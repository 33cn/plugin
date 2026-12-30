package executor

import (
	"bytes"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

// doubleViewPayload builds payload bytes that decode as both MintAsset and TransferAsset:
// field 1 (TransferAsset.Symbol) and field 4 (MintAsset.Symbol / TransferAsset.To) both carry
// bytes; proto keeps fields with a mismatched wire type as unknown, so neither decode fails.
func doubleViewPayload(transferSymbol, toOrMintSymbol, fromUtxo string, amount int64) []byte {
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendString(b, transferSymbol)
	b = protowire.AppendTag(b, 2, protowire.VarintType)
	b = protowire.AppendVarint(b, uint64(amount))
	b = protowire.AppendTag(b, 3, protowire.BytesType)
	b = protowire.AppendString(b, fromUtxo)
	b = protowire.AppendTag(b, 4, protowire.BytesType)
	b = protowire.AppendString(b, toOrMintSymbol)
	return b
}

// TestConfirmActionTypeMismatchRejected pins A2: Confirm.ActionType must be a legal action
// type and must equal the ActionType recorded on the pending tx. Deleting either check turns
// one of the subtests red.
func TestConfirmActionTypeMismatchRejected(t *testing.T) {
	t.Run("transfer confirm against pending mint", func(t *testing.T) {
		f := newE14ConfirmFixture(t, "victim", rtypes.TyMintAction)
		payload := doubleViewPayload("victim", "atkasset", f.pendingUtxo, 3)
		var mint rtypes.MintAsset
		require.NoError(t, types.Decode(payload, &mint))
		require.Equal(t, "atkasset", mint.Symbol, "payload must decode as a mint")
		var transfer rtypes.TransferAsset
		require.NoError(t, types.Decode(payload, &transfer))
		require.Equal(t, "victim", transfer.Symbol, "payload must decode as a transfer")
		require.Equal(t, int64(3), transfer.Amount)
		require.Equal(t, f.pendingUtxo, transfer.FromUtxo)
		require.Equal(t, "atkasset", transfer.To)

		f.setRawPayload(t, payload)
		f.confirm.ActionType = rtypes.TyTransferAction
		require.ErrorIs(t, f.r.checkConfirm(testCommitAddr, "txH", f.confirm),
			ErrConfirmActionTypeMismatch)
	})

	t.Run("mint confirm against pending transfer", func(t *testing.T) {
		f := newE14ConfirmFixture(t, "victimxfer", rtypes.TyTransferAction)
		payload := doubleViewPayload("victimxfer", "atkasset", f.pendingUtxo, 3)
		f.setRawPayload(t, payload)
		f.confirm.ActionType = rtypes.TyMintAction
		require.ErrorIs(t, f.r.checkConfirm(testCommitAddr, "txH", f.confirm),
			ErrConfirmActionTypeMismatch)
	})

	t.Run("stale localdb tombstone does not affect check", func(t *testing.T) {
		for _, tombstoneAction := range []int32{0, rtypes.TyDepositAsset, rtypes.TyConfirmAction} {
			f := newE14ConfirmFixture(t, "legalmint3", rtypes.TyMintAction)
			f.setPayload(t, &rtypes.MintAsset{Symbol: "legalmint3", TotalAmount: 7})
			require.NoError(t, f.local.Set(formatPendingTxKey(0, 0), types.Encode(&rtypes.PendingTx{
				ActionType: tombstoneAction,
				Confirmed:  true,
			})))
			require.NoErrorf(t, f.r.checkConfirm(testCommitAddr, "txH", f.confirm),
				"stale localdb tombstone actionType=%d must be ignored", tombstoneAction)
		}
	})

	t.Run("illegal confirm action types", func(t *testing.T) {
		f := newE14ConfirmFixture(t, "legalmint2", rtypes.TyMintAction)
		f.setPayload(t, &rtypes.MintAsset{Symbol: "legalmint2", TotalAmount: 7})
		for _, ty := range []int32{0, rtypes.TyDepositAsset, rtypes.TyConfirmAction, rtypes.TyUnlockAsset, 999} {
			confirm := &rtypes.ConfirmTx{
				ActionType:    ty,
				TxBlockHeight: f.confirm.TxBlockHeight,
				TxIndex:       f.confirm.TxIndex,
				TxHash:        f.confirm.TxHash,
				UtxoProof:     f.confirm.UtxoProof,
				BtcTxProof:    f.confirm.BtcTxProof,
			}
			require.ErrorIsf(t, f.r.checkConfirm(testCommitAddr, "txH", confirm),
				ErrInvalidConfirmActionType, "actionType=%d", ty)
		}
	})
}

// TestConfirmLegalActionTypesStillSettle verifies that the action-type binding does not break
// the three legal confirm paths: mint, transfer, withdraw.
func TestConfirmLegalActionTypesStillSettle(t *testing.T) {
	t.Run("mint confirm", func(t *testing.T) {
		const symbol = "legalmint"
		f := newE14ConfirmFixture(t, symbol, rtypes.TyMintAction)
		f.setPayload(t, &rtypes.MintAsset{Symbol: symbol, TotalAmount: 7})
		require.NoError(t, f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
		receipt := testExec(t, f.r, rtypes.NameConfirmAction, f.confirm, nil, 0)
		require.NotNil(t, receipt)
		applyStateKV(t, f.state, receipt.KV)
		acc, err := f.r.newAccount(symbol)
		require.NoError(t, err)
		require.Equal(t, int64(7), acc.LoadAccount(f.ownerUtxo).Balance)
	})

	t.Run("transfer confirm", func(t *testing.T) {
		const symbol = "legalxfer"
		addr, _ := util.Genaddress()
		f := newE14ConfirmFixture(t, symbol, rtypes.TyTransferAction)
		f.setPayload(t, &rtypes.TransferAsset{
			Symbol: symbol, Amount: 3, FromUtxo: f.pendingUtxo, To: addr,
		})
		f.fundAsset(t, symbol, 10)
		require.NoError(t, f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
		receipt := testExec(t, f.r, rtypes.NameConfirmAction, f.confirm, nil, 0)
		require.NotNil(t, receipt)
		applyStateKV(t, f.state, receipt.KV)
		acc, err := f.r.newAccount(symbol)
		require.NoError(t, err)
		require.Equal(t, int64(3), acc.LoadAccount(addr).Balance)
	})

	t.Run("withdraw confirm", func(t *testing.T) {
		r := newRgbx().(*rgbx)
		tx := &types.Transaction{}
		tx.Sign(types.SECP256K1, testPriv)
		burnTxHash := []byte("legal-withdraw-burn")
		btcTx := wire.NewMsgTx(wire.TxVersion)
		btcTx.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_0, 0x14}))
		addWithdrawCommitmentOutput(t, btcTx, burnTxHash)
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

		withdraw := &rtypes.WithdrawAsset{AssetSymbol: rtypes.RGB20USDTSymbol, Amount: 100}
		priv, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
			rtypes.MaxPrecision, priv.PubKey().SerializeCompressed())
		pending := &rtypes.PendingTx{
			ActionType:    rtypes.TyWithdrawAsset,
			TxBlockHeight: 3,
			TxIndex:       0,
			TxHash:        burnTxHash,
			AssetSymbol:   rtypes.RGB20USDTSymbol,
		}
		// Leave LocalDB empty on purpose: the consensus pending record in stateDB must suffice.
		setTxStateForTest(t, state, burnTxHash, withdraw, pending)
		recordBurnForTest(t, r, state, rtypes.RGB20USDTSymbol, withdraw.GetAmount(), burnTxHash)
		mintForTest(t, r, state, rtypes.RGB20USDTSymbol, "depositor", withdraw.GetAmount(), "legal")

		confirm := &rtypes.ConfirmTx{
			ActionType:      rtypes.TyWithdrawAsset,
			TxBlockHeight:   3,
			TxIndex:         0,
			TxHash:          burnTxHash,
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
		confirm.ThresholdSig = signWithdrawConfirmProof(t, priv, confirm)
		action := &rtypes.RgbxAction{Ty: rtypes.TyConfirmAction, Value: &rtypes.RgbxAction_Confirm{
			Confirm: confirm,
		}}
		tx.Payload = types.Encode(action)
		require.NoError(t, r.CheckTx(tx, 0))
	})
}

// TestMintAssetRejectsDuplicateAsset covers the defense-in-depth duplicate-asset check in
// mintAsset (A2): a confirm must not recreate an asset record that already exists.
func TestMintAssetRejectsDuplicateAsset(t *testing.T) {
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	defer util.CloseTestDB(dir, state)
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	r.SetAPI(api)
	r.SetStateDB(state)

	confirmHash := []byte("dup-mint-tx")
	require.NoError(t, state.Set(formatAssetKey("dup"), types.Encode(&rtypes.RgbxAsset{Symbol: "DUP"})))
	setTxStatePayloadForTest(t, state, confirmHash, &rtypes.MintAsset{Symbol: "dup", TotalAmount: 1})

	_, err := r.mintAsset(&rtypes.ConfirmTx{
		TxHash:    confirmHash,
		UtxoProof: &rtypes.UtxoSpendingProof{},
	}, "txH", "cH", "spendHash")
	require.ErrorIs(t, err, ErrDuplicateAssetSymbol)
}
