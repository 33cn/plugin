package neutrino

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/33cn/chain33/common/log/log15"
	"github.com/33cn/chain33/system/crypto/tss/cggmp"
	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// captureNeutrinoLog redirects the package logger into a buffer for the duration of the test.
func captureNeutrinoLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	old := log
	var buf bytes.Buffer
	log = log15.New("module", "test")
	log.SetHandler(log15.StreamHandler(&buf, log15.LogfmtFormat()))
	t.Cleanup(func() { log = old })
	return &buf
}

func TestWaitMainChainForkDecision_retriesTransientErrors(t *testing.T) {
	calls := 0
	status, err := waitMainChainForkDecision(context.Background(), func() forkActivationStatus {
		calls++
		if calls < 3 {
			return forkActivationStatus{Fork: mainChainForkLightclient, ForkHeight: 10, MainHeight: -1,
				Err: errors.New("main chain rpc unavailable")}
		}
		return forkActivationStatus{Fork: mainChainForkLightclient, ForkHeight: 10, MainHeight: 5}
	}, time.Millisecond, &btcHeaderReportLimiter{})
	require.NoError(t, err)
	require.False(t, status.Active)
	require.Equal(t, 3, calls, "transient query errors must be retried, not treated as inactive")

	// A definitive active status returns immediately without sleeping.
	calls = 0
	status, err = waitMainChainForkDecision(context.Background(), func() forkActivationStatus {
		calls++
		return forkActivationStatus{Fork: mainChainForkLightclient, Active: true, ForkHeight: 0}
	}, time.Hour, nil)
	require.NoError(t, err)
	require.True(t, status.Active)
	require.Equal(t, 1, calls)

	// Context cancellation while the query keeps failing returns the context error.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls = 0
	_, err = waitMainChainForkDecision(ctx, func() forkActivationStatus {
		calls++
		return forkActivationStatus{Fork: mainChainForkLightclient, Err: errors.New("rpc down")}
	}, time.Millisecond, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
}

func TestResolveInitialRelayAnchorParams(t *testing.T) {
	base := ltypes.GetBtcChainParams("mainnet")

	t.Run("definitive inactive starts with local checkpoints", func(t *testing.T) {
		local := testLocalCheckpoint(t, "mainnet", 860000, testAnchorHashA)
		n := &neutrinoClient{ctx: context.Background(), cfg: config{NetName: "mainnet"}, localBtcCheckpoint: local}
		params, err := n.resolveInitialRelayAnchorParams(base,
			forkActivationStatus{Fork: mainChainForkLightclient, ForkHeight: 10, MainHeight: 5},
			&btcHeaderReportLimiter{})
		require.NoError(t, err)
		require.Equal(t, uint64(860001), btcHeaderStartHeight(params))
	})

	t.Run("active resolves and uses the main-chain anchor", func(t *testing.T) {
		chain := &typesmocks.Chain33Client{}
		chain.On("QueryChain", mock.Anything, mock.Anything).Return(
			&types.Reply{IsOk: true, Msg: types.Encode(&ltypes.BtcHeader{
				Height: 860000, Hash: testAnchorHashA,
			})}, nil)
		n := &neutrinoClient{ctx: context.Background(), cfg: config{NetName: "mainnet"}, mainChainGrpc: chain}
		params, err := n.resolveInitialRelayAnchorParams(base,
			forkActivationStatus{Fork: mainChainForkLightclient, Active: true}, &btcHeaderReportLimiter{})
		require.NoError(t, err)
		require.Equal(t, uint64(860001), btcHeaderStartHeight(params))
	})
}

func TestResolveRelayAnchorOrFail(t *testing.T) {
	base := ltypes.GetBtcChainParams("mainnet")

	t.Run("mismatching anchor panics fail-closed", func(t *testing.T) {
		chain := &typesmocks.Chain33Client{}
		chain.On("QueryChain", mock.Anything, mock.Anything).Return(
			&types.Reply{IsOk: true, Msg: types.Encode(&ltypes.BtcHeader{
				Height: 810000, Hash: testAnchorHashA,
			})}, nil)
		n := &neutrinoClient{ctx: context.Background(), cfg: config{NetName: "mainnet"}, mainChainGrpc: chain}
		require.Panics(t, func() {
			n.resolveRelayAnchorOrFail(context.Background(), base, &btcHeaderReportLimiter{})
		})
	})

	t.Run("context cancellation returns nil without panic", func(t *testing.T) {
		chain := &typesmocks.Chain33Client{}
		chain.On("QueryChain", mock.Anything, mock.Anything).Return(
			(*types.Reply)(nil), errors.New("rpc down"))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		n := &neutrinoClient{ctx: ctx, cfg: config{NetName: "mainnet"}, mainChainGrpc: chain}
		var params *chaincfg.Params
		require.NotPanics(t, func() {
			params = n.resolveRelayAnchorOrFail(ctx, base, nil)
		})
		require.Nil(t, params)
	})

	t.Run("matching anchor resolves", func(t *testing.T) {
		last := base.Checkpoints[len(base.Checkpoints)-1]
		chain := &typesmocks.Chain33Client{}
		chain.On("QueryChain", mock.Anything, mock.Anything).Return(
			&types.Reply{IsOk: true, Msg: types.Encode(&ltypes.BtcHeader{
				Height: uint64(last.Height), Hash: last.Hash.String(),
			})}, nil)
		n := &neutrinoClient{ctx: context.Background(), cfg: config{NetName: "mainnet"}, mainChainGrpc: chain}
		params := n.resolveRelayAnchorOrFail(context.Background(), base, &btcHeaderReportLimiter{})
		require.NotNil(t, params)
		require.Equal(t, uint64(810001), btcHeaderStartHeight(params))
	})
}

func TestFetchOnChainBtcCheckpoint_checksReplyIsOk(t *testing.T) {
	t.Run("non-ok unsupported reply is classified unsupported", func(t *testing.T) {
		chain := &typesmocks.Chain33Client{}
		chain.On("QueryChain", mock.Anything, mock.Anything).Return(
			&types.Reply{IsOk: false, Msg: []byte(types.ErrActionNotSupport.Error())}, nil)
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
		anchor, unsupported, err := n.fetchOnChainBtcCheckpoint(context.Background())
		require.NoError(t, err)
		require.True(t, unsupported)
		require.Nil(t, anchor)
	})

	t.Run("non-ok error reply fails closed", func(t *testing.T) {
		chain := &typesmocks.Chain33Client{}
		chain.On("QueryChain", mock.Anything, mock.Anything).Return(
			&types.Reply{IsOk: false, Msg: []byte("executor not loaded")}, nil)
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
		_, _, err := n.fetchOnChainBtcCheckpoint(context.Background())
		require.Error(t, err)
		require.Contains(t, err.Error(), "executor not loaded")
	})

	t.Run("nil reply fails closed", func(t *testing.T) {
		chain := &typesmocks.Chain33Client{}
		chain.On("QueryChain", mock.Anything, mock.Anything).Return((*types.Reply)(nil), nil)
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
		_, _, err := n.fetchOnChainBtcCheckpoint(context.Background())
		require.Error(t, err)
	})
}

func newGatingTestMaterial(t *testing.T) *generationKeyMaterial {
	t.Helper()
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), &chaincfg.MainNetParams)
	require.NoError(t, err)
	return &generationKeyMaterial{
		Generation: 1,
		DKG:        &cggmp.DKGResult{PubX: priv.PubKey().X().Bytes(), PubY: priv.PubKey().Y().Bytes()},
		Refresh:    &cggmp.RefreshResult{Share: []byte{0x01}},
		PublicKey:  priv.PubKey(),
		Address:    addr,
		PkScript:   []byte{0x00, 0x14},
	}
}

func TestEnsureLoadedGenerationsOnChainWith_waitingSentinelPreservedNoErrorLog(t *testing.T) {
	buf := captureNeutrinoLog(t)
	mat := newGatingTestMaterial(t)
	svc := &tssService{cfg: tssConfig{Generation: 1, RotationActivationHeight: 100}}
	svc.registerMaterial(mat)

	query := func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
		return []*rtypes.CrossChainGenerationInfo{{Generation: 0, Pubkey: []byte{1}}}, nil
	}
	submit := func(string, string, types.Message) (string, error) {
		return "", rtypes.ErrWaitingForMainChainForkActivation
	}
	err := svc.ensureLoadedGenerationsOnChainWith([]string{rtypes.BTCSymbol}, query, submit, nil)
	require.Error(t, err)
	require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
	require.NotContains(t, buf.String(), "lvl=eror", "fork waiting must not log ERROR")
}

func TestEnsureLoadedGenerationsOnChainWith_gatesBeforeQuery(t *testing.T) {
	mat := newGatingTestMaterial(t)
	q := newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 5) // not active yet
	n := &neutrinoClient{
		ctx:               context.Background(),
		mainChainGrpc:     &typesmocks.Chain33Client{},
		mainChainForkGate: newMainChainForkGate(q, time.Minute),
	}
	svc := &tssService{client: n, cfg: tssConfig{Generation: 1, RotationActivationHeight: 100}}
	svc.registerMaterial(mat)

	queryCalls, submitCalls := 0, 0
	query := func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
		queryCalls++
		return nil, nil
	}
	submit := func(string, string, types.Message) (string, error) {
		submitCalls++
		return "", nil
	}
	err := svc.ensureLoadedGenerationsOnChainWith([]string{rtypes.BTCSymbol}, query, submit, nil)
	require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
	require.Zero(t, queryCalls, "inactive fork must not query the chain")
	require.Zero(t, submitCalls)

	// Active fork proceeds and recognises the target generation already on chain.
	svc.client.mainChainForkGate = newMainChainForkGate(activeForkQuery(), time.Minute)
	query = func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
		queryCalls++
		return []*rtypes.CrossChainGenerationInfo{{
			Generation: 1, Pubkey: mat.pubBytes(), TssAddress: mat.Address.EncodeAddress(),
			PkScript: mat.PkScript, Status: "active",
		}}, nil
	}
	err = svc.ensureLoadedGenerationsOnChainWith([]string{rtypes.BTCSymbol}, query, submit, nil)
	require.NoError(t, err)
	require.Equal(t, 1, queryCalls)
	require.Zero(t, submitCalls)
}

func TestCrossChainPrecisionSubmitWaitingSentinelSkipsStallReport(t *testing.T) {
	buf := captureNeutrinoLog(t)
	baseTime := time.Unix(1_700_000_000, 0)
	var nowNanos atomic.Int64
	nowNanos.Store(baseTime.UnixNano())
	oldNow, oldWait, oldRetry := crossChainPrecisionNow, crossChainPrecisionWaitInterval,
		crossChainPrecisionRetryInterval
	crossChainPrecisionNow = func() time.Time { return time.Unix(0, nowNanos.Load()) }
	crossChainPrecisionWaitInterval = 10 * time.Millisecond
	crossChainPrecisionRetryInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		crossChainPrecisionNow, crossChainPrecisionWaitInterval, crossChainPrecisionRetryInterval =
			oldNow, oldWait, oldRetry
	})

	n := &neutrinoClient{
		ctx:               context.Background(),
		mainChainGrpc:     &typesmocks.Chain33Client{},
		mainChainForkGate: newMainChainForkGate(activeForkQuery(), time.Minute),
	}
	go func() {
		time.Sleep(5 * time.Millisecond)
		nowNanos.Store(baseTime.Add(60 * time.Second).UnixNano())
	}()

	const symbol = "RGB20_USDT"
	chain := newFakePrecisionChain()
	chain.set(rgb20Record(symbol, rtypes.PrecisionUnknown))
	submits := 0
	submit := func(string, string, types.Message) (string, error) {
		submits++
		return "", rtypes.ErrWaitingForMainChainForkActivation
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	n.ensureCrossChainAssetPrecisionsWith(ctx, []string{symbol},
		map[string]rgb20.ContractAsset{symbol: testContractAsset(6)}, chain.query, submit)

	require.Greater(t, submits, 0, "backfill must keep retrying")
	out := buf.String()
	require.NotContains(t, out, "cross chain asset precision not aligned",
		"a waiting sentinel must not be reported as a precision stall")
	require.NotContains(t, out, "lvl=eror", "waiting for fork activation must not log ERROR")
	require.NotContains(t, out, "on-chain asset meta matches",
		"waiting on the fork gate is not success")
}

func TestForkWaitDoesNotCountTowardStallTimer(t *testing.T) {
	baseTime := time.Unix(1_700_000_000, 0)

	t.Run("cross chain precision", func(t *testing.T) {
		buf := captureNeutrinoLog(t)
		var nowNanos atomic.Int64
		nowNanos.Store(baseTime.UnixNano())
		oldNow, oldWait := crossChainPrecisionNow, crossChainPrecisionWaitInterval
		crossChainPrecisionNow = func() time.Time { return time.Unix(0, nowNanos.Load()) }
		crossChainPrecisionWaitInterval = 50 * time.Millisecond
		t.Cleanup(func() {
			crossChainPrecisionNow, crossChainPrecisionWaitInterval = oldNow, oldWait
		})

		q := newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 5)
		n := &neutrinoClient{
			ctx:               context.Background(),
			mainChainGrpc:     &typesmocks.Chain33Client{},
			mainChainForkGate: newMainChainForkGate(q, 5*time.Millisecond),
		}
		go func() {
			time.Sleep(10 * time.Millisecond)
			nowNanos.Store(baseTime.Add(60 * time.Second).UnixNano())
			q.setHeight(10)
		}()

		const symbol = "RGB20_USDT"
		chain := newFakePrecisionChain()
		chain.set(rgb20Record(symbol, rtypes.PrecisionUnknown))
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		n.ensureCrossChainAssetPrecisionsWith(ctx, []string{symbol},
			map[string]rgb20.ContractAsset{symbol: testContractAsset(6)}, chain.query, chain.submit)

		out := buf.String()
		require.Contains(t, out, "cross chain asset precision not aligned yet")
		require.NotContains(t, out, "lvl=eror",
			"a 60s fork wait followed by a fresh backfill must not immediately log the stall ERROR")
	})

	t.Run("commit DKG", func(t *testing.T) {
		buf := captureNeutrinoLog(t)
		var nowNanos atomic.Int64
		nowNanos.Store(baseTime.UnixNano())
		oldNow, oldWait, oldRetry := commitDKGNow, commitDKGWaitInterval, commitDKGRetryInterval
		commitDKGNow = func() time.Time { return time.Unix(0, nowNanos.Load()) }
		commitDKGWaitInterval = 50 * time.Millisecond
		commitDKGRetryInterval = 10 * time.Millisecond
		t.Cleanup(func() {
			commitDKGNow, commitDKGWaitInterval, commitDKGRetryInterval = oldNow, oldWait, oldRetry
		})

		q := newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 5)
		svc := newTestTssService(t)
		svc.client = &neutrinoClient{
			ctx:               context.Background(),
			mainChainGrpc:     &typesmocks.Chain33Client{},
			mainChainForkGate: newMainChainForkGate(q, 5*time.Millisecond),
		}
		go func() {
			time.Sleep(10 * time.Millisecond)
			nowNanos.Store(baseTime.Add(60 * time.Second).UnixNano())
			q.setHeight(10)
		}()

		// Submit succeeds without landing the record, so the next pass reports a normal pending state.
		query := func(string) (*rtypes.CrossChainInfo, error) { return &rtypes.CrossChainInfo{}, nil }
		submit := func(string, string, *rtypes.CommitDKG) (string, error) { return "tx-hash", nil }
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		require.NoError(t, svc.commitDKGToChainWith(ctx, svc.buildCommitDKGPayload(rtypes.BTCSymbol), query, submit))

		out := buf.String()
		require.Contains(t, out, "commitDKG not confirmed on chain yet")
		require.NotContains(t, out, "lvl=eror",
			"a 60s fork wait followed by a fresh submit must not immediately log the stall ERROR")
	})
}
