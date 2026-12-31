package relayd

import (
	"context"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	"github.com/33cn/plugin/plugin/dapp/relay/chain33tx"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestRelayPQHeader(t *testing.T) {
	key, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	a, err := chain33tx.NewAccount(leansphincs.Name, address.PubKeyToAddr(pq.AddressID, key.PubKey().Bytes()))
	require.NoError(t, err)
	c := &typesmocks.Chain33Client{}
	h := &types.Header{Height: 6}
	c.On("GetFork", mock.Anything, &types.ReqKey{Key: []byte(types.ForkQuantumV1)}).Return(&types.Int64{Data: 7}, nil)
	c.On("GetLastHeader", mock.Anything, mock.Anything).Return(h, nil)
	cfg := &types.ChainConfigInfo{MinTxFeeRate: 12000, MaxTxFee: 1e6, ChainID: 42}
	c.On("GetChainConfig", mock.Anything, mock.Anything).Return(cfg, nil)
	c.On("GetProperFee", mock.Anything, mock.Anything).Return(&types.ReplyProperFee{ProperFee: 13000}, nil)
	r := &Relayd{ctx: context.Background(), config: &Config{}, signer: a, privateKey: key, client33: &Client33{Chain33Client: c}}
	_, err = r.transaction(nil)
	require.ErrorContains(t, err, types.ForkQuantumV1)
	h.Height++
	tx, err := r.transaction(make([]byte, 400))
	require.NoError(t, err)
	require.True(t, tx.CheckSign(-1))
	require.Equal(t, a.Address, tx.From())
	require.Equal(t, int64(9*13000), tx.Fee)
	cfg.MaxTxFee = 1000
	_, err = r.transaction(nil)
	require.ErrorIs(t, err, types.ErrTxFeeTooHigh)
}
