// A separate test binary is intentional: Chain33 registers dapp drivers once per
// process, and token/testnode also exercises configurations with PQ disabled.
package pq_test

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/executor"
	rpctypes "github.com/33cn/chain33/rpc/types"
	_ "github.com/33cn/chain33/system"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	pqty "github.com/33cn/chain33/system/dapp/pq/types"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/33cn/chain33/util/testnode"
	_ "github.com/33cn/plugin/plugin/dapp/token"
	"github.com/33cn/plugin/plugin/dapp/token/cmd/signatory-server/signatory"
	"github.com/33cn/plugin/plugin/dapp/token/commands"
	pty "github.com/33cn/plugin/plugin/dapp/token/types"
	_ "github.com/33cn/plugin/plugin/dapp/trade"
	tradeTy "github.com/33cn/plugin/plugin/dapp/trade/types"
	"github.com/stretchr/testify/require"
)

func send(t *testing.T, node *testnode.Chain33Mock, tx *types.Transaction) *types.TransactionDetail {
	t.Helper()
	require.True(t, tx.CheckSign(1))
	reply, err := node.GetAPI().SendTx(tx)
	require.NoError(t, err)
	require.True(t, reply.GetIsOk(), string(reply.GetMsg()))
	deadline := time.Now().Add(20 * time.Second)
	for {
		detail, err := node.GetAPI().QueryTx(&types.ReqHash{Hash: reply.Msg})
		if err == nil && detail != nil {
			require.Equal(t, int32(types.ExecOk), detail.GetReceipt().GetTy(), "receipt: %v", detail.GetReceipt())
			return detail
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %x: %v", tx.Hash(), err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func decode(t *testing.T, encoded string) *types.Transaction {
	t.Helper()
	raw, err := common.FromHex(encoded)
	require.NoError(t, err)
	tx := new(types.Transaction)
	require.NoError(t, types.Decode(raw, tx))
	return tx
}

func TestTokenPQ(t *testing.T) {
	cfg := types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), `Title="local"`, `Title="chain33"`, 1))
	cfg.SetFork(types.ForkQuantumV1, 0)
	cfg.SetDappFork(pqty.PQX, "Enable", 0)
	cfg.SetDappFork(pty.TokenX, pty.ForkTokenBatchTransfer, 0)
	cfg.SetFork("ForkTransferExec", 0)
	cfg.SetFork("ForkWithdraw", 0)
	module := cfg.GetModuleConfig()
	module.Address = &address.Config{EnableHeight: map[string]int64{"pq": 0}}
	module.Crypto = &crypto.Config{EnableHeight: map[string]int64{leansphincs.Name: 0}}
	names, _ := crypto.GetCryptoList()
	for _, name := range names {
		if name != "none" {
			module.Crypto.EnableTypes = append(module.Crypto.EnableTypes, name)
		}
	}
	require.NoError(t, cfg.CheckPQConfig())
	node := testnode.NewWithConfig(cfg, nil)
	defer node.Close()
	node.Listen()
	require.NoError(t, node.SendHot())
	rate := cfg.GetMinTxFeeRate()
	require.Positive(t, rate)
	pqID := types.EncodeSignID(types.PQCryptoID, types.PQAddressID)
	old, owner := node.GetGenesisKey(), node.GetGenesisAddress()
	key, err := leansphincs.Driver{}.PrivKeyFromBytes(bytes.Repeat([]byte{41}, leansphincs.SeedSize))
	require.NoError(t, err)
	keyB, err := leansphincs.Driver{}.PrivKeyFromBytes(bytes.Repeat([]byte{42}, leansphincs.SeedSize))
	require.NoError(t, err)
	a := address.PubKeyToAddr(types.PQAddressID, key.PubKey().Bytes())
	b := address.PubKeyToAddr(types.PQAddressID, keyB.PubKey().Bytes())
	signer := func(priv crypto.PrivKey, id int32) *signatory.Signatory {
		return &signatory.Signatory{Privkey: common.ToHex(priv.Bytes()), SignID: id, ChainID: cfg.GetChainID(), MinFeeRate: rate, MaxTxFee: cfg.GetMaxTxFee(1)}
	}
	// Two one-BTY legacy subsidies fund a PQ-signed subsidy, including its fee.
	var out interface{}
	for i := 0; i < 2; i++ {
		require.NoError(t, signer(old, types.SECP256K1).SignTransfer(&a, &out))
		send(t, node, decode(t, out.(string)))
	}
	require.NoError(t, signer(key, pqID).SignTransfer(&b, &out))
	subsidy := decode(t, out.(string))
	require.Equal(t, a, subsidy.From())
	send(t, node, subsidy)

	sign := func(tx *types.Transaction, id int32, priv crypto.PrivKey) *types.TransactionDetail {
		t.Helper()
		tx.Signature = &types.Signature{Ty: id}
		fee, err := tx.GetRealFee(rate)
		require.NoError(t, err)
		tx.Fee = fee
		require.NoError(t, tx.SignTx(id, priv))
		return send(t, node, tx)
	}
	create := func(exec, action string, msg types.Message, to string) *types.Transaction {
		t.Helper()
		tx, err := types.CallCreateTransaction(exec, action, msg)
		require.NoError(t, err)
		tx.To = to
		tx, err = types.FormatTx(cfg, exec, tx)
		require.NoError(t, err)
		return tx
	}
	const symbol, total = "PQTOKEN", 1000 * types.DefaultCoinPrecision
	send(t, node, util.CreateManageTx(cfg, node.GetHotKey(), "token-blacklist", "add", "BTY"))
	var raw string
	require.NoError(t, node.GetJSONC().Call("token.CreateRawTokenPreCreateTx", &pty.TokenPreCreate{
		Name: symbol, Symbol: symbol, Total: total, Owner: owner, Introduction: symbol}, &raw))
	sign(decode(t, raw), types.SECP256K1, old)
	require.NoError(t, signer(node.GetHotKey(), types.SECP256K1).SignApprove(&signatory.TokenFinish{OwnerAddr: owner, Symbol: symbol}, &out))
	finish := send(t, node, decode(t, out.(string)))
	balance := func(exec, addr string, want int64) int64 {
		t.Helper()
		req := &pty.ReqTokenBalance{Addresses: []string{addr}, TokenSymbol: symbol, Execer: exec}
		var accounts []*rpctypes.Account
		require.NoError(t, node.GetJSONC().Call("token.GetTokenBalance", req, &accounts))
		require.Len(t, accounts, 1)
		require.Equal(t, addr, accounts[0].Addr)
		require.Equal(t, want, accounts[0].Balance)
		return accounts[0].Frozen
	}
	metadata := func(height int64) []byte {
		t.Helper()
		db := executor.NewStateDB(node.GetClient(), node.GetBlock(height).StateHash, nil, nil)
		data, err := db.Get([]byte("mavl-token-" + symbol))
		require.NoError(t, err)
		return data
	}
	before := metadata(finish.Height)
	var issued pty.Token
	require.NoError(t, types.Decode(before, &issued))
	require.Equal(t, owner, issued.Owner)
	require.Equal(t, owner, issued.Creator)
	require.Equal(t, total, issued.Total)
	balance("token", owner, total)
	sign(create("pq", "Enroll", &pqty.PQEnroll{PqPubKey: key.PubKey().Bytes(), AlgoID: pqty.AlgoLeanSPHINCS, Nonce: 1}, ""), types.SECP256K1, old)
	migration := sign(create("pq", "Migrate", &pqty.PQMigrate{OldAddr: owner, To: a, Amount: 12345, Nonce: 2}, ""), pqID, key)
	require.Equal(t, pqty.TyLogPQMigrate, migration.Receipt.Logs[len(migration.Receipt.Logs)-1].Ty)
	require.Equal(t, before, metadata(migration.Height))
	balance("token", owner, total)
	balance("token", a, 0)

	transfer := func(priv crypto.PrivKey, id int32, to string, amount int64) {
		t.Helper()
		tx := create("token", "Transfer", &types.AssetsTransfer{Cointoken: symbol, To: to, Amount: amount}, to)
		d := sign(tx, id, priv)
		var credits int
		for _, log := range d.Receipt.Logs {
			if log.Ty == types.TyLogTransfer {
				var change types.ReceiptAccountTransfer
				require.NoError(t, types.Decode(log.Log, &change))
				if change.Current.Addr == to {
					require.Equal(t, amount, change.Current.Balance-change.Prev.Balance)
					credits++
				}
			}
		}
		require.Equal(t, 1, credits)
	}
	transfer(old, types.SECP256K1, a, 123456789)
	balance("token", owner, total-123456789)
	balance("token", a, 123456789)
	transfer(key, pqID, b, 500001)
	balance("token", a, 122956788)
	balance("token", b, 500001)
	transfer(keyB, pqID, owner, 1)
	balance("token", b, 500000)
	balance("token", owner, total-123456788)
	trade := address.ExecAddress("trade")
	sign(create("token", "TransferToExec", &types.AssetsTransferToExec{Cointoken: symbol, To: trade, ExecName: "trade", Amount: 56789}, trade), pqID, key)
	require.Zero(t, balance("trade", a, 56789))
	balance("token", a, 122899999)
	sell := create("trade", "SellLimit", &tradeTy.TradeForSell{AssetExec: "token", TokenSymbol: symbol,
		AmountPerBoardlot: 12345, MinBoardlot: 1, TotalBoardlot: 2, PricePerBoardlot: 10000}, trade)
	sign(sell, pqID, key)
	require.Equal(t, int64(24690), balance("trade", a, 32099))
	sign(create("trade", "RevokeSell", &tradeTy.TradeForRevokeSell{SellID: hex.EncodeToString(sell.Hash())}, trade), pqID, key)
	require.Zero(t, balance("trade", a, 56789))
	sign(create("token", "Withdraw", &types.AssetsWithdraw{Cointoken: symbol, To: trade, ExecName: "trade", Amount: 56789}, trade), pqID, key)
	balance("trade", a, 0)
	balance("token", a, 122956788)

	cli := func(args ...string) string {
		t.Helper()
		cmd := commands.TokenCmd()
		cmd.PersistentFlags().String("rpc_laddr", "http://"+module.RPC.JrpcBindAddr, "")
		cmd.PersistentFlags().String("paraName", "", "")
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute())
		return strings.TrimSpace(buf.String())
	}
	tx := decode(t, cli("batch_transfer", "-s", symbol, "-o", b+":3", "-o", owner+":5", "-o", b+":7"))
	require.Nil(t, tx.Signature)
	detail := sign(tx, pqID, key)
	require.Equal(t, int64(15), detail.Amount)
	balance("token", a, 122956773)
	balance("token", b, 500010)
	balance("token", owner, total-123456783)
	var record pty.ReceiptTokenBatchOutput
	require.NoError(t, types.JSONToPB([]byte(cli("query_batch_output", "-t", common.ToHex(tx.Hash()), "-i", "2")), &record))
	require.Equal(t, tx.Hash(), record.TxHash)
	require.Equal(t, uint32(2), record.Index)
	require.Equal(t, b, record.To)
	require.Equal(t, a, record.From)
	require.Equal(t, int64(7), record.Amount)
	require.Equal(t, before, metadata(detail.Height))

	// A PQ finisher needs an explicit grant. It is unrelated to the owner's Enroll/Migrate.
	send(t, node, util.CreateManageTx(cfg, node.GetHotKey(), "token-finisher", "add", a))
	const second = "PQTWO"
	require.NoError(t, node.GetJSONC().Call("token.CreateRawTokenPreCreateTx", &pty.TokenPreCreate{
		Name: second, Symbol: second, Total: total, Owner: owner, Introduction: second}, &raw))
	sign(decode(t, raw), types.SECP256K1, old)
	require.NoError(t, signer(key, pqID).SignApprove(&signatory.TokenFinish{OwnerAddr: owner, Symbol: second}, &out))
	approval := decode(t, out.(string))
	require.Equal(t, a, approval.From())
	send(t, node, approval)
}
