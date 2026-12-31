package neutrino

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func Test_classifyDepositSubmitErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want depositSubmitResult
	}{
		{name: "nil", err: nil, want: depositSubmitAccepted},
		{name: "duplicate deposit proof", err: errors.New("duplicate deposit proof"), want: depositSubmitDuplicateAccepted},
		{name: "ErrDupTx", err: errors.New("ErrDupTx: duplicate tx"), want: depositSubmitDuplicateAccepted},
		{name: "generation ambiguous", err: errors.New("deposit script generation ambiguous"), want: depositSubmitRejected},
		{name: "generation retired", err: errors.New("deposit script generation retired"), want: depositSubmitRejected},
		{name: "generation not active", err: errors.New("deposit script generation not active"), want: depositSubmitRejected},
		{name: "script not registered", err: errors.New("deposit script not registered"), want: depositSubmitRejected},
		{name: "script mismatch", err: errors.New("deposit script registration mismatch"), want: depositSubmitRejected},
		{name: "invalid deposit amount", err: errors.New("invalid deposit amount"), want: depositSubmitRejected},
		{name: "invalid deposit address", err: errors.New("invalid deposit address"), want: depositSubmitRejected},
		{name: "invalid deposit script", err: errors.New("invalid deposit p2wsh script"), want: depositSubmitRejected},
		{name: "invalid rgb deposit seal", err: errors.New("invalid rgb deposit seal script"), want: depositSubmitRejected},
		{name: "insufficient confirmations stays retryable", err: errors.New("insufficient btc confirmations"), want: depositSubmitTransient},
		{name: "network error stays retryable", err: errors.New("connection refused"), want: depositSubmitTransient},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, classifyDepositSubmitErr(tt.err))
		})
	}
}

// newDepositSubmitTestClient builds a client whose SendTransaction calls sendFn for each
// DepositAsset submission and counts the attempts.
func newDepositSubmitTestClient(t *testing.T, sendFn func(*rtypes.DepositAsset) error) (*neutrinoClient, *int) {
	t.Helper()
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "deposit-reject-state.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	key := testCommitKey(t)
	addr := testCommitAddr(t, key)
	signer, err := newCommitSigner(addr)
	require.NoError(t, err)
	signer.setKey(key)

	attempts := 0
	chain := &typesmocks.Chain33Client{}
	chain.On("CreateTransaction", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.CreateTxIn, _ ...grpc.CallOption) (*types.UnsignTx, error) {
			tx := &types.Transaction{Execer: in.GetExecer(), Payload: in.GetPayload()}
			return &types.UnsignTx{Data: types.Encode(tx)}, nil
		}, nil)
	chain.On("GetChainConfig", mock.Anything, mock.Anything).Return(&types.ChainConfigInfo{MinTxFeeRate: 1000, MaxTxFee: 1e8}, nil)
	chain.On("GetProperFee", mock.Anything, mock.Anything).Return(
		&types.ReplyProperFee{ProperFee: 1000}, nil)
	chain.On("GetFork", mock.Anything, &types.ReqKey{Key: []byte(types.ForkQuantumSunset)}).Return(&types.Int64{Data: types.MaxHeight}, nil)
	chain.On("GetFork", mock.Anything, mock.Anything).Return(&types.Int64{Data: 0}, nil)
	chain.On("SendTransaction", mock.Anything, mock.Anything).Return(
		func(_ context.Context, tx *types.Transaction, _ ...grpc.CallOption) (*types.Reply, error) {
			dep := &rtypes.DepositAsset{}
			require.NoError(t, types.Decode(tx.GetPayload(), dep))
			attempts++
			if err := sendFn(dep); err != nil {
				return nil, err
			}
			return &types.Reply{IsOk: true}, nil
		}, nil)

	bw := &btcWallet{
		blockVerboseFn: func(*chainhash.Hash) (*btcjson.GetBlockVerboseResult, error) {
			return nil, errors.New("block verbose not configured")
		},
		removePendingChan: make(chan btcPendingKey, 16),
	}
	n := &neutrinoClient{
		ctx:           context.Background(),
		mainChainGrpc: chain,
		commitSigner:  signer,
		bw:            bw,
	}
	n.neutrinoCfg.Database = db
	bw.client = n
	return n, &attempts
}

func setDepositTestBlockVerbose(b *btcWallet, blocks map[chainhash.Hash][]string) {
	cbRaw := proofTestCoinbaseRawNoFail()
	cbID := proofTestCoinbaseID()
	b.coinbaseTxFn = func(*chainhash.Hash) ([]byte, error) { return cbRaw, nil }
	b.blockVerboseFn = func(hash *chainhash.Hash) (*btcjson.GetBlockVerboseResult, error) {
		txids, ok := blocks[*hash]
		if !ok {
			return nil, errors.New("unknown block")
		}
		// Block tx[0] is the coinbase transaction; the recorded target txids follow.
		txids = append([]string{cbID}, txids...)
		return &btcjson.GetBlockVerboseResult{Tx: txids, Time: 123, Height: 100}, nil
	}
}

func newTestDepositPending(seed byte, userID string, amount btcutil.Amount, blockHash chainhash.Hash, generation uint64) *btcPendingTx {
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{seed}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(int64(amount), testP2WSHDepositScript(userID+string(rune('a'+seed)))))
	hash := tx.TxHash()
	return &btcPendingTx{
		tx:                    tx,
		txHash:                hash,
		blockHash:             blockHash,
		blockHeight:           100,
		confirmations:         1,
		txType:                transactionTypeDeposit,
		depositAmount:         amount,
		chain33DepositAddress: userID,
		depositPkScript:       tx.TxOut[0].PkScript,
		depositGeneration:     generation,
	}
}

// TestCommitDepositTx_deterministicRejectStopsRetry: a deterministic executor rejection does not
// retry, records the rejected terminal state, removes the pending entry, and a replay submits
// nothing again.
func TestCommitDepositTx_deterministicRejectStopsRetry(t *testing.T) {
	const userID = testDepositUserA
	blockHash := chainhash.Hash{0xa1}
	pending := newTestDepositPending(1, userID, 1000, blockHash, 0)

	n, attempts := newDepositSubmitTestClient(t, func(*rtypes.DepositAsset) error {
		return errors.New("deposit script generation ambiguous")
	})
	setDepositTestBlockVerbose(n.bw, map[chainhash.Hash][]string{blockHash: {pending.txHash.String()}})
	key := depositStateKey(pending.txHash, userID, 1000)

	require.NoError(t, n.commitDepositTx(pending))
	require.Equal(t, 1, *attempts, "a deterministic rejection must be submitted once, not retried")
	require.Equal(t, depositStatusRejected, n.getDepositState(key))
	require.Len(t, n.bw.removePendingChan, 1)

	// Replay after restart: already rejected, dropped without another submission or state change.
	require.NoError(t, n.commitDepositTx(pending))
	require.Equal(t, 1, *attempts)
	require.Equal(t, depositStatusRejected, n.getDepositState(key))
	require.Len(t, n.bw.removePendingChan, 2)
}

// TestCommitDepositTx_sameKeyTwoGenerationsRejectedOnce: two pending claims sharing the
// (txid, depositAddress, amount) key (same user's two script generations paying the same amount)
// must not resubmit or deadlock each other; the first rejection settles both.
func TestCommitDepositTx_sameKeyTwoGenerationsRejectedOnce(t *testing.T) {
	const userID = testDepositUserA
	blockHash := chainhash.Hash{0xa2}
	gen0 := newTestDepositPending(2, userID, 1000, blockHash, 0)
	gen1 := newTestDepositPending(2, userID, 1000, blockHash, 1)
	require.Equal(t, gen0.txHash, gen1.txHash)
	require.Equal(t, depositStateKey(gen0.txHash, userID, 1000), depositStateKey(gen1.txHash, userID, 1000))

	n, attempts := newDepositSubmitTestClient(t, func(*rtypes.DepositAsset) error {
		return errors.New("deposit script generation retired")
	})
	setDepositTestBlockVerbose(n.bw, map[chainhash.Hash][]string{blockHash: {gen0.txHash.String()}})

	require.NoError(t, n.commitDepositTx(gen0))
	require.NoError(t, n.commitDepositTx(gen1))
	require.Equal(t, 1, *attempts, "the shared state key must suppress the second submission")
	require.Equal(t, depositStatusRejected,
		n.getDepositState(depositStateKey(gen0.txHash, userID, 1000)))
	require.Len(t, n.bw.removePendingChan, 2)
}

// TestCommitDepositTx_duplicateStillProcessed: chain duplicate remains an accepted terminal
// outcome and is recorded as processed.
func TestCommitDepositTx_duplicateStillProcessed(t *testing.T) {
	const userID = testDepositUserA
	blockHash := chainhash.Hash{0xa3}
	pending := newTestDepositPending(3, userID, 1500, blockHash, 0)

	n, attempts := newDepositSubmitTestClient(t, func(*rtypes.DepositAsset) error {
		return errors.New("duplicate deposit proof")
	})
	setDepositTestBlockVerbose(n.bw, map[chainhash.Hash][]string{blockHash: {pending.txHash.String()}})

	require.NoError(t, n.commitDepositTx(pending))
	require.Equal(t, 1, *attempts)
	require.Equal(t, depositStatusProcessed,
		n.getDepositState(depositStateKey(pending.txHash, userID, 1500)))
	require.Len(t, n.bw.removePendingChan, 1)
}

// TestCommitDepositTx_transientErrorRetries: a transient failure returns an error without
// writing a terminal state or removing the pending entry, so the caller can retry it later.
func TestCommitDepositTx_transientErrorRetries(t *testing.T) {
	const userID = testDepositUserA
	blockHash := chainhash.Hash{0xa4}
	pending := newTestDepositPending(4, userID, 1700, blockHash, 0)

	n, attempts := newDepositSubmitTestClient(t, func(*rtypes.DepositAsset) error {
		return errors.New("connection refused")
	})
	setDepositTestBlockVerbose(n.bw, map[chainhash.Hash][]string{blockHash: {pending.txHash.String()}})

	require.Error(t, n.commitDepositTx(pending))
	require.Equal(t, 1, *attempts)
	require.Nil(t, n.getDepositState(depositStateKey(pending.txHash, userID, 1700)))
	require.Empty(t, n.bw.removePendingChan)
}

// TestDepositWatcher_badPendingDoesNotBlockLaterDeposits: the watcher treats a deterministic
// rejected deposit as terminal and immediately proceeds to the next valid deposit.
func TestDepositWatcher_badPendingDoesNotBlockLaterDeposits(t *testing.T) {
	const userID = testDepositUserA
	badBlock := chainhash.Hash{0xb1}
	goodBlock := chainhash.Hash{0xb2}
	bad := newTestDepositPending(5, userID, 1000, badBlock, 0)
	good := newTestDepositPending(6, userID, 2000, goodBlock, 0)

	n, attempts := newDepositSubmitTestClient(t, func(dep *rtypes.DepositAsset) error {
		if dep.GetAmount() == 1000 {
			return errors.New("deposit script generation not active")
		}
		return nil
	})
	setDepositTestBlockVerbose(n.bw, map[chainhash.Hash][]string{
		badBlock:  {bad.txHash.String()},
		goodBlock: {good.txHash.String()},
	})
	n.bw.removePendingChan = make(chan btcPendingKey, 16)
	n.bw.depositChan = make(chan *btcPendingTx, 4)
	ctx, cancel := context.WithCancel(context.Background())
	n.ctx = ctx
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.depositWatcher()
	}()

	n.bw.depositChan <- bad
	n.bw.depositChan <- good

	deadline := time.After(5 * time.Second)
	for {
		if n.getDepositState(depositStateKey(good.txHash, userID, 2000)) != nil {
			break
		}
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatal("good deposit was blocked behind the rejected deposit")
		case <-time.After(10 * time.Millisecond):
		}
	}
	// Let the watcher finish the final commit (state write precedes pending removal).
	cancel()
	<-done
	require.Equal(t, depositStatusRejected,
		n.getDepositState(depositStateKey(bad.txHash, userID, 1000)))
	require.Equal(t, depositStatusProcessed,
		n.getDepositState(depositStateKey(good.txHash, userID, 2000)))
	require.Equal(t, 2, *attempts)
	require.Len(t, n.bw.removePendingChan, 2)
}
