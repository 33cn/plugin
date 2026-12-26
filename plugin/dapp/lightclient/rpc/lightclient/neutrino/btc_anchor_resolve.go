package neutrino

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/chaincfg"
)

const (
	// btcAnchorResolveQueryTimeout bounds one main-chain checkpoint query. QueryChain can hang
	// under concurrency, so retries always use a bounded context.
	btcAnchorResolveQueryTimeout = 5 * time.Second
	// btcAnchorResolveRetryInterval is how long the relay waits between transient main-chain
	// anchor query failures before retrying.
	btcAnchorResolveRetryInterval = 3 * time.Second
)

// btcAnchorFetcher returns the on-chain lightclient checkpoint anchor, whether the query is
// unsupported by an older executor, or a transient error that must be retried.
type btcAnchorFetcher func(ctx context.Context) (anchor *ltypes.BtcHeader, unsupported bool, err error)

// fetchOnChainBtcCheckpoint queries the main-chain lightclient executor's highest checkpoint
// (the same Query_GetBtcCheckpoint the bootstrap anchor guard uses).
func (n *neutrinoClient) fetchOnChainBtcCheckpoint(ctx context.Context) (*ltypes.BtcHeader, bool, error) {
	if n == nil || n.mainChainGrpc == nil {
		return nil, false, errors.New("main chain grpc client unavailable")
	}
	qctx, cancel := context.WithTimeout(ctx, btcAnchorResolveQueryTimeout)
	defer cancel()
	reply, err := n.mainChainGrpc.QueryChain(qctx, &types.ChainExecutor{
		Driver:   ltypes.LightclientX,
		FuncName: btcChainAnchorQuery,
	})
	if err != nil {
		if isBtcAnchorQueryUnsupported(err) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("query %s: %w", btcChainAnchorQuery, err)
	}
	if reply == nil {
		return nil, false, fmt.Errorf("query %s: empty reply", btcChainAnchorQuery)
	}
	if !reply.GetIsOk() {
		msg := strings.TrimSpace(string(reply.GetMsg()))
		if isBtcAnchorQueryUnsupported(errors.New(msg)) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("query %s failed: %s", btcChainAnchorQuery, msg)
	}
	header := &ltypes.BtcHeader{}
	if err = types.Decode(reply.GetMsg(), header); err != nil {
		return nil, false, fmt.Errorf("decode %s: %w", btcChainAnchorQuery, err)
	}
	return header, false, nil
}

// checkpointFromBtcHeader converts the on-chain anchor into a chaincfg checkpoint. A zero
// height with an empty hash means "the network has no anchor"; malformed values are errors.
func checkpointFromBtcHeader(anchor *ltypes.BtcHeader) (*chaincfg.Checkpoint, error) {
	if anchor == nil {
		return nil, nil
	}
	height := anchor.GetHeight()
	hashStr := strings.TrimSpace(anchor.GetHash())
	if height == 0 {
		if hashStr != "" {
			return nil, fmt.Errorf("on-chain btc checkpoint has height 0 but non-empty hash %q", hashStr)
		}
		return nil, nil
	}
	if height > math.MaxInt32 {
		return nil, fmt.Errorf("on-chain btc checkpoint height %d exceeds int32 range", height)
	}
	hash, err := ltypes.ParseBtcCheckpointHash(hashStr)
	if err != nil {
		return nil, fmt.Errorf("on-chain btc checkpoint at height %d has invalid hash %q: %w", height, hashStr, err)
	}
	return &chaincfg.Checkpoint{Height: int32(height), Hash: hash}, nil
}

// resolveBtcAnchorParams merges the main-chain lightclient anchor with the local network params.
//
// Rules (fail-closed):
//   - A locally configured [exec.sub.lightclient] checkpoint must match the main-chain anchor
//     exactly (height and hash); otherwise the node refuses to start the relay.
//   - Without local config, the main-chain anchor is appended to the chaincfg checkpoints
//     (it must be strictly above the built-in anchors, or match one with the same hash).
//   - A main-chain "no anchor" (height 0) is only consistent on networks without built-in
//     checkpoints; otherwise it indicates a net/build mismatch and is rejected.
func resolveBtcAnchorParams(baseParams *chaincfg.Params, localCheckpoint *chaincfg.Checkpoint,
	anchor *ltypes.BtcHeader) (*chaincfg.Params, error) {
	anchorCP, err := checkpointFromBtcHeader(anchor)
	if err != nil {
		return nil, err
	}
	if localCheckpoint != nil {
		if anchorCP == nil {
			return nil, fmt.Errorf("btc checkpoint mismatch: local [exec.sub.lightclient] configures "+
				"%d:%s, but the main-chain lightclient executor reports no btc checkpoint",
				localCheckpoint.Height, localCheckpoint.Hash)
		}
		if anchorCP.Height != localCheckpoint.Height || !anchorCP.Hash.IsEqual(localCheckpoint.Hash) {
			return nil, fmt.Errorf("btc checkpoint mismatch: local [exec.sub.lightclient] configures "+
				"%d:%s, but the main-chain lightclient executor anchor is %d:%s",
				localCheckpoint.Height, localCheckpoint.Hash, anchorCP.Height, anchorCP.Hash)
		}
		return ltypes.BtcChainParamsWithCheckpoint(baseParams, localCheckpoint)
	}
	if anchorCP == nil {
		if baseParams != nil && len(baseParams.Checkpoints) > 0 {
			return nil, fmt.Errorf("btc checkpoint mismatch: the main-chain lightclient executor reports no "+
				"btc checkpoint, but this node has built-in chaincfg checkpoints for %s", baseParams.Name)
		}
		return ltypes.BtcChainParamsWithCheckpoint(baseParams, nil)
	}
	return ltypes.BtcChainParamsWithCheckpoint(baseParams, anchorCP)
}

// resolveRelayAnchorOrFail resolves the header relay's effective anchor after fork activation.
// A context cancellation (shutdown) returns nil so the relay exits quietly. Any other non-nil
// error is a checkpoint configuration mismatch or malformed anchor that will never heal: the
// relay fails closed by panicking, matching the Start-time fail-closed path, instead of silently
// killing only the header relay goroutine while the rest of the bridge keeps running.
func (n *neutrinoClient) resolveRelayAnchorOrFail(ctx context.Context, baseParams *chaincfg.Params,
	report *btcHeaderReportLimiter) *chaincfg.Params {
	effective, err := resolveBtcAnchorWithRetry(ctx, n.fetchOnChainBtcCheckpoint,
		baseParams, n.localBtcCheckpoint, btcAnchorResolveRetryInterval, func(retryErr error) {
			if report == nil || report.allow("anchor-query") {
				log.Warn("waiting for the main-chain lightclient btc checkpoint anchor; retrying",
					"err", retryErr)
			}
		})
	if err == nil {
		return effective
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		(ctx != nil && ctx.Err() != nil) {
		log.Info("submitBitcoinHeaders resolve main-chain btc checkpoint anchor cancelled on shutdown")
		return nil
	}
	log.Error("submitBitcoinHeaders resolve main-chain btc checkpoint anchor failed; refusing to run with "+
		"a divergent relay config (fail-closed, node must be restarted with a consistent btc checkpoint)",
		"err", err)
	panic(err)
}

// resolveBtcAnchorWithRetry queries the main-chain anchor until it gets a definitive answer:
// either the anchor is resolved (or found unsupported by an old executor), or ctx is cancelled.
// Transient query errors are retried and never treated as "no anchor"; a config mismatch fails
// immediately and fails closed.
func resolveBtcAnchorWithRetry(ctx context.Context, fetch btcAnchorFetcher,
	baseParams *chaincfg.Params, localCheckpoint *chaincfg.Checkpoint,
	interval time.Duration, onRetry func(error)) (*chaincfg.Params, error) {
	if interval <= 0 {
		interval = btcAnchorResolveRetryInterval
	}
	for {
		anchor, unsupported, err := fetch(ctx)
		if err == nil {
			if unsupported {
				// Old executor without the checkpoint query: keep the local effective params
				// (built-ins + any local config), matching the previous degrade behavior.
				return ltypes.BtcChainParamsWithCheckpoint(baseParams, localCheckpoint)
			}
			return resolveBtcAnchorParams(baseParams, localCheckpoint, anchor)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if onRetry != nil {
			onRetry(err)
		}
		timer := time.NewTimer(interval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
}
