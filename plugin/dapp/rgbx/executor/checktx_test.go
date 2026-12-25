package executor

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/common/merkle"
	"github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	paratypes "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var testCommitAddr string
var testPriv crypto.PrivKey
var testCfg *types.Chain33Config

func init() {
	testCommitAddr, testPriv = util.Genaddress()
	rgbxCfg.CommitAddress = testCommitAddr
	testCfg = types.NewChain33Config(types.GetDefaultCfgstring())
	Init(driverName, testCfg, nil)
}

type testCase struct {
	action    types.Message
	expectErr error
}

func Test_CheckTx(t *testing.T) {

	r := newRgbx()

	action := &rtypes.RgbxAction{}
	tx := &types.Transaction{Payload: []byte("testdata")}
	require.Equal(t, types.ErrActionNotSupport, r.CheckTx(tx, 0))

	tx.Payload = types.Encode(action)
	require.Equal(t, types.ErrActionNotSupport, r.CheckTx(tx, 0))
}

func testCheck(t *testing.T, driver dapp.Driver, tx *types.Transaction, action types.Message, expectErr error, idx int) {

	tx.Payload = types.Encode(action)
	require.Equalf(t, expectErr, driver.CheckTx(tx, 0), "testcase: %d", idx)
}

func Test_checkMint(t *testing.T) {

	r := newRgbx()
	action := &rtypes.RgbxAction{}
	action.Ty = rtypes.TyMintAction

	tx := &types.Transaction{}
	mintAction := &rtypes.RgbxAction_Mint{}
	action.Value = mintAction

	tcArr := []*testCase{
		{
			expectErr: ErrInvalidSymbolLength,
			action:    &rtypes.MintAsset{Symbol: ""},
		},
		{
			expectErr: ErrInvalidSymbolLength,
			action:    &rtypes.MintAsset{Symbol: "aaaabbbbccccdddde"},
		},
		{
			// A6：非白名单字符（ToUpper 非单射，"xſ" 与 "xs" 归一化相同）必须被拒，
			// 否则可与已有 symbol 撞同一个 asset key（抢注/别名化）。
			expectErr: ErrInvalidAssetSymbol,
			action:    &rtypes.MintAsset{Symbol: "xſ", TotalAmount: 1},
		},
		{
			expectErr: ErrInvalidAssetSymbol,
			action:    &rtypes.MintAsset{Symbol: "us-dt", TotalAmount: 1},
		},
		{
			expectErr: ErrInvalidAssetAmount,
			action:    &rtypes.MintAsset{Symbol: "test"},
		},
		{
			expectErr: ErrInvalidAssetAmount,
			action:    &rtypes.MintAsset{Symbol: "test", TotalAmount: rtypes.MaxAssetAmount + 1},
		},
		{
			expectErr: ErrInvalidAssetAmount,
			action:    &rtypes.MintAsset{Symbol: "test", Type: 1, TotalAmount: 2},
		},
		{
			expectErr: ErrInvalidMetaHashLength,
			action:    &rtypes.MintAsset{Symbol: "test", TotalAmount: 1, MetaHash: []byte(strings.Repeat("abcd", 9))},
		},
		{
			expectErr: ErrDuplicateAssetSymbol,
			action:    &rtypes.MintAsset{Symbol: "test", TotalAmount: 1, MetaHash: []byte("hash")},
		},
		{
			expectErr: ErrNilGenesisOut,
			action:    &rtypes.MintAsset{Symbol: "test1", TotalAmount: 1, MetaHash: []byte("hash"), GenesisOut: &rtypes.OutPoint{Hash: "hash"}},
		},
		{
			expectErr: nil,
			action: &rtypes.MintAsset{Symbol: "test1", TotalAmount: 1, MetaHash: []byte("hash"), GenesisOut: &rtypes.OutPoint{
				Hash:     "hash",
				PkScript: []byte("pubkey"),
			}},
		},
	}

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(testCfg)
	r.SetStateDB(state)
	err := state.Set(formatAssetKey("test"), []byte("test"))
	require.Nil(t, err)

	for idx, tc := range tcArr {
		mintAction.Mint = tc.action.(*rtypes.MintAsset)
		testCheck(t, r, tx, action, tc.expectErr, idx)
	}
}

func Test_checkTransfer(t *testing.T) {
	r := newRgbx()
	action := &rtypes.RgbxAction{}
	action.Ty = rtypes.TyTransferAction
	addr, priv := util.Genaddress()
	tx := &types.Transaction{}
	tx.Sign(types.SECP256K1, priv)
	value := &rtypes.RgbxAction_Transfer{}
	action.Value = value
	utxoAddr := "74503993e7c8d4280f6fbb99ae5aaa92231a1981a358e40f97e2b4f4dfbea13c:0"
	tcArr := []*testCase{
		{
			expectErr: ErrInvalidFromUtxo,
			action:    &rtypes.TransferAsset{FromUtxo: "f4dfbea13c:0", To: addr, Amount: 1, Symbol: "normal"},
		},
		{
			expectErr: types.ErrInvalidAddress,
			action:    &rtypes.TransferAsset{To: utxoAddr, ChangeAddr: "invalidaddr", Amount: 1, Symbol: "normal"},
		},
		{
			expectErr: ErrInvalidFromUtxo,
			action:    &rtypes.TransferAsset{FromUtxo: utxoAddr, To: addr, Amount: 1, Symbol: "normal"},
		},
		{
			expectErr: ErrAssetNotExist,
			action:    &rtypes.TransferAsset{To: addr, Amount: 1},
		},
		{
			expectErr: ErrInvalidAssetAmount,
			action:    &rtypes.TransferAsset{To: addr, Symbol: "normal"},
		},
		{
			expectErr: types.ErrInsufficientBalance,
			action:    &rtypes.TransferAsset{To: addr, Symbol: "normal", Amount: 1},
		},
		{
			expectErr: ErrInvalidAssetSender,
			action:    &rtypes.TransferAsset{To: addr, Symbol: "collect", Amount: 1},
		},
		{
			expectErr: nil,
			action:    &rtypes.TransferAsset{To: addr, Symbol: "xbtc", Amount: 1},
		},
		{
			expectErr: nil,
			action:    &rtypes.TransferAsset{FromUtxo: utxoAddr, To: addr, Symbol: "xbtc", Amount: 1},
		},
		{
			expectErr: types.ErrInsufficientBalance,
			action:    &rtypes.TransferAsset{To: addr, Symbol: "xbtc", Amount: 2},
		},
		{
			expectErr: nil,
			action:    &rtypes.TransferAsset{FromUtxo: utxoAddr, To: tx.From(), Symbol: "collect", Amount: 1, FromUtxoPkScript: []byte("pubkey")},
		},
	}

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(testCfg)
	r.SetStateDB(state)
	err := state.Set(formatAssetKey("normal"), types.Encode(&rtypes.RgbxAsset{}))
	require.Nil(t, err)
	err = state.Set(formatAssetKey("collect"), types.Encode(&rtypes.RgbxAsset{
		Type:  1,
		Owner: utxoAddr,
	}))
	require.Nil(t, err)
	err = state.Set(formatCrossChainInfoKey("btc"), types.Encode(&rtypes.CrossChainInfo{AssetSymbol: "BTC"}))
	require.Nil(t, err)
	// checkCrossChainTransfer 现在使用 newAccount，symbol 为 "xbtc"
	crossAcc, err := r.(*rgbx).newAccount("xbtc")
	require.Nil(t, err)
	_, err = crossAcc.Mint(tx.From(), 1)
	require.Nil(t, err)

	for idx, tc := range tcArr {
		value.Transfer = tc.action.(*rtypes.TransferAsset)
		testCheck(t, r, tx, action, tc.expectErr, idx)
	}
}

func Test_checkConfirm(t *testing.T) {
	r := newRgbx()
	action := &rtypes.RgbxAction{}
	action.Ty = rtypes.TyConfirmAction
	tx := &types.Transaction{}
	tx.Sign(types.SECP256K1, testPriv)
	value := &rtypes.RgbxAction_Confirm{}
	action.Value = value
	utxoAddr := "74503993e7c8d4280f6fbb99ae5aaa92231a1981a358e40f97e2b4f4dfbea13c:0"

	btcTx := wire.MsgTx{}
	out, err := wire.NewOutPointFromString(utxoAddr)
	require.Nil(t, err)
	btcTx.TxIn = append(btcTx.TxIn,
		&wire.TxIn{PreviousOutPoint: *out},
		&wire.TxIn{PreviousOutPoint: wire.OutPoint{
			Hash:  out.Hash,
			Index: 1,
		}})
	btcTx.TxOut = append(btcTx.TxOut, wire.NewTxOut(0, []byte("testScript")))
	buf := bytes.NewBuffer(make([]byte, 0, btcTx.SerializeSizeStripped()))
	err = btcTx.SerializeNoWitness(buf)
	require.Nil(t, err)

	tcArr := []*testCase{
		{
			expectErr: ErrPendingTxNotExist,
			action:    &rtypes.ConfirmTx{TxIndex: 1, ActionType: rtypes.TyMintAction},
		},
		{
			expectErr: ErrTxAlreadyConfirmed,
			action:    &rtypes.ConfirmTx{TxBlockHeight: 1, ActionType: rtypes.TyMintAction},
		},
		{
			expectErr: ErrConfirmedHashNotEqual,
			action:    &rtypes.ConfirmTx{TxBlockHeight: 2, TxIndex: 0, TxHash: []byte("hash"), ActionType: rtypes.TyMintAction},
		},
		{
			expectErr: nil,
			action:    &rtypes.ConfirmTx{Timeout: true, ActionType: rtypes.TyMintAction},
		},
		{
			expectErr: ErrWithdrawConfirmTimeoutNotAllowed,
			action:    &rtypes.ConfirmTx{TxBlockHeight: 3, Timeout: true, ActionType: rtypes.TyWithdrawAsset},
		},
		{
			expectErr: ErrInvalidBtcTxProof,
			action:    &rtypes.ConfirmTx{UtxoProof: &rtypes.UtxoSpendingProof{}, ActionType: rtypes.TyMintAction},
		},
		{
			// 尾随字节可塑性（A2/E1）：给同一笔花费追加尾部字节后，解析结果与 txid 都不变，
			// 但原始字节变了 —— 必须被拒，否则"归属 utxo id / OP_RETURN 承诺"的判据会随编码漂移。
			// 上游把内容判据统一改走 merkle 认证过的 BtcTxProof（validateBtcTxProof 拒尾随字节），
			// 故这里期望 ErrInvalidBtcTxProof（旧码 ErrNonCanonicalSpendingTx 已无引用）。
			// 该用例不需要区块头 mock：尾随字节在 getBtcHeader 之前就被拒。
			expectErr: ErrInvalidBtcTxProof,
			action: &rtypes.ConfirmTx{UtxoProof: &rtypes.UtxoSpendingProof{}, ActionType: rtypes.TyMintAction, BtcTxProof: &rtypes.BtcTxProof{
				TxData: append(append([]byte{}, buf.Bytes()...), 0x00),
			}},
		},
		{
			// 解不出来的证明字节 ⇒ ErrInvalidBtcTxProof（上游新增的形态）。
			expectErr: ErrInvalidBtcTxProof,
			action:    &rtypes.ConfirmTx{UtxoProof: &rtypes.UtxoSpendingProof{}, ActionType: rtypes.TyMintAction, BtcTxProof: &rtypes.BtcTxProof{TxData: []byte("invalid")}},
		},
	}

	dir, state, local := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(testCfg)
	r.SetStateDB(state)
	r.SetLocalDB(local)
	require.Nil(t, state.Set(formatPayloadKey(nil), types.Encode(&rtypes.PendingTx{})))
	require.Nil(t, state.Set(formatPayloadKey([]byte("hash")), types.Encode(&rtypes.MintAsset{Symbol: "x", TotalAmount: 1})))
	require.Nil(t, local.Set(formatPendingTxKey(0, 0), types.Encode(&rtypes.PendingTx{ActionType: rtypes.TyMintAction, Utxo: &rtypes.OutPoint{Hash: out.Hash.String()}})))
	require.Nil(t, local.Set(formatPendingTxKey(3, 0), types.Encode(&rtypes.PendingTx{ActionType: rtypes.TyWithdrawAsset, Utxo: &rtypes.OutPoint{Hash: out.Hash.String()}})))
	require.Nil(t, local.Set(formatPendingTxKey(2, 0), types.Encode(&rtypes.PendingTx{
		ActionType: rtypes.TyMintAction,
		Utxo:       &rtypes.OutPoint{Hash: out.Hash.String()},
		TxHash:     []byte("other"),
	})))
	require.Nil(t, local.Set(formatPendingTxKey(1, 0), types.Encode(&rtypes.PendingTx{ActionType: rtypes.TyMintAction, Confirmed: true})))

	for idx, tc := range tcArr {
		value.Confirm = tc.action.(*rtypes.ConfirmTx)
		testCheck(t, r, tx, action, tc.expectErr, idx)
	}

	// ===== BtcTxProof validation test cases =====
	// Set up additional pending txs and construct proper BtcTxProof fixtures.
	var spendTx wire.MsgTx
	spendTx.TxIn = append(spendTx.TxIn, &wire.TxIn{PreviousOutPoint: *out})
	spendTx.TxOut = append(spendTx.TxOut, wire.NewTxOut(1000, []byte{0x51}))

	spendBuf := new(bytes.Buffer)
	require.NoError(t, spendTx.SerializeNoWitness(spendBuf))
	spendTxData := spendBuf.Bytes()
	spendTxID := spendTx.TxHash()

	// Compute a valid Merkle proof for spendTx
	leaves := [][]byte{spendTxID.CloneBytes()}
	_, branch := merkle.GetMerkleRootAndBranch(leaves, 0)
	root := merkle.GetMerkleRoot(leaves)
	rootHash, err := chainhash.NewHash(root)
	require.Nil(t, err)

	// Pending / payload at (10, 0) for the valid proof case
	require.Nil(t, local.Set(formatPendingTxKey(10, 0), types.Encode(&rtypes.PendingTx{
		ActionType: rtypes.TyMintAction,
		Utxo:       &rtypes.OutPoint{Hash: out.Hash.String()},
		TxHash:     []byte("hash10"),
	})))
	require.Nil(t, state.Set(formatPayloadKey([]byte("hash10")), types.Encode(&rtypes.MintAsset{Symbol: "y", TotalAmount: 1})))

	// Pending / payload at (11, 0) for block height mismatch case
	require.Nil(t, local.Set(formatPendingTxKey(11, 0), types.Encode(&rtypes.PendingTx{
		ActionType: rtypes.TyMintAction,
		Utxo:       &rtypes.OutPoint{Hash: out.Hash.String()},
		TxHash:     []byte("hash11"),
	})))
	require.Nil(t, state.Set(formatPayloadKey([]byte("hash11")), types.Encode(&rtypes.MintAsset{Symbol: "z", TotalAmount: 1})))

	// Pending / payload at (12, 0) for merkle proof mismatch case
	require.Nil(t, local.Set(formatPendingTxKey(12, 0), types.Encode(&rtypes.PendingTx{
		ActionType: rtypes.TyMintAction,
		Utxo:       &rtypes.OutPoint{Hash: out.Hash.String()},
		TxHash:     []byte("hash12"),
	})))
	require.Nil(t, state.Set(formatPayloadKey([]byte("hash12")), types.Encode(&rtypes.MintAsset{Symbol: "w", TotalAmount: 1})))

	// Pending / payload at (13, 0) for spending input index out of range case
	require.Nil(t, local.Set(formatPendingTxKey(13, 0), types.Encode(&rtypes.PendingTx{
		ActionType: rtypes.TyMintAction,
		Utxo:       &rtypes.OutPoint{Hash: out.Hash.String()},
		TxHash:     []byte("hash13"),
	})))
	require.Nil(t, state.Set(formatPayloadKey([]byte("hash13")), types.Encode(&rtypes.MintAsset{Symbol: "x13", TotalAmount: 1})))

	// Pending / payload at (14, 0) for spending input utxo mismatch case
	require.Nil(t, local.Set(formatPendingTxKey(14, 0), types.Encode(&rtypes.PendingTx{
		ActionType: rtypes.TyMintAction,
		Utxo:       &rtypes.OutPoint{Hash: "1111111111111111111111111111111111111111111111111111111111111111"},
		TxHash:     []byte("hash14"),
	})))
	require.Nil(t, state.Set(formatPayloadKey([]byte("hash14")), types.Encode(&rtypes.MintAsset{Symbol: "x14", TotalAmount: 1})))

	// Proof 1: valid proof for height 10
	validProof := &rtypes.BtcTxProof{
		TxData:      spendTxData,
		BlockHeight: 10,
		BlockHash:   "dead10",
		TxIndex:     0,
		MerkleProof: branch,
	}

	// Proof 2: valid tx data + merkle proof but API returns wrong height (10 vs 11)
	heightMismatchProof := &rtypes.BtcTxProof{
		TxData:      spendTxData,
		BlockHeight: 11,
		BlockHash:   "dead11",
		TxIndex:     0,
		MerkleProof: branch,
	}

	// Proof 3: tx data is fine but Merkle branch is wrong
	badBranch := [][]byte{bytes.Repeat([]byte{0xff}, 32)}
	badMerkleProof := &rtypes.BtcTxProof{
		TxData:      spendTxData,
		BlockHeight: 12,
		BlockHash:   "dead12",
		TxIndex:     0,
		MerkleProof: badBranch,
	}

	// Mock header queries for each proof height.
	// Height 10: exact match -> validateBtcTxProof should succeed.
	api.On("Query", ltypes.LightclientX, "GetBtcHeader", mock.MatchedBy(func(req types.Message) bool {
		h, ok := req.(*ltypes.ReqGetBtcHeader)
		return ok && h != nil && h.Height == 10
	})).Return(&ltypes.BtcHeader{
		Hash:       "dead10",
		Height:     10,
		MerkleRoot: rootHash.String(),
	}, nil)

	// Height 11: header height is 10 (doesn't match proof.BlockHeight=11)
	api.On("Query", ltypes.LightclientX, "GetBtcHeader", mock.MatchedBy(func(req types.Message) bool {
		h, ok := req.(*ltypes.ReqGetBtcHeader)
		return ok && h != nil && h.Height == 11
	})).Return(&ltypes.BtcHeader{
		Hash:       "dead11",
		Height:     10,
		MerkleRoot: rootHash.String(),
	}, nil)

	// Height 12: header returns valid data but merkle branch in proof is wrong
	api.On("Query", ltypes.LightclientX, "GetBtcHeader", mock.MatchedBy(func(req types.Message) bool {
		h, ok := req.(*ltypes.ReqGetBtcHeader)
		return ok && h != nil && h.Height == 12
	})).Return(&ltypes.BtcHeader{
		Hash:       "dead12",
		Height:     12,
		MerkleRoot: rootHash.String(),
	}, nil)

	btcProofCases := []*testCase{
		{
			expectErr: nil, // valid BtcTxProof with matching merkle proof
			action: &rtypes.ConfirmTx{
				TxBlockHeight: 10,
				TxIndex:       0,
				ActionType:    rtypes.TyMintAction,
				TxHash:        []byte("hash10"),
				UtxoProof:     &rtypes.UtxoSpendingProof{SpendingInputIdx: 0, OpRetOutputIdx: 0},
				BtcTxProof:    validProof,
			},
		},
		{
			// 证明有效、输入也匹配，但 opRetOutIdx 越界（该 utxo 已在 btc 链上花费却没有
			// rgbx 约束的 OP_RETURN 输出）⇒ 资产冻结：checkConfirm 放行，Exec_Confirm 只做标记。
			expectErr: nil,
			action: &rtypes.ConfirmTx{
				TxBlockHeight: 10,
				TxIndex:       0,
				ActionType:    rtypes.TyMintAction,
				TxHash:        []byte("hash10"),
				UtxoProof:     &rtypes.UtxoSpendingProof{SpendingInputIdx: 0, OpRetOutputIdx: -1},
				BtcTxProof:    validProof,
			},
		},
		{
			expectErr: ErrInvalidBtcProofBlock, // header height 10 != proof height 11
			action: &rtypes.ConfirmTx{
				TxBlockHeight: 11,
				TxIndex:       0,
				ActionType:    rtypes.TyMintAction,
				TxHash:        []byte("hash11"),
				UtxoProof:     &rtypes.UtxoSpendingProof{SpendingInputIdx: 0, OpRetOutputIdx: -1},
				BtcTxProof:    heightMismatchProof,
			},
		},
		{
			expectErr: ErrInvalidBtcProofMerkle, // merkle branch doesn't match tx data
			action: &rtypes.ConfirmTx{
				TxBlockHeight: 12,
				TxIndex:       0,
				ActionType:    rtypes.TyMintAction,
				TxHash:        []byte("hash12"),
				UtxoProof:     &rtypes.UtxoSpendingProof{SpendingInputIdx: 0, OpRetOutputIdx: -1},
				BtcTxProof:    badMerkleProof,
			},
		},
		{
			// valid merkle proof but spending input index out of range
			// (spendTx has 1 input, SpendingInputIdx=5)
			expectErr: ErrInvalidSpendingTxIn,
			action: &rtypes.ConfirmTx{
				TxBlockHeight: 13,
				TxIndex:       0,
				ActionType:    rtypes.TyMintAction,
				TxHash:        []byte("hash13"),
				UtxoProof:     &rtypes.UtxoSpendingProof{SpendingInputIdx: 5, OpRetOutputIdx: -1},
				BtcTxProof:    validProof,
			},
		},
		{
			// valid merkle proof and input index, but pending tx utxo does not
			// match the spending tx input's previous outpoint
			expectErr: ErrSpendingInputNotEqual,
			action: &rtypes.ConfirmTx{
				TxBlockHeight: 14,
				TxIndex:       0,
				ActionType:    rtypes.TyMintAction,
				TxHash:        []byte("hash14"),
				UtxoProof:     &rtypes.UtxoSpendingProof{SpendingInputIdx: 0, OpRetOutputIdx: -1},
				BtcTxProof:    validProof,
			},
		},
	}

	for idx, tc := range btcProofCases {
		value.Confirm = tc.action.(*rtypes.ConfirmTx)
		testCheck(t, r, tx, action, tc.expectErr, len(tcArr)+idx)
	}
}

// Test_isValidSymbolCharset A6：formatSymbol 的 ToUpper 只在 ASCII 字母/数字/下划线上单射，
// 白名单之外的字符会与 ASCII 字母归一化到同一结果（别名化），必须拒绝。
func Test_isValidSymbolCharset(t *testing.T) {
	for _, ok := range []string{"BTC", "btc", "RGB20_USDT", "normal1", "x9", "A_b_9"} {
		require.Truef(t, isValidSymbolCharset(ok), "合法 symbol: %q", ok)
	}
	for _, bad := range []string{"", "xſ", "uſdt", "İ", "us-dt", "us dt", "us.dt", "usdt√", "全角Ａ"} {
		require.Falsef(t, isValidSymbolCharset(bad), "非法 symbol: %q", bad)
	}

	// 复现前提：ToUpper 对白名单外字符非单射（"xſ" 与 "xs" 得到同一个 key），
	// 这正是为什么必须在入口处按字符集拒绝，而不是只依赖 formatSymbol 归一化。
	require.Equal(t, formatSymbol("xs"), formatSymbol("xſ"))
	require.Equal(t, formatAssetKey("XS"), formatAssetKey("xſ"))

	// 白名单内归一化保持单射（大小写仍是同一个资产，这是既有语义）
	require.Equal(t, formatSymbol("btc"), formatSymbol("BTC"))
	require.NotEqual(t, formatSymbol("usdt"), formatSymbol("usdc"))
}

// Test_checkMint_rejectsAliasedSymbol A6 验收：别名化 symbol 无法抢注已有 symbol 的 asset key。
// 已有 "USDT" 资产时，mint "uſdt"（ToUpper 后同为 "USDT"）必须在入口被拒，
// 而不是被当作 "USDT" 的重复资产（ErrDuplicateAssetSymbol）——否则 key 的所有权口径就乱了。
func Test_checkMint_rejectsAliasedSymbol(t *testing.T) {
	r := newRgbx()
	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(testCfg)
	r.SetStateDB(state)

	// 未注册 "USDT" 时也不能用别名占位（否则合法 USDT 之后会被判为重复）
	err := r.(*rgbx).checkMint("tx", &rtypes.MintAsset{Symbol: "uſdt", TotalAmount: 1})
	require.Equal(t, ErrInvalidAssetSymbol, err)

	// 合法 symbol 正常通过
	err = r.(*rgbx).checkMint("tx", &rtypes.MintAsset{
		Symbol: "USDT", TotalAmount: 1, GenesisOut: &rtypes.OutPoint{Hash: "hash", PkScript: []byte("pk")},
	})
	require.NoError(t, err)
}

func newTestnetWitnessAddr(t *testing.T) (addr string, pkScript []byte) {
	t.Helper()
	addr, pkScript, _ = newTestnetWitnessAddrAndPub(t)
	return addr, pkScript
}

// newTestnetWitnessAddrAndPub 同 newTestnetWitnessAddr，另外返回与 pkScript 绑定的压缩公钥
// （CommitDKG 现在对所有 symbol 都要求带 pubkey，且校验 hash160(pubkey)==pkScript[2:]）。
func newTestnetWitnessAddrAndPub(t *testing.T) (addr string, pkScript, pub []byte) {
	t.Helper()
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub = priv.PubKey().SerializeCompressed()
	waddr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(pub), &chaincfg.TestNet3Params)
	require.NoError(t, err)
	pk, err := txscript.PayToAddrScript(waddr)
	require.NoError(t, err)
	return waddr.String(), pk, pub
}

// newTestnetP2WSHAddr 由给定 witnessScript 造一个 native P2WSH 目标地址（任意脚本，
// 用于证明"普通 P2WSH 目标不受影响"）。
func newTestnetP2WSHAddr(t *testing.T, witnessScript []byte) (string, []byte) {
	t.Helper()
	sum := sha256.Sum256(witnessScript)
	addr, err := btcutil.NewAddressWitnessScriptHash(sum[:], &chaincfg.TestNet3Params)
	require.NoError(t, err)
	pk, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	return addr.String(), pk
}

func Test_checkWithdraw(t *testing.T) {
	r := newRgbx()
	action := &rtypes.RgbxAction{}
	action.Ty = rtypes.TyWithdrawAsset
	userAddr, userPriv := util.Genaddress()
	validDest, _ := newTestnetWitnessAddr(t)
	tx := &types.Transaction{}
	tx.Sign(types.SECP256K1, userPriv)
	value := &rtypes.RgbxAction_Withdraw{}
	action.Value = value

	tcArr := []*testCase{
		{expectErr: ErrInvalidWithdrawAmount, action: &rtypes.WithdrawAsset{
			AssetSymbol: "btc", Amount: minBtcWithdrawAmount - 1, DestinationAddr: validDest, FeeRate: 1,
		}},
		{expectErr: ErrInvalidWithdrawFeeRate, action: &rtypes.WithdrawAsset{
			AssetSymbol: "btc", Amount: minBtcWithdrawAmount, DestinationAddr: validDest, FeeRate: 0,
		}},
		{expectErr: ErrInvalidWithdrawFeeRate, action: &rtypes.WithdrawAsset{
			AssetSymbol: "btc", Amount: minBtcWithdrawAmount, DestinationAddr: validDest, FeeRate: maxBtcFeeRate + 1,
		}},
		{expectErr: ErrInvalidWithdrawDestination, action: &rtypes.WithdrawAsset{
			AssetSymbol: "btc", Amount: minBtcWithdrawAmount, DestinationAddr: "not-a-btc-address", FeeRate: 1,
		}},
		{expectErr: types.ErrInsufficientBalance, action: &rtypes.WithdrawAsset{
			AssetSymbol: "btc", Amount: 10001, DestinationAddr: validDest, FeeRate: 1,
		}},
		{expectErr: nil, action: &rtypes.WithdrawAsset{
			AssetSymbol: "btc", Amount: minBtcWithdrawAmount, DestinationAddr: validDest, FeeRate: 10,
		}},
	}

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetStateDB(state)
	// checkWithdraw 需要链上那条记录：既能取 tssPub（E15-a 判"目标是不是发起人自己的充值脚本"），
	// 也要靠它登记**资产类别**决定走哪条门禁分支（BTC 类按 P2WSH 派生脚本判定）。两者都缺 ⇒ 早拒。
	infoWithPub := func() *rtypes.CrossChainInfo {
		return &rtypes.CrossChainInfo{
			AssetSymbol: "BTC",
			Pubkey:      newP2WSHDepositFixture(t, frozenVectorA).tssPub,
			AssetKind:   uint32(rtypes.CrossChainAssetBtc),
			Precision:   rtypes.BTCChainPrecision,
		}
	}
	require.Nil(t, state.Set(formatCrossChainInfoKey("btc"), types.Encode(infoWithPub())))
	// checkWithdraw 现在使用 newAccount(withdraw.GetAssetSymbol())，即 newAccount("btc")
	// formatSymbol("btc") -> "BTC"，所以账户 symbol 是 "BTC"
	acc, err := r.(*rgbx).newAccount("xbtc")
	require.Nil(t, err)
	_, err = acc.Mint(userAddr, 10000)
	require.Nil(t, err)

	for idx, tc := range tcArr {
		value.Withdraw = tc.action.(*rtypes.WithdrawAsset)
		testCheck(t, r, tx, action, tc.expectErr, idx)
	}

	// 记录缺失 / 类别未知时 fail-closed：读不出类别就不能决定走哪条分支。
	require.Nil(t, state.Delete(formatCrossChainInfoKey("btc")))
	value.Withdraw = &rtypes.WithdrawAsset{
		AssetSymbol: "btc", Amount: minBtcWithdrawAmount, DestinationAddr: validDest, FeeRate: 1,
	}
	testCheck(t, r, tx, action, ErrGetCrossChainInfo, len(tcArr))
}

// Test_checkWithdraw_rgb20RejectsUserFeeRate RGB20 提现的矿工费率由桥选择，链上只接受 0；
// 任何非零（含负值）都在 CheckTx 阶段拒绝。BTC 分支的 1..maxBtcFeeRate 口径不受影响
// （见 Test_checkWithdraw）。
func Test_checkWithdraw_rgb20RejectsUserFeeRate(t *testing.T) {
	r := newRgbx()
	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	r.SetAPI(api)
	r.SetStateDB(state)

	userAddr, _ := util.Genaddress()
	setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
		rtypes.PrecisionUnknown, newP2WSHDepositFixture(t, frozenVectorA).tssPub)
	acc, err := r.(*rgbx).newAccount(ensureCrossChainSymbol(rtypes.RGB20USDTSymbol))
	require.NoError(t, err)
	_, err = acc.Mint(userAddr, 1000)
	require.NoError(t, err)

	withdraw := func(feeRate int64) *rtypes.WithdrawAsset {
		return &rtypes.WithdrawAsset{
			AssetSymbol:     rtypes.RGB20USDTSymbol,
			Amount:          10,
			DestinationAddr: "rgb:invoice",
			FeeRate:         feeRate,
		}
	}
	require.NoError(t, r.(*rgbx).checkWithdraw(userAddr, "tx", withdraw(0)))
	require.ErrorIs(t, r.(*rgbx).checkWithdraw(userAddr, "tx", withdraw(1)),
		ErrRgb20WithdrawFeeRateNotAllowed)
	require.ErrorIs(t, r.(*rgbx).checkWithdraw(userAddr, "tx", withdraw(-1)),
		ErrRgb20WithdrawFeeRateNotAllowed)
}

// Test_checkWithdraw_depositScriptGuard E15-a：**只拒"提现目标 = 发起人自己的充值脚本"**，
// 不拒一般的 P2WSH / P2TR 目标（交易所、多签钱包、闪电通道大量使用这两类地址）。
func Test_checkWithdraw_depositScriptGuard(t *testing.T) {
	r := newRgbx().(*rgbx)
	tx := &types.Transaction{}
	tx.Sign(types.SECP256K1, testPriv) // from == testCommitAddr
	fromAddr := tx.From()
	require.Equal(t, testCommitAddr, fromAddr)

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetStateDB(state)

	params := &chaincfg.TestNet3Params
	user := newP2WSHDepositFixture(t, frozenVectorA)
	require.NoError(t, state.Set(formatCrossChainInfoKey("btc"), types.Encode(user.crossChainInfo([]byte{0x51}))))

	// 与 checkWithdraw 的 ensureCrossChainSymbol("btc") 口径一致：账户 symbol 是 "XBTC"
	acc, err := r.newAccount("xbtc")
	require.NoError(t, err)
	_, err = acc.Mint(fromAddr, 100000)
	require.NoError(t, err)

	// 1) 目标 = 发起人自己的充值地址（P2WSH(发起人, tssPub)）→ 拒
	ownDepositAddr, err := rtypes.DeriveDepositAddress(fromAddr, user.tssPub, params)
	require.NoError(t, err)
	ownScript, err := r.decodeBtcAddressScript(ownDepositAddr)
	require.NoError(t, err)
	require.True(t, rtypes.IsDepositPkScript(ownScript, fromAddr, user.tssPub), "前提：这个目标就是自己的充值脚本")
	require.Equal(t, ErrWithdrawToDepositScript, r.checkWithdraw(fromAddr, "tx", &rtypes.WithdrawAsset{
		AssetSymbol: "btc", Amount: 10000, FeeRate: 10, DestinationAddr: ownDepositAddr,
	}))

	// 2) 目标 = **普通** P2WSH（2-of-2 多签）→ 放行
	priv1, _ := btcec.NewPrivateKey()
	priv2, _ := btcec.NewPrivateKey()
	multisig, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_2).
		AddData(priv1.PubKey().SerializeCompressed()).
		AddData(priv2.PubKey().SerializeCompressed()).
		AddOp(txscript.OP_2).AddOp(txscript.OP_CHECKMULTISIG).Script()
	require.NoError(t, err)
	multisigAddr, _ := newTestnetP2WSHAddr(t, multisig)
	require.NoError(t, r.checkWithdraw(fromAddr, "tx", &rtypes.WithdrawAsset{
		AssetSymbol: "btc", Amount: 10000, FeeRate: 10, DestinationAddr: multisigAddr,
	}))

	// 3) 目标 = P2WPKH → 放行
	wpkhAddr, _ := newTestnetWitnessAddr(t)
	require.NoError(t, r.checkWithdraw(fromAddr, "tx", &rtypes.WithdrawAsset{
		AssetSymbol: "btc", Amount: 10000, FeeRate: 10, DestinationAddr: wpkhAddr,
	}))

	// 4) 目标 = P2TR（witness v1）→ 放行
	taprootAddr, err := btcutil.NewAddressTaproot(bytes.Repeat([]byte{0x02}, 32), params)
	require.NoError(t, err)
	require.NoError(t, r.checkWithdraw(fromAddr, "tx", &rtypes.WithdrawAsset{
		AssetSymbol: "btc", Amount: 10000, FeeRate: 10, DestinationAddr: taprootAddr.String(),
	}))

	// 5) 已知覆盖面边界（如实钉住，不假装覆盖）：目标是**另一个** chain33 地址的充值地址时，
	//    链上无法枚举已发放地址 ⇒ 放行；这一段只能由桥侧 registry 兜底（C2/C4）。
	otherUser := newP2WSHDepositFixture(t, frozenVectorB)
	require.NotEqual(t, fromAddr, otherUser.depositAddr)
	otherDepositAddr, err := rtypes.DeriveDepositAddress(otherUser.depositAddr, user.tssPub, params)
	require.NoError(t, err)
	require.True(t, rtypes.IsDepositPkScript(mustDecodeScript(t, r, otherDepositAddr), otherUser.depositAddr, user.tssPub))
	require.NoError(t, r.checkWithdraw(fromAddr, "tx", &rtypes.WithdrawAsset{
		AssetSymbol: "btc", Amount: 10000, FeeRate: 10, DestinationAddr: otherDepositAddr,
	}), "链上挡不住这个变体（边界，需桥侧 registry 兜底）")

	// 6) CrossChainInfo 没有 pubkey ⇒ fail-closed（无法判定"是不是自己的充值脚本"就不放行）
	require.NoError(t, state.Set(formatCrossChainInfoKey("btc"), types.Encode(&rtypes.CrossChainInfo{AssetSymbol: "BTC"})))
	require.Equal(t, ErrInvalidCrossChainInfo, r.checkWithdraw(fromAddr, "tx", &rtypes.WithdrawAsset{
		AssetSymbol: "btc", Amount: 10000, FeeRate: 10, DestinationAddr: wpkhAddr,
	}))
}

// Test_checkWithdraw_depositScriptGuard_pendingGeneration E15-a: a pending (not yet activated)
// generation's deposit script must already be rejected as a withdrawal target, otherwise the
// attacker can withdraw to it before activation, register it after activation, and claim the
// same BTC payment back (self-deposit loop). Both the CheckTx gate and Exec_Withdraw enforce it.
func Test_checkWithdraw_depositScriptGuard_pendingGeneration(t *testing.T) {
	r := newRgbx().(*rgbx)
	tx := &types.Transaction{}
	tx.Sign(types.SECP256K1, testPriv)
	fromAddr := tx.From()
	require.Equal(t, testCommitAddr, fromAddr)

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).
		Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetStateDB(state)
	r.SetEnv(100, 0, 0)

	user := newP2WSHDepositFixture(t, frozenVectorA)
	pendingPub := newP2WSHDepositFixture(t, frozenVectorB).tssPub
	info := user.crossChainInfo([]byte{0x51})
	info.Generation = 0
	info.ActivationHeight = 0
	info.Generations = []*rtypes.CrossChainGeneration{{
		Generation:              1,
		Pubkey:                  pendingPub,
		ActivationHeight:        1000,
		BtcDepositScriptVersion: rtypes.BtcDepositScriptVersionV1,
	}}
	require.NoError(t, state.Set(formatCrossChainInfoKey("btc"), types.Encode(info)))

	acc, err := r.newAccount("xbtc")
	require.NoError(t, err)
	_, err = acc.Mint(fromAddr, 100000)
	require.NoError(t, err)

	pendingAddr, err := rtypes.DeriveDepositAddress(fromAddr, pendingPub, &chaincfg.TestNet3Params)
	require.NoError(t, err)
	withdraw := &rtypes.WithdrawAsset{
		AssetSymbol: "btc", Amount: 10000, FeeRate: 10, DestinationAddr: pendingAddr,
	}
	require.Equal(t, ErrWithdrawToDepositScript, r.checkWithdraw(fromAddr, "tx", withdraw))

	_, err = r.Exec_Withdraw(withdraw, signedTestTx("withdraw-to-pending-gen"), 0)
	require.Equal(t, ErrWithdrawToDepositScript, err)
}

// Test_checkWithdraw_pendingRotationApplyGuard E15-a: a quorum-confirmed rotation apply that
// has not been approved yet already exposes the next generation's pubkey. The withdraw
// self-deposit guard must reject a withdrawal to that future deposit address in both CheckTx
// and Exec_Withdraw; after approval the same address is rejected through the recorded
// generation, and ordinary withdrawals are unaffected throughout.
func Test_checkWithdraw_pendingRotationApplyGuard(t *testing.T) {
	f := newRotationFixture(t)
	f.r.SetEnv(100, 0, 0)
	activation := int64(100 + thresholdRotationTimelockBlocks + 10)
	apply, _, pendingPub := f.applyPayload(t, 1, activation)
	applyID := thresholdRotationApplyID(apply)

	recA, err := f.submitApply(t, apply, f.addrA, f.privA, "pending-guard-a")
	require.NoError(t, err)
	applyStateKV(t, f.state, recA.KV)
	recB, err := f.submitApply(t, apply, f.addrB, f.privB, "pending-guard-b")
	require.NoError(t, err)
	require.Len(t, recB.KV, 3, "quorum writes confirmations, pending apply and pending index")
	applyStateKV(t, f.state, recB.KV)

	pendingIndex, err := readThresholdRotationPendingIndex(f.state, rtypes.BTCSymbol)
	require.NoError(t, err)
	require.Equal(t, []string{applyID}, pendingIndex.ApplyIDs)

	sender := f.addrC
	acc, err := f.r.newAccount(ensureCrossChainSymbol(rtypes.BTCSymbol))
	require.NoError(t, err)
	_, err = acc.Mint(sender, 1_000_000)
	require.NoError(t, err)

	// Future generation deposit address (sender, pendingApply.Pubkey) is rejected before approval.
	pendingAddr, err := rtypes.DeriveDepositAddress(sender, pendingPub, &chaincfg.TestNet3Params)
	require.NoError(t, err)
	pendingWithdraw := &rtypes.WithdrawAsset{
		AssetSymbol: rtypes.BTCSymbol, Amount: 10000, FeeRate: 10, DestinationAddr: pendingAddr,
	}
	require.Equal(t, ErrWithdrawToDepositScript, f.r.checkWithdraw(sender, "tx-pending", pendingWithdraw))
	_, err = f.r.Exec_Withdraw(pendingWithdraw, signedTxBy(t, f.privC, "withdraw-pending-gen"), 0)
	require.Equal(t, ErrWithdrawToDepositScript, err)

	// A normal withdrawal target is not affected while the apply is pending.
	normalAddr, _ := newTestnetWitnessAddr(t)
	normalWithdraw := &rtypes.WithdrawAsset{
		AssetSymbol: rtypes.BTCSymbol, Amount: 10000, FeeRate: 10, DestinationAddr: normalAddr,
	}
	require.NoError(t, f.r.checkWithdraw(sender, "tx-normal", normalWithdraw))
	_, err = f.r.Exec_Withdraw(normalWithdraw, signedTxBy(t, f.privC, "withdraw-normal-pending"), 0)
	require.NoError(t, err)

	// Approval removes the pending index entry; the address stays blocked via the recorded
	// generation and normal withdrawals keep passing.
	recApprove, err := f.r.Exec_ThresholdRotationApprove(&rtypes.ThresholdRotationApprove{
		ApplyId: applyID, AutonomyItemId: "item-1",
	}, signedTxBy(t, f.privC, "approve-pending-guard"), 0)
	require.NoError(t, err)
	applyStateKV(t, f.state, recApprove.KV)

	pendingIndex, err = readThresholdRotationPendingIndex(f.state, rtypes.BTCSymbol)
	require.NoError(t, err)
	require.Empty(t, pendingIndex.ApplyIDs)
	require.Equal(t, ErrWithdrawToDepositScript, f.r.checkWithdraw(sender, "tx-approved", pendingWithdraw))
	_, err = f.r.Exec_Withdraw(pendingWithdraw, signedTxBy(t, f.privC, "withdraw-approved-gen"), 0)
	require.Equal(t, ErrWithdrawToDepositScript, err)
	require.NoError(t, f.r.checkWithdraw(sender, "tx-normal-after", normalWithdraw))
}

func mustDecodeScript(t *testing.T, r *rgbx, addr string) []byte {
	t.Helper()
	script, err := r.decodeBtcAddressScript(addr)
	require.NoError(t, err)
	return script
}

func Test_checkDeposit(t *testing.T) {
	r := newRgbx()
	action := &rtypes.RgbxAction{}
	action.Ty = rtypes.TyDepositAsset
	tx := &types.Transaction{}
	value := &rtypes.RgbxAction_Deposit{}
	action.Value = value

	depAddr, _ := util.Genaddress()
	var minimalBtcTx wire.MsgTx
	minimalBtcTx.Version = 2
	buf := bytes.NewBuffer(make([]byte, 0, minimalBtcTx.SerializeSizeStripped()))
	require.NoError(t, minimalBtcTx.SerializeNoWitness(buf))

	// 重复充值用例的 TxData 必须是一份可严格解析的合法交易（解析失败会先被 ErrInvalidBtcTxProof 拒掉），
	// 且 txid 需与下面 ErrGetBtcHeader 用例用的 minimalBtcTx 不同。
	dupTx := &wire.MsgTx{Version: 2}
	dupTx.TxOut = append(dupTx.TxOut, wire.NewTxOut(1, []byte{0x51}))
	dupBuf := bytes.NewBuffer(nil)
	require.NoError(t, dupTx.SerializeNoWitness(dupBuf))
	dupProofData := dupBuf.Bytes()
	dupTxID, err := parseBtcTxIDStrict("dup-tx", dupProofData)
	require.NoError(t, err)
	minimalTxID := minimalBtcTx.TxHash()
	require.NotEqual(t, minimalTxID.CloneBytes(), dupTxID)

	tcArr := []*testCase{
		{expectErr: ErrInvalidDepositAmount, action: &rtypes.DepositAsset{
			AssetSymbol: "btc", Amount: 0, DepositAddress: depAddr, TxProof: &rtypes.BtcTxProof{TxData: []byte{1}},
		}},
		{expectErr: ErrInvalidDepositAddress, action: &rtypes.DepositAsset{
			AssetSymbol: "btc", Amount: 1, DepositAddress: "", TxProof: &rtypes.BtcTxProof{TxData: []byte{1}},
		}},
		{expectErr: ErrInvalidBtcTxProof, action: &rtypes.DepositAsset{
			AssetSymbol: "btc", Amount: 1, DepositAddress: depAddr, TxProof: nil,
		}},
		{expectErr: ErrInvalidBtcTxProof, action: &rtypes.DepositAsset{
			AssetSymbol: "btc", Amount: 1, DepositAddress: depAddr, TxProof: &rtypes.BtcTxProof{TxData: []byte{0xff}},
		}},
		{expectErr: ErrDuplicateDepositProof, action: &rtypes.DepositAsset{
			AssetSymbol: "btc", Amount: 1, DepositAddress: depAddr, TxProof: &rtypes.BtcTxProof{TxData: dupProofData},
		}},
	}

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(testCfg)
	r.SetStateDB(state)
	require.Nil(t, state.Set(formatDepositUsedTxIDKey(dupTxID, depAddr, 1), []byte("1")))

	for idx, tc := range tcArr {
		value.Deposit = tc.action.(*rtypes.DepositAsset)
		testCheck(t, r, tx, action, tc.expectErr, idx)
	}

	// decode ok, header query fails
	api.On("Query", ltypes.LightclientX, "GetBtcHeader", mock.Anything).Return(nil, errors.New("no header"))
	value.Deposit = &rtypes.DepositAsset{
		AssetSymbol:    "btc",
		Amount:         1,
		DepositAddress: depAddr,
		TxProof: &rtypes.BtcTxProof{
			TxData:      buf.Bytes(),
			BlockHeight: 1,
			BlockHash:   "00",
			TxIndex:     0,
			MerkleProof: nil,
		},
	}
	testCheck(t, r, tx, action, ErrGetBtcHeader, len(tcArr))
}

func Test_checkCommitDKG(t *testing.T) {
	r := newRgbx()
	action := &rtypes.RgbxAction{}
	action.Ty = rtypes.TyCommitDKGAction
	tx := &types.Transaction{}
	tx.Sign(types.SECP256K1, testPriv)
	value := &rtypes.RgbxAction_CommitDKG{}
	action.Value = value

	dkgAddr, validPk, validPub := newTestnetWitnessAddrAndPub(t)

	// P2WSH 起，**所有** symbol 的 CommitDKG 都必须带 TSS 群公钥（派生充值脚本要用），
	// 且 hash160(pubkey) 必须等于 DKG 地址的 pkScript[2:]。
	tcArr := []*testCase{
		{expectErr: ErrInvalidDkgAddress, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: []byte{0x01}, Pubkey: validPub,
		}},
		{expectErr: ErrInvalidDkgAddress, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk, // 缺 pubkey → 拒
		}},
		{expectErr: ErrInvalidDkgAddress, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk, Pubkey: newP2WSHDepositFixture(t, frozenVectorB).tssPub,
		}},
		{expectErr: ErrInvalidDkgAddress, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk,
			Pubkey: append(append([]byte{}, validPub[:32]...), validPub[32]^0x01), // 改了最后一字节 → 与地址不符
		}},
		{expectErr: ErrGetGuardianNodeAddress, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk, Pubkey: validPub,
		}},
		{expectErr: ErrInvalidGuardianCommitter, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk, Pubkey: validPub,
		}},
		{expectErr: ErrDuplicateDKGCommit, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk, Pubkey: validPub,
		}},
		{expectErr: nil, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk, Pubkey: validPub,
		}},
	}
	// 这些用例都是 BTC 类资产（AssetKind 零值就是 BTC 类），精度是协议常量：链上强制的配套关系，
	// 与"缺 pubkey / 地址公钥不配套"一样属于载荷本身必须成立的前提。
	for _, tc := range tcArr {
		tc.action.(*rtypes.CommitDKG).Precision = rtypes.BTCChainPrecision
	}
	// 类别与精度的配套关系（checkCommitDKGPrecision）：类别非法 / 精度与类别不配套一律拒。
	// 这三条在 CHECK 的最前面，不受 guardian / 记录是否存在的 mock 影响。
	tcArr = append(tcArr,
		&testCase{expectErr: ErrInvalidAssetKind, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk, Pubkey: validPub,
			AssetKind: uint32(rtypes.CrossChainAssetRgb20) + 9, Precision: rtypes.BTCChainPrecision,
		}},
		&testCase{expectErr: ErrInvalidAssetPrecision, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk, Pubkey: validPub,
			AssetKind: uint32(rtypes.CrossChainAssetBtc), Precision: 6,
		}},
		&testCase{expectErr: ErrInvalidAssetPrecision, action: &rtypes.CommitDKG{
			// RGB20 类在 DKG 提交时合约精度还未知，**只能是**"尚未回填"哨兵：
			// 这里写 8 就是"猜了一个值"，链上拒（真实值由 crossChainMeta 回填）。
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk, Pubkey: validPub,
			AssetKind: uint32(rtypes.CrossChainAssetRgb20), Precision: 8,
		}},
		&testCase{expectErr: nil, action: &rtypes.CommitDKG{
			AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: validPk, Pubkey: validPub,
			AssetKind: uint32(rtypes.CrossChainAssetRgb20), Precision: rtypes.PrecisionUnknown,
		}},
	)

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetStateDB(state)

	for idx, tc := range tcArr {
		switch idx {
		case 4:
			api.ExpectedCalls = nil
			api.On("GetConfig").Return(testCfg)
			api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
			api.On("Query", paratypes.ParaX, "GetNodeGroupStatus", mock.Anything).Return(nil, errors.New("query fail"))
		case 5:
			api.ExpectedCalls = nil
			api.On("GetConfig").Return(testCfg)
			api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
			api.On("Query", paratypes.ParaX, "GetNodeGroupStatus", mock.Anything).Return(
				&paratypes.ParaNodeGroupStatus{TargetAddrs: "other1,other2"}, nil)
		case 6:
			api.ExpectedCalls = nil
			api.On("GetConfig").Return(testCfg)
			api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
			api.On("Query", paratypes.ParaX, "GetNodeGroupStatus", mock.Anything).Return(
				&paratypes.ParaNodeGroupStatus{TargetAddrs: testCommitAddr}, nil)
			require.Nil(t, state.Set(formatCrossChainInfoKey("btc"), types.Encode(&rtypes.CrossChainInfo{AssetSymbol: "BTC"})))
		case 7:
			api.ExpectedCalls = nil
			api.On("GetConfig").Return(testCfg)
			api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
			api.On("Query", paratypes.ParaX, "GetNodeGroupStatus", mock.Anything).Return(
				&paratypes.ParaNodeGroupStatus{TargetAddrs: testCommitAddr}, nil)
			require.Nil(t, state.Delete(formatCrossChainInfoKey("btc")))
		}
		value.CommitDKG = tc.action.(*rtypes.CommitDKG)
		testCheck(t, r, tx, action, tc.expectErr, idx)
	}
}

func Test_decodeBtcAddressScript(t *testing.T) {

	params := ltypes.GetBtcChainParams("regtest")

	priv, err := btcec.NewPrivateKey()
	require.Nil(t, err)
	pub := priv.PubKey().SerializeCompressed()
	waddr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(pub), params)
	require.Nil(t, err)
	fmt.Println(waddr.String())
	_, err = btcutil.DecodeAddress(waddr.String(), params)
	require.Nil(t, err)
}
