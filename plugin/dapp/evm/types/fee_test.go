package types

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	ctypes "github.com/33cn/chain33/types"
	"github.com/stretchr/testify/require"
)

func TestUnsignedFee(t *testing.T) {
	const rate = int64(12345)
	tx := &ctypes.Transaction{Execer: []byte("evm"), ChainID: 23, Nonce: math.MaxInt64, Payload: make([]byte, 750)}
	require.NoError(t, SetUnsignedFee(tx, 0, rate, 0, 0))
	require.Equal(t, 2*rate, tx.Fee) // unknown signer: +300
	require.NoError(t, SetUnsignedFee(tx, ctypes.SECP256K1, rate, 0, 0))
	require.Equal(t, rate, tx.Fee)
	require.Nil(t, tx.Signature)
	require.NoError(t, SetUnsignedFee(tx, ctypes.SECP256K1, rate, 0, 50_000))
	require.Equal(t, rate+50_000, tx.Fee)
	require.ErrorIs(t, SetUnsignedFee(tx, ctypes.SECP256K1, rate, tx.Fee-1, 50_000), ctypes.ErrTxFeeTooHigh)
	require.ErrorIs(t, SetUnsignedFee(tx, 0, rate, 0, math.MaxInt64), ctypes.ErrTxFeeTooHigh)
	require.Error(t, SetUnsignedFee(tx, 999, rate, 0, 0))
	require.ErrorIs(t, SetUnsignedFee(tx, 0, math.MaxInt64, 0, 0), ctypes.ErrTxFeeTooHigh)
	require.Equal(t, rate+50_000, tx.Fee, "errors must not mutate the quote")
	tx.Payload = make([]byte, ctypes.MaxTxSize)
	require.ErrorIs(t, SetUnsignedFee(tx, 0, rate, 0, 0), ctypes.ErrTxMsgSizeTooBig)

	// 699 bytes plus the fallback allowance fits one segment until Fee is encoded.
	tx = &ctypes.Transaction{Payload: make([]byte, 696)}
	require.Equal(t, 699, ctypes.Size(tx))
	require.NoError(t, SetUnsignedFee(tx, 0, rate, 0, 0))
	require.Equal(t, 2*rate, tx.Fee)
	require.NoError(t, SetUnsignedFee(tx, 0, 0, 0, 0))
	require.Zero(t, tx.Fee)
}

func TestUnsignedFeeRejectsSignedAndGroupMembers(t *testing.T) {
	priv, err := (secp256k1.Driver{}).PrivKeyFromBytes(bytes.Repeat([]byte{3}, 32))
	require.NoError(t, err)
	tx := &ctypes.Transaction{Execer: []byte("evm"), Fee: 50_000}
	require.NoError(t, tx.SignTx(ctypes.SECP256K1, priv))
	group := &ctypes.Transaction{GroupCount: 2, Header: []byte("header"), Next: []byte("next"), Fee: 321}
	for _, item := range []*ctypes.Transaction{tx, group} {
		before := ctypes.Encode(item)
		require.ErrorIs(t, SetUnsignedFee(item, 0, 12345, 0, 0), ctypes.ErrInvalidParam)
		require.Equal(t, before, ctypes.Encode(item))
	}
	require.True(t, tx.CheckSign(-1))
}

func TestPQNetworkFeeBoundaryAndIsolation(t *testing.T) {
	const rate = int64(12345)
	cfg := ctypes.NewChain33Config(ctypes.GetDefaultCfgstring())
	cfg.SetFork("ForkBlockCheck", 0)
	priv, err := (leansphincs.Driver{}).PrivKeyFromBytes(bytes.Repeat([]byte{51}, leansphincs.SeedSize))
	require.NoError(t, err)
	signID := ctypes.EncodeSignID(ctypes.PQCryptoID, ctypes.PQAddressID)
	for _, size := range []int{7999, 8000} {
		to := address.ExecAddress(ExecutorName)
		tx := &ctypes.Transaction{Execer: []byte(ExecutorName), To: to, ChainID: cfg.GetChainID(), Nonce: 21, Fee: 9 * rate}
		action := &EVMContractAction{ContractAddr: to, Para: make([]byte, 20), Amount: 1, Note: strings.Repeat("x", 100)}
		// Size the note using the driver's fixed signature/public key, then sign
		// the real protobuf transaction once (no fabricated signature in checks).
		tx.Signature = &ctypes.Signature{Ty: signID, Pubkey: priv.PubKey().Bytes(), Signature: make([]byte, leansphincs.SigSize)}
		tx.Payload = ctypes.Encode(action)
		for i := 0; i < 3 && ctypes.Size(tx) != size; i++ {
			length := len(action.Note) + size - ctypes.Size(tx)
			require.Positive(t, length)
			action.Note = strings.Repeat("x", length)
			tx.Payload = ctypes.Encode(action)
		}
		require.Equal(t, size, ctypes.Size(tx))
		tx.Signature = nil
		require.ErrorIs(t, SetUnsignedFee(tx, signID, rate, 0, 0), ErrUnsupportedPQCaller)
		// Test the underlying network quote separately from EVM admission.
		quote, err := unsignedFee(tx, signID, rate, 0)
		require.NoError(t, err)
		tx.Fee = quote
		require.NoError(t, tx.SignTx(signID, priv))
		require.True(t, tx.CheckSign(-1))
		require.Equal(t, size, len(ctypes.Encode(tx)))
		actual, err := tx.GetRealFee(rate)
		require.NoError(t, err)
		require.Equal(t, int64(size/1000+1)*rate, actual)
		require.GreaterOrEqual(t, quote, actual)
		require.NoError(t, tx.Check(cfg, 100, rate, quote))
		require.ErrorIs(t, tx.Check(cfg, 100, rate, quote-1), ctypes.ErrTxFeeTooHigh)
		tx.Fee = actual - 1
		require.NoError(t, tx.SignTx(signID, priv))
		require.True(t, tx.CheckSign(-1))
		require.ErrorIs(t, tx.Check(cfg, 100, rate, quote), ctypes.ErrTxFeeTooLow)
		t.Logf("signed=%d bytes quote=%d minimum=%d", size, quote, actual)
	}
}
