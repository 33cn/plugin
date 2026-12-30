package executor

import (
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type kvSetter interface {
	Set(key, value []byte) error
}

// applyStateKV applies receipt KVs to a stateDB-like store. StateDB has no delete semantics,
// so a nil value is a bug: fail instead of emulating a delete.
func applyStateKV(t *testing.T, stateDB kvSetter, kvs []*types.KeyValue) {
	t.Helper()
	for _, kv := range kvs {
		require.NotNil(t, kv.Value, "StateDB KV must not carry a nil value (no delete semantics): key=%q", string(kv.Key))
		if stateDB != nil {
			require.NoError(t, stateDB.Set(kv.Key, kv.Value))
		}
	}
}

// setTxStateRawForTest writes the single consensus tx-state record for txHash with raw payload
// bytes and optional pending binding fields.
func setTxStateRawForTest(t *testing.T, state kvSetter, txHash, payload []byte, pending *rtypes.PendingTx) {
	t.Helper()
	if pending == nil {
		pending = &rtypes.PendingTx{}
	}
	if len(pending.TxHash) == 0 {
		pending.TxHash = txHash
	}
	require.NoError(t, state.Set(formatTxStateKey(txHash), types.Encode(&rtypes.RgbxTxState{
		Pending: pending,
		Payload: payload,
	})))
}

// setTxStateForTest writes the single consensus tx-state record with an encoded payload and
// explicit pending binding fields.
func setTxStateForTest(t *testing.T, state kvSetter, txHash []byte, payload types.Message, pending *rtypes.PendingTx) {
	t.Helper()
	setTxStateRawForTest(t, state, txHash, types.Encode(payload), pending)
}

// setTxStatePayloadForTest writes a consensus tx-state record carrying only a payload (zero
// pending binding fields) for paths that read the payload alone.
func setTxStatePayloadForTest(t *testing.T, state kvSetter, txHash []byte, payload types.Message) {
	t.Helper()
	setTxStateRawForTest(t, state, txHash, types.Encode(payload), &rtypes.PendingTx{TxHash: txHash})
}

type kvSetOnly interface {
	Set(key, value []byte) error
}

// setCrossChainInfoForTest 写入一条**已登记**的跨链资产记录。
//
// 类别与精度在真实链上由两条交易分别落定（CommitDKG 登记类别、crossChainMeta 回填精度），
// 测试里直接写最终形态即可。注意 pubkey 必须给合法值：执行器读它派生充值脚本 / 验 thresholdSig，
// 不给就会在别的判据上先失败，把用例断言的焦点带偏。
func setCrossChainInfoForTest(t *testing.T, state kvSetter, symbol string,
	kind rtypes.CrossChainAssetKind, precision uint32, pubkey []byte) {
	t.Helper()
	info := &rtypes.CrossChainInfo{
		AssetSymbol:   formatSymbol(symbol),
		WrappedSymbol: formatCrossChainSymbol(symbol),
		TssAddress:    "tb1qtestdkgaddress",
		PkScript:      []byte{0x00, 0x14, 0x01, 0x02, 0x03},
		Pubkey:        pubkey,
		AssetKind:     uint32(kind),
		Precision:     precision,
	}
	// CommitDKG records the BTC deposit script scheme for BTC-class assets; mirror it here so
	// registration / deposit tests exercise the accepted path rather than the version gate.
	if kind == rtypes.CrossChainAssetBtc {
		info.BtcDepositScriptVersion = rtypes.BtcDepositScriptVersionV1
	}
	require.NoError(t, state.Set(formatCrossChainInfoKey(symbol), types.Encode(info)))
}

// setRgbAssetIdentityForTest records the issuance-time RGB identity (contract / schema /
// seal version) on an already registered record, mirroring what crossChainAssetMeta writes.
func setRgbAssetIdentityForTest(t *testing.T, state db.DB, symbol string, contractID, schemaID []byte, version uint32) {
	t.Helper()
	key := formatCrossChainInfoKey(symbol)
	raw, err := state.Get(key)
	require.NoError(t, err)
	info := &rtypes.CrossChainInfo{}
	require.NoError(t, types.Decode(raw, info))
	info.ContractId = contractID
	info.SchemaId = schemaID
	info.RgbSealScriptVersion = version
	require.NoError(t, state.Set(key, types.Encode(info)))
}

func applyLocalKV(t *testing.T, localDB kvSetOnly, kvs []*types.KeyValue) {
	for _, kv := range kvs {
		if localDB == nil || kv.Value == nil {
			continue
		}
		require.Nil(t, localDB.Set(kv.Key, kv.Value))
	}
}

// TestExecWithdraw_Rgb20RejectsUserFeeRate 防「出块者绕过 mempool」：直接走 Exec_Withdraw
// （不经过 CheckTx）时，RGB20 提现的非零 feeRate 同样必须在执行期拒绝。否则这笔提现会被打包，
// 而签名节点按「链上 feeRate 必须为 0」拒签，锁定金额就没有放款路径。
func TestExecWithdraw_Rgb20RejectsUserFeeRate(t *testing.T) {
	r := newRgbx()
	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	r.SetAPI(api)
	r.SetStateDB(state)

	userAddr, userPriv := util.Genaddress()
	setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
		rtypes.PrecisionUnknown, nil)
	acc, err := r.(*rgbx).newAccount(ensureCrossChainSymbol(rtypes.RGB20USDTSymbol))
	require.NoError(t, err)
	_, err = acc.Mint(userAddr, 1000)
	require.NoError(t, err)

	execWithdraw := func(feeRate int64) (*types.Receipt, error) {
		withdraw := &rtypes.WithdrawAsset{
			Amount:          10,
			FeeRate:         feeRate,
			DestinationAddr: "rgb:invoice",
			AssetSymbol:     rtypes.RGB20USDTSymbol,
		}
		tx, err := r.GetExecutorType().CreateTransaction(rtypes.NameWithdrawAssetAction, withdraw)
		require.NoError(t, err)
		tx.Sign(types.SECP256K1, userPriv)
		// 直接调用 Exec，不经过 CheckTx。
		return r.Exec(tx, 0)
	}

	_, err = execWithdraw(10)
	require.ErrorIs(t, err, ErrRgb20WithdrawFeeRateNotAllowed)

	// 0 费率的同形态提现正常执行，证明上面的拒绝只来自费率规则。
	receipt, err := execWithdraw(0)
	require.NoError(t, err)
	applyStateKV(t, state, receipt.KV)
}

func TestCrossChainDepositWithdrawConfirmExec(t *testing.T) {
	r := newRgbx()
	dir, state, local := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)

	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetAPI(api)
	r.SetStateDB(state)
	r.SetLocalDB(local)
	setBtcNetNameForTest(t, state, "testnet3")
	// 跨链资产必须先登记（真实链上由 CommitDKG 建）：执行器要靠它的类别决定充值/提现走哪条分支。
	setCrossChainInfoForTest(t, state, "btc", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision,
		newP2WSHDepositFixture(t, frozenVectorA).tssPub)

	userAddr, userPriv := util.Genaddress()

	deposit := &rtypes.DepositAsset{
		Amount:         1000,
		DepositAddress: userAddr,
		AssetSymbol:    "btc",
	}
	installValidDepositProof(t, r.(*rgbx), state, deposit, "crosschain-deposit", true)
	depositTx, err := r.GetExecutorType().CreateTransaction(rtypes.NameDepositAssetAction, deposit)
	require.Nil(t, err)
	depositTx.Sign(types.SECP256K1, userPriv)
	depositReceipt, err := r.Exec(depositTx, 0)
	require.Nil(t, err)
	applyStateKV(t, state, depositReceipt.KV)

	depositLocal, err := r.ExecLocal(depositTx, &types.ReceiptData{Ty: depositReceipt.Ty, Logs: depositReceipt.Logs}, 0)
	require.Nil(t, err)
	applyLocalKV(t, local, depositLocal.KV)

	accDB, err := r.(*rgbx).newAccount("xbtc")
	require.Nil(t, err)
	userAcc := accDB.LoadAccount(userAddr)
	require.Equal(t, int64(1000), userAcc.GetBalance())

	destAddr, _ := newTestnetWitnessAddr(t)
	withdraw := &rtypes.WithdrawAsset{
		Amount:          600,
		FeeRate:         10,
		DestinationAddr: destAddr,
		AssetSymbol:     "BTC",
	}
	withdrawTx, err := r.GetExecutorType().CreateTransaction(rtypes.NameWithdrawAssetAction, withdraw)
	require.Nil(t, err)
	withdrawTx.Sign(types.SECP256K1, userPriv)
	withdrawReceipt, err := r.Exec(withdrawTx, 1)
	require.Nil(t, err)
	applyStateKV(t, state, withdrawReceipt.KV)

	withdrawLocal, err := r.ExecLocal(withdrawTx, &types.ReceiptData{Ty: withdrawReceipt.Ty, Logs: withdrawReceipt.Logs}, 1)
	require.Nil(t, err)
	applyLocalKV(t, local, withdrawLocal.KV)
	listResp, err := r.(*rgbx).Query_ListPendingTxByFrom(&types.ReqString{Data: userAddr})
	require.Nil(t, err)
	require.Len(t, listResp.(*rtypes.PendingTxs).GetPendingList(), 1)

	userAcc = accDB.LoadAccount(userAddr)
	require.Equal(t, int64(400), userAcc.GetBalance())
	lockAddr := r.(*rgbx).crossChainLockAddress(accDB)
	require.Equal(t, int64(600), accDB.LoadAccount(lockAddr).GetBalance())

	confirm := &rtypes.ConfirmTx{
		ActionType:           rtypes.TyWithdrawAsset,
		TxBlockHeight:        0,
		TxIndex:              1,
		TxHash:               withdrawTx.Hash(),
		ConfirmedBlockHeight: 2,
	}
	confirmTx, err := r.GetExecutorType().CreateTransaction(rtypes.NameConfirmAction, confirm)
	require.Nil(t, err)
	confirmTx.Sign(types.SECP256K1, testPriv)
	confirmReceipt, err := r.Exec(confirmTx, 2)
	require.Nil(t, err)
	applyStateKV(t, state, confirmReceipt.KV)
	confirmLocal, err := r.ExecLocal(confirmTx, &types.ReceiptData{Ty: confirmReceipt.Ty, Logs: confirmReceipt.Logs}, 2)
	require.Nil(t, err)
	applyLocalKV(t, local, confirmLocal.KV)

	userAcc = accDB.LoadAccount(userAddr)
	require.Equal(t, int64(400), userAcc.GetBalance())
	require.Equal(t, int64(0), accDB.LoadAccount(lockAddr).GetBalance())
	listResp, err = r.(*rgbx).Query_ListPendingTxByFrom(&types.ReqString{Data: userAddr})
	require.Nil(t, err)
	require.Len(t, listResp.(*rtypes.PendingTxs).GetPendingList(), 0)
}

func TestFormatCrossChainAccountSymbolByConfig(t *testing.T) {
	origin := rgbxCfg.CrossChainAssetPrefix
	defer func() { rgbxCfg.CrossChainAssetPrefix = origin }()

	rgbxCfg.CrossChainAssetPrefix = "rb"
	require.Equal(t, "rbBTC", formatCrossChainSymbol("btc"))

	rgbxCfg.CrossChainAssetPrefix = "X"
	require.Equal(t, "XBTC", formatCrossChainSymbol("btc"))
}
