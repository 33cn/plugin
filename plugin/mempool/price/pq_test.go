package price

import (
	"testing"

	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/mempool"
	"github.com/33cn/chain33/types"
	"github.com/stretchr/testify/require"
)

func TestPQPriceQueue(t *testing.T) {
	const rate = int64(100000)
	key, err := leansphincs.Driver{}.GenKey()
	require.NoError(t, err)
	id := types.EncodeSignID(types.PQCryptoID, types.PQAddressID)
	makeTx := func(nonce, fee int64) *types.Transaction {
		return &types.Transaction{Execer: []byte("coins"), To: toAddr, Payload: types.Encode(transfer), Fee: fee, Nonce: nonce}
	}
	q := initEnv(2)
	legacy, pq := makeTx(1, rate), makeTx(2, 8*rate)
	require.NoError(t, legacy.SignTx(types.SECP256K1, privKey))
	require.NoError(t, pq.SignTx(id, key))
	require.NoError(t, q.Push(&mempool.Item{Value: pq}))
	require.NoError(t, q.Push(&mempool.Item{Value: legacy}))
	require.Equal(t, int64(types.Size(pq)+types.Size(legacy)), q.GetCacheBytes())
	require.Equal(t, pq.Hash(), q.Last().Hash(), "the larger fee has the lower price per byte")
	other := makeTx(3, 8*rate)
	require.NoError(t, other.SignTx(id, key))
	require.ErrorIs(t, q.Push(&mempool.Item{Value: other, EnterTime: 2}), types.ErrMemFull)
	other.Fee *= 2
	require.NoError(t, other.SignTx(id, key))
	require.NoError(t, q.Push(&mempool.Item{Value: other}))
	require.False(t, q.Exist(string(pq.Hash())))
	require.True(t, q.Exist(string(other.Hash())))
	require.Equal(t, int64(types.Size(other)+types.Size(legacy)), q.GetCacheBytes())

	// At 100 entries the queue switches from the configured fallback to a
	// sampled quote. Count each signed group member once, not the wrapper.
	q = initEnv(100)
	for n := int64(0); n < 99; n++ {
		tx := makeTx(n, rate)
		require.NoError(t, tx.SignTx(types.SECP256K1, privKey))
		require.NoError(t, q.Push(&mempool.Item{Value: tx}))
	}
	a, b := makeTx(100, 0), makeTx(101, 0)
	b.Signature = &types.Signature{Ty: id}
	group, err := types.CreateTxGroup([]*types.Transaction{a, b}, rate)
	require.NoError(t, err)
	require.NoError(t, group.SignN(0, types.SECP256K1, privKey))
	require.NoError(t, group.SignN(1, id, key))
	actual, err := group.GetRealFee(rate)
	require.NoError(t, err)
	require.Equal(t, actual, a.Fee)
	require.NoError(t, q.Push(&mempool.Item{Value: group.Tx()}))
	require.Equal(t, rate, q.GetProperFee())
}
