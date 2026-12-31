package chain33tx

import (
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/address/btc"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	"github.com/stretchr/testify/require"
)

func TestPQFeeBoundaries(t *testing.T) {
	cfg := types.NewChain33Config(types.GetDefaultCfgstring())
	address.Init(&address.Config{DefaultDriver: btc.NormalName, EnableHeight: map[string]int64{"pq": 1}})
	crypto.Init(&crypto.Config{EnableTypes: []string{secp256k1.Name, leansphincs.Name}, EnableHeight: map[string]int64{leansphincs.Name: 1}}, nil)
	cfg.SetFork(types.ForkQuantumV1, 1)
	cfg.SetFork(types.ForkQuantumSunset, 1)
	k, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	addr := address.PubKeyToAddr(pq.AddressID, k.PubKey().Bytes())
	a, err := NewAccount(leansphincs.Name, addr)
	require.NoError(t, err)
	require.Equal(t, types.EncodeSignID(262, 5), a.SignID)
	require.Error(t, LegacyRecipient(addr))
	require.Error(t, NativeRecipient(addr))
	require.Error(t, EthereumRecipient(addr))
	require.ErrorContains(t, SignLegacyEVM(&types.Transaction{}, k), "requires secp256k1")
	f, err := fees(cfg.GetChainID(), 12345, 1000, 1000000)
	require.NoError(t, err)
	require.Equal(t, int64(12345), f.Rate)
	tx := &types.Transaction{Execer: []byte("coins"), ChainID: f.ChainID, Payload: make([]byte, 170)}
	require.NoError(t, f.Sign(tx, a, k))
	for _, target := range []int{7999, 8000} {
		size := len(tx.Payload) + target - types.Size(tx)
		tx.Payload = make([]byte, size)
		tx.Signature = nil
		tx.Fee = 0
		quote, err := Quote(tx, a.SignID, f.Rate)
		require.NoError(t, err)
		require.Nil(t, tx.Signature)
		require.NoError(t, f.Sign(tx, a, k))
		require.Equal(t, target, types.Size(tx))
		require.Equal(t, quote, tx.Fee)
		want := int64(target/1000+1) * f.Rate
		actual, err := tx.GetRealFee(f.Rate)
		require.NoError(t, err)
		require.Equal(t, want, actual)
		require.GreaterOrEqual(t, quote, actual)
		require.True(t, tx.CheckSign(1))
		require.NoError(t, tx.Check(cfg, 1, f.Rate, f.Max))
		require.Equal(t, addr, tx.From())
	}
	low := f
	low.Max = tx.Fee - 1
	require.ErrorIs(t, low.Verify(tx, a), types.ErrTxFeeTooHigh)
	tx.Signature = nil
	tx.Fee = 0
	require.ErrorIs(t, low.Sign(tx, a, k), types.ErrTxFeeTooHigh)
	require.Nil(t, tx.Signature)
	tx.Fee = f.Rate
	require.NoError(t, tx.SignTx(a.SignID, k))
	require.ErrorIs(t, f.Verify(tx, a), types.ErrTxFeeTooLow)
	require.ErrorIs(t, tx.Check(cfg, 1, f.Rate, f.Max), types.ErrTxFeeTooLow)
}

func TestLegacyQuoteAndRestrictions(t *testing.T) {
	k, err := (secp256k1.Driver{}).GenKey()
	require.NoError(t, err)
	addr := address.PubKeyToAddr(btc.NormalAddressID, k.PubKey().Bytes())
	a, err := NewAccount("", addr)
	require.NoError(t, err)
	_, err = NewAccount(leansphincs.Name, addr)
	require.Error(t, err)
	_, err = NewAccount("unrecognized", addr)
	require.Error(t, err)
	f := Fees{Rate: 12345, Max: 1e6}
	for _, n := range []int{600, 750, 1700} {
		tx := &types.Transaction{Execer: []byte("evm"), Payload: make([]byte, n)}
		fee, err := Quote(tx, a.SignID, f.Rate)
		require.NoError(t, err)
		require.Equal(t, int64((types.Size(tx)+300)/1000+1)*f.Rate, fee)
		tx.Fee = 500000
		require.NoError(t, f.Sign(tx, a, k))
		require.Equal(t, int64(500000), tx.Fee)
		require.Error(t, f.Prepare(tx, a.SignID))
		require.NoError(t, f.Verify(tx, a))
	}
	require.ErrorIs(t, f.Sign(&types.Transaction{ChainID: 1}, a, k), types.ErrTxChainID)
	require.Error(t, f.Sign(&types.Transaction{GroupCount: 2}, a, k))
	_, err = Quote(&types.Transaction{}, types.ED25519, f.Rate)
	require.ErrorIs(t, err, types.ErrSign)
}
