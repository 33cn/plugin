package commands

import (
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	rpctypes "github.com/33cn/chain33/rpc/types"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	ty "github.com/33cn/plugin/plugin/dapp/ticket/types"
	"github.com/stretchr/testify/require"
)

func TestTicketCLIQuote(t *testing.T) {
	address.Init(&address.Config{DefaultDriver: "btc", EnableHeight: map[string]int64{pq.Name: 0}})
	crypto.Init(&crypto.Config{EnableTypes: []string{"secp256k1", leansphincs.Name}}, nil)
	cfg := &rpctypes.ChainConfigInfo{ChainID: 23, MinTxFeeRate: 12345, MaxTxFee: 1234500, IsPara: true, Title: "user.p.fee."}
	key, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	signer := address.PubKeyToAddr(pq.AddressID, key.PubKey().Bytes())
	raw := func() *types.Transaction {
		return &types.Transaction{Payload: types.Encode(&ty.TicketAction{Ty: ty.TicketActionClose, Value: &ty.TicketAction_Tclose{Tclose: &ty.TicketClose{TicketId: []string{"test"}}}})}
	}
	legacy, err := formatUnsigned(cfg, "", "12qyocayNF7Lv6C9qW4avxs2E7U41fKSfv", raw())
	require.NoError(t, err)
	require.Equal(t, cfg.MinTxFeeRate, legacy.Fee)
	tx, err := formatUnsigned(cfg, "", signer, raw())
	require.NoError(t, err)
	require.Nil(t, tx.Signature)
	require.Equal(t, cfg.ChainID, tx.ChainID)
	require.Equal(t, "user.p.fee.ticket", string(tx.Execer))
	require.Equal(t, address.ExecAddress(string(tx.Execer)), tx.To)
	require.GreaterOrEqual(t, tx.Fee, 8*cfg.MinTxFeeRate)
	require.NoError(t, tx.SignTx(types.EncodeSignID(leansphincs.ID, pq.AddressID), key))
	require.True(t, tx.CheckSign(1))
	require.Equal(t, signer, tx.From())
	_, err = formatUnsigned(cfg, "", "unknown", raw())
	require.Error(t, err)
	cfg.MaxTxFee = cfg.MinTxFeeRate
	_, err = formatUnsigned(cfg, "", signer, raw())
	require.ErrorIs(t, err, types.ErrTxFeeTooHigh)
	group := raw()
	group.GroupCount = 2
	group.Header = []byte("group")
	before := types.Encode(group)
	require.ErrorIs(t, ty.QuoteTicketFee(group, signer, 12345, 0), types.ErrInvalidParam)
	require.Equal(t, before, types.Encode(group))
}

func TestTicketQuoteRejectsInvalidInputs(t *testing.T) {
	const signer = "12qyocayNF7Lv6C9qW4avxs2E7U41fKSfv"
	for _, tc := range []struct {
		name string
		tx   *types.Transaction
		rate int64
		want error
	}{
		{"header", &types.Transaction{Header: []byte{1}}, 12345, types.ErrInvalidParam},
		{"next", &types.Transaction{Next: []byte{1}}, 12345, types.ErrInvalidParam},
		// Eight fee units at this rate wrap to zero in int64.
		{"overflow", &types.Transaction{Payload: make([]byte, 7100)}, 1 << 61, types.ErrTxFeeTooHigh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := types.Encode(tc.tx)
			require.ErrorIs(t, ty.QuoteTicketFee(tc.tx, signer, tc.rate, 0), tc.want)
			require.Equal(t, before, types.Encode(tc.tx))
		})
	}
}
