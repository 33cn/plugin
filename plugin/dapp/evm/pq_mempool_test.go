// Keep the opt-in PQ drivers in this test binary: their enable heights and
// Chain33's dapp registration are process-wide, not per-executor settings.
package evm_test

import (
	"bytes"
	"encoding/hex"
	"testing"
	"time"

	"github.com/33cn/chain33/account"
	"github.com/33cn/chain33/common/address"
	_ "github.com/33cn/chain33/system"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/33cn/chain33/util/testnode"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	"github.com/stretchr/testify/require"
)

func TestPQCallerMempool(t *testing.T) {
	cfg := testnode.GetDefaultConfig()
	// Stage A: the native drivers work but neither the PQ executor nor the
	// EVM precompile is needed for sender isolation.
	require.False(t, cfg.IsFork(1, types.ForkQuantumV1))
	m := cfg.GetModuleConfig()
	m.Address.EnableHeight["pq"] = 0
	m.Crypto.EnableTypes = []string{"secp256k1", leansphincs.Name}
	m.Crypto.EnableHeight[leansphincs.Name] = 0
	m.Mempool.DisableExecCheck = false
	require.NoError(t, cfg.CheckPQConfig())
	node := testnode.NewWithConfig(cfg, nil)
	defer node.Close()
	node.Listen()
	api := node.GetAPI()
	rate := cfg.GetMinTxFeeRate()
	require.Positive(t, rate)
	send := func(tx *types.Transaction) {
		t.Helper()
		require.True(t, tx.CheckSign(1))
		reply, err := api.SendTx(tx)
		require.NoError(t, err)
		require.True(t, reply.GetIsOk(), string(reply.GetMsg()))
		var detail *types.TransactionDetail
		require.Eventually(t, func() bool {
			detail, err = api.QueryTx(&types.ReqHash{Hash: reply.GetMsg()})
			return err == nil && detail != nil
		}, 15*time.Second, 50*time.Millisecond)
		require.Equal(t, int32(types.ExecOk), detail.GetReceipt().GetTy(), "%v", detail.GetReceipt())
	}

	key, err := (leansphincs.Driver{}).PrivKeyFromBytes(bytes.Repeat([]byte{37}, leansphincs.SeedSize))
	require.NoError(t, err)
	from := address.PubKeyToAddr(types.PQAddressID, key.PubKey().Bytes())
	funding := 100 * rate
	send(util.CreateCoinsTx(cfg, node.GetGenesisKey(), from, funding))

	// Deploy a contract with one STOP instruction via the actual EVM JSON-RPC.
	var raw string
	req := &evmtypes.EvmContractCreateReq{Code: "0x600060005360016000f3", SignID: types.SECP256K1, Fee: 2 * rate}
	require.NoError(t, node.GetJSONC().Call("evm.CreateDeployTx", req, &raw))
	data, err := hex.DecodeString(raw)
	require.NoError(t, err)
	var tx types.Transaction
	require.NoError(t, types.Decode(data, &tx))
	require.Nil(t, tx.Signature)
	require.Equal(t, 3*rate, tx.Fee)
	require.NoError(t, tx.SignTx(types.SECP256K1, node.GetGenesisKey()))
	send(&tx)

	// An external signer can bypass the builder. Check both admission gates
	// with a funded address and valid signatures, not a synthetic signature.
	pqID := types.EncodeSignID(types.PQCryptoID, types.PQAddressID)
	var pq types.Transaction
	require.NoError(t, types.Decode(data, &pq))
	pq.Nonce++
	require.NoError(t, pq.SignTx(pqID, key))
	require.True(t, pq.CheckSign(1))
	fee, err := pq.GetRealFee(rate)
	require.NoError(t, err)
	require.Greater(t, fee, pq.Fee)
	_, err = api.SendTx(&pq)
	require.ErrorContains(t, err, types.ErrTxFeeTooLow.Error())
	pq.Fee = fee
	require.NoError(t, pq.SignTx(pqID, key))
	require.True(t, pq.CheckSign(1))
	require.NoError(t, pq.Check(cfg, 3, rate, cfg.GetMaxTxFee(3)))
	_, err = api.SendTx(&pq)
	require.ErrorContains(t, err, evmtypes.ErrUnsupportedPQCaller.Error())
	balances, err := account.NewCoinsAccount(cfg).GetBalance(api, &types.ReqBalance{Addresses: []string{from}})
	require.NoError(t, err)
	require.Len(t, balances, 1)
	require.Equal(t, funding, balances[0].GetBalance())
}
