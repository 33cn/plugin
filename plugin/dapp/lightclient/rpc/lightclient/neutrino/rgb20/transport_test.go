package rgb20

import (
	"context"
	"sync"
	"testing"
	"time"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeTransportGateway is an in-memory gateway used to drive the poll loop.
type fakeTransportGateway struct {
	mu          sync.Mutex
	consignment []byte
	txid        string // defaults to strings111
	getErr      error
	ackErr      error
	gets        int
	acks        []bool
	ackTxids    []string
}

func (f *fakeTransportGateway) ConsignmentGet(_ context.Context, recipientID string) (*ConsignmentResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if f.getErr != nil {
		return nil, f.getErr
	}
	if len(f.consignment) == 0 {
		return nil, ErrConsignmentNotFound
	}
	txid := f.txid
	if txid == "" {
		txid = strings111
	}
	return &ConsignmentResult{Consignment: f.consignment, TxID: txid}, nil
}

const strings111 = "1111111111111111111111111111111111111111111111111111111111111111"

func (f *fakeTransportGateway) AckPost(_ context.Context, _, txid string, ack bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ackErr != nil {
		return false, f.ackErr
	}
	f.acks = append(f.acks, ack)
	f.ackTxids = append(f.ackTxids, txid)
	return len(f.acks) == 1, nil
}

func (f *fakeTransportGateway) counts() (int, []bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets, append([]bool(nil), f.acks...)
}

func (f *fakeTransportGateway) ackedTxids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ackTxids...)
}

// newTransportTestAdapter connects an adapter to the mock sidecar without starting the
// background pollers, so each test drives `pollTransportGatewayOnce` itself.
func newTransportTestAdapter(t *testing.T, mock *MockSidecar, cfg func(*Config)) (*Adapter, func()) {
	t.Helper()
	seedMockAsset(mock, mockSidecarAssetID, 6)
	sock, cleanup := StartTestSidecar(t, mock)
	conf := Config{
		SidecarAddr: sock,
		Contracts: []Contract{
			{Symbol: "RGB20_USDT", AssetID: mockSidecarAssetID, MinDeposit: 100, MinWithdraw: 100},
		},
	}
	if cfg != nil {
		cfg(&conf)
	}
	adapter, err := NewAdapter(conf, NewMemStore())
	require.NoError(t, err)
	adapter.SetBridge(&fakeBridge{})
	require.NoError(t, adapter.Connect(context.Background()))
	return adapter, cleanup
}

func newPendingReceive(t *testing.T, adapter *Adapter) *ReceiveRecord {
	t.Helper()
	return newPendingReceiveForRequest(t, adapter, "req-1")
}

func newPendingReceiveForRequest(t *testing.T, adapter *Adapter, requestID string) *ReceiveRecord {
	t.Helper()
	rec, err := adapter.DepositFlow(context.Background(), signedDepositRequest(t, &DepositRequest{
		RequestID:   requestID,
		AssetSymbol: "RGB20_USDT",
		Amount:      1000,
		Chain33Addr: "1JnYYeefMhWsXvZyvjCKPZK7eYQdFpzDsk",
	}))
	require.NoError(t, err)
	require.NotEmpty(t, rec.RecipientID, "sidecar must return the invoice's recipient_id")
	return rec
}

func TestCreateReceive_PassesTransportEndpointAndStoresRecipientID(t *testing.T) {
	mock := NewMockSidecar()
	var gotEndpoint string
	mock.CreateReceiveFn = func(_ context.Context, req *pb.CreateReceiveRequest) (*pb.ReceiveData, error) {
		gotEndpoint = req.TransportEndpoint
		return &pb.ReceiveData{
			Invoice:     "rgb:invoice",
			ReceiveId:   "rcv-1",
			RecipientId: "bcrt:beneficiary",
		}, nil
	}
	adapter, cleanup := newTransportTestAdapter(t, mock, func(c *Config) {
		c.TransportEndpoint = "rpcs://gw.example.com/0.2/json-rpc"
	})
	defer cleanup()

	rec, err := adapter.DepositFlow(context.Background(), signedDepositRequest(t, &DepositRequest{
		RequestID: "req-1", AssetSymbol: "RGB20_USDT", Amount: 1000,
		Chain33Addr: "1JnYYeefMhWsXvZyvjCKPZK7eYQdFpzDsk",
	}))
	require.NoError(t, err)
	require.Equal(t, "rpcs://gw.example.com/0.2/json-rpc", gotEndpoint)
	require.Equal(t, "bcrt:beneficiary", rec.RecipientID)
	// The mapping is persisted, so a restart can resume polling.
	stored, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, "bcrt:beneficiary", stored.RecipientID)
}

func TestPollTransport_SuccessAcksTrueAndIsIdempotent(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	rec := newPendingReceive(t, adapter)

	var provided []byte
	mock.OnProvide = func(_ context.Context, req *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
		provided = req.Consignment
		return &pb.TransferState{
			ReceiveId: rec.ReceiveID, Status: "settled", Amount: rec.Amount,
			AssetId: mockSidecarAssetID, Txid: strings111, Vout: 0,
		}, nil
	}
	gw := &fakeTransportGateway{consignment: []byte("consignment-bytes")}

	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	require.Equal(t, []byte("consignment-bytes"), provided, "the fetched bytes go to the existing ProvideConsignment path")
	gets, acks := gw.counts()
	require.Equal(t, 1, gets)
	require.Equal(t, []bool{true}, acks)
	require.Equal(t, []string{strings111}, gw.ackedTxids(), "the ACK targets the transport txid")
	stored, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, "true", stored.GatewayAck)

	// A second round must not fetch, re-validate or re-ACK.
	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	gets, acks = gw.counts()
	require.Equal(t, 1, gets)
	require.Equal(t, []bool{true}, acks)
}

func TestPollTransport_ValidationFailureNacksWithoutFreezingReceive(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	rec := newPendingReceive(t, adapter)

	// The sidecar marks an affirmative refusal with INVALID_ARGUMENT (see the proto's
	// ProvideConsignment contract). A rejection is NACKed at the gateway to defer the bad entry,
	// but it must not become a terminal state on the receive: anonymous garbage posted to the
	// shared recipient_id must not stop this receive from polling for a later valid consignment.
	mock.OnProvide = func(context.Context, *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
		return nil, status.Error(codes.InvalidArgument, "consignment invalid: no seal at the TSS script")
	}
	gw := &fakeTransportGateway{consignment: []byte("bad-consignment")}

	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	_, acks := gw.counts()
	require.Equal(t, []bool{false}, acks, "a rejected consignment must be NACKed")
	stored, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Empty(t, stored.GatewayAck, "a rejection must not freeze the receive record")

	// The receive remains pollable and keeps NACKing the still-head entry.
	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	_, acks = gw.counts()
	require.Equal(t, []bool{false, false}, acks)
}

// Garbage first, then a valid consignment for the same receive: the rejected entry is deferred
// by the gateway NACK and the receive keeps polling until it fetches and accepts the valid one.
func TestPollTransport_RejectedEntryDoesNotBlockLaterValidConsignment(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	rec := newPendingReceive(t, adapter)

	const validTxid = "3333333333333333333333333333333333333333333333333333333333333333"
	mock.OnProvide = func(_ context.Context, req *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
		if string(req.Consignment) == "garbage" {
			return nil, status.Error(codes.InvalidArgument, "consignment invalid: garbage")
		}
		return &pb.TransferState{
			ReceiveId: req.ReceiveIdHint, Status: "settled", Amount: rec.Amount,
			AssetId: mockSidecarAssetID, Txid: validTxid, Vout: 0,
		}, nil
	}
	gw := &queueTransportGateway{entries: []queueEntry{
		{txid: "4444444444444444444444444444444444444444444444444444444444444444", consignment: []byte("garbage")},
		{txid: validTxid, consignment: []byte("valid")},
	}}

	// Round 1: garbage at the head is rejected and NACKed (deferred); receive stays pollable.
	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	stored, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Empty(t, stored.GatewayAck, "the rejected garbage must not freeze the receive")

	// Round 2: the deferred garbage no longer hides the valid consignment, which is accepted.
	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	stored, err = adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, "true", stored.GatewayAck)
	require.Equal(t, []byte("valid"), stored.Consignment)

	gw.mu.Lock()
	defer gw.mu.Unlock()
	require.NotNil(t, gw.entries[0].ack)
	require.False(t, *gw.entries[0].ack)
	require.False(t, gw.entries[0].consumed)
	require.True(t, gw.entries[1].consumed)
}

// A consignment that belongs to another receive is a normal result for a stale consumer: every
// address-based invoice shares one recipient_id. It must not be positively ACKed (that would
// consume the consignment and the receive it really settles would never see it). B7: it is
// NACKed (ack false) at the gateway so the gateway defers it behind fresh entries, while the stale
// receive record stays un-frozen and keeps polling.
func TestPollTransport_NotForThisReceiveLeavesItForTheNextReceive(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	stale := newPendingReceiveForRequest(t, adapter, "req-stale")
	matching := newPendingReceiveForRequest(t, adapter, "req-matching")

	mock.OnProvide = func(_ context.Context, req *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
		if req.ReceiveIdHint == stale.ReceiveID {
			return nil, status.Error(codes.FailedPrecondition, "consignment does not correspond to hinted receive")
		}
		return &pb.TransferState{
			ReceiveId: req.ReceiveIdHint, Status: "settled", Amount: matching.Amount,
			AssetId: mockSidecarAssetID, Txid: strings111,
		}, nil
	}
	gw := &fakeTransportGateway{consignment: []byte("consignment-bytes")}

	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	gets, acks := gw.counts()
	require.Equal(t, 2, gets, "both receives are polled in the same round")
	require.ElementsMatch(t, []bool{true, false}, acks,
		"the matching receive ACKs true; the stale receive NACKs the mismatch to defer it")

	staleStored, err := adapter.receives.Get(stale.ReceiveID)
	require.NoError(t, err)
	require.Empty(t, staleStored.GatewayAck, "a non-matching consignment must not freeze the receive")
	require.Equal(t, ReceiveStatusCreated, staleStored.Status)

	matchingStored, err := adapter.receives.Get(matching.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, "true", matchingStored.GatewayAck)

	// The stale receive keeps polling (and keeps NACKing a still-mismatched head entry).
	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	gets, acks = gw.counts()
	require.Equal(t, 3, gets)
	require.Len(t, acks, 3)
	require.False(t, acks[2], "the remaining stale receive keeps NACKing the mismatch")
}

// queueTransportGateway is a stateful fake of the gateway's queue semantics for B7:
// consignment.get returns the oldest fresh (never-ACKed) entry, or the oldest NACKed entry when no
// fresh remains; a positive ACK consumes the entry; a NACK keeps it queued but deferred behind
// fresh entries.
type queueTransportGateway struct {
	mu      sync.Mutex
	entries []queueEntry
}

type queueEntry struct {
	txid        string
	consignment []byte
	ack         *bool
	consumed    bool
}

func (q *queueTransportGateway) ConsignmentGet(_ context.Context, recipientID string) (*ConsignmentResult, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var fresh, rejected *queueEntry
	for i := range q.entries {
		e := &q.entries[i]
		if e.consumed {
			continue
		}
		if e.ack == nil {
			if fresh == nil {
				fresh = e
			}
		} else if !*e.ack && rejected == nil {
			rejected = e
		}
	}
	pick := fresh
	if pick == nil {
		pick = rejected
	}
	if pick == nil {
		return nil, ErrConsignmentNotFound
	}
	return &ConsignmentResult{Consignment: pick.consignment, TxID: pick.txid}, nil
}

func (q *queueTransportGateway) AckPost(_ context.Context, _, txid string, ack bool) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.entries {
		e := &q.entries[i]
		if e.txid != txid {
			continue
		}
		if e.ack != nil && *e.ack {
			if ack {
				return false, nil
			}
			return false, nil
		}
		changed := e.ack == nil || *e.ack != ack
		v := ack
		e.ack = &v
		if ack {
			e.consumed = true
		}
		return changed, nil
	}
	return false, nil
}

// B7 head-of-line blocking: a mismatched consignment ahead of the real one in the gateway queue
// must not block the real consignment. The stale attempt NACKs the head entry (deferring it), and
// the next poll reaches the real consignment and ACKs it true.
func TestPollTransport_MismatchedHeadDoesNotBlockRealConsignment(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	rec := newPendingReceive(t, adapter)

	const realTxid = "2222222222222222222222222222222222222222222222222222222222222222"
	// First call (head entry) is not for this receive; the real consignment is behind it.
	calls := 0
	mock.OnProvide = func(_ context.Context, req *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
		calls++
		if calls == 1 {
			return nil, status.Error(codes.FailedPrecondition, "consignment does not correspond to hinted receive")
		}
		return &pb.TransferState{
			ReceiveId: req.ReceiveIdHint, Status: "settled", Amount: rec.Amount,
			AssetId: mockSidecarAssetID, Txid: realTxid,
		}, nil
	}
	gw := &queueTransportGateway{entries: []queueEntry{
		{txid: strings111, consignment: []byte("mismatched")},
		{txid: realTxid, consignment: []byte("real")},
	}}

	// Round 1: gets the mismatched head entry → NACK defers it; receive stays pollable.
	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	stored, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Empty(t, stored.GatewayAck, "a NACK must not freeze the receive record")

	// Round 2: the deferred entry no longer hides the real consignment → ACK true consumes it.
	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	stored, err = adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, "true", stored.GatewayAck)
	require.Equal(t, []byte("real"), stored.Consignment)

	// The mismatched entry remains queued as NACKed (not consumed) for a later consumer.
	gw.mu.Lock()
	defer gw.mu.Unlock()
	require.NotNil(t, gw.entries[0].ack)
	require.False(t, *gw.entries[0].ack)
	require.False(t, gw.entries[0].consumed)
	require.True(t, gw.entries[1].consumed)
}

// INTERNAL is an infrastructure failure, not a verdict: it must neither become a NACK nor be
// mistaken for "not this receive".
func TestPollTransport_InternalErrorDoesNotAck(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	rec := newPendingReceive(t, adapter)

	mock.OnProvide = func(context.Context, *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
		return nil, status.Error(codes.Internal, "btcd rpc failure while resolving the witness")
	}
	gw := &fakeTransportGateway{consignment: []byte("consignment-bytes")}

	err := adapter.pollTransportGatewayOnce(context.Background(), gw)
	require.Error(t, err)
	_, acks := gw.counts()
	require.Empty(t, acks, "an infrastructure error is not a rejection")
	stored, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Empty(t, stored.GatewayAck)
}

// #99: the gateway indexes a consignment by the txid the payer posted. The sidecar's settled txid
// is not that index key, so the ACK must target the transport txid even when the two differ —
// otherwise the gateway answers -300 and the ACK retries forever.
func TestPollTransport_AckTargetsTransportTxid(t *testing.T) {
	const transportTxid = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const sidecarTxid = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	rec := newPendingReceive(t, adapter)

	mock.OnProvide = func(context.Context, *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
		return &pb.TransferState{
			ReceiveId: rec.ReceiveID, Status: "settled", Amount: rec.Amount,
			AssetId: mockSidecarAssetID, Txid: sidecarTxid,
		}, nil
	}
	gw := &fakeTransportGateway{consignment: []byte("consignment-bytes"), txid: transportTxid}

	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	gets, acks := gw.counts()
	require.Equal(t, 1, gets)
	require.Equal(t, []bool{true}, acks, "a valid transfer is still ACKed true")
	require.Equal(t, []string{transportTxid}, gw.ackedTxids(),
		"the ACK must locate the consignment by the transport txid, not the sidecar's settled txid")
}

func TestAckTxidMismatch(t *testing.T) {
	require.NoError(t, ackTxidMismatch("", &pb.TransferState{Txid: "b"}), "no transport txid, nothing to compare")
	require.NoError(t, ackTxidMismatch("a", nil))
	require.NoError(t, ackTxidMismatch("a", &pb.TransferState{}), "sidecar provided no txid")
	require.NoError(t, ackTxidMismatch("ABC", &pb.TransferState{Txid: "abc"}), "case is not a mismatch")
	err := ackTxidMismatch("aaaa", &pb.TransferState{Txid: "bbbb"})
	require.Error(t, err, "a differing sidecar txid is reported")
	require.Contains(t, err.Error(), "aaaa")
	require.Contains(t, err.Error(), "bbbb")
}

func TestRecordTransportAckRefusesEmptyTxid(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	rec := newPendingReceive(t, adapter)
	gw := &fakeTransportGateway{}

	err := adapter.recordTransportAck(context.Background(), gw, rec, "", true)
	require.Error(t, err)
	_, acks := gw.counts()
	require.Empty(t, acks, "an ACK without the transport txid would target an ambiguous entry")
}

func TestPollTransport_TransientSidecarErrorDoesNotAck(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	rec := newPendingReceive(t, adapter)

	mock.OnProvide = func(context.Context, *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
		return nil, status.Error(codes.Unavailable, "sidecar is restarting")
	}
	gw := &fakeTransportGateway{consignment: []byte("consignment-bytes")}

	err := adapter.pollTransportGatewayOnce(context.Background(), gw)
	require.Error(t, err)
	_, acks := gw.counts()
	require.Empty(t, acks, "cannot conclude invalidity when the sidecar is unreachable")
	stored, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Empty(t, stored.GatewayAck)
}

func TestPollTransport_GatewayNotFoundIsNotAnError(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	newPendingReceive(t, adapter)

	gw := &fakeTransportGateway{getErr: ErrConsignmentNotFound}
	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	_, acks := gw.counts()
	require.Empty(t, acks)
}

func TestPollTransport_GatewayHTTPErrorPropagates(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	newPendingReceive(t, adapter)

	gw := &fakeTransportGateway{getErr: &transportHTTPError{StatusCode: 503, Reason: "unavailable"}}
	err := adapter.pollTransportGatewayOnce(context.Background(), gw)
	require.Error(t, err)
	var httpErr *transportHTTPError
	require.ErrorAs(t, err, &httpErr)
	require.True(t, IsRetryableTransportError(httpErr))
	_, acks := gw.counts()
	require.Empty(t, acks)
}

func TestPollTransport_SettledReceiveWithoutConsignmentIsStillFetched(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	rec := newPendingReceive(t, adapter)

	// Simulate the transfer poller winning the race: it sees the sidecar's settled transfer and
	// settles the local receive before this poller has fetched the consignment bytes.
	require.NoError(t, adapter.receives.Settle(rec.ReceiveID, strings111, 1, strings111+":1"))
	stored, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, ReceiveStatusSettled, stored.Status)
	require.Empty(t, stored.Consignment, "the race leaves the record settled with no bytes")

	// The sidecar answers a repeated provide for an already-settled receive with the settled record.
	mock.OnProvide = func(_ context.Context, req *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
		return &pb.TransferState{
			ReceiveId: req.ReceiveIdHint, Status: "settled", Amount: rec.Amount,
			AssetId: mockSidecarAssetID, Txid: strings111, Vout: 1,
		}, nil
	}
	gw := &fakeTransportGateway{consignment: []byte("consignment-bytes")}

	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	gets, acks := gw.counts()
	require.Equal(t, 1, gets,
		"a settled receive that still lacks the consignment must remain in the transport poll")
	require.Equal(t, []bool{true}, acks)
	stored, err = adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, []byte("consignment-bytes"), stored.Consignment)
	require.Equal(t, "true", stored.GatewayAck)
	require.Equal(t, ReceiveStatusSettled, stored.Status, "fetching the bytes must not undo the settlement")

	// Once the bytes are stored, the poller leaves the record alone.
	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	gets, acks = gw.counts()
	require.Equal(t, 1, gets)
	require.Equal(t, []bool{true}, acks)
}

func TestPollTransport_FinalReceiveIsNotFetched(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	rec := newPendingReceive(t, adapter)
	require.NoError(t, adapter.receives.UpdateStatus(rec.ReceiveID, ReceiveStatusMinted))

	gw := &fakeTransportGateway{consignment: []byte("consignment-bytes")}
	require.NoError(t, adapter.pollTransportGatewayOnce(context.Background(), gw))
	gets, acks := gw.counts()
	require.Equal(t, 0, gets, "a final receive cannot be advanced by a consignment")
	require.Empty(t, acks)
}

func TestNextGatewayBackoff(t *testing.T) {
	require.Equal(t, 2*defaultGatewayPollInterval, nextGatewayBackoff(defaultGatewayPollInterval))
	require.Equal(t, gatewayMaxBackoff, nextGatewayBackoff(gatewayMaxBackoff))
	require.Equal(t, gatewayMaxBackoff, nextGatewayBackoff(gatewayMaxBackoff/2))
	require.Equal(t, defaultGatewayPollInterval, nextGatewayBackoff(0))
	// Never exceeds the cap.
	d := defaultGatewayPollInterval
	for i := 0; i < 20; i++ {
		d = nextGatewayBackoff(d)
		require.LessOrEqual(t, d, gatewayMaxBackoff)
	}
}

func TestStartWithoutTransportConfigDoesNotPanic(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, nil)
	defer cleanup()
	// No gateway and no endpoint configured: Start must simply not start the poller.
	require.NoError(t, adapter.Start(context.Background()))
	rec := newPendingReceive(t, adapter)
	require.NotEmpty(t, rec.RecipientID)
	adapter.Stop()
}

func TestStartWithGatewayConfigured(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTransportTestAdapter(t, mock, func(c *Config) {
		c.TransportGateway = "http://127.0.0.1:1/0.2/json-rpc"
		c.AllowInsecureGatewayHTTP = true
		c.TransportEndpoint = "rpcs://gw.example.com/0.2/json-rpc"
	})
	defer cleanup()
	require.NoError(t, adapter.Start(context.Background()))
	// Give the goroutine a moment to start, then stop: an unreachable gateway must not hang Stop.
	time.Sleep(10 * time.Millisecond)
	adapter.Stop()
}
