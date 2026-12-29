package executor

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/rgbx/depositrequest"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func testNetParams() *chaincfg.Params {
	return &chaincfg.TestNet3Params
}

func mockGuardianAPI(t *testing.T, state kvSetter, commitAddr string) *mocks.QueueProtocolAPI {
	t.Helper()
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	setBtcNetNameForTest(t, state, "testnet3")
	setGuardianStatusForTest(t, state, commitAddr)
	// B8：充值路径从执行状态读 canonical tip。默认给足深度，深度规则本身由 btc_confirm_test.go 覆盖。
	setBtcLastHeaderForTest(t, state, &ltypes.BtcHeader{Hash: "tip", Height: testBtcConfirmedTipHeight()})
	return api
}

// testBtcConfirmedTipHeight 一个足够深的 canonical tip（> 测试里用到的证明高度 + 默认 N - 1）。
func testBtcConfirmedTipHeight() uint64 {
	return 100 + uint64(defaultMinBtcConfirmations) - 1
}

func buildMinimalBtcTx(t *testing.T) []byte {
	t.Helper()
	var tx wire.MsgTx
	tx.Version = 2
	buf := bytes.NewBuffer(make([]byte, 0, tx.SerializeSizeStripped()))
	require.NoError(t, tx.SerializeNoWitness(buf))
	return buf.Bytes()
}

// Test_thresholdSig_verify 验证 thresholdSig 验签路径（B1：btcec 直验 C，禁用 VerifyBytes 双重哈希）。
func Test_thresholdSig_verify(t *testing.T) {
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub := priv.PubKey().SerializeCompressed()

	dep := &rtypes.DepositAsset{
		Amount:         1000,
		DepositAddress: "addr",
		AssetSymbol:    rtypes.RGB20USDTSymbol,
		TxProof: &rtypes.BtcTxProof{
			TxData:      []byte("txdata"),
			BlockHash:   "hash",
			BlockHeight: 100,
			TxIndex:     0,
		},
	}
	msg := computeDepositSignMessage(dep)
	require.Len(t, msg, 32)

	sig := ecdsa.Sign(priv, msg)
	der := sig.Serialize()

	good := proto.Clone(dep).(*rtypes.DepositAsset)
	good.ThresholdSig = der
	require.NoError(t, verifyThresholdSig(pub, good))

	// 签名错误应失败（截断的 DER 无法解析）
	bad := proto.Clone(dep).(*rtypes.DepositAsset)
	bad.ThresholdSig = der[:len(der)-1]
	require.Error(t, verifyThresholdSig(pub, bad))

	// 空签名/空公钥失败
	empty := proto.Clone(dep).(*rtypes.DepositAsset)
	require.Error(t, verifyThresholdSig(pub, empty))
	require.Error(t, verifyThresholdSig(nil, good))
}

// Test_computeDepositSignMessage_deterministic 消息确定性：去掉 thresholdSig 前后一致。
func Test_computeDepositSignMessage_deterministic(t *testing.T) {
	dep := &rtypes.DepositAsset{
		Amount:         1,
		DepositAddress: "a",
		AssetSymbol:    rtypes.RGB20USDTSymbol,
		TxProof:        &rtypes.BtcTxProof{TxData: []byte("x")},
	}
	m1 := computeDepositSignMessage(dep)
	dep.ThresholdSig = []byte("sig")
	m2 := computeDepositSignMessage(dep)
	require.Equal(t, m1, m2)

	// 与 domain-separated 摘要一致：sha256("rgbx/deposit/v1" || 0x00 || Encode(DepositAsset{thresholdSig:nil}))
	dep.ThresholdSig = nil
	h := sha256.New()
	h.Write([]byte(rtypes.DepositSignDomain))
	h.Write([]byte{0})
	h.Write(types.Encode(dep))
	require.Equal(t, h.Sum(nil), m1)
	require.Equal(t, rtypes.DepositSignDigest(dep), m1)

	// sealScript is part of the signed message: changing it changes the digest, so the TSS
	// signature covers the beneficiary seal.
	dep.SealScript = []byte{0x51}
	require.NotEqual(t, m1, computeDepositSignMessage(dep))
}

// Test_formatDkgConfirmationsKey_bySymbol BL-2：同地址不同 symbol 的确认集合互不污染。
func Test_formatDkgConfirmationsKey_bySymbol(t *testing.T) {
	addr := "bcrt1qtsaddress"
	btcKey := formatDkgConfirmationsKey("BTC", addr)
	rgbKey := formatDkgConfirmationsKey(rtypes.RGB20USDTSymbol, addr)
	require.NotEqual(t, btcKey, rgbKey)
	require.NotEqual(t, btcKey, formatDkgConfirmationsKey("BTC", "other"))
}

// Test_checkCommitDKG_rgb20_pubkey RGB20 CommitDKG 校验 hash160(pubkey)==pkScript[2:]。
func Test_checkCommitDKG_rgb20_pubkey(t *testing.T) {
	r := newRgbx()
	action := &rtypes.RgbxAction{}
	action.Ty = rtypes.TyCommitDKGAction
	tx := &types.Transaction{}
	tx.Sign(types.SECP256K1, testPriv)
	value := &rtypes.RgbxAction_CommitDKG{}
	action.Value = value

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub := priv.PubKey().SerializeCompressed()
	pubHash := btcutil.Hash160(pub)
	// P2WPKH script：OP_0 PUSH20 <hash>
	pkScript := append([]byte{txscript.OP_0, 0x14}, pubHash...)
	waddr, err := btcutil.NewAddressWitnessPubKeyHash(pubHash, testNetParams())
	require.NoError(t, err)

	otherPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	tcArr := []struct {
		name     string
		pubkey   []byte
		pkScript []byte
		wantErr  error
	}{
		{"ok", pub, pkScript, nil},
		{"empty pubkey", nil, pkScript, ErrInvalidDkgAddress},
		{"wrong pubkey", otherPriv.PubKey().SerializeCompressed(), pkScript, ErrInvalidDkgAddress},
	}

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := mockGuardianAPI(t, state, testCommitAddr)
	r.SetAPI(api)
	r.SetStateDB(state)

	for _, tc := range tcArr {
		t.Run(tc.name, func(t *testing.T) {
			value.CommitDKG = &rtypes.CommitDKG{
				AssetSymbol: rtypes.RGB20USDTSymbol,
				DkgAddress:  waddr.String(),
				PkScript:    tc.pkScript,
				Pubkey:      tc.pubkey,
				// RGB20 类资产：类别随建记录一起登记；精度此时**只能是**"尚未回填"哨兵
				// （真实值来自合约，由桥核对后经 crossChainMeta 回填）。
				AssetKind: uint32(rtypes.CrossChainAssetRgb20),
				Precision: rtypes.PrecisionUnknown,
			}
			tx.Payload = types.Encode(action)
			err := r.CheckTx(tx, 0)
			require.Equal(t, tc.wantErr, err)
		})
	}
}

// Test_checkDeposit_rgb20_thresholdSig RGB20 deposit 跳过 commitment、验 thresholdSig。
func Test_checkDeposit_rgb20_thresholdSig(t *testing.T) {
	r := newRgbx()
	action := &rtypes.RgbxAction{}
	action.Ty = rtypes.TyDepositAsset
	tx := &types.Transaction{}
	value := &rtypes.RgbxAction_Deposit{}
	action.Value = value

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub := priv.PubKey().SerializeCompressed()
	// The mint's recipient is bound to the user's signed request: derive the address from the
	// signing key so the request verifies.
	userPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	userPub := userPriv.PubKey().SerializeCompressed()
	depAddr := address.PubKeyToAddr(-1, userPub)

	// 构造有效的 SPV：合成区块 [coinbase, btcTx]。
	btcTx := wire.NewMsgTx(wire.TxVersion)
	btcTx.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_0, 0x14}))
	var buf bytes.Buffer
	require.NoError(t, btcTx.SerializeNoWitness(&buf))
	txData := buf.Bytes()
	branch, coinbaseTxData, coinbaseBranch, root := singleTargetBlockFixture(t, btcTx)

	// User-signed deposit request (required for RGB20 mints).
	userReq := depositrequest.Request{
		RequestID:   "req-rgb20-1",
		Chain33Addr: depAddr,
		AssetSymbol: rtypes.RGB20USDTSymbol,
		Amount:      1000,
		Timestamp:   1_700_000_000,
	}
	userSig := ecdsa.Sign(userPriv, depositrequest.MessageHash(rgbxCfg.GuardianParachainTitle, userReq)).Serialize()

	// The beneficiary seal is the user's dedicated RGB seal script, derived from the same TSS
	// pubkey used by registration / BTC deposits.
	sealScript, err := rtypes.DeriveRgbSealPkScript(depAddr, pub)
	require.NoError(t, err)

	dep := &rtypes.DepositAsset{
		Amount:           1000,
		DepositAddress:   depAddr,
		AssetSymbol:      rtypes.RGB20USDTSymbol,
		RequestId:        userReq.RequestID,
		RequestTimestamp: userReq.Timestamp,
		RequestPubkey:    userPub,
		RequestSignature: userSig,
		SealScript:       sealScript,
		TxProof: &rtypes.BtcTxProof{
			TxData:              txData,
			BlockHeight:         100,
			BlockHash:           "hash1",
			TxIndex:             1,
			MerkleProof:         branch,
			CoinbaseTxData:      coinbaseTxData,
			CoinbaseMerkleProof: coinbaseBranch,
		},
	}
	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := mockGuardianAPI(t, state, testCommitAddr)
	hdr := setBtcHeaderForTest(t, state, &ltypes.BtcHeader{Hash: "hash1", Height: 100, MerkleRoot: root})
	dep.TxProof.BlockHash = hdr.GetHash()
	// Sign after the proof block hash is finalized: thresholdSig covers the whole DepositAsset.
	msg := computeDepositSignMessage(dep)
	sig := ecdsa.Sign(priv, msg)
	dep.ThresholdSig = sig.Serialize()
	r.SetAPI(api)
	r.SetStateDB(state)
	// 链上登记的类别是 RGB20，充值才走 thresholdSig 门禁分支（不再按符号字面量判断）。
	setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
		rtypes.MaxPrecision, pub)
	// BTC 记录提供 seal 派生所用的 TSS 群公钥（与 RGB20 记录同一把钥）。
	setCrossChainInfoForTest(t, state, rtypes.BTCSymbol, rtypes.CrossChainAssetBtc,
		rtypes.BTCChainPrecision, pub)
	// 资产身份由 crossChainAssetMeta 一次性回填；缺任何一项 RGB 充值都应 fail-closed。
	setRgbAssetIdentityForTest(t, state, rtypes.RGB20USDTSymbol,
		[]byte("contract-id"), []byte("schema-id"), rtypes.RgbSealScriptVersionV1)

	// RGB20 充值不要求 BTC 充值地址登记（A4 登记门禁只作用于 BTC/P2WSH 分支）；
	// 其归属由 signed request + thresholdSig + sealScript 绑定。
	value.Deposit = dep
	tx.Payload = types.Encode(action)
	_, err = state.Get(formatDepositScriptKey(depAddr))
	require.ErrorIs(t, err, types.ErrNotFound, "test premise: RGB20 address is not registered")
	require.NoError(t, r.CheckTx(tx, 0))

	// 篡改 thresholdSig 应失败
	bad := proto.Clone(dep).(*rtypes.DepositAsset)
	bad.ThresholdSig = []byte("bad")
	value.Deposit = bad
	tx.Payload = types.Encode(action)
	require.ErrorIs(t, r.CheckTx(tx, 0), ErrInvalidThresholdSig)

	// 篡改 seal 并**重新签** thresholdSig：签名本身有效（攻击者控制协调者 / TSS 门限），
	// 链上仍必须按派生脚本拒绝 —— 归属不能只靠签名方的自觉。
	wrongSeal := proto.Clone(dep).(*rtypes.DepositAsset)
	wrongSeal.SealScript = append([]byte{}, sealScript...)
	wrongSeal.SealScript[2] ^= 0x01
	wrongSeal.ThresholdSig = ecdsa.Sign(priv, computeDepositSignMessage(wrongSeal)).Serialize()
	value.Deposit = wrongSeal
	tx.Payload = types.Encode(action)
	require.ErrorIs(t, r.CheckTx(tx, 0), ErrInvalidDepositSealScript)

	// 空 seal 同样拒绝（即使签名覆盖的是空 seal 并合法）。
	emptySeal := proto.Clone(dep).(*rtypes.DepositAsset)
	emptySeal.SealScript = nil
	emptySeal.ThresholdSig = ecdsa.Sign(priv, computeDepositSignMessage(emptySeal)).Serialize()
	value.Deposit = emptySeal
	tx.Payload = types.Encode(action)
	require.ErrorIs(t, r.CheckTx(tx, 0), ErrInvalidDepositSealScript)

	// 资产身份缺失（contractId 未回填）也必须 fail-closed。
	setRgbAssetIdentityForTest(t, state, rtypes.RGB20USDTSymbol,
		nil, []byte("schema-id"), rtypes.RgbSealScriptVersionV1)
	value.Deposit = dep
	tx.Payload = types.Encode(action)
	require.ErrorIs(t, r.CheckTx(tx, 0), ErrRgbAssetIdentityNotSet)
	// 恢复身份，后续用例继续走完整门禁。
	setRgbAssetIdentityForTest(t, state, rtypes.RGB20USDTSymbol,
		[]byte("contract-id"), []byte("schema-id"), rtypes.RgbSealScriptVersionV1)

	// 篡改签名请求的内容（时间戳）并**重新签** thresholdSig：模拟一个控制协调者的攻击者
	// （TSS 门禁过得去），用户签名仍然对不上 → 请求校验必须拒绝。
	badReq := proto.Clone(dep).(*rtypes.DepositAsset)
	badReq.RequestTimestamp++
	badReq.ThresholdSig = ecdsa.Sign(priv, computeDepositSignMessage(badReq)).Serialize()
	value.Deposit = badReq
	tx.Payload = types.Encode(action)
	require.ErrorIs(t, r.CheckTx(tx, 0), ErrInvalidDepositRequest)

	// 重放：requestId 已用过。
	require.NoError(t, state.Set(formatDepositRequestUsedKey(userReq.RequestID), []byte("used")))
	value.Deposit = dep
	tx.Payload = types.Encode(action)
	require.ErrorIs(t, r.CheckTx(tx, 0), ErrDepositRequestReplay)
}

// Test_Exec_Deposit_rgb20Seal 执行器侧（绕过 CheckTx 的纵深防御）同样要求：
// 资产身份已配置、sealScript 非空且等于该用户的 RGB seal 脚本；BTC 分支不受影响。
func Test_Exec_Deposit_rgb20Seal(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub := priv.PubKey().SerializeCompressed()

	userPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	userPub := userPriv.PubKey().SerializeCompressed()
	depAddr := address.PubKeyToAddr(-1, userPub)

	setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
		6, pub)
	setCrossChainInfoForTest(t, state, rtypes.BTCSymbol, rtypes.CrossChainAssetBtc,
		rtypes.BTCChainPrecision, pub)
	setRgbAssetIdentityForTest(t, state, rtypes.RGB20USDTSymbol,
		[]byte("contract-id"), []byte("schema-id"), rtypes.RgbSealScriptVersionV1)

	sealScript, err := rtypes.DeriveRgbSealPkScript(depAddr, pub)
	require.NoError(t, err)

	buildDeposit := func(requestID string, seal []byte) *rtypes.DepositAsset {
		t.Helper()
		userReq := depositrequest.Request{
			RequestID:   requestID,
			Chain33Addr: depAddr,
			AssetSymbol: rtypes.RGB20USDTSymbol,
			Amount:      1000,
			Timestamp:   1_700_000_001,
		}
		userSig := ecdsa.Sign(userPriv, depositrequest.MessageHash(rgbxCfg.GuardianParachainTitle, userReq)).Serialize()
		dep := &rtypes.DepositAsset{
			Amount:           1000,
			DepositAddress:   depAddr,
			AssetSymbol:      rtypes.RGB20USDTSymbol,
			RequestId:        userReq.RequestID,
			RequestTimestamp: userReq.Timestamp,
			RequestPubkey:    userPub,
			RequestSignature: userSig,
			SealScript:       seal,
		}
		installValidDepositProof(t, r, state, dep, requestID, false)
		dep.ThresholdSig = ecdsa.Sign(priv, computeDepositSignMessage(dep)).Serialize()
		return dep
	}

	// Correct seal: Exec accepts.
	receipt, err := r.Exec_Deposit(buildDeposit("exec-rgb-seal-ok", sealScript), signedTestTx("exec-rgb-seal-ok"), 0)
	require.NoError(t, err)
	require.NotEmpty(t, receipt.GetKV())

	// Wrong seal (re-signed so the threshold signature itself is valid): rejected by the chain.
	wrongSeal := append([]byte{}, sealScript...)
	wrongSeal[2] ^= 0x01
	_, err = r.Exec_Deposit(buildDeposit("exec-rgb-seal-wrong", wrongSeal), signedTestTx("exec-rgb-seal-wrong"), 1)
	require.ErrorIs(t, err, ErrInvalidDepositSealScript)

	// Empty seal: rejected even when the signature covers the empty seal.
	_, err = r.Exec_Deposit(buildDeposit("exec-rgb-seal-empty", nil), signedTestTx("exec-rgb-seal-empty"), 2)
	require.ErrorIs(t, err, ErrInvalidDepositSealScript)

	// Missing identity: fail closed before the deposit can mint.
	setRgbAssetIdentityForTest(t, state, rtypes.RGB20USDTSymbol,
		[]byte("contract-id"), nil, rtypes.RgbSealScriptVersionV1)
	_, err = r.Exec_Deposit(buildDeposit("exec-rgb-seal-noidentity", sealScript), signedTestTx("exec-rgb-seal-noidentity"), 3)
	require.ErrorIs(t, err, ErrRgbAssetIdentityNotSet)
	setRgbAssetIdentityForTest(t, state, rtypes.RGB20USDTSymbol,
		[]byte("contract-id"), []byte("schema-id"), rtypes.RgbSealScriptVersionV1)

	// BTC branch is unchanged: a BTC-class deposit ignores sealScript entirely (the binding is
	// the output-scan done in CheckTx, not this field).
	btcDeposit := &rtypes.DepositAsset{
		Amount:         500,
		DepositAddress: depAddr,
		AssetSymbol:    rtypes.BTCSymbol,
		// Deliberately unrelated bytes: the BTC path must not look at this field.
		SealScript: []byte{0xde, 0xad, 0xbe, 0xef},
	}
	installValidDepositProof(t, r, state, btcDeposit, "exec-btc-seal-ignored", true)
	_, err = r.Exec_Deposit(btcDeposit, signedTestTx("exec-btc-seal-ignored"), 4)
	require.NoError(t, err)
}

// Test_execCommitDKG_rgb20_pubkey Exec_CommitDKG 存 pubkey，形成 CrossChainInfo。
func Test_execCommitDKG_rgb20_pubkey(t *testing.T) {
	r := newRgbx().(*rgbx)
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub := priv.PubKey().SerializeCompressed()
	pubHash := btcutil.Hash160(pub)
	pkScript := append([]byte{txscript.OP_0, 0x14}, pubHash...)
	waddr, err := btcutil.NewAddressWitnessPubKeyHash(pubHash, testNetParams())
	require.NoError(t, err)

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := mockGuardianAPI(t, state, testCommitAddr)
	r.SetAPI(api)
	r.SetStateDB(state)

	commit := &rtypes.CommitDKG{
		AssetSymbol: rtypes.RGB20USDTSymbol,
		DkgAddress:  waddr.String(),
		PkScript:    pkScript,
		Pubkey:      pub,
	}
	tx := &types.Transaction{}
	// tx.From() 必须是守护者地址（testCommitAddr）。
	tx.Sign(types.SECP256K1, testPriv)

	receipt, err := r.Exec_CommitDKG(commit, tx, 0)
	require.NoError(t, err)
	// 直接调用 Exec_XXX 不会自动落 receipt KV，需手动应用到 state DB。
	for _, kv := range receipt.KV {
		require.NoError(t, state.Set(kv.Key, kv.Value))
	}

	info := &rtypes.CrossChainInfo{}
	err = readDB(r.GetStateDB(), formatCrossChainInfoKey(rtypes.RGB20USDTSymbol), info)
	require.NoError(t, err)
	require.Equal(t, pub, info.GetPubkey())
	require.Equal(t, waddr.String(), info.GetTssAddress())
}

// Test_checkDeposit_rgb20_rejectsWithdrawPayoutMarker covers F3: the RGB20 deposit branch must
// apply the same `rgbx:withdraw:` marker guard as the BTC branch, so a withdrawal payout tx
// cannot be replayed as an RGB20 deposit even when all other RGB20 fields look valid.
func Test_checkDeposit_rgb20_rejectsWithdrawPayoutMarker(t *testing.T) {
	r := newRgbx().(*rgbx)
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub := priv.PubKey().SerializeCompressed()
	userPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	depAddr := address.PubKeyToAddr(-1, userPriv.PubKey().SerializeCompressed())

	btcTx := wire.NewMsgTx(wire.TxVersion)
	btcTx.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_0, 0x14}))
	addWithdrawCommitmentOutput(t, btcTx, bytes.Repeat([]byte{0xaa}, rtypes.OperationIDLen))
	var buf bytes.Buffer
	require.NoError(t, btcTx.SerializeNoWitness(&buf))
	branch, coinbaseTxData, coinbaseBranch, root := singleTargetBlockFixture(t, btcTx)

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := mockGuardianAPI(t, state, testCommitAddr)
	hdr := setBtcHeaderForTest(t, state, &ltypes.BtcHeader{Hash: "hash1", Height: 100, MerkleRoot: root})
	r.SetAPI(api)
	r.SetStateDB(state)
	setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
		rtypes.MaxPrecision, pub)

	dep := &rtypes.DepositAsset{
		Amount:         1000,
		DepositAddress: depAddr,
		AssetSymbol:    rtypes.RGB20USDTSymbol,
		TxProof: &rtypes.BtcTxProof{
			TxData:              buf.Bytes(),
			BlockHeight:         100,
			BlockHash:           hdr.GetHash(),
			TxIndex:             1,
			MerkleProof:         branch,
			CoinbaseTxData:      coinbaseTxData,
			CoinbaseMerkleProof: coinbaseBranch,
		},
	}
	err = r.checkDeposit("tx-rgb20-withdraw-payout", dep)
	require.ErrorIs(t, err, ErrDepositTxIsWithdrawPayout)
}
