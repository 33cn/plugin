package executor

import (
	"bytes"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// addWithdrawCommitmentOutput appends the `rgbx:withdraw:<burn>` OP_RETURN commitment to a
// BTC payout transaction (required for both BTC and RGB20 withdrawal Confirm).
func addWithdrawCommitmentOutput(t *testing.T, tx *wire.MsgTx, burn []byte) {
	t.Helper()
	script, err := txscript.NullDataScript(append([]byte(withdrawCommitmentPrefix), burn...))
	require.NoError(t, err)
	tx.AddTxOut(wire.NewTxOut(0, script))
}

func Test_btcProof2String_and_merkleProof2String(t *testing.T) {
	proof := &rtypes.BtcTxProof{
		BlockHeight: 12,
		BlockHash:   "abc",
		TxIndex:     3,
		TxData:      []byte{1, 2},
	}
	s := btcProof2String(proof)
	require.Contains(t, s, "12")
	require.Contains(t, s, "abc")
	require.Contains(t, s, "3")
	require.Contains(t, s, "0102")

	require.Equal(t, "", merkleProof2String(nil))
	require.Contains(t, merkleProof2String([][]byte{{0xaa}, {0xbb}}), "aa")
}

// Test_hasWithdrawCommitment 提现侧的 OP_RETURN 承诺仍保留（充值侧已随硬切删除）。
func Test_hasWithdrawCommitment(t *testing.T) {
	data := []byte("rgbx:test")
	script, err := txscript.NullDataScript(data)
	require.NoError(t, err)
	tx := &wire.MsgTx{}
	tx.TxOut = append(tx.TxOut, wire.NewTxOut(0, script))
	require.True(t, hasExpectedOpReturnData(tx, data))
	require.False(t, hasExpectedOpReturnData(tx, []byte("other")))

	chain33Hash := []byte{9, 8, 7}
	wdData := append([]byte(withdrawCommitmentPrefix), chain33Hash...)
	wdScript, err := txscript.NullDataScript(wdData)
	require.NoError(t, err)
	txWd := &wire.MsgTx{}
	txWd.TxOut = append(txWd.TxOut, wire.NewTxOut(0, wdScript))
	require.True(t, hasWithdrawCommitment(txWd, chain33Hash))

	// 充值承诺前缀已删除：同样形态的 rgbx:deposit: 输出不再被任何人认（只作为历史记录）
	depData := append([]byte("rgbx:deposit:"), []byte("addr")...)
	depScript, err := txscript.NullDataScript(depData)
	require.NoError(t, err)
	txDep := &wire.MsgTx{}
	txDep.TxOut = append(txDep.TxOut, wire.NewTxOut(0, depScript))
	require.False(t, hasExpectedOpReturnData(txDep, append([]byte(withdrawCommitmentPrefix), []byte("addr")...)))
}

// Test_rgbx_validateDepositTxContent P2WSH 充值绑定：按 (充值地址, 对应代 tssPub) 重建 program 再核金额。
//
// 用例覆盖 C0 §2.2 的单测要点：派生一致 / 通过 / 金额差 1 sat / 另一个用户 / 另一把 tssPub /
// 一笔 tx 付两个用户各自只算自己那份 / 非规范（非派生脚本）输出不被计入。
func Test_rgbx_validateDepositTxContent(t *testing.T) {
	r := newRgbx()
	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	r.SetStateDB(state)

	userA := newP2WSHDepositFixture(t, frozenVectorA)
	userB := newP2WSHDepositFixture(t, frozenVectorB)
	genFor := func(info *rtypes.CrossChainInfo) *rtypes.CrossChainGeneration {
		return &rtypes.CrossChainGeneration{
			Generation:              info.GetGeneration(),
			TssAddress:              info.GetTssAddress(),
			PkScript:                info.GetPkScript(),
			Pubkey:                  info.GetPubkey(),
			ActivationHeight:        info.GetActivationHeight(),
			BtcDepositScriptVersion: info.GetBtcDepositScriptVersion(),
			RgbSealScriptVersion:    info.GetRgbSealScriptVersion(),
		}
	}

	btcTx := &wire.MsgTx{}
	btcTx.TxOut = append(btcTx.TxOut,
		wire.NewTxOut(600, userA.pkScript),
		wire.NewTxOut(400, userB.pkScript),
		wire.NewTxOut(5000, []byte{0x51}), // 与任何用户的 P2WSH 无关的输出
	)

	// 1) 没有 pubkey（旧状态/未带 pubkey 的 CommitDKG）→ 拒，且不留兼容分支
	//    （脚本方案版本先置成本版，确保本用例只钉 pubkey 这一条判据）
	noPub := &rtypes.CrossChainInfo{
		AssetSymbol: "BTC", PkScript: []byte{0x51},
		AssetKind:               uint32(rtypes.CrossChainAssetBtc),
		BtcDepositScriptVersion: rtypes.BtcDepositScriptVersionV1,
	}
	err := r.(*rgbx).validateDepositTxContentWithGeneration("h1", userA.deposit(600), btcTx, genFor(noPub))
	require.Equal(t, ErrInvalidCrossChainInfo, err)

	// 2) pubkey 合法（= 用户 A 的那把）：各自只算自己那份
	infoA := userA.crossChainInfo([]byte{0x51})
	require.NoError(t, r.(*rgbx).validateDepositTxContentWithGeneration("h1", userA.deposit(600), btcTx, genFor(infoA)))

	// 3) 用户 B 在同一个 symbol 下：另一把 tssPub ⇒ 执行器重建不出 B 的脚本（B 的地址属于另一个 symbol）
	err = r.(*rgbx).validateDepositTxContentWithGeneration("h1", userB.deposit(400), btcTx, genFor(infoA))
	require.Equal(t, ErrInvalidDepositScript, err)

	// 4) 金额多 1 / 少 1 sat → ErrInvalidDepositAmount（分母只含该用户自己的那段）
	err = r.(*rgbx).validateDepositTxContentWithGeneration("h1", userA.deposit(601), btcTx, genFor(infoA))
	require.Equal(t, ErrInvalidDepositAmount, err)
	err = r.(*rgbx).validateDepositTxContentWithGeneration("h1", userA.deposit(599), btcTx, genFor(infoA))
	require.Equal(t, ErrInvalidDepositAmount, err)

	// 5) 把与本次充值无关的输出（付给别的脚本）算进来也没用：金额只看派生脚本那段
	bigTx := &wire.MsgTx{}
	bigTx.TxOut = append(bigTx.TxOut,
		wire.NewTxOut(600, userA.pkScript),
		wire.NewTxOut(100000, []byte{0x51}),
	)
	require.NoError(t, r.(*rgbx).validateDepositTxContentWithGeneration("h1", userA.deposit(600), bigTx, genFor(infoA)))
	require.Equal(t, ErrInvalidDepositAmount,
		r.(*rgbx).validateDepositTxContentWithGeneration("h1", userA.deposit(100600), bigTx, genFor(infoA)))

	// 6) 完全没有付给该用户的输出 → ErrInvalidDepositScript（与"金额不对"区分开）
	noOutput := &wire.MsgTx{}
	noOutput.TxOut = append(noOutput.TxOut, wire.NewTxOut(600, userB.pkScript))
	err = r.(*rgbx).validateDepositTxContentWithGeneration("h1", userA.deposit(600), noOutput, genFor(infoA))
	require.Equal(t, ErrInvalidDepositScript, err)

	// 7) 同一地址、旧世代的 tssPub → 重建不出原脚本 → 拒
	oldGen := newP2WSHDepositFixture(t, frozenVectorB)
	oldInfo := userA.crossChainInfo([]byte{0x51})
	oldInfo.Pubkey = oldGen.tssPub
	err = r.(*rgbx).validateDepositTxContentWithGeneration("h1", userA.deposit(600), noOutput, genFor(oldInfo))
	require.Equal(t, ErrInvalidDepositScript, err)

	// 8) BTC 脚本方案版本缺失（0）或未知：一律 fail-closed，不按 V1 假定派生。
	for _, version := range []uint32{0, rtypes.BtcDepositScriptVersionV1 + 1} {
		badVersion := userA.crossChainInfo([]byte{0x51})
		badVersion.BtcDepositScriptVersion = version
		err = r.(*rgbx).validateDepositTxContentWithGeneration("h1", userA.deposit(600), btcTx, genFor(badVersion))
		require.Equal(t, ErrUnsupportedBtcDepositScriptVersion, err, "version=%d", version)
	}
}

func Test_rgbx_validateWithdrawTxContent(t *testing.T) {
	r := newRgbx()
	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetStateDB(state)
	setBtcNetNameForTest(t, state, "testnet3")

	destAddr, destScript := newTestnetWitnessAddr(t)
	tssScript := []byte{0x51, 0x20, 0xab, 0xcd}

	err := r.(*rgbx).validateWithdrawTxContent("h1", nil, &wire.MsgTx{})
	require.Equal(t, ErrPendingTxNotExist, err)

	pending := &rtypes.PendingTx{AssetSymbol: "btc", TargetAddress: destAddr, Amount: 50000, FeeRate: 10}
	err = r.(*rgbx).validateWithdrawTxContent("h1", pending, &wire.MsgTx{})
	require.Equal(t, ErrInvalidCrossChainInfo, err)

	require.NoError(t, state.Set(formatCrossChainInfoKey("btc"), types.Encode(&rtypes.CrossChainInfo{
		AssetSymbol: "BTC",
		PkScript:    tssScript,
	})))

	pendingBad := &rtypes.PendingTx{AssetSymbol: "btc", TargetAddress: "not-valid", Amount: 50000}
	err = r.(*rgbx).validateWithdrawTxContent("h1", pendingBad, &wire.MsgTx{})
	require.Equal(t, ErrInvalidWithdrawDestination, err)

	btcTx := &wire.MsgTx{}
	btcTx.TxOut = append(btcTx.TxOut,
		wire.NewTxOut(40000, destScript),
		wire.NewTxOut(10000, []byte{0x76}), // unexpected script
	)
	err = r.(*rgbx).validateWithdrawTxContent("h1", pending, btcTx)
	require.Equal(t, ErrInvalidWithdrawDestinationScript, err)

	// Fee = 50000 - 49460 = 540 = 54 (tx size) * 10 fee rate; within the bound.
	btcTx2 := &wire.MsgTx{}
	btcTx2.TxOut = append(btcTx2.TxOut,
		wire.NewTxOut(49460, destScript),
		wire.NewTxOut(10000, tssScript),
	)
	err = r.(*rgbx).validateWithdrawTxContent("h1", pending, btcTx2)
	require.NoError(t, err)

	btcTx3 := &wire.MsgTx{}
	btcTx3.TxOut = append(btcTx3.TxOut, wire.NewTxOut(0, destScript)) // destAmount 0
	btcTx3.TxOut = append(btcTx3.TxOut, wire.NewTxOut(60000, tssScript))
	err = r.(*rgbx).validateWithdrawTxContent("h1", pending, btcTx3)
	require.Equal(t, ErrInvalidWithdrawAmount, err)

	btcTx4 := &wire.MsgTx{}
	btcTx4.TxOut = append(btcTx4.TxOut, wire.NewTxOut(60000, destScript)) // > pending amount
	btcTx4.TxOut = append(btcTx4.TxOut, wire.NewTxOut(10000, tssScript))
	err = r.(*rgbx).validateWithdrawTxContent("h1", pending, btcTx4)
	require.Equal(t, ErrInvalidWithdrawAmount, err)
}

func Test_rgbx_validateWithdrawTxContent_FeeBound(t *testing.T) {
	r := newRgbx()
	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetStateDB(state)
	setBtcNetNameForTest(t, state, "testnet3")

	destAddr, destScript := newTestnetWitnessAddr(t)
	tssScript := []byte{0x51, 0x20, 0xab, 0xcd}
	require.NoError(t, state.Set(formatCrossChainInfoKey("btc"), types.Encode(&rtypes.CrossChainInfo{
		AssetSymbol: "BTC",
		PkScript:    tssScript,
	})))

	buildTx := func(destAmount int64) *wire.MsgTx {
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 0}, nil, nil))
		opRet, err := txscript.NullDataScript([]byte("commit"))
		require.NoError(t, err)
		tx.AddTxOut(wire.NewTxOut(0, opRet))
		tx.AddTxOut(wire.NewTxOut(destAmount, destScript))
		tx.AddTxOut(wire.NewTxOut(1000, tssScript))
		return tx
	}
	// Size of the tx with the given output value is value-independent.
	baseTx := buildTx(1)
	feeBaseSize := int64(baseTx.SerializeSizeStripped()) + int64(len(baseTx.TxIn))*btcWitnessEstimatePerInput
	if signedSize := int64(baseTx.SerializeSize()); signedSize > feeBaseSize {
		feeBaseSize = signedSize
	}
	const amount int64 = 100000
	bound := func(rate int64) int64 {
		if rate <= 0 {
			rate = 1
		}
		return feeBaseSize*rate + withdrawFeeToleranceSats
	}

	for _, tc := range []struct {
		name    string
		feeRate int64
		dest    int64
		wantErr error
	}{
		{"exact fee passes", 10, amount - feeBaseSize*10, nil},
		{"fee at bound passes", 10, amount - bound(10), nil},
		{"fee over bound rejected", 10, amount - bound(10) - 1, ErrInvalidWithdrawAmount},
		{"dest greater than pending rejected", 10, amount + 1, ErrInvalidWithdrawAmount},
		{"feeRate zero uses floor 1", 0, amount - feeBaseSize, nil},
		{"feeRate zero over bound rejected", 0, amount - bound(0) - 1, ErrInvalidWithdrawAmount},
		{"dest zero rejected", 10, 0, ErrInvalidWithdrawAmount},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := &rtypes.PendingTx{
				AssetSymbol:   "btc",
				TargetAddress: destAddr,
				Amount:        amount,
				FeeRate:       tc.feeRate,
			}
			err := r.(*rgbx).validateWithdrawTxContent("h", pending, buildTx(tc.dest))
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.Equal(t, tc.wantErr, err)
			}
		})
	}
}

func Test_rgbx_validateWithdrawTxContent_BumpFeeRate(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	destAddr, destScript := newTestnetWitnessAddr(t)
	tssScript := []byte{0x51, 0x20, 0xab, 0xcd}
	require.NoError(t, state.Set(formatCrossChainInfoKey("btc"), types.Encode(&rtypes.CrossChainInfo{
		AssetSymbol: "BTC",
		PkScript:    tssScript,
	})))

	buildTx := func(destAmount int64) *wire.MsgTx {
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 0}, nil, nil))
		opRet, err := txscript.NullDataScript([]byte("commit"))
		require.NoError(t, err)
		tx.AddTxOut(wire.NewTxOut(0, opRet))
		tx.AddTxOut(wire.NewTxOut(destAmount, destScript))
		tx.AddTxOut(wire.NewTxOut(1000, tssScript))
		return tx
	}
	baseTx := buildTx(1)
	feeBaseSize := int64(baseTx.SerializeSizeStripped()) + int64(len(baseTx.TxIn))*btcWitnessEstimatePerInput
	if signedSize := int64(baseTx.SerializeSize()); signedSize > feeBaseSize {
		feeBaseSize = signedSize
	}
	const amount int64 = 100000
	burnHash := []byte("bump-burn")
	pending := &rtypes.PendingTx{
		AssetSymbol:   "btc",
		TargetAddress: destAddr,
		Amount:        amount,
		FeeRate:       10,
		TxHash:        burnHash,
	}
	validate := func(dest int64) error {
		return r.validateWithdrawTxContent("h", pending, buildTx(dest))
	}
	writeBump := func(rate int64, hash []byte) {
		t.Helper()
		require.NoError(t, state.Set(formatBumpWithdrawFeeLatestKey(burnHash), types.Encode(&rtypes.BumpWithdrawFeeItem{
			WithdrawalTxHash: hash,
			FeeRate:          rate,
		})))
	}

	// Above the original rate's bound: rejected while no bump record exists.
	overOldBound := amount - feeBaseSize*20
	require.Equal(t, ErrInvalidWithdrawAmount, validate(overOldBound))

	// An accepted bump to 30 raises the effective bound.
	writeBump(30, burnHash)
	require.NoError(t, validate(overOldBound))
	bound30 := feeBaseSize*30 + withdrawFeeToleranceSats
	require.NoError(t, validate(amount-bound30))
	require.Equal(t, ErrInvalidWithdrawAmount, validate(amount-bound30-1))

	// A bump record with a lower rate than the pending rate does not lower the bound.
	writeBump(5, burnHash)
	require.Equal(t, ErrInvalidWithdrawAmount, validate(overOldBound))
	require.Equal(t, ErrInvalidWithdrawAmount, validate(amount-(feeBaseSize*10+withdrawFeeToleranceSats)-1))

	// Corrupt record fails closed.
	require.NoError(t, state.Set(formatBumpWithdrawFeeLatestKey(burnHash), []byte("not-an-item")))
	require.Equal(t, ErrInvalidBumpWithdrawFeeRecord, validate(overOldBound))

	// Record indexed for a different withdrawal fails closed.
	writeBump(30, []byte("other-burn"))
	require.Equal(t, ErrInvalidBumpWithdrawFeeRecord, validate(overOldBound))

	// Record with a non-positive or above-hard-cap rate fails closed.
	writeBump(0, burnHash)
	require.Equal(t, ErrInvalidBumpWithdrawFeeRecord, validate(overOldBound))
	writeBump(maxBtcFeeRate+1, burnHash)
	require.Equal(t, ErrInvalidBumpWithdrawFeeRecord, validate(overOldBound))
}

func Test_rgbx_checkConfirm_ownerOutputMissing(t *testing.T) {
	// Build a certified spending tx whose only output is the OP_RETURN commitment
	// (no opRetIdx+1 output), with a matching pending record and payload.
	setup := func(t *testing.T, symbol string, actionType int32) *e14ConfirmFixture {
		t.Helper()
		f := newE14ConfirmFixture(t, symbol, actionType)
		commitment, err := txscript.NullDataScript(f.txHash)
		require.NoError(t, err)
		tx := &wire.MsgTx{Version: 2}
		tx.TxIn = append(tx.TxIn, wire.NewTxIn(&wire.OutPoint{Hash: *f.prevHash, Index: 0}, nil, nil))
		tx.TxOut = append(tx.TxOut, wire.NewTxOut(0, commitment))
		buf := new(bytes.Buffer)
		require.NoError(t, tx.SerializeNoWitness(buf))
		branch, coinbaseTxData, coinbaseBranch, root := singleTargetBlockFixture(t, tx)
		hdr := setBtcHeaderForTest(t, f.state, &ltypes.BtcHeader{
			Hash: "no-owner-block", Height: e14ProofHeight, MerkleRoot: root,
		})
		f.confirm.BtcTxProof = &rtypes.BtcTxProof{
			TxData:              buf.Bytes(),
			BlockHeight:         e14ProofHeight,
			BlockHash:           hdr.GetHash(),
			TxIndex:             1,
			MerkleProof:         branch,
			CoinbaseTxData:      coinbaseTxData,
			CoinbaseMerkleProof: coinbaseBranch,
		}
		return f
	}

	t.Run("mint", func(t *testing.T) {
		f := setup(t, "noowner", rtypes.TyMintAction)
		f.setPayload(t, &rtypes.MintAsset{Symbol: "noowner", TotalAmount: 1})
		require.Equal(t, ErrConfirmOutputIndexOutOfRange, f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
	})

	t.Run("transfer without change address", func(t *testing.T) {
		addr, _ := util.Genaddress()
		f := setup(t, "noownerxfer", rtypes.TyTransferAction)
		f.fundAsset(t, "noownerxfer", 10)
		f.setPayload(t, &rtypes.TransferAsset{Symbol: "noownerxfer", Amount: 3, FromUtxo: f.pendingUtxo, To: addr})
		require.Equal(t, ErrConfirmOutputIndexOutOfRange, f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
	})

	t.Run("transfer with explicit change address passes", func(t *testing.T) {
		addr, _ := util.Genaddress()
		f := setup(t, "ownerxfer", rtypes.TyTransferAction)
		require.NoError(t, f.state.Set(formatAssetKey("ownerxfer"),
			types.Encode(&rtypes.RgbxAsset{Symbol: formatSymbol("ownerxfer")})))
		f.setPayload(t, &rtypes.TransferAsset{
			Symbol: "ownerxfer", Amount: 3, FromUtxo: f.pendingUtxo, To: addr, ChangeAddr: addr,
		})
		require.NoError(t, f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
	})
}

func newBtcTxProofFixture(t *testing.T) (*rgbx, dbm.DB, *rtypes.BtcTxProof, string) {
	t.Helper()
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	r.SetAPI(api)
	r.SetStateDB(state)
	var btcTx wire.MsgTx
	btcTx.Version = 2
	btcTx.TxOut = append(btcTx.TxOut, wire.NewTxOut(1000, []byte{0x51}))
	buf := new(bytes.Buffer)
	require.NoError(t, btcTx.SerializeNoWitness(buf))
	branch, coinbaseTxData, coinbaseBranch, root := singleTargetBlockFixture(t, &btcTx)
	proof := &rtypes.BtcTxProof{
		TxData:              buf.Bytes(),
		BlockHeight:         100,
		TxIndex:             1,
		MerkleProof:         branch,
		CoinbaseTxData:      coinbaseTxData,
		CoinbaseMerkleProof: coinbaseBranch,
	}
	hdr := setBtcHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash:       "deadbeef",
		Height:     100,
		MerkleRoot: root,
	})
	proof.BlockHash = hdr.GetHash()
	setBtcLastHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash:   "tip",
		Height: 100,
	})
	return r, state, proof, root
}

func Test_rgbx_validateBtcTxProof_emptyAndDecode(t *testing.T) {
	r := newRgbx().(*rgbx)
	_, err := r.validateBtcTxProof("tx1", nil)
	require.Equal(t, ErrInvalidBtcTxProof, err)
	_, err = r.validateBtcTxProof("tx1", &rtypes.BtcTxProof{TxData: []byte{0xff}})
	require.Equal(t, ErrInvalidBtcTxProof, err)
}

func Test_rgbx_validateBtcTxProof_getHeaderError(t *testing.T) {
	r, state, proof, _ := newBtcTxProofFixture(t)
	require.NoError(t, state.Delete(ltypes.BtcHeaderStateKey(100)))
	_, err := r.validateBtcTxProof("tx1", proof)
	require.Equal(t, ErrGetBtcHeader, err)
}

func Test_rgbx_validateBtcTxProof_headerMismatch(t *testing.T) {
	r, state, proof, rootStr := newBtcTxProofFixture(t)
	// Store a compact header whose recorded height (101) differs from the requested key (100):
	// getBtcHeader rejects the height mismatch as not-found -> validate fails closed.
	setBtcHeaderStateForTest(t, state, 100, newTestBtcHeader(t, 101, rootStr, "header-mismatch"))
	_, err := r.getBtcHeader(100)
	require.Equal(t, types.ErrNotFound, err)
	_, err = r.validateBtcTxProof("tx1", proof)
	require.Equal(t, ErrGetBtcHeader, err)
}

func Test_rgbx_validateBtcTxProof_headerHashMismatch(t *testing.T) {
	r, state, proof, rootStr := newBtcTxProofFixture(t)
	// Valid compact header at the same height with a different block hash than the proof.
	setBtcHeaderStateForTest(t, state, 100, newTestBtcHeader(t, 100, rootStr, "header-hash-mismatch"))
	_, err := r.validateBtcTxProof("tx1", proof)
	require.Equal(t, ErrInvalidBtcProofBlock, err)
}

// Test_rgbx_validateBtcTxProof_legacyFullProtoHeaderRejected: a full-proto header left in
// state (the old layout) is not a compact header; DecodeBtcHeaderState fails closed.
func Test_rgbx_validateBtcTxProof_legacyFullProtoHeaderRejected(t *testing.T) {
	r, state, proof, rootStr := newBtcTxProofFixture(t)
	full := newTestBtcHeader(t, 100, rootStr, "legacy")
	require.NoError(t, state.Set(ltypes.BtcHeaderStateKey(100), types.Encode(full)))
	_, err := r.getBtcHeader(100)
	require.ErrorIs(t, err, ltypes.ErrDecodeBtcHeaderState)
	_, err = r.validateBtcTxProof("tx1", proof)
	require.Equal(t, ErrGetBtcHeader, err)
}

func Test_rgbx_validateBtcTxProof_invalidHeaderType(t *testing.T) {
	r, state, proof, _ := newBtcTxProofFixture(t)
	require.NoError(t, state.Set(ltypes.BtcHeaderStateKey(100), []byte("bad-data")))
	_, err := r.validateBtcTxProof("tx1", proof)
	require.Equal(t, ErrGetBtcHeader, err)
}

func Test_rgbx_validateBtcTxProof_merkleBranchMismatch(t *testing.T) {
	r, state, proof, rootStr := newBtcTxProofFixture(t)
	badProof := &rtypes.BtcTxProof{
		TxData:              proof.TxData,
		BlockHeight:         proof.BlockHeight,
		BlockHash:           proof.BlockHash,
		TxIndex:             proof.TxIndex,
		MerkleProof:         [][]byte{bytes.Repeat([]byte{1}, 32)},
		CoinbaseTxData:      proof.CoinbaseTxData,
		CoinbaseMerkleProof: proof.CoinbaseMerkleProof,
	}
	setBtcHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash:       "deadbeef",
		Height:     100,
		MerkleRoot: rootStr,
	})
	_, err := r.validateBtcTxProof("tx1", badProof)
	require.Equal(t, ErrInvalidBtcProofMerkle, err)
}

func Test_rgbx_validateBtcTxProof_success(t *testing.T) {
	r, state, proof, rootStr := newBtcTxProofFixture(t)
	setBtcHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash:       "deadbeef",
		Height:     100,
		MerkleRoot: rootStr,
	})
	tx, err := r.validateBtcTxProof("tx1", proof)
	require.NoError(t, err)
	require.Equal(t, int32(2), tx.Version)
}

// Test_rgbx_validateBtcTxProof_trailingBytesRejected: btcd DeserializeNoWitness
// accepts trailing garbage bytes after a valid tx; those bytes would let a
// raw-byte spendHash diverge from the merkle-certified txid, so they must be
// rejected at decode time.
func Test_rgbx_validateBtcTxProof_trailingBytesRejected(t *testing.T) {
	r, state, proof, rootStr := newBtcTxProofFixture(t)
	setBtcHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash:       "deadbeef",
		Height:     100,
		MerkleRoot: rootStr,
	})

	// clean proof passes
	_, err := r.validateBtcTxProof("tx1", proof)
	require.NoError(t, err)

	// trailing bytes appended -> must be rejected
	dirty := &rtypes.BtcTxProof{
		TxData:      append(append([]byte{}, proof.TxData...), 0xde, 0xad, 0xbe, 0xef),
		BlockHeight: proof.BlockHeight,
		BlockHash:   proof.BlockHash,
		TxIndex:     proof.TxIndex,
		MerkleProof: proof.MerkleProof,
	}
	_, err = r.validateBtcTxProof("tx-dirty", dirty)
	require.Equal(t, ErrInvalidBtcTxProof, err)
}

// Test_rgbx_validateBtcTxProof_twoLeafMerkle covers a real 2-tx block merkle
// branch: both the left-leaf (index 0, branch contains right sibling) and the
// right-leaf (index 1, branch contains left sibling) orderings must verify, and
// a branch/index mismatch must be rejected.
func Test_rgbx_validateBtcTxProof_twoLeafMerkle(t *testing.T) {
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	r.SetAPI(api)
	r.SetStateDB(state)

	mkTx := func(version int32, val int64, script []byte) wire.MsgTx {
		tx := wire.MsgTx{}
		tx.Version = version
		tx.TxOut = append(tx.TxOut, wire.NewTxOut(val, script))
		return tx
	}
	tx0 := mkTx(2, 1000, []byte{0x51})
	tx1 := mkTx(2, 2000, []byte{0x52})

	// Synthetic 3-leaf block [coinbase, tx0, tx1]: tx0 at index 1, tx1 at index 2.
	block := buildBtcBlockFixture(t, &tx0, &tx1)
	branch0 := block.branches[0]
	branch1 := block.branches[1]
	require.Len(t, branch0, 2)
	require.Len(t, branch1, 2)

	hdr := setBtcHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash:       "deadbeef",
		Height:     100,
		MerkleRoot: block.root,
	})
	setBtcLastHeaderForTest(t, state, &ltypes.BtcHeader{Hash: "tip", Height: 100})

	serialize := func(tx wire.MsgTx) []byte {
		buf := new(bytes.Buffer)
		require.NoError(t, tx.SerializeNoWitness(buf))
		return buf.Bytes()
	}

	// Valid proof for tx0 (index 1).
	proof0 := &rtypes.BtcTxProof{TxData: serialize(tx0), BlockHeight: 100, BlockHash: hdr.GetHash(), TxIndex: 1,
		MerkleProof: branch0, CoinbaseTxData: block.coinbaseTxData, CoinbaseMerkleProof: block.coinbaseBranch}
	gotTx, err := r.validateBtcTxProof("tx0", proof0)
	require.NoError(t, err)
	require.Equal(t, int32(2), gotTx.Version)

	// Valid proof for tx1 (index 2).
	proof1 := &rtypes.BtcTxProof{TxData: serialize(tx1), BlockHeight: 100, BlockHash: hdr.GetHash(), TxIndex: 2,
		MerkleProof: branch1, CoinbaseTxData: block.coinbaseTxData, CoinbaseMerkleProof: block.coinbaseBranch}
	gotTx, err = r.validateBtcTxProof("tx1", proof1)
	require.NoError(t, err)
	require.Equal(t, int32(2), gotTx.Version)

	// Negative: tx1 data proven at index 1 (using tx0's branch) must fail.
	badProof := &rtypes.BtcTxProof{TxData: serialize(tx1), BlockHeight: 100, BlockHash: hdr.GetHash(), TxIndex: 1,
		MerkleProof: branch0, CoinbaseTxData: block.coinbaseTxData, CoinbaseMerkleProof: block.coinbaseBranch}
	_, err = r.validateBtcTxProof("bad", badProof)
	require.Equal(t, ErrInvalidBtcProofMerkle, err)

	// Negative: tx0 data proven at index 2 (using tx1's branch) must fail.
	badProof2 := &rtypes.BtcTxProof{TxData: serialize(tx0), BlockHeight: 100, BlockHash: hdr.GetHash(), TxIndex: 2,
		MerkleProof: branch1, CoinbaseTxData: block.coinbaseTxData, CoinbaseMerkleProof: block.coinbaseBranch}
	_, err = r.validateBtcTxProof("bad2", badProof2)
	require.Equal(t, ErrInvalidBtcProofMerkle, err)
}

func Test_rgbx_checkWithdrawConfirm(t *testing.T) {
	r := newRgbx()
	api := &mocks.QueueProtocolAPI{}
	r.SetAPI(api)
	cfg := types.NewChain33Config(types.GetDefaultCfgstring())
	api.On("GetConfig").Return(cfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	// The withdraw-confirm path reads the BTC net name from state; see the fixture setup below.

	confirm := &rtypes.ConfirmTx{TxHash: []byte{1, 2, 3}}
	pending := &rtypes.PendingTx{AssetSymbol: "btc", Amount: 1000}
	destAddr, destPk := newTestnetWitnessAddr(t)
	pending.TargetAddress = destAddr
	tssScript := []byte{0x51, 0x20, 0x11, 0x22}

	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	r.SetStateDB(state)
	setBtcNetNameForTest(t, state, "testnet3")
	require.NoError(t, state.Set(formatCrossChainInfoKey("btc"), types.Encode(&rtypes.CrossChainInfo{
		AssetSymbol: "BTC",
		PkScript:    tssScript,
	})))
	// S2：结算前置状态 —— payload + burn 台账记录 + 已铸造供应量（链上分别由 Exec_Withdraw /
	// Exec_Deposit 写入；本用例直接调 checkWithdrawConfirm，故显式补齐）。
	setTxStatePayloadForTest(t, state, confirm.GetTxHash(),
		&rtypes.WithdrawAsset{AssetSymbol: "btc", Amount: pending.GetAmount()})
	recordBurnForTest(t, r.(*rgbx), state, "btc", pending.GetAmount(), confirm.GetTxHash())
	mintForTest(t, r.(*rgbx), state, "btc", "depositor", pending.GetAmount(), "withdraw-confirm")

	commitData := append([]byte(withdrawCommitmentPrefix), confirm.GetTxHash()...)
	commitScript, err := txscript.NullDataScript(commitData)
	require.NoError(t, err)
	var btcTx wire.MsgTx
	btcTx.Version = 2
	btcTx.TxOut = append(btcTx.TxOut,
		wire.NewTxOut(0, commitScript),
		wire.NewTxOut(500, destPk),
		wire.NewTxOut(500, tssScript),
	)
	buf := new(bytes.Buffer)
	require.NoError(t, btcTx.SerializeNoWitness(buf))
	branch, coinbaseTxData, coinbaseBranch, root := singleTargetBlockFixture(t, &btcTx)
	proof := &rtypes.BtcTxProof{
		TxData:              buf.Bytes(),
		BlockHeight:         1,
		BlockHash:           "dead",
		TxIndex:             1,
		MerkleProof:         branch,
		CoinbaseTxData:      coinbaseTxData,
		CoinbaseMerkleProof: coinbaseBranch,
	}
	confirm.BtcTxProof = proof

	hdr := setBtcHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash:       "dead",
		Height:     1,
		MerkleRoot: root,
	})
	proof.BlockHash = hdr.GetHash()
	// B8：链上最小确认数（tip >= 1 + N - 1）。给足深度；深度规则本身见 btc_confirm_test.go。
	tip := &ltypes.BtcHeader{Hash: "tip", Height: 1 + uint64(defaultMinBtcConfirmations) - 1}
	setBtcLastHeaderForTest(t, state, tip)

	err = r.(*rgbx).checkWithdrawConfirm("a", "b", confirm, pending)
	require.NoError(t, err)

	confirmMismatch := &rtypes.ConfirmTx{TxHash: []byte{9, 9, 9}, BtcTxProof: proof}
	err = r.(*rgbx).checkWithdrawConfirm("a", "b", confirmMismatch, pending)
	require.Equal(t, ErrInvalidBtcProofCommitment, err)

	// B8：承诺（OP_RETURN）是**永久性**判定、深度是**暂时性**判定；深度不足时也必须先报承诺错误，
	// 否则"这份证明永远无效"会被报成"确认不足"，把运维引向等待。tip 仍不低于 proof 高度，
	// 否则会被 getBtcHeader 的 canonical tip 边界先拒掉。
	setBtcLastHeaderForTest(t, state, &ltypes.BtcHeader{Hash: "tip", Height: 1})
	require.Equal(t, ErrInvalidBtcProofCommitment, r.(*rgbx).checkWithdrawConfirm("a", "b", confirmMismatch, pending))

	// 深度不足（tip = proof.Height）时，合法证明同样被拒。
	require.ErrorIs(t, r.(*rgbx).checkWithdrawConfirm("a", "b", confirm, pending), ErrInsufficientBtcConfirmations)
	// 刚好满足（tip == proof.Height + N - 1）→ 通过。
	tip.Height = 1 + uint64(defaultMinBtcConfirmations) - 1
	setBtcLastHeaderForTest(t, state, tip)
	require.NoError(t, r.(*rgbx).checkWithdrawConfirm("a", "b", confirm, pending))
	// 少 1 个确认 → 拒。
	tip.Height = 1 + uint64(defaultMinBtcConfirmations) - 2
	setBtcLastHeaderForTest(t, state, tip)
	require.ErrorIs(t, r.(*rgbx).checkWithdrawConfirm("a", "b", confirm, pending), ErrInsufficientBtcConfirmations)
}

// Test_checkWithdrawConfirm_burnReplayGuard S3：同一笔提现 burn 只能结算一次。
// 走真实 CheckTx 路径——dapp CheckTx 在出块执行阶段被每个节点重跑（chain33 executor/execenv.go Exec → CheckTx），
// 是共识强制点，因此这里的拒绝等价于"该 burn 不可能被放款两次"。
func Test_checkWithdrawConfirm_burnReplayGuard(t *testing.T) {
	r := newRgbx()
	tx := &types.Transaction{}
	tx.Sign(types.SECP256K1, testPriv) // from == testCommitAddr (guardian)

	burnA := []byte("burnA")
	burnB := []byte("burnB")
	// 单交易区块的有效 SPV：header.merkleRoot == btc txid
	btcTx := wire.NewMsgTx(wire.TxVersion)
	btcTx.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_0, 0x14}))
	addWithdrawCommitmentOutput(t, btcTx, burnA)
	addWithdrawCommitmentOutput(t, btcTx, burnB)
	var buf bytes.Buffer
	require.NoError(t, btcTx.SerializeNoWitness(&buf))
	branch, coinbaseTxData, coinbaseBranch, root := singleTargetBlockFixture(t, btcTx)

	dir, state, local := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := mockGuardianAPI(t, state, testCommitAddr)
	hdr := setBtcHeaderForTest(t, state, &ltypes.BtcHeader{Hash: "hash1", Height: 100, MerkleRoot: root})
	r.SetAPI(api)
	r.SetStateDB(state)
	r.SetLocalDB(local)

	// 链上登记该 RGB20 资产（类别决定 checkWithdrawConfirm 走 RGB20 门禁分支）。
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
		rtypes.MaxPrecision, priv.PubKey().SerializeCompressed())

	withdraw := &rtypes.WithdrawAsset{AssetSymbol: rtypes.RGB20USDTSymbol, Amount: 100}
	for i, burn := range [][]byte{burnA, burnB} {
		setTxStateForTest(t, state, burn, withdraw, &rtypes.PendingTx{
			ActionType:    rtypes.TyWithdrawAsset,
			TxBlockHeight: 3,
			TxIndex:       int64(i),
			TxHash:        burn,
			AssetSymbol:   rtypes.RGB20USDTSymbol,
		})
		// S2：两笔 burn 的锁定时台账记录（链上由 Exec_Withdraw 登记）+ 已铸造供应量
		recordBurnForTest(t, r.(*rgbx), state, rtypes.RGB20USDTSymbol, withdraw.GetAmount(), burn)
	}
	mintForTest(t, r.(*rgbx), state, rtypes.RGB20USDTSymbol, "depositor", 200, "burn-replay")

	action := &rtypes.RgbxAction{}
	action.Ty = rtypes.TyConfirmAction
	value := &rtypes.RgbxAction_Confirm{}
	action.Value = value
	confirmOf := func(burn []byte, idx int) *rtypes.ConfirmTx {
		c := &rtypes.ConfirmTx{
			ActionType:      rtypes.TyWithdrawAsset,
			TxBlockHeight:   3,
			TxIndex:         int64(idx),
			TxHash:          burn,
			ConsignmentHash: bytes.Repeat([]byte{0xcd}, rtypes.ConsignmentHashLen),
			BtcTxProof: &rtypes.BtcTxProof{
				TxData:              buf.Bytes(),
				BlockHeight:         100,
				BlockHash:           hdr.GetHash(),
				TxIndex:             1,
				MerkleProof:         branch,
				CoinbaseTxData:      coinbaseTxData,
				CoinbaseMerkleProof: coinbaseBranch,
			},
		}
		c.ThresholdSig = signWithdrawConfirmProof(t, priv, c)
		return c
	}

	// 1) 首次确认通过（等价于升级时链上已存在的历史 pending：无 consumed 标记不构成误判）
	value.Confirm = confirmOf(burnA, 0)
	tx.Payload = types.Encode(action)
	require.NoError(t, r.CheckTx(tx, 0))

	// 2) 结算登记后，同一 burn 再次确认 → 明确错误码拒绝
	require.NoError(t, state.Set(formatWithdrawFinalKey(burnA), withdrawFinalSettled))
	tx.Payload = types.Encode(action)
	require.Equal(t, ErrWithdrawAlreadyConfirmed, r.CheckTx(tx, 0))

	// 3) 不同 burn 互不影响
	value.Confirm = confirmOf(burnB, 1)
	tx.Payload = types.Encode(action)
	require.NoError(t, r.CheckTx(tx, 0))
}

func Test_rgbx_decodeBtcAddressScript_empty(t *testing.T) {
	r := newRgbx()
	_, err := r.(*rgbx).decodeBtcAddressScript("")
	require.Equal(t, types.ErrInvalidAddress, err)
}

func Test_rgbx_getBtcNetName_state(t *testing.T) {
	r := newRgbx()
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	r.SetAPI(api)
	r.(*rgbx).SetStateDB(state)

	// Missing consensus state fails closed.
	_, err := r.(*rgbx).getBtcNetName()
	require.ErrorIs(t, err, ErrBtcNetNameNotPinned)

	// Corrupt state fails closed.
	require.NoError(t, state.Set(formatBtcNetNameKey(), []byte("not-a-reply-string")))
	_, err = r.(*rgbx).getBtcNetName()
	require.ErrorIs(t, err, ErrBtcNetNameNotPinned)

	// Seeded state is returned without any query.
	setBtcNetNameForTest(t, state, "testnet3")
	name, err := r.(*rgbx).getBtcNetName()
	require.NoError(t, err)
	require.Equal(t, "testnet3", name)
}

// Test_checkWithdrawConfirm_rgb20RequiresBurnCommitment covers F2: an RGB20 Confirm must prove
// the BTC transaction is this burn's payout by carrying `rgbx:withdraw:<burn>`; an unrelated
// BTC transaction (committed to another burn) must be rejected.
func Test_checkWithdrawConfirm_rgb20RequiresBurnCommitment(t *testing.T) {
	r := newRgbx()
	dir, state, local := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })

	burn := []byte("rgb20-burn-f2")
	payTx := wire.NewMsgTx(wire.TxVersion)
	payTx.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_0, 0x14}))
	addWithdrawCommitmentOutput(t, payTx, []byte("another-burn"))
	var raw bytes.Buffer
	require.NoError(t, payTx.SerializeNoWitness(&raw))
	branch, coinbaseTxData, coinbaseBranch, root := singleTargetBlockFixture(t, payTx)

	api := mockGuardianAPI(t, state, testCommitAddr)
	hdr := setBtcHeaderForTest(t, state, &ltypes.BtcHeader{Hash: "hash1", Height: 100, MerkleRoot: root})
	r.SetAPI(api)
	r.SetStateDB(state)
	r.SetLocalDB(local)

	setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
		rtypes.MaxPrecision, newP2WSHDepositFixture(t, frozenVectorA).tssPub)
	withdraw := &rtypes.WithdrawAsset{AssetSymbol: rtypes.RGB20USDTSymbol, Amount: 100}
	setTxStatePayloadForTest(t, state, burn, withdraw)
	recordBurnForTest(t, r.(*rgbx), state, rtypes.RGB20USDTSymbol, withdraw.GetAmount(), burn)
	mintForTest(t, r.(*rgbx), state, rtypes.RGB20USDTSymbol, "depositor", withdraw.GetAmount(), "f2")

	pending := &rtypes.PendingTx{AssetSymbol: rtypes.RGB20USDTSymbol, Amount: withdraw.GetAmount()}
	confirm := &rtypes.ConfirmTx{
		ActionType: rtypes.TyWithdrawAsset,
		TxHash:     burn,
		BtcTxProof: &rtypes.BtcTxProof{
			TxData:              raw.Bytes(),
			BlockHeight:         100,
			BlockHash:           hdr.GetHash(),
			TxIndex:             1,
			MerkleProof:         branch,
			CoinbaseTxData:      coinbaseTxData,
			CoinbaseMerkleProof: coinbaseBranch,
		},
	}
	err := r.(*rgbx).checkWithdrawConfirm("tx", "confirm", confirm, pending)
	require.Equal(t, ErrInvalidBtcProofCommitment, err)
}
