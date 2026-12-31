package rpc

import (
	"bytes"
	"context"
	"math"
	"strings"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	"github.com/stretchr/testify/require"
)

func TestEVMRPCFee(t *testing.T) {
	const rate, budget = int64(12345), int64(100_000)
	cfg := types.NewChain33Config(types.GetDefaultCfgstring())
	cfg.SetTxFeeConfig(rate, 10*rate, 1_000_000)
	api := new(mocks.QueueProtocolAPI)
	api.On("GetConfig").Return(cfg)
	api.On("GetLastHeader").Return(&types.Header{Height: 1000}, nil)
	c := new(channelClient)
	c.QueueProtocolAPI = api
	ctx := context.Background()
	priv, err := (secp256k1.Driver{}).PrivKeyFromBytes(bytes.Repeat([]byte{2}, 32))
	require.NoError(t, err)
	to := address.ExecAddress("coins")
	note := strings.Repeat("a", 670)
	for name, build := range map[string]func(int32) (*types.UnsignTx, error){
		"deploy": func(id int32) (*types.UnsignTx, error) {
			return c.CreateDeployTx(ctx, evmtypes.EvmContractCreateReq{Code: "0x00", SignID: id, Note: note, Fee: budget})
		},
		"call": func(id int32) (*types.UnsignTx, error) {
			return c.CreateCallTx(ctx, evmtypes.EvmContractCallReq{ContractAddr: to, Abi: `[{"name":"f","type":"function","inputs":[]}]`, Parameter: "f()", SignID: id, Note: note, Fee: budget})
		},
		"transfer": func(id int32) (*types.UnsignTx, error) {
			return c.CreateTransferOnlyTx(ctx, evmtypes.EvmTransferOnlyReq{To: to, Amount: 5, SignID: id, Note: note, Fee: budget})
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, id := range []int32{0, types.SECP256K1} {
				raw, err := build(id)
				require.NoError(t, err)
				var tx types.Transaction
				require.NoError(t, types.Decode(raw.Data, &tx))
				require.Nil(t, tx.Signature)
				require.Equal(t, cfg.GetChainID(), tx.ChainID)
				if id == 0 {
					require.Equal(t, budget+2*rate, tx.Fee)
				} else {
					require.Equal(t, budget+rate, tx.Fee)
				}
				require.NoError(t, tx.SignTx(types.SECP256K1, priv))
				require.True(t, tx.CheckSign(-1))
				require.NoError(t, tx.Check(cfg, 1000, rate, cfg.GetMaxTxFee(1000)))
			}
			_, err := build(types.EncodeSignID(types.PQCryptoID, types.PQAddressID))
			require.ErrorIs(t, err, evmtypes.ErrUnsupportedPQCaller)
		})
	}
	_, err = c.CreateDeployTx(ctx, evmtypes.EvmContractCreateReq{Code: "0x00", Fee: math.MaxInt64})
	require.ErrorIs(t, err, types.ErrTxFeeTooHigh)
	_, err = c.CreateDeployTx(ctx, evmtypes.EvmContractCreateReq{Code: "0x00", Note: strings.Repeat("x", types.MaxTxSize)})
	require.ErrorIs(t, err, types.ErrTxMsgSizeTooBig)
	pq := address.PubKeyToAddr(types.PQAddressID, make([]byte, 32))
	var result interface{}
	err = new(Jrpc).CalcNewContractAddr(&evmtypes.EvmCalcNewContractAddrReq{Caller: pq}, &result)
	require.ErrorIs(t, err, evmtypes.ErrUnsupportedPQCaller)
}
