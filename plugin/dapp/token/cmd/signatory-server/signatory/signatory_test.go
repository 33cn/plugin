package signatory

import (
	"encoding/hex"
	"math"
	"strings"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	cty "github.com/33cn/chain33/system/dapp/coins/types"
	"github.com/33cn/chain33/types"
	tokenty "github.com/33cn/plugin/plugin/dapp/token/types"
	"github.com/stretchr/testify/require"
)

func TestSignatoryTransactions(t *testing.T) {
	pqID := types.EncodeSignID(types.PQCryptoID, types.PQAddressID)
	recipient := address.PubKeyToAddr(types.PQAddressID, make([]byte, leansphincs.PubKeySize))
	for _, tc := range []struct {
		id, want, chain int32
		rate            int64
	}{
		{0, types.SECP256K1, 0, 0}, {types.SECP256K1, types.SECP256K1, 19, 113333}, {pqID, pqID, 19, 113333},
	} {
		s := &Signatory{Privkey: strings.Repeat("37", 32), SignID: tc.id, ChainID: tc.chain, MinFeeRate: tc.rate}
		require.NoError(t, s.Validate())
		rate := tc.rate
		if rate == 0 {
			rate = types.DefaultMinFee
		}
		for _, approve := range []bool{true, false} {
			var out interface{}
			if approve {
				require.NoError(t, s.SignApprove(&TokenFinish{OwnerAddr: recipient, Symbol: "TEST"}, &out))
			} else {
				require.NoError(t, s.SignTransfer(&recipient, &out))
			}
			raw, err := hex.DecodeString(out.(string))
			require.NoError(t, err)
			var tx types.Transaction
			require.NoError(t, types.Decode(raw, &tx))
			require.True(t, tx.CheckSign(-1))
			require.Equal(t, tc.want, tx.Signature.Ty)
			require.Equal(t, tc.chain, tx.ChainID)
			require.GreaterOrEqual(t, tx.Fee, int64(len(raw)/1000+1)*rate)
			require.Equal(t, int64(0), tx.Fee%rate)
			if tc.want == pqID {
				require.Len(t, tx.Signature.Signature, leansphincs.SigSize)
				require.GreaterOrEqual(t, tx.Fee, 8*rate)
			} else {
				require.Equal(t, rate, tx.Fee)
			}
			if approve {
				var action tokenty.TokenAction
				require.NoError(t, types.Decode(tx.Payload, &action))
				require.Equal(t, recipient, action.GetTokenFinishCreate().Owner)
				require.Equal(t, "TEST", action.GetTokenFinishCreate().Symbol)
				require.Equal(t, address.ExecAddress(tokenty.TokenX), tx.To)
			} else {
				var action cty.CoinsAction
				require.NoError(t, types.Decode(tx.Payload, &action))
				require.Equal(t, coinPrecision, action.GetTransfer().Amount)
				require.Equal(t, recipient, tx.To)
			}
		}
	}
}

func TestSignatoryRejectsUnsupported(t *testing.T) {
	s := &Signatory{Privkey: strings.Repeat("38", 32), MinFeeRate: 123456, MaxTxFee: 7 * 123456}
	var out interface{}
	to := address.ExecAddress("token")
	for _, id := range []int32{types.PQCryptoID, types.EncodeSignID(types.SECP256K1, types.PQAddressID), -1, 999} {
		s.SignID = id
		require.ErrorIs(t, s.SignTransfer(&to, &out), types.ErrNotSupport)
	}
	s.SignID = types.EncodeSignID(types.PQCryptoID, types.PQAddressID)
	require.ErrorIs(t, s.SignTransfer(&to, &out), types.ErrTxFeeTooHigh)
	require.ErrorIs(t, s.sign(&types.Transaction{GroupCount: 2}, &out), types.ErrNotSupport)
	require.Nil(t, out)
	s.MinFeeRate = math.MaxInt64
	require.ErrorIs(t, s.Validate(), types.ErrInvalidParam)
	s.MinFeeRate = -1
	require.ErrorIs(t, s.Validate(), types.ErrInvalidParam)
	s.MinFeeRate, s.Privkey = 0, "1234"
	require.Error(t, s.Validate())
}

func TestSignedPQFeeBoundary(t *testing.T) {
	const rate int64 = 123456
	cfg := types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), `Title="local"`, `Title="chain33"`, 1))
	cfg.SetFork("ForkBlockCheck", 0)
	s := &Signatory{Privkey: strings.Repeat("37", 32), SignID: types.EncodeSignID(types.PQCryptoID, types.PQAddressID)}
	id, key, err := s.signingKey()
	require.NoError(t, err)
	for _, n := range []int{7999, 8000} {
		want := int64(n/1000+1) * rate
		tx := &types.Transaction{Execer: []byte("token"), ChainID: cfg.GetChainID(), Fee: want, Payload: make([]byte, 160),
			Signature: &types.Signature{Ty: id, Pubkey: key.PubKey().Bytes(), Signature: make([]byte, leansphincs.SigSize)}}
		tx.Payload = make([]byte, len(tx.Payload)+n-types.Size(tx))
		require.NoError(t, tx.SignTx(id, key))
		require.True(t, tx.CheckSign(-1))
		require.Len(t, types.Encode(tx), n)
		actual, err := tx.GetRealFee(rate)
		require.NoError(t, err)
		require.Equal(t, want, actual)
		require.NoError(t, tx.Check(cfg, 1, rate, want))
		require.ErrorIs(t, tx.Check(cfg, 1, rate, want-1), types.ErrTxFeeTooHigh)
		require.ErrorIs(t, tx.Check(cfg, 1, rate+1, 0), types.ErrTxFeeTooLow)
	}
}
