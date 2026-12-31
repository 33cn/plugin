package neutrino

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeForkQuery is an injectable main-chain fork/height query for gate tests.
type fakeForkQuery struct {
	mu          sync.Mutex
	forks       map[string]int64
	forkErr     error
	height      int64
	heightErr   error
	blockOnCtx  bool
	forkCalls   int
	heightCalls int
}

func newFakeForkQuery(forks map[string]int64, height int64) *fakeForkQuery {
	if forks == nil {
		forks = map[string]int64{}
	}
	return &fakeForkQuery{forks: forks, height: height}
}

func (f *fakeForkQuery) setHeight(h int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.height = h
}

func (f *fakeForkQuery) forkCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.forkCalls
}

func (f *fakeForkQuery) heightCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heightCalls
}

func (f *fakeForkQuery) GetFork(ctx context.Context, in *types.ReqKey, _ ...grpc.CallOption) (*types.Int64, error) {
	f.mu.Lock()
	f.forkCalls++
	forkErr := f.forkErr
	block := f.blockOnCtx
	height, ok := f.forks[string(in.GetKey())]
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if forkErr != nil {
		return nil, forkErr
	}
	if !ok {
		// Mirror chain33's Forks.GetFork: an UNREGISTERED key reports MaxHeight. Registered dapp
		// keys (rgbx.Enable / lightclient.Enable) default to 0 when omitted from toml, so a
		// registered key is represented explicitly in the test map (usually 0 = active).
		return &types.Int64{Data: types.MaxHeight}, nil
	}
	return &types.Int64{Data: height}, nil
}

func (f *fakeForkQuery) GetLastHeader(ctx context.Context, _ *types.ReqNil, _ ...grpc.CallOption) (*types.Header, error) {
	f.mu.Lock()
	f.heightCalls++
	heightErr := f.heightErr
	block := f.blockOnCtx
	height := f.height
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if heightErr != nil {
		return nil, heightErr
	}
	return &types.Header{Height: height}, nil
}

type fakeForkClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeForkClock() *fakeForkClock {
	return &fakeForkClock{now: time.Unix(1_700_000_000, 0)}
}

func (c *fakeForkClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeForkClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// activeForkQuery returns a query where both executor forks are active (Enable=0).
func activeForkQuery() *fakeForkQuery {
	return newFakeForkQuery(map[string]int64{
		mainChainForkRgbx:        0,
		mainChainForkLightclient: 0,
	}, 100)
}

func newTestActiveForkGate() *mainChainForkGate {
	return newMainChainForkGate(activeForkQuery(), time.Minute)
}

func TestMainChainForkGate_statusCases(t *testing.T) {
	tests := []struct {
		name       string
		fork       string
		query      *fakeForkQuery
		wantActive bool
		wantDisab  bool
		wantErr    bool
	}{
		{
			name:  "height before activation waits",
			fork:  mainChainForkRgbx,
			query: newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 9),
		},
		{
			name:       "height at activation is active",
			fork:       mainChainForkRgbx,
			query:      newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 10),
			wantActive: true,
		},
		{
			name:       "height after activation is active",
			fork:       mainChainForkRgbx,
			query:      newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 11),
			wantActive: true,
		},
		{
			// rgbx.Enable / lightclient.Enable are registered with compiled default 0, so toml
			// omitting the key resolves to height 0 == active from chain height 0.
			name:       "registered dapp fork height zero (default) is active without height query",
			fork:       mainChainForkLightclient,
			query:      newFakeForkQuery(map[string]int64{mainChainForkLightclient: 0}, 0),
			wantActive: true,
		},
		{
			name:      "fork disabled via MaxHeight waits",
			fork:      mainChainForkRgbx,
			query:     newFakeForkQuery(map[string]int64{mainChainForkRgbx: types.MaxHeight}, 100),
			wantDisab: true,
		},
		{
			name:      "fork disabled via raw -1 waits",
			fork:      mainChainForkRgbx,
			query:     newFakeForkQuery(map[string]int64{mainChainForkRgbx: -1}, 100),
			wantDisab: true,
		},
		{
			// Only an unregistered key maps to MaxHeight; a registered dapp key omitted from toml
			// stays at its default 0 (the active case above), so disabling requires Enable=-1.
			name:      "unregistered fork key (MaxHeight) waits",
			fork:      mainChainForkLightclient,
			query:     newFakeForkQuery(map[string]int64{}, 100),
			wantDisab: true,
		},
		{
			name:    "get fork error fails closed",
			fork:    mainChainForkRgbx,
			query:   &fakeForkQuery{forks: map[string]int64{mainChainForkRgbx: 10}, height: 10, forkErr: errors.New("rpc down")},
			wantErr: true,
		},
		{
			name:    "get last header error fails closed",
			fork:    mainChainForkRgbx,
			query:   &fakeForkQuery{forks: map[string]int64{mainChainForkRgbx: 10}, heightErr: errors.New("rpc down")},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gate := newMainChainForkGate(tc.query, time.Minute)
			st := gate.check(context.Background(), tc.fork)
			require.Equal(t, tc.wantActive, st.Active)
			require.Equal(t, tc.wantDisab, st.Disabled)
			require.Equal(t, tc.wantErr, st.Err != nil)
			if tc.wantActive {
				require.NoError(t, st.waitingError())
				require.False(t, IsWaitingForMainChainForkActivation(st.waitingError()))
			} else {
				err := st.waitingError()
				require.Error(t, err)
				require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
			}
			if tc.wantActive && tc.fork == mainChainForkLightclient && tc.query.forks[tc.fork] == 0 {
				require.Zero(t, tc.query.heightCallCount(), "fork height 0 is active without a height query")
			}
		})
	}

	t.Run("nil query client fails closed", func(t *testing.T) {
		gate := newMainChainForkGate(nil, time.Minute)
		st := gate.check(context.Background(), mainChainForkRgbx)
		require.False(t, st.Active)
		require.Error(t, st.Err)
		require.True(t, IsWaitingForMainChainForkActivation(st.waitingError()))
	})

	t.Run("rpc timeout fails closed", func(t *testing.T) {
		q := activeForkQuery()
		q.blockOnCtx = true
		gate := newMainChainForkGate(q, time.Minute)
		gate.timeout = 20 * time.Millisecond
		start := time.Now()
		st := gate.check(context.Background(), mainChainForkRgbx)
		require.False(t, st.Active)
		require.Error(t, st.Err)
		require.True(t, errors.Is(st.Err, context.DeadlineExceeded), "err=%v", st.Err)
		require.Less(t, time.Since(start), time.Second)
	})

	t.Run("canceled context fails closed", func(t *testing.T) {
		q := activeForkQuery()
		q.blockOnCtx = true
		gate := newMainChainForkGate(q, time.Minute)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		st := gate.check(ctx, mainChainForkRgbx)
		require.False(t, st.Active)
		require.Error(t, st.Err)
	})
}

func TestMainChainForkGate_cacheTTLRefresh(t *testing.T) {
	clock := newFakeForkClock()
	q := newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 5)
	gate := newMainChainForkGate(q, 2*time.Second)
	gate.now = clock.Now

	st := gate.check(context.Background(), mainChainForkRgbx)
	require.False(t, st.Active)
	calls := q.forkCallCount()
	require.GreaterOrEqual(t, calls, 1)

	// Within the TTL the cached inactive result is returned without querying again.
	clock.Advance(time.Second)
	st = gate.check(context.Background(), mainChainForkRgbx)
	require.False(t, st.Active)
	require.Equal(t, calls, q.forkCallCount())

	// Main chain reaches the activation height; after the TTL the gate refreshes and activates.
	q.setHeight(10)
	clock.Advance(time.Second)
	st = gate.check(context.Background(), mainChainForkRgbx)
	require.True(t, st.Active)
	require.Greater(t, q.forkCallCount(), calls)
	// Active result is also cached within its TTL.
	activeCalls := q.forkCallCount()
	clock.Advance(time.Second)
	require.True(t, gate.check(context.Background(), mainChainForkRgbx).Active)
	require.Equal(t, activeCalls, q.forkCallCount())
}

func newTestCommitSigner(t *testing.T) *commitSigner {
	t.Helper()
	key := testCommitKey(t)
	addr := testCommitAddr(t, key)
	signer, err := newCommitSigner(addr)
	require.NoError(t, err)
	signer.setKey(key)
	return signer
}

// newSuccessfulSubmitChain returns a mock chain that accepts CreateTransaction /
// SendTransaction and records submitted execers.
func newSuccessfulSubmitChain(t *testing.T, forks map[string]int64, height int64) (*typesmocks.Chain33Client, *[]string) {
	t.Helper()
	chain := &typesmocks.Chain33Client{}
	var submitted []string
	chain.On("GetFork", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ReqKey, _ ...grpc.CallOption) (*types.Int64, error) {
			if h, ok := forks[string(in.GetKey())]; ok {
				return &types.Int64{Data: h}, nil
			}
			return &types.Int64{Data: types.MaxHeight}, nil
		}, nil)
	chain.On("GetLastHeader", mock.Anything, mock.Anything).Return(
		func(_ context.Context, _ *types.ReqNil, _ ...grpc.CallOption) (*types.Header, error) {
			return &types.Header{Height: height}, nil
		}, nil)
	chain.On("CreateTransaction", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.CreateTxIn, _ ...grpc.CallOption) (*types.UnsignTx, error) {
			tx := &types.Transaction{Execer: in.GetExecer(), Payload: in.GetPayload()}
			return &types.UnsignTx{Data: types.Encode(tx)}, nil
		}, nil)
	chain.On("GetChainConfig", mock.Anything, mock.Anything).Return(&types.ChainConfigInfo{MinTxFeeRate: 1000, MaxTxFee: 1e8}, nil)
	chain.On("GetProperFee", mock.Anything, mock.Anything).Return(
		&types.ReplyProperFee{ProperFee: 1000}, nil)
	chain.On("SendTransaction", mock.Anything, mock.Anything).Return(
		func(_ context.Context, tx *types.Transaction, _ ...grpc.CallOption) (*types.Reply, error) {
			submitted = append(submitted, string(tx.GetExecer()))
			return &types.Reply{IsOk: true}, nil
		}, nil)
	return chain, &submitted
}

func TestSubmitMainChainTx_gatedByForkActivation(t *testing.T) {
	payload := &rtypes.DepositAsset{Amount: 1, DepositAddress: "addr", AssetSymbol: rtypes.BTCSymbol}

	t.Run("before activation skips build/sign/broadcast", func(t *testing.T) {
		chain := &typesmocks.Chain33Client{}
		chain.On("GetFork", mock.Anything, mock.Anything).Return(&types.Int64{Data: 10}, nil)
		chain.On("GetLastHeader", mock.Anything, mock.Anything).Return(&types.Header{Height: 9}, nil)
		// No CreateTransaction/GetProperFee/SendTransaction expectations: any call panics.
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, commitSigner: newTestCommitSigner(t)}

		_, err := n.submitMainChainTx(rtypes.RgbxX, rtypes.NameDepositAssetAction, payload)
		require.Error(t, err)
		require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
		chain.AssertNotCalled(t, "CreateTransaction", mock.Anything, mock.Anything)
		chain.AssertNotCalled(t, "SendTransaction", mock.Anything, mock.Anything)
		chain.AssertNotCalled(t, "GetProperFee", mock.Anything, mock.Anything)
	})

	t.Run("disabled fork never submits", func(t *testing.T) {
		for _, forkHeight := range []int64{types.MaxHeight, -1} {
			chain := &typesmocks.Chain33Client{}
			chain.On("GetFork", mock.Anything, mock.Anything).Return(&types.Int64{Data: forkHeight}, nil)
			n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, commitSigner: newTestCommitSigner(t)}

			_, err := n.submitMainChainTx(rtypes.RgbxX, rtypes.NameDepositAssetAction, payload)
			require.Error(t, err)
			require.True(t, IsWaitingForMainChainForkActivation(err), "forkHeight=%d err=%v", forkHeight, err)
			chain.AssertNotCalled(t, "CreateTransaction", mock.Anything, mock.Anything)
			chain.AssertNotCalled(t, "SendTransaction", mock.Anything, mock.Anything)
		}
	})

	t.Run("rpc error fails closed without submit", func(t *testing.T) {
		chain := &typesmocks.Chain33Client{}
		chain.On("GetFork", mock.Anything, mock.Anything).Return(
			(*types.Int64)(nil), status.Error(codes.Unavailable, "main chain down"))
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, commitSigner: newTestCommitSigner(t)}

		_, err := n.submitMainChainTx(rtypes.RgbxX, rtypes.NameDepositAssetAction, payload)
		require.Error(t, err)
		require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
		chain.AssertNotCalled(t, "CreateTransaction", mock.Anything, mock.Anything)
		chain.AssertNotCalled(t, "SendTransaction", mock.Anything, mock.Anything)
	})

	t.Run("at activation height submits", func(t *testing.T) {
		chain, submitted := newSuccessfulSubmitChain(t, map[string]int64{mainChainForkRgbx: 10}, 10)
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, commitSigner: newTestCommitSigner(t)}

		txHash, err := n.submitMainChainTx(rtypes.RgbxX, rtypes.NameDepositAssetAction, payload)
		require.NoError(t, err)
		require.NotEmpty(t, txHash)
		require.Equal(t, []string{rtypes.RgbxX}, *submitted)
	})

	t.Run("lightclient active does not activate rgbx", func(t *testing.T) {
		chain, submitted := newSuccessfulSubmitChain(t, map[string]int64{
			mainChainForkLightclient: 0,
			mainChainForkRgbx:        10,
		}, 5)
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, commitSigner: newTestCommitSigner(t)}

		// rgbx fork not active yet -> waiting, no tx.
		_, err := n.submitMainChainTx(rtypes.RgbxX, rtypes.NameDepositAssetAction, payload)
		require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
		require.Empty(t, *submitted)

		// lightclient fork active -> header tx proceeds.
		_, err = n.submitMainChainTx(ltypes.LightclientX, ltypes.NameBtcHeadersAction, &ltypes.BtcHeaders{})
		require.NoError(t, err)
		require.Equal(t, []string{ltypes.LightclientX}, *submitted)
	})

	t.Run("rgbx active does not activate lightclient", func(t *testing.T) {
		chain, submitted := newSuccessfulSubmitChain(t, map[string]int64{
			mainChainForkRgbx:        0,
			mainChainForkLightclient: 10,
		}, 5)
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, commitSigner: newTestCommitSigner(t)}

		_, err := n.submitMainChainTx(ltypes.LightclientX, ltypes.NameBtcHeadersAction, &ltypes.BtcHeaders{})
		require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
		require.Empty(t, *submitted)

		_, err = n.submitMainChainTx(rtypes.RgbxX, rtypes.NameDepositAssetAction, payload)
		require.NoError(t, err)
		require.Equal(t, []string{rtypes.RgbxX}, *submitted)
	})
}

// countingChainHeaderView counts reconciliation calls so tests can assert the header relay
// did not touch chain state while waiting for activation.
type countingChainHeaderView struct {
	tipCalls int
}

func (v *countingChainHeaderView) chainTipHeader() (*ltypes.BtcHeader, error) {
	v.tipCalls++
	return nil, errors.New("chain view must not be queried before activation")
}

func (v *countingChainHeaderView) chainHeaderHashAt(uint64) (string, bool, error) {
	return "", false, nil
}

func (v *countingChainHeaderView) chainAnchor() (*ltypes.BtcHeader, error) {
	return &ltypes.BtcHeader{}, nil
}

func TestSubmitBtcHeadersOnce_waitsForLightclientFork(t *testing.T) {
	chain := &typesmocks.Chain33Client{}
	chain.On("GetFork", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ReqKey, _ ...grpc.CallOption) (*types.Int64, error) {
			switch string(in.GetKey()) {
			case mainChainForkLightclient:
				return &types.Int64{Data: 10}, nil
			case mainChainForkRgbx:
				return &types.Int64{Data: 0}, nil
			default:
				return &types.Int64{Data: types.MaxHeight}, nil
			}
		}, nil)
	chain.On("GetLastHeader", mock.Anything, mock.Anything).Return(&types.Header{Height: 5}, nil)
	n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, commitSigner: newTestCommitSigner(t)}

	view := &countingChainHeaderView{}
	r := &btcHeaderReconciler{chain: view, local: &fakeLocalHeaderView{}, startHeight: 1, maxDepth: maxBtcHeaderReorgDepth}
	st := &btcHeaderSyncState{}
	n.submitBtcHeadersOnce(r, st, 20)

	require.Zero(t, view.tipCalls, "header relay must not reconcile before lightclient fork activation")
	require.Zero(t, st.pendingTop)
	chain.AssertNotCalled(t, "CreateTransaction", mock.Anything, mock.Anything)
	chain.AssertNotCalled(t, "SendTransaction", mock.Anything, mock.Anything)
}

func TestSubmitBtcHeadersOnce_lightclientIndependentOfRgbx(t *testing.T) {
	chain := &typesmocks.Chain33Client{}
	chain.On("GetFork", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ReqKey, _ ...grpc.CallOption) (*types.Int64, error) {
			switch string(in.GetKey()) {
			case mainChainForkLightclient:
				return &types.Int64{Data: 0}, nil // active
			case mainChainForkRgbx:
				return &types.Int64{Data: types.MaxHeight}, nil // disabled
			default:
				return &types.Int64{Data: types.MaxHeight}, nil
			}
		}, nil)
	n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, commitSigner: newTestCommitSigner(t)}

	view := &countingChainHeaderView{}
	r := &btcHeaderReconciler{chain: view, local: &fakeLocalHeaderView{}, startHeight: 1, maxDepth: maxBtcHeaderReorgDepth}
	st := &btcHeaderSyncState{}
	n.submitBtcHeadersOnce(r, st, 20)

	require.Equal(t, 1, view.tipCalls, "lightclient fork active should allow the header relay to reconcile")
	chain.AssertNotCalled(t, "CreateTransaction", mock.Anything, mock.Anything)
	chain.AssertNotCalled(t, "SendTransaction", mock.Anything, mock.Anything)
}

func TestWaitingSentinel_classifiedTransient(t *testing.T) {
	waiting := (&forkActivationStatus{Fork: mainChainForkRgbx, ForkHeight: 10, MainHeight: 5}).waitingError()
	require.True(t, IsWaitingForMainChainForkActivation(waiting))
	require.Equal(t, depositSubmitTransient, classifyDepositSubmitErr(waiting))
	require.Equal(t, btcHeaderSubmitTransient, classifyBtcHeaderSubmitErr(waiting))
}

func TestProcessWithdrawRequest_waitingBeforeActivationSkipsBuild(t *testing.T) {
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "fork-gate-withdraw.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	buildCalls := 0
	n := newWithdrawQueueTestClient(t, db, &memSignedWithdrawTxStore{}, &buildCalls)
	// Override the helper's active gate with one where the rgbx fork is still in the future.
	q := newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 5)
	n.mainChainForkGate = newMainChainForkGate(q, time.Minute)
	n.ctx = context.Background()

	burn := []byte{0x11, 0x22, 0x33}
	err = n.processWithdrawRequest(withdrawQueueTestRequest(burn))
	require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
	require.Zero(t, buildCalls, "must not build/sign/broadcast before fork activation")
	require.Nil(t, n.getWithdrawState(burn))
	require.Nil(t, n.getWithdrawStickyUTXO(burn))
}

func TestCommitDepositTx_waitingBeforeActivationNoSideEffects(t *testing.T) {
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "fork-gate-deposit.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	q := newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 5)
	bw := &btcWallet{removePendingChan: make(chan btcPendingKey, 16)}
	n := &neutrinoClient{
		ctx:               context.Background(),
		mainChainForkGate: newMainChainForkGate(q, time.Minute),
		commitSigner:      newTestCommitSigner(t),
		bw:                bw,
	}
	n.neutrinoCfg.Database = db
	bw.client = n

	pending := newTestDepositPending(1, testDepositUserA, 1000, [32]byte{0xa1}, 0)
	key := depositStateKey(pending.txHash, pending.chain33DepositAddress, pending.depositAmount)

	err = n.commitDepositTx(pending)
	require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
	require.Nil(t, n.getDepositState(key), "waiting must not mark the deposit processed or rejected")
	select {
	case pk := <-bw.removePendingChan:
		t.Fatalf("waiting must not remove the pending deposit: %v", pk)
	default:
	}
}

func TestRgbxCommitPendingTx_waitingKeepsPendingCache(t *testing.T) {
	q := newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 5)
	n := &neutrinoClient{ctx: context.Background(), mainChainForkGate: newMainChainForkGate(q, time.Minute)}
	r := newRGBX()
	r.client = n
	pending := &rtypes.PendingTx{TxHash: []byte{0x01, 0x02}, ActionType: rtypes.TyDepositAsset}
	r.pendingCache.addTx("pending-1", pending)
	req := &confirmRequest{
		spendingInfo: &utxoSpendInfo{pendingTxHash: "pending-1"},
		pendTx:       pending,
	}

	err := r.commitPendingTx(req)
	require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
	require.NotNil(t, r.pendingCache.getTx("pending-1"), "waiting must not remove the pending confirm")
}

func TestTryUnlockWithdraw_waitingBeforeActivationSkipsSigning(t *testing.T) {
	q := newFakeForkQuery(map[string]int64{mainChainForkRgbx: 10}, 5)
	n := &neutrinoClient{
		ctx:               context.Background(),
		mainChainForkGate: newMainChainForkGate(q, time.Minute),
		tss:               &tssService{},
	}
	err := n.tryUnlockWithdraw(&rtypes.PendingTx{
		ActionType:  rtypes.TyWithdrawAsset,
		TxHash:      []byte{0x01, 0x02},
		FromAddress: "owner",
	})
	require.True(t, IsWaitingForMainChainForkActivation(err), "err=%v", err)
}
