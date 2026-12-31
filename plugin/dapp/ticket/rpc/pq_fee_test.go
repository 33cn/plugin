package rpc

import (
	"testing"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	ty "github.com/33cn/plugin/plugin/dapp/ticket/types"
	"github.com/stretchr/testify/require"
)

func TestBindMinerQuoteOrigin(t *testing.T) {
	cfg := types.NewChain33Config(types.GetDefaultCfgstring())
	legacy := "12qyocayNF7Lv6C9qW4avxs2E7U41fKSfv"
	key, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	addr := address.PubKeyToAddr(pq.AddressID, key.PubKey().Bytes())
	quote := func(owner, miner string) int64 {
		reply, err := bindMiner(cfg, 1, &ty.ReqBindMiner{OriginAddr: owner, BindAddr: miner})
		require.NoError(t, err)
		data, err := common.FromHex(reply.TxHex)
		require.NoError(t, err)
		var tx types.Transaction
		require.NoError(t, types.Decode(data, &tx))
		require.Nil(t, tx.Signature)
		var a ty.TicketAction
		require.NoError(t, types.Decode(tx.Payload, &a))
		require.Equal(t, owner, a.GetTbind().ReturnAddress)
		require.Equal(t, miner, a.GetTbind().MinerAddress)
		return tx.Fee
	}
	require.Equal(t, cfg.GetMinTxFeeRate(), quote(legacy, addr))
	require.GreaterOrEqual(t, quote(addr, legacy), 8*cfg.GetMinTxFeeRate())
	require.GreaterOrEqual(t, quote(addr, ""), 8*cfg.GetMinTxFeeRate())
}
