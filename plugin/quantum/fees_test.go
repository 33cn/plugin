package quantum_test

import (
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	_ "github.com/33cn/chain33/system"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	"github.com/stretchr/testify/require"
)

var pqID = types.EncodeSignID(types.PQCryptoID, types.PQAddressID)

func TestSignedFeeBoundaries(t *testing.T) {
	cfg := types.NewChain33Config(types.GetDefaultCfgstring())
	crypto.Init(&crypto.Config{EnableTypes: []string{"secp256k1", leansphincs.Name}}, nil)
	address.Init(&address.Config{EnableHeight: map[string]int64{"pq": 0}})
	key, err := leansphincs.Driver{}.GenKey()
	require.NoError(t, err)
	const rate = int64(17321)
	for _, size := range []int{7999, 8000} {
		tx := &types.Transaction{Execer: []byte("token"), Payload: make([]byte, 150), ChainID: cfg.GetChainID(), Fee: rate * 9}
		require.NoError(t, tx.SignTx(pqID, key))
		tx.Payload = make([]byte, len(tx.Payload)+size-types.Size(tx))
		require.NoError(t, tx.SignTx(pqID, key))
		require.Equal(t, size, len(types.Encode(tx)))
		require.True(t, tx.CheckSign(10))
		fee, err := tx.GetRealFee(rate)
		require.NoError(t, err)
		require.Equal(t, rate*int64(size/1000+1), fee)
		require.NoError(t, tx.Check(cfg, 10, rate, rate*9))
		require.ErrorIs(t, tx.Check(cfg, 10, rate, rate*9-1), types.ErrTxFeeTooHigh)
		tx.Fee = fee - 1
		require.NoError(t, tx.SignTx(pqID, key))
		require.ErrorIs(t, tx.Check(cfg, 10, rate, rate*9), types.ErrTxFeeTooLow)
	}
}
