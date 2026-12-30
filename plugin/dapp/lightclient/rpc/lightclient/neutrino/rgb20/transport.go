package rgb20

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Consignment delivery through the standard RGB HTTP JSON-RPC transport.
//
// After `CreateReceive`, the bridge registers the invoice's `recipient_id` on the local receive
// record and polls the gateway for a consignment. The fetching/validation/ACK loop is strictly
// additive: the custom upload endpoint (http.go) stays available for E2E and out-of-band
// delivery, while the gateway is the production path.

const (
	// defaultGatewayPollInterval is how often a healthy gateway is polled.
	defaultGatewayPollInterval = 5 * time.Second
	// gatewayMaxBackoff caps the retry delay when the gateway is unavailable.
	gatewayMaxBackoff = time.Minute
)

// transportGateway is the subset of TransportClient the poll loop needs (an interface so tests
// can drive the loop without HTTP).
type transportGateway interface {
	ConsignmentGet(ctx context.Context, recipientID string) (*ConsignmentResult, error)
	AckPost(ctx context.Context, recipientID, txid string, ack bool) (bool, error)
}

// runTransportGatewayPolling polls the gateway until the adapter stops. Failures back off
// exponentially (capped) and never block the rest of the bridge.
func (a *Adapter) runTransportGatewayPolling() {
	defer a.wg.Done()
	client, err := NewTransportClient(a.cfg.TransportGateway, nil)
	if err != nil {
		// A malformed endpoint is a configuration error; retrying cannot fix it. Log loudly and
		// leave the rest of the adapter running (the custom upload endpoint still works).
		log.Error("rgb20 transport gateway disabled: invalid transportGateway", "endpoint", a.cfg.TransportGateway, "err", err)
		return
	}
	client.SetAuthToken(a.cfg.GatewayToken)
	log.Info("rgb20 transport gateway polling started", "endpoint", a.cfg.TransportGateway)

	delay := defaultGatewayPollInterval
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-time.After(delay):
		}
		if err := a.pollTransportGatewayOnce(a.ctx, client); err != nil {
			next := nextGatewayBackoff(delay)
			log.Warn("rgb20 transport gateway poll failed; will retry",
				"endpoint", a.cfg.TransportGateway, "retryIn", next, "err", err)
			delay = next
			continue
		}
		delay = defaultGatewayPollInterval
	}
}

// nextGatewayBackoff doubles the retry delay up to gatewayMaxBackoff. A first failure moves from
// the normal interval to twice it, so a flapping gateway is not hammered.
func nextGatewayBackoff(current time.Duration) time.Duration {
	if current < defaultGatewayPollInterval {
		return defaultGatewayPollInterval
	}
	next := current * 2
	if next < current || next > gatewayMaxBackoff {
		return gatewayMaxBackoff
	}
	return next
}

// pollTransportGatewayOnce advances every receive that still needs its consignment fetched from
// the gateway. It stops the round on the first gateway error so the caller can back off.
//
// The delivery state machine must not be gated on the settlement state machine. The sidecar can
// report a transfer as settled before this node has fetched the consignment: the transfer poll
// (pollTransfers) settles the receive from the sidecar's settled list, while the bytes only arrive
// here, and the two pollers run on independent timers. When the transfer poller wins that race the
// record is already `settled` with no consignment stored, and `submitDeposit` would retry
// "consignment not provided" forever. `settled` records that still lack the bytes therefore stay in
// scope here; the sidecar handles a repeated provide for an already-settled receive idempotently
// (engine.rs provide_consignment returns the existing settled record when it corresponds).
func (a *Adapter) pollTransportGatewayOnce(ctx context.Context, gw transportGateway) error {
	recs, err := a.receives.ListByStatus("")
	if err != nil {
		return fmt.Errorf("list receives: %w", err)
	}
	for _, rec := range recs {
		if rec.RecipientID == "" || rec.GatewayAck == "true" {
			// Legacy receive (no sidecar recipient_id) or already positively ACKed: nothing to poll.
			// Legacy "false" records (from before NACKs became non-terminal) stay pollable.
			continue
		}
		switch rec.Status {
		case ReceiveStatusCreated:
			// Waiting for the sidecar to settle; fetch so the bytes are stored before it does.
		case ReceiveStatusSettled:
			// The transfer poller may have settled the receive before this poller fetched the
			// consignment (see the doc comment). Keep polling until the bytes are stored; once
			// they are, there is nothing left to fetch.
			if len(rec.Consignment) > 0 {
				continue
			}
		default:
			// minted/failed/timeout/rejected: the receive is final, a consignment cannot advance it.
			continue
		}
		if err := a.pollTransportReceive(ctx, gw, rec); err != nil {
			return fmt.Errorf("receive %s: %w", rec.ReceiveID, err)
		}
	}
	return nil
}

// pollTransportReceive fetches, validates and ACKs one receive.
//
// Funds correctness: ACK true only after the sidecar accepted the consignment. A NACK (ack false)
// is used for an explicit sidecar rejection or a consignment that does not settle this receive,
// but it is never persisted as a terminal state on the receive record: the gateway's NACK
// semantics keep the entry queued but defer it behind never-rejected entries, so an anonymous
// garbage consignment at the head of the queue cannot poison the receive forever; it keeps
// polling and eventually fetches its own valid consignment.
//
// B7: a consignment belonging to another receive (address-based invoices share one recipient_id)
// is likewise NACKed without writing GatewayAck. Transport/sidecar-unavailable errors are not
// ACKed either: the bridge cannot conclude the bytes are invalid, so it retries later.
func (a *Adapter) pollTransportReceive(ctx context.Context, gw transportGateway, rec *ReceiveRecord) error {
	res, err := gw.ConsignmentGet(ctx, rec.RecipientID)
	if errors.Is(err, ErrConsignmentNotFound) {
		return nil // not delivered yet
	}
	if err != nil {
		return err
	}

	st, err := a.ProvideConsignment(ctx, res.Consignment, rec.ReceiveID)
	if err != nil {
		switch consignmentVerdictOf(err) {
		case consignmentNotForReceive:
			// Defer it behind fresh entries at the gateway (NACK is not final) but do NOT write
			// GatewayAck on this receive: this receive must keep polling for its own consignment.
			log.Debug("rgb20 transport: consignment does not settle this receive; deferring it at the gateway",
				"receiveId", rec.ReceiveID, "txid", res.TxID, "err", err)
			return a.nackConsignment(ctx, gw, rec, res.TxID)
		case consignmentRejected:
			// A rejection is not a terminal verdict for the receive: anyone can post anonymous
			// garbage to the shared recipient_id. Defer the rejected entry at the gateway (NACK)
			// without freezing this receive so a later valid consignment can still be fetched.
			log.Warn("rgb20 transport: sidecar rejected the consignment; deferring it at the gateway",
				"receiveId", rec.ReceiveID, "txid", res.TxID, "err", err)
			return a.nackConsignment(ctx, gw, rec, res.TxID)
		default:
			return fmt.Errorf("provide consignment (transient, will retry): %w", err)
		}
	}

	// The ACK locates the consignment by the txid the gateway stored it under (the transport id),
	// never by the sidecar's settled txid: the gateway indexes consignment.post by the payer's
	// txid, so a different-looking settled id answers -300 and the ACK retries forever (#99). The
	// sidecar id is only a consistency signal; a mismatch is surfaced but must not redirect the ACK.
	if err := ackTxidMismatch(res.TxID, st); err != nil {
		log.Error("rgb20 transport: sidecar settled txid differs from the transport txid; ACKing with the transport txid",
			"receiveId", rec.ReceiveID, "err", err)
	}
	return a.recordTransportAck(ctx, gw, rec, res.TxID, true)
}

// consignmentVerdict is how the bridge must react to the sidecar's answer to ProvideConsignment.
// The sidecar encodes the business outcome in the gRPC status code (see proto/rgb_sidecar.proto).
type consignmentVerdict int

const (
	// consignmentTransient: no verdict (RPC/transport failure, sidecar-internal error). Retry,
	// never ACK.
	consignmentTransient consignmentVerdict = iota
	// consignmentNotForReceive: the bytes do not settle this receive. NACK at the gateway (defer) without finalizing this receive record.
	consignmentNotForReceive
	// consignmentRejected: the sidecar affirmatively refused the bytes. NACK at the gateway (defer) without finalizing this receive record.
	consignmentRejected
)

// consignmentVerdictOf classifies the sidecar error. Only the two codes the sidecar documents as
// business outcomes are interpreted; every other code (including plain Go errors, which
// status.FromError reports as Unknown) is infrastructure and retried without an ACK.
func consignmentVerdictOf(err error) consignmentVerdict {
	st, ok := status.FromError(err)
	if !ok {
		return consignmentTransient
	}
	switch st.Code() {
	case codes.FailedPrecondition:
		return consignmentNotForReceive
	case codes.InvalidArgument:
		return consignmentRejected
	default:
		return consignmentTransient
	}
}

// ackTxidMismatch reports a sidecar settled txid that differs from the transport txid. It is
// informational only: the ACK always targets the transport txid.
func ackTxidMismatch(transportTxid string, st *pb.TransferState) error {
	if transportTxid == "" || st == nil || st.Txid == "" {
		return nil
	}
	if strings.EqualFold(transportTxid, st.Txid) {
		return nil
	}
	return fmt.Errorf("sidecar settled txid %s differs from transport txid %s", st.Txid, transportTxid)
}

// nackConsignment posts a NACK for a consignment that must not be accepted by rec, without marking
// rec as finally ACKed. The gateway keeps NACKed entries queued but defers them behind fresh ones,
// so a mismatched or garbage consignment at the head of the queue cannot block the valid one.
// A NACK is keyed by the transport txid (same key as the positive ACK).
func (a *Adapter) nackConsignment(ctx context.Context, gw transportGateway, rec *ReceiveRecord,
	txid string) error {

	if txid == "" {
		return fmt.Errorf("refusing to nack a consignment without the transport txid")
	}
	if _, err := gw.AckPost(ctx, rec.RecipientID, txid, false); err != nil {
		return fmt.Errorf("ack.post(false) for deferred consignment: %w", err)
	}
	return nil
}

// recordTransportAck posts the ACK and persists it. A repeated ACK with the same value is
// idempotent at the gateway (it answers false); once persisted, the receive is never polled again.
//
// txid must be the transport id returned by ConsignmentGet: the gateway locates the consignment
// it should mark by that id, and an empty id falls back to "whatever get would return", which is
// ambiguous when several consignments share a recipient_id.
func (a *Adapter) recordTransportAck(ctx context.Context, gw transportGateway, rec *ReceiveRecord,
	txid string, ack bool) error {

	if txid == "" {
		return fmt.Errorf("refusing to ack(%t) without the transport txid", ack)
	}
	created, err := gw.AckPost(ctx, rec.RecipientID, txid, ack)
	if err != nil {
		return fmt.Errorf("ack.post(%t): %w", ack, err)
	}
	// Re-read: `ProvideConsignment` persists the consignment bytes on the same record, so writing
	// the stale copy from the poll snapshot would drop them (and the later mint path needs them).
	stored, err := a.receives.Get(rec.ReceiveID)
	if err != nil {
		return fmt.Errorf("reload receive for gateway ack: %w", err)
	}
	stored.GatewayAck = strconv.FormatBool(ack)
	if err := a.receives.Put(stored); err != nil {
		return fmt.Errorf("persist gateway ack: %w", err)
	}
	log.Info("rgb20 transport: consignment ACK recorded",
		"receiveId", stored.ReceiveID, "ack", ack, "created", created)
	return nil
}
