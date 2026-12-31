package neutrino

import (
	"context"
	"testing"

	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// newCommitDepositTestClient builds a neutrinoClient whose main chain accepts DepositAsset
// submissions, recording each decoded DepositAsset.
func newCommitDepositTestClient(t *testing.T, blockTxid string) (*neutrinoClient, *[]*rtypes.DepositAsset) {
	t.Helper()
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "deposit-state.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	key := testCommitKey(t)
	addr := testCommitAddr(t, key)
	signer, err := newCommitSigner(addr)
	require.NoError(t, err)
	signer.setKey(key)

	submitted := &[]*rtypes.DepositAsset{}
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
			*submitted = append(*submitted, dep)
			return &types.Reply{IsOk: true}, nil
		}, nil)

	cbRaw := proofTestCoinbaseRaw(t)
	bw := &btcWallet{
		blockVerboseFn: func(*chainhash.Hash) (*btcjson.GetBlockVerboseResult, error) {
			return &btcjson.GetBlockVerboseResult{
				Tx:     []string{proofTestCoinbaseID(), blockTxid},
				Time:   123,
				Height: 100,
			}, nil
		},
		coinbaseTxFn:      func(*chainhash.Hash) ([]byte, error) { return cbRaw, nil },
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
	return n, submitted
}

// TestCommitDepositTx_multiUserSameTxTracksPerUserState: one BTC tx paying two registered users
// commits one DepositAsset per user, records processed state per (txid, depositAddress), removes
// only each user's pending entry, and a replay submits nothing again.
func TestCommitDepositTx_multiUserSameTxTracksPerUserState(t *testing.T) {
	vectors := loadDepositVectors(t)
	b, pub, _ := newAttributionWallet(t, vectors)
	user1, user2 := vectors[0].UserID, vectors[1].UserID

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x0b}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1_200, depositPkScript(t, user1, pub)))
	tx.AddTxOut(wire.NewTxOut(3_400, depositPkScript(t, user2, pub)))
	hash := tx.TxHash()
	pendings := b.analyzeTransaction(&hash, tx)
	require.Len(t, pendings, 2)

	n, submitted := newCommitDepositTestClient(t, hash.String())
	n.deposits = b.client.deposits
	factoryBw := n.bw
	b.blockVerboseFn = factoryBw.blockVerboseFn
	b.coinbaseTxFn = factoryBw.coinbaseTxFn
	b.removePendingChan = factoryBw.removePendingChan
	n.bw = b
	b.client = n
	b.pendingTxs = make(map[btcPendingKey]*btcPendingTx)
	blockHash := chainhash.Hash{0xcc}
	for _, p := range pendings {
		p.blockHash = blockHash
		p.blockHeight = 100
		p.confirmations = 1
		key := pendingKeyOf(p)
		b.pendingTxs[key] = p
	}

	for _, p := range pendings {
		require.NoError(t, n.commitDepositTx(p))
		require.Equal(t, depositStatusProcessed,
			n.getDepositState(depositStateKey(p.txHash, p.chain33DepositAddress, p.depositAmount)))
	}
	// The other user's key is tracked independently; a raw txid-only key must not be what was written.
	require.NotEqual(t, depositStatusProcessed, n.getDepositState([]byte(hash.String())))

	require.Len(t, *submitted, 2, "each user gets its own DepositAsset submission")
	got := make(map[string]int64, len(*submitted))
	for _, dep := range *submitted {
		require.Equal(t, rtypes.BTCSymbol, dep.GetAssetSymbol())
		require.NotEmpty(t, dep.GetTxProof().GetCoinbaseTxData(), "deposit proof must carry coinbase tx data")
		require.NotEmpty(t, dep.GetTxProof().GetCoinbaseMerkleProof(), "deposit proof must carry coinbase branch")
		require.Equal(t, uint32(1), dep.GetTxProof().GetTxIndex(), "deposit tx follows the coinbase")
		got[dep.GetDepositAddress()] = dep.GetAmount()
	}
	require.Equal(t, int64(1_200), got[user1])
	require.Equal(t, int64(3_400), got[user2])

	// Each user's pending entry is removed independently.
	removed := make(map[btcPendingKey]int)
	for len(b.removePendingChan) > 0 {
		removed[<-b.removePendingChan]++
	}
	require.Equal(t, map[btcPendingKey]int{
		pendingKeyOf(pendings[0]): 1,
		pendingKeyOf(pendings[1]): 1,
	}, removed)

	// Replay must not submit again; each already-processed user just triggers its own removal.
	for _, p := range pendings {
		require.NoError(t, n.commitDepositTx(p))
	}
	require.Len(t, *submitted, 2, "replay of processed deposits must not resubmit")
	require.Len(t, b.removePendingChan, 2)
}
