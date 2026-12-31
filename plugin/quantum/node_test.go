//go:build integration

package quantum_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/address/btc"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	coins "github.com/33cn/chain33/system/dapp/coins/types"
	pt "github.com/33cn/chain33/system/dapp/pq/types"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/33cn/chain33/util/testnode"
	_ "github.com/33cn/plugin/plugin/dapp/multisig"
	mscli "github.com/33cn/plugin/plugin/dapp/multisig/commands"
	ms "github.com/33cn/plugin/plugin/dapp/multisig/types"
	_ "github.com/33cn/plugin/plugin/dapp/token"
	"github.com/stretchr/testify/require"
)

// Use the real solo, mempool, wallet and pq modules, not an executor mock.
func TestWalletAndMigration(t *testing.T) {
	raw := strings.NewReplacer(
		"enableTypes=[]", `enableTypes=["secp256k1","ed25519","secp256k1eth","leansphincs"]`,
		"# pq=0", "pq=0",
	).Replace(types.GetDefaultCfgstring())
	cfg := types.NewChain33Config(raw)
	cfg.SetFork(types.ForkQuantumV1, 0)
	cfg.SetDappFork("pq", "Enable", 0)
	node := testnode.NewWithConfig(cfg, nil)
	require.NotNil(t, node)
	defer node.Close()
	node.Listen()
	require.NoError(t, node.SendHot())
	api := node.GetAPI()
	key, err := leansphincs.Driver{}.GenKey()
	require.NoError(t, err)
	payer := address.PubKeyToAddr(types.PQAddressID, key.PubKey().Bytes())
	rate := cfg.GetMinTxFeeRate()
	send := func(tx *types.Transaction) {
		t.Helper()
		reply, err := api.SendTx(tx)
		require.NoError(t, err)
		require.True(t, reply.IsOk)
		var detail *types.TransactionDetail
		require.Eventually(t, func() bool {
			var e error
			detail, e = api.QueryTx(&types.ReqHash{Hash: reply.Msg})
			return e == nil && detail != nil
		}, 15*time.Second, 50*time.Millisecond)
		require.Equal(t, int32(types.ExecOk), detail.GetReceipt().GetTy())
	}
	makeTx := func(a *pt.PQAction) *types.Transaction {
		t.Helper()
		tx, err := types.CreateFormatTx(cfg, pt.PQX, types.Encode(a))
		require.NoError(t, err)
		return tx
	}
	enroll := makeTx(&pt.PQAction{
		Ty: pt.PQActionEnroll,
		Value: &pt.PQAction_Enroll{Enroll: &pt.PQEnroll{
			PqPubKey: key.PubKey().Bytes(), AlgoID: pt.AlgoLeanSPHINCS, Nonce: 1,
		}},
	})
	require.NoError(t, enroll.SignTx(types.SECP256K1, node.GetHotKey()))
	require.True(t, enroll.CheckSign(1))
	send(enroll)
	old := node.GetHotAddress()
	amount := cfg.GetCoinPrecision()
	move := makeTx(&pt.PQAction{
		Ty:    pt.PQActionMigrate,
		Value: &pt.PQAction_Migrate{Migrate: &pt.PQMigrate{OldAddr: old, Amount: amount, Nonce: 2}},
	})
	move.Signature = &types.Signature{Ty: pqID}
	move.Fee, err = move.GetRealFee(rate)
	require.NoError(t, err)
	require.NoError(t, move.SignTx(pqID, key))
	require.True(t, move.CheckSign(1))
	require.NoError(t, move.Check(cfg, 1, rate, 0))
	_, err = api.SendTx(move)
	require.ErrorContains(t, err, types.ErrNoBalance.Error(), "the new address must already have fee funds")
	nonce := func() uint64 {
		t.Helper()
		msg, err := api.Query(pt.PQX, "GetEnrollment", &types.ReqString{Data: old})
		require.NoError(t, err)
		return msg.(*pt.PQEnrollment).Nonce
	}
	require.EqualValues(t, 1, nonce())
	send(util.CreateCoinsTx(cfg, node.GetHotKey(), payer, 10*amount))
	balance := func(addr string) int64 { return node.GetAccount(node.GetLastBlock().StateHash, addr).Balance }
	before := balance(old)
	send(move)
	require.EqualValues(t, 2, nonce())
	require.Equal(t, before-amount, balance(old))
	require.Equal(t, 11*amount-move.Fee, balance(payer))

	// A member-only signature is not allowed to rewrite the head or the fee.
	members := []*types.Transaction{util.CreateCoinsTx(cfg, nil, payer, 1), util.CreateCoinsTx(cfg, nil, old, 1)}
	group, err := types.CreateTxGroup(members, rate)
	require.NoError(t, err)
	require.NoError(t, group.SignN(0, types.SECP256K1, node.GetHotKey()))
	signMember := func() (types.Message, error) {
		return api.ExecWalletFunc("wallet", "SignRawTx", &types.ReqSignRawTx{
			TxHex: hex.EncodeToString(types.Encode(group.Tx())), Privkey: hex.EncodeToString(key.Bytes()),
			AddressID: types.PQAddressID, Expire: "0", Index: 2,
		})
	}
	_, err = signMember()
	require.ErrorContains(t, err, types.ErrTxFeeTooLow.Error())
	// The assembler controls both members here, so it may reprice and re-sign.
	members[0].Signature = nil
	members[1].Signature = &types.Signature{Ty: pqID}
	members[0].Fee, err = group.GetRealFee(rate)
	require.NoError(t, err)
	group.RebuiltGroup()
	require.NoError(t, group.SignN(0, types.SECP256K1, node.GetHotKey()))
	head := types.Encode(members[0])
	msg, err := signMember()
	require.NoError(t, err)
	b, err := common.FromHex(msg.(*types.ReplySignRawTx).TxHex)
	require.NoError(t, err)
	var result types.Transaction
	require.NoError(t, types.Decode(b, &result))
	signed, err := result.GetTxGroup()
	require.NoError(t, err)
	require.Equal(t, head, types.Encode(signed.Txs[0]))
	require.True(t, signed.CheckSign(1))
	require.NoError(t, signed.Check(cfg, 1, rate, 0))
	send(&result)
	testMultisig(t, node, key, send)
}

// Reuse the running solo node: executor registration is global to the process.
func testMultisig(t *testing.T, node *testnode.Chain33Mock, first crypto.PrivKey, send func(*types.Transaction)) {
	t.Helper()
	cfg := node.GetAPI().GetConfig()
	second, err := leansphincs.Driver{}.GenKey()
	require.NoError(t, err)
	a := address.PubKeyToAddr(types.PQAddressID, first.PubKey().Bytes())
	b := address.PubKeyToAddr(types.PQAddressID, second.PubKey().Bytes())
	send(util.CreateCoinsTx(cfg, node.GetHotKey(), b, cfg.GetCoinPrecision()))
	asset, symbol := cfg.GetCoinExec(), cfg.GetCoinSymbol()
	sign := func(tx *types.Transaction, key crypto.PrivKey) {
		t.Helper()
		tx.Signature = &types.Signature{Ty: pqID}
		fee, err := tx.GetRealFee(cfg.GetMinTxFeeRate())
		require.NoError(t, err)
		tx.Fee = fee
		require.NoError(t, tx.SignTx(pqID, key))
		require.True(t, tx.CheckSign(1))
		send(tx)
	}
	act := func(action *ms.MultiSigAction, key crypto.PrivKey) *types.Transaction {
		t.Helper()
		tx, err := types.CreateFormatTx(cfg, ms.MultiSigX, types.Encode(action))
		require.NoError(t, err)
		sign(tx, key)
		return tx
	}
	create := act(&ms.MultiSigAction{
		Ty: ms.ActionMultiSigAccCreate,
		Value: &ms.MultiSigAction_MultiSigAccCreate{MultiSigAccCreate: &ms.MultiSigAccCreate{
			Owners: []*ms.Owner{{OwnerAddr: a, Weight: 2}, {OwnerAddr: b, Weight: 3}}, RequiredWeight: 5,
			DailyLimit: &ms.SymbolDailyLimit{Execer: asset, Symbol: symbol, DailyLimit: 1},
		}},
	}, first)
	container := btc.FormatBtcAddr(address.MultiSignVer, create.Hash())
	for _, tc := range []struct {
		available string
		weight    uint64
	}{{a, 2}, {a + "," + b, 5}} {
		cmd := mscli.MultiSigCmd()
		cmd.PersistentFlags().String("rpc_laddr", "http://"+node.GetCfg().RPC.JrpcBindAddr, "")
		cmd.SetArgs([]string{"account", "pq-weight", "-a", container, "--available", tc.available})
		var output bytes.Buffer
		cmd.SetOut(&output)
		require.NoError(t, cmd.Execute())
		var got struct {
			Account             string
			Available, Required uint64
			MeetsThreshold      bool
		}
		require.NoError(t, json.Unmarshal(output.Bytes(), &got))
		require.Equal(t, container, got.Account)
		require.EqualValues(t, 5, got.Required)
		require.Equal(t, tc.weight, got.Available)
		require.Equal(t, tc.weight == 5, got.MeetsThreshold)
	}
	vault := address.ExecAddress(ms.MultiSigX)
	deposit, err := types.CreateFormatTx(cfg, asset, types.Encode(&coins.CoinsAction{
		Ty: coins.CoinsActionTransferToExec,
		Value: &coins.CoinsAction_TransferToExec{TransferToExec: &types.AssetsTransferToExec{
			To: vault, ExecName: ms.MultiSigX, Amount: 10,
		}},
	}))
	require.NoError(t, err)
	deposit.To = vault
	sign(deposit, first)
	act(&ms.MultiSigAction{
		Ty: ms.ActionMultiSigExecTransferTo,
		Value: &ms.MultiSigAction_MultiSigExecTransferTo{MultiSigExecTransferTo: &ms.MultiSigExecTransferTo{
			To: container, Amount: 10, Execname: asset, Symbol: symbol,
		}},
	}, first)
	account := func(addr string) *types.Account {
		return node.GetExecAccount(node.GetLastBlock().StateHash, ms.MultiSigX, addr)
	}
	require.EqualValues(t, 10, account(container).Frozen)
	for _, amount := range []int64{1, 5} {
		act(&ms.MultiSigAction{
			Ty: ms.ActionMultiSigExecTransferFrom,
			Value: &ms.MultiSigAction_MultiSigExecTransferFrom{MultiSigExecTransferFrom: &ms.MultiSigExecTransferFrom{
				From: container, To: b, Amount: amount, Execname: asset, Symbol: symbol,
			}},
		}, first)
		require.EqualValues(t, 9, account(container).Frozen)
	}
	confirm := func(owner crypto.PrivKey, yes bool) {
		t.Helper()
		act(&ms.MultiSigAction{
			Ty: ms.ActionMultiSigConfirmTx,
			Value: &ms.MultiSigAction_MultiSigConfirmTx{MultiSigConfirmTx: &ms.MultiSigConfirmTx{
				MultiSigAccAddr: container, TxId: 1, ConfirmOrRevoke: yes,
			}},
		}, owner)
	}
	confirm(first, false)
	confirm(second, true)
	require.EqualValues(t, 9, account(container).Frozen)
	confirm(first, true)
	require.EqualValues(t, 4, account(container).Frozen)
	require.EqualValues(t, 6, account(b).Balance)
}
