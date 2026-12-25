package executor

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/common/merkle"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	paratypes "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type rotationFixture struct {
	r        *rgbx
	state    db.DB
	api      *mocks.QueueProtocolAPI
	addrA    string
	privA    crypto.PrivKey
	addrB    string
	privB    crypto.PrivKey
	addrC    string
	privC    crypto.PrivKey
	guards   string
	basePk   []byte
	applyKey string
}

func newRotationFixture(t *testing.T) *rotationFixture {
	t.Helper()
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	f := &rotationFixture{r: r, state: state, api: api}
	f.addrA, f.privA = util.Genaddress()
	f.addrB, f.privB = util.Genaddress()
	f.addrC, f.privC = util.Genaddress()
	f.guards = f.addrA + "," + f.addrB
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).
		Return(&types.ReplyString{Data: "testnet3"}, nil)
	api.On("Query", paratypes.ParaX, "GetNodeGroupStatus", mock.Anything).Return(
		&paratypes.ParaNodeGroupStatus{TargetAddrs: f.guards}, nil)
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, rtypes.BTCSymbol, rtypes.CrossChainAssetBtc,
		rtypes.BTCChainPrecision, newP2WSHDepositFixture(t, frozenVectorA).tssPub)
	f.basePk = newP2WSHDepositFixture(t, frozenVectorA).tssPub
	r.SetEnv(100, 0, 0)
	return f
}

func (f *rotationFixture) applyPayload(t *testing.T, generation uint64, activation int64) (*rtypes.ThresholdRotationApply, []byte, []byte) {
	t.Helper()
	addr, pk, pub := newTestnetWitnessAddrAndPub(t)
	return &rtypes.ThresholdRotationApply{
		AssetSymbol:      rtypes.BTCSymbol,
		Generation:       generation,
		TssAddress:       addr,
		PkScript:         pk,
		Pubkey:           pub,
		ActivationHeight: activation,
	}, pk, pub
}

func (f *rotationFixture) submitApply(t *testing.T, apply *rtypes.ThresholdRotationApply, addr string, priv crypto.PrivKey, payload string) (*types.Receipt, error) {
	t.Helper()
	tx := &types.Transaction{Payload: []byte(payload)}
	tx.Sign(types.SECP256K1, priv)
	if err := f.r.checkThresholdRotationApply(hex.EncodeToString(tx.Hash()), addr, apply); err != nil {
		return nil, err
	}
	return f.r.Exec_ThresholdRotationApply(apply, tx, 0)
}

func (f *rotationFixture) rotate(t *testing.T, activation int64) *rtypes.ThresholdRotationApply {
	t.Helper()
	apply, _, _ := f.applyPayload(t, 1, activation)
	recA, err := f.submitApply(t, apply, f.addrA, f.privA, "rot-a")
	require.NoError(t, err)
	applyStateKV(t, f.state, recA.KV)
	require.Len(t, recA.KV, 1, "first guardian confirmation only records the confirmation")
	recB, err := f.submitApply(t, apply, f.addrB, f.privB, "rot-b")
	require.NoError(t, err)
	require.Len(t, recB.KV, 3, "second guardian completes the quorum, stores the pending apply and indexes it")
	applyStateKV(t, f.state, recB.KV)
	f.applyKey = thresholdRotationApplyID(apply)
	approveTx := &types.Transaction{Payload: []byte("approve")}
	approveTx.Sign(types.SECP256K1, f.privC)
	rec, err := f.r.Exec_ThresholdRotationApprove(&rtypes.ThresholdRotationApprove{
		ApplyId: f.applyKey, AutonomyItemId: "item-1",
	}, approveTx, 0)
	require.NoError(t, err)
	applyStateKV(t, f.state, rec.KV)
	return apply
}

func Test_selectGenerationAt_activationBoundaries(t *testing.T) {
	raw := &rtypes.CrossChainInfo{
		AssetSymbol:      "BTC",
		ActivationHeight: 0,
		Generations: []*rtypes.CrossChainGeneration{
			{Generation: 1, ActivationHeight: 100},
			{Generation: 2, ActivationHeight: 200},
		},
	}
	for _, tc := range []struct {
		height int64
		want   uint64
	}{{0, 0}, {99, 0}, {100, 1}, {199, 1}, {200, 2}, {999, 2}} {
		gen, err := selectGenerationAt(raw, tc.height)
		require.NoError(t, err)
		require.Equal(t, tc.want, gen.GetGeneration(), "height=%d", tc.height)
	}
	// retirement starts generationTransitionBlocks after the successor activates
	require.Equal(t, int64(100+generationTransitionBlocks), retireHeight(raw, 0))
	require.Equal(t, int64(200+generationTransitionBlocks), retireHeight(raw, 1))
	require.Equal(t, int64(0), retireHeight(raw, 2))
	require.True(t, isGenerationRetired(raw, 0, 100+generationTransitionBlocks))
	require.False(t, isGenerationRetired(raw, 0, 100+generationTransitionBlocks-1))
}

func Test_ThresholdRotation_GovernanceValidationAndActivation(t *testing.T) {
	f := newRotationFixture(t)
	activation := int64(100 + thresholdRotationTimelockBlocks + 10)

	// Non-guardian committer is rejected by CheckTx.
	apply, _, _ := f.applyPayload(t, 1, activation)
	txNonGuardian := &types.Transaction{Payload: []byte("non-guardian")}
	txNonGuardian.Sign(types.SECP256K1, f.privC)
	require.Equal(t, ErrInvalidGuardianCommitter,
		f.r.checkThresholdRotationApply(hex.EncodeToString(txNonGuardian.Hash()), f.addrC, apply))

	// Skipping a generation / reusing an existing key / activation inside timelock are rejected.
	skip, _, _ := f.applyPayload(t, 2, activation)
	require.Equal(t, ErrThresholdRotationInvalidGeneration,
		f.r.checkThresholdRotationApply("tx", f.addrA, skip))
	early, _, _ := f.applyPayload(t, 1, 100+thresholdRotationTimelockBlocks-1)
	require.Equal(t, ErrThresholdRotationInvalidActivation,
		f.r.checkThresholdRotationApply("tx", f.addrA, early))
	// The timelock boundary is inclusive: activationHeight == height + timelock is accepted.
	exactBoundary, _, _ := f.applyPayload(t, 1, 100+thresholdRotationTimelockBlocks)
	require.NoError(t, f.r.checkThresholdRotationApply("tx", f.addrA, exactBoundary))

	// A single guardian cannot approve before quorum: the pending record does not exist yet.
	recA, err := f.submitApply(t, apply, f.addrA, f.privA, "a")
	require.NoError(t, err)
	applyStateKV(t, f.state, recA.KV)
	approveTx := &types.Transaction{Payload: []byte("approve")}
	approveTx.Sign(types.SECP256K1, f.privC)
	require.Equal(t, ErrThresholdRotationApplyNotExist,
		f.r.checkThresholdRotationApprove("tx", &rtypes.ThresholdRotationApprove{
			ApplyId: thresholdRotationApplyID(apply), AutonomyItemId: "item-1",
		}))
	_, err = f.r.Exec_ThresholdRotationApprove(&rtypes.ThresholdRotationApprove{
		ApplyId: thresholdRotationApplyID(apply), AutonomyItemId: "item-1",
	}, approveTx, 0)
	require.Equal(t, ErrThresholdRotationApplyNotExist, err)

	// Duplicate submission from the same guardian is idempotent (no KV).
	recADup, err := f.r.Exec_ThresholdRotationApply(apply, signedTxBy(t, f.privA, "a2"), 0)
	require.NoError(t, err)
	require.Empty(t, recADup.KV)

	// Second guardian completes the quorum and creates the pending record.
	recB, err := f.submitApply(t, apply, f.addrB, f.privB, "b")
	require.NoError(t, err)
	require.Empty(t, recB.Logs, "a pending apply must not emit the activation log")
	applyStateKV(t, f.state, recB.KV)
	require.NoError(t, f.r.checkThresholdRotationApprove("tx", &rtypes.ThresholdRotationApprove{
		ApplyId: thresholdRotationApplyID(apply), AutonomyItemId: "item-1",
	}))
	// Still the base generation until approval.
	raw, err := f.r.readCrossChainInfoRaw(rtypes.BTCSymbol)
	require.NoError(t, err)
	require.Empty(t, raw.GetGenerations())

	// Autonomy refusal keeps the rotation pending.
	rejectAPI := &mocks.QueueProtocolAPI{}
	rejectAPI.On("GetConfig").Return(bridgeConfigTestChainCfg())
	rejectAPI.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).
		Return(&types.ReplyString{Data: "testnet3"}, nil)
	rejectAPI.On("Query", paratypes.ParaX, "GetNodeGroupStatus", mock.Anything).Return(
		&paratypes.ParaNodeGroupStatus{TargetAddrs: f.guards}, nil)
	rejectAPI.On("QueryChain", mock.Anything).Return(nil, errors.New("not approved"))
	savedAPI := f.r.GetAPI()
	f.r.SetAPI(rejectAPI)
	_, err = f.r.Exec_ThresholdRotationApprove(&rtypes.ThresholdRotationApprove{
		ApplyId: thresholdRotationApplyID(apply), AutonomyItemId: "item-1",
	}, approveTx, 0)
	require.Error(t, err)
	f.r.SetAPI(savedAPI)

	// Approval appends generation 1.
	recApprove, err := f.r.Exec_ThresholdRotationApprove(&rtypes.ThresholdRotationApprove{
		ApplyId: thresholdRotationApplyID(apply), AutonomyItemId: "item-1",
	}, approveTx, 0)
	require.NoError(t, err)
	require.Len(t, recApprove.Logs, 1)
	require.Equal(t, int32(rtypes.TyThresholdRotationLog), recApprove.Logs[0].GetTy())
	applyStateKV(t, f.state, recApprove.KV)

	// Re-approval is rejected (not pending); generation 1 cannot be overwritten by a new apply.
	require.Equal(t, ErrThresholdRotationNotPending,
		f.r.checkThresholdRotationApprove("tx", &rtypes.ThresholdRotationApprove{
			ApplyId: thresholdRotationApplyID(apply), AutonomyItemId: "item-1",
		}))
	overwrite, _, _ := f.applyPayload(t, 1, activation+100)
	require.Equal(t, ErrThresholdRotationInvalidGeneration,
		f.r.checkThresholdRotationApply("tx", f.addrA, overwrite))
	next, _, _ := f.applyPayload(t, 2, activation+100)
	require.NoError(t, f.r.checkThresholdRotationApply("tx", f.addrA, next))
	// Next generation must activate strictly after the previous one and cannot reuse key material.
	backwards, _, _ := f.applyPayload(t, 2, activation)
	require.Equal(t, ErrThresholdRotationInvalidActivation,
		f.r.checkThresholdRotationApply("tx", f.addrA, backwards))
	reuse := &rtypes.ThresholdRotationApply{
		AssetSymbol:      rtypes.BTCSymbol,
		Generation:       2,
		TssAddress:       apply.GetTssAddress(),
		PkScript:         apply.GetPkScript(),
		Pubkey:           apply.GetPubkey(),
		ActivationHeight: activation + 100,
	}
	require.Equal(t, ErrThresholdRotationKeyReuse,
		f.r.checkThresholdRotationApply("tx", f.addrA, reuse))

	// Selection boundary: before activation the effective generation is still 0, at activation it is 1.
	f.r.SetEnv(activation-1, 0, 0)
	eff, err := f.r.Query_GetCrossChainInfo(&types.ReqString{Data: rtypes.BTCSymbol})
	require.NoError(t, err)
	require.Equal(t, uint64(0), eff.(*rtypes.CrossChainInfo).GetGeneration())
	f.r.SetEnv(activation, 0, 0)
	eff, err = f.r.Query_GetCrossChainInfo(&types.ReqString{Data: rtypes.BTCSymbol})
	require.NoError(t, err)
	require.Equal(t, uint64(1), eff.(*rtypes.CrossChainInfo).GetGeneration())
	require.Equal(t, activation, eff.(*rtypes.CrossChainInfo).GetActivationHeight())
	require.Equal(t, apply.GetPubkey(), eff.(*rtypes.CrossChainInfo).GetPubkey())

	list, err := f.r.Query_GetCrossChainGenerations(&rtypes.ReqCrossChainGenerations{AssetSymbol: rtypes.BTCSymbol})
	require.NoError(t, err)
	gens := list.(*rtypes.CrossChainGenerations)
	require.Equal(t, uint64(1), gens.GetCurrentGeneration())
	require.Len(t, gens.GetItems(), 2)
	require.Equal(t, "active", gens.GetItems()[0].GetStatus())
	require.Equal(t, "active", gens.GetItems()[1].GetStatus())
	// Before activation the new generation is reported pending.
	f.r.SetEnv(activation-1, 0, 0)
	one, err := f.r.Query_GetCrossChainGeneration(&rtypes.ReqCrossChainGeneration{
		AssetSymbol: rtypes.BTCSymbol, Generation: 1,
	})
	require.NoError(t, err)
	require.Equal(t, "pending", one.(*rtypes.CrossChainGenerationInfo).GetStatus())
}

func signedTxBy(t *testing.T, priv crypto.PrivKey, payload string) *types.Transaction {
	t.Helper()
	tx := &types.Transaction{Payload: []byte(payload)}
	tx.Sign(types.SECP256K1, priv)
	return tx
}

func Test_DepositScript_GenerationRotation_OldAddressClaimAndRetire(t *testing.T) {
	f := newRotationFixture(t)
	// register a user in generation 0 at height 10
	f.r.SetEnv(10, 0, 0)
	userAddr, userPriv := util.Genaddress()
	userTx := signedTxBy(t, userPriv, "register-gen0")
	rec0, err := f.r.Exec_RegisterDepositScript(&rtypes.RegisterDepositScript{}, userTx, 0)
	require.NoError(t, err)
	applyStateKV(t, f.state, rec0.KV)
	item0 := &rtypes.DepositScriptItem{}
	require.NoError(t, types.Decode(rec0.GetLogs()[0].GetLog(), item0))
	require.Equal(t, uint64(0), item0.GetGeneration())

	// rotate to generation 1 (activation clears timelock from height 100)
	f.r.SetEnv(100, 0, 0)
	activation := int64(100 + thresholdRotationTimelockBlocks + 10)
	apply := f.rotate(t, activation)
	retire0 := activation + generationTransitionBlocks

	// at activation the user re-registers and gets a new generation-1 address
	f.r.SetEnv(activation, 0, 0)
	rec1, err := f.r.Exec_RegisterDepositScript(&rtypes.RegisterDepositScript{}, signedTxBy(t, userPriv, "register-gen1"), 0)
	require.NoError(t, err)
	applyStateKV(t, f.state, rec1.KV)
	item1 := &rtypes.DepositScriptItem{}
	require.NoError(t, types.Decode(rec1.GetLogs()[0].GetLog(), item1))
	require.Equal(t, uint64(1), item1.GetGeneration())
	expectPk1, err := rtypes.DeriveDepositPkScript(userAddr, apply.GetPubkey())
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(expectPk1), item1.GetPkScript())
	require.NotEqual(t, item0.GetAddress(), item1.GetAddress())

	// query by generation returns both the archived old item and the new head item
	old, err := f.r.Query_GetDepositAddressByGeneration(&rtypes.ReqDepositAddressGeneration{
		UserID: userAddr, Generation: 0,
	})
	require.NoError(t, err)
	require.Equal(t, item0.GetAddress(), old.GetAddress())
	head, err := f.r.Query_GetDepositAddress(&types.ReqString{Data: userAddr})
	require.NoError(t, err)
	require.Equal(t, uint64(1), head.GetGeneration())

	// old-generation address deposit is still recognised inside the transition window
	f.r.SetEnv(retire0-1, 0, 0)
	depOld := &rtypes.DepositAsset{AssetSymbol: "btc", DepositAddress: userAddr, Amount: 600}
	pkOld, err := hex.DecodeString(item0.GetPkScript())
	require.NoError(t, err)
	btcTxOld := buildBtcTxWithOutputs(pkOld, 600)
	gens, err := f.r.resolveRegisteredDepositGenerations("tx-old", depOld)
	require.NoError(t, err)
	require.Len(t, gens, 2)
	gen, err := f.r.selectDepositGenerationForPayment("tx-old", depOld, gens, btcTxOld)
	require.NoError(t, err)
	require.Equal(t, uint64(0), gen.GetGeneration())

	// the old P2WSH script is validated with the old generation key even after rotation
	require.NoError(t, f.r.validateDepositTxContentWithGeneration("tx-old", depOld, btcTxOld, gen))

	// after retireHeight the old generation fails closed
	f.r.SetEnv(retire0, 0, 0)
	_, err = f.r.selectDepositGenerationForPayment("tx-old-retired", depOld, gens, btcTxOld)
	require.Equal(t, ErrDepositGenerationRetired, err)

	// new-generation registration remains claimable after the old one retires
	depNew := &rtypes.DepositAsset{AssetSymbol: "btc", DepositAddress: userAddr, Amount: 600}
	pkNew, err := hex.DecodeString(item1.GetPkScript())
	require.NoError(t, err)
	btcTxNew := buildBtcTxWithOutputs(pkNew, 600)
	gensNew, err := f.r.resolveRegisteredDepositGenerations("tx-new", depNew)
	require.NoError(t, err)
	genNew, err := f.r.selectDepositGenerationForPayment("tx-new", depNew, gensNew, btcTxNew)
	require.NoError(t, err)
	require.Equal(t, uint64(1), genNew.GetGeneration())

	// Same BTC tx paying the same user's old-generation and new-generation scripts:
	// attribution is by (script, output amount), never by "first candidate".
	f.r.SetEnv(activation, 0, 0)
	txBoth := &wire.MsgTx{}
	txBoth.TxOut = append(txBoth.TxOut,
		wire.NewTxOut(600, pkOld),
		wire.NewTxOut(700, pkNew),
	)
	dep600 := &rtypes.DepositAsset{AssetSymbol: "btc", DepositAddress: userAddr, Amount: 600}
	dep700 := &rtypes.DepositAsset{AssetSymbol: "btc", DepositAddress: userAddr, Amount: 700}
	gen, err = f.r.selectDepositGenerationForPayment("tx-both-600", dep600, gens, txBoth)
	require.NoError(t, err)
	require.Equal(t, uint64(0), gen.GetGeneration())
	gen, err = f.r.selectDepositGenerationForPayment("tx-both-700", dep700, gens, txBoth)
	require.NoError(t, err)
	require.Equal(t, uint64(1), gen.GetGeneration())

	// Equal amounts paid to both scripts cannot be attributed: reject, don't pick the first.
	txEqual := &wire.MsgTx{}
	txEqual.TxOut = append(txEqual.TxOut,
		wire.NewTxOut(600, pkOld),
		wire.NewTxOut(600, pkNew),
	)
	_, err = f.r.selectDepositGenerationForPayment("tx-equal", dep600, gens, txEqual)
	require.Equal(t, ErrDepositGenerationAmbiguous, err)

	// Paid to a candidate generation but with a different amount: amount mismatch.
	depWrong := &rtypes.DepositAsset{AssetSymbol: "btc", DepositAddress: userAddr, Amount: 650}
	_, err = f.r.selectDepositGenerationForPayment("tx-wrong-amount", depWrong, gens, txBoth)
	require.Equal(t, ErrInvalidDepositAmount, err)

	// No output pays any registered generation script.
	txNone := buildBtcTxWithOutputs([]byte{0x51}, 600)
	_, err = f.r.selectDepositGenerationForPayment("tx-none", dep600, gens, txNone)
	require.Equal(t, ErrInvalidDepositScript, err)

	// A pending generation's script is recognized but not selectable before activation.
	f.r.SetEnv(activation-1, 0, 0)
	_, err = f.r.selectDepositGenerationForPayment("tx-pending", depNew, gensNew, btcTxNew)
	require.Equal(t, ErrDepositGenerationNotActive, err)

	// After generation 0 retires, it is never selectable: the active generation still claims
	// its own amount, while the retired one is rejected with the retirement error.
	f.r.SetEnv(retire0, 0, 0)
	_, err = f.r.selectDepositGenerationForPayment("tx-retired-gen0", dep600, gens, txBoth)
	require.Equal(t, ErrDepositGenerationRetired, err)
	gen, err = f.r.selectDepositGenerationForPayment("tx-active-gen1", dep700, gens, txBoth)
	require.NoError(t, err)
	require.Equal(t, uint64(1), gen.GetGeneration())
}

// Test_Deposit_DedupKeyIncludesAmountAcrossGenerations drives checkDeposit and Exec_Deposit
// end to end for one BTC transaction that pays the same user's generation-0 and generation-1
// deposit scripts different amounts. Both claims must pass and write distinct dedup keys; a
// replay of the same (txid, address, amount) is rejected. Removing the amount from the dedup
// key makes the second claim collide with the first and fail this test.
func Test_Deposit_DedupKeyIncludesAmountAcrossGenerations(t *testing.T) {
	f := newRotationFixture(t)
	f.r.SetEnv(10, 0, 0)
	userAddr, userPriv := util.Genaddress()
	rec0, err := f.r.Exec_RegisterDepositScript(&rtypes.RegisterDepositScript{},
		signedTxBy(t, userPriv, "dedup-gen0-register"), 0)
	require.NoError(t, err)
	applyStateKV(t, f.state, rec0.GetKV())
	item0 := &rtypes.DepositScriptItem{}
	require.NoError(t, types.Decode(rec0.GetLogs()[0].GetLog(), item0))

	f.r.SetEnv(100, 0, 0)
	activation := int64(100 + thresholdRotationTimelockBlocks + 10)
	f.rotate(t, activation)

	f.r.SetEnv(activation, 0, 0)
	rec1, err := f.r.Exec_RegisterDepositScript(&rtypes.RegisterDepositScript{},
		signedTxBy(t, userPriv, "dedup-gen1-register"), 0)
	require.NoError(t, err)
	applyStateKV(t, f.state, rec1.GetKV())
	item1 := &rtypes.DepositScriptItem{}
	require.NoError(t, types.Decode(rec1.GetLogs()[0].GetLog(), item1))
	require.Equal(t, uint64(1), item1.GetGeneration())

	pkOld, err := hex.DecodeString(item0.GetPkScript())
	require.NoError(t, err)
	pkNew, err := hex.DecodeString(item1.GetPkScript())
	require.NoError(t, err)

	btcTx := &wire.MsgTx{Version: wire.TxVersion}
	btcTx.TxIn = append(btcTx.TxIn, wire.NewTxIn(
		&wire.OutPoint{Hash: chainhash.DoubleHashH([]byte("dedup-multigen-prevout")), Index: 0}, nil, nil))
	btcTx.TxOut = append(btcTx.TxOut,
		wire.NewTxOut(600, pkOld),
		wire.NewTxOut(700, pkNew))
	var raw bytes.Buffer
	require.NoError(t, btcTx.SerializeNoWitness(&raw))
	txID := btcTx.TxHash()
	leaves := [][]byte{txID.CloneBytes()}
	_, branch := merkle.GetMerkleRootAndBranch(leaves, 0)
	rootHash, err := chainhash.NewHash(merkle.GetMerkleRoot(leaves))
	require.NoError(t, err)

	// Equal amounts paid to both scripts remain ambiguous and are rejected at selection.
	txEqual := &wire.MsgTx{Version: wire.TxVersion}
	txEqual.TxIn = append(txEqual.TxIn, wire.NewTxIn(
		&wire.OutPoint{Hash: chainhash.DoubleHashH([]byte("dedup-multigen-equal-prevout")), Index: 0}, nil, nil))
	txEqual.TxOut = append(txEqual.TxOut,
		wire.NewTxOut(600, pkOld),
		wire.NewTxOut(600, pkNew))
	var rawEqual bytes.Buffer
	require.NoError(t, txEqual.SerializeNoWitness(&rawEqual))
	equalTxID := txEqual.TxHash()
	equalLeaves := [][]byte{equalTxID.CloneBytes()}
	_, equalBranch := merkle.GetMerkleRootAndBranch(equalLeaves, 0)
	equalRoot, err := chainhash.NewHash(merkle.GetMerkleRoot(equalLeaves))
	require.NoError(t, err)

	f.api.On("Query", ltypes.LightclientX, "GetBtcHeader", mock.MatchedBy(func(msg types.Message) bool {
		req, ok := msg.(*ltypes.ReqGetBtcHeader)
		return ok && req.GetHeight() == 100
	})).Return(&ltypes.BtcHeader{
		Hash: "dedup-multigen-block", Height: 100, MerkleRoot: rootHash.String(),
	}, nil)
	f.api.On("Query", ltypes.LightclientX, "GetBtcHeader", mock.MatchedBy(func(msg types.Message) bool {
		req, ok := msg.(*ltypes.ReqGetBtcHeader)
		return ok && req.GetHeight() == 101
	})).Return(&ltypes.BtcHeader{
		Hash: "dedup-multigen-equal-block", Height: 101, MerkleRoot: equalRoot.String(),
	}, nil)
	f.api.On("Query", ltypes.LightclientX, "GetBtcLastHeader", mock.Anything).Return(&ltypes.BtcHeader{
		Hash: "dedup-multigen-tip", Height: 101 + uint64(defaultMinBtcConfirmations) - 1,
	}, nil)

	proof := func() *rtypes.BtcTxProof {
		return &rtypes.BtcTxProof{
			TxData:      raw.Bytes(),
			BlockHeight: 100,
			BlockHash:   "dedup-multigen-block",
			TxIndex:     0,
			MerkleProof: branch,
		}
	}
	depOld := &rtypes.DepositAsset{Amount: 600, DepositAddress: userAddr,
		AssetSymbol: "btc", TxProof: proof()}
	depNew := &rtypes.DepositAsset{Amount: 700, DepositAddress: userAddr,
		AssetSymbol: "btc", TxProof: proof()}

	// The first generation claim passes CheckTx and Exec and writes its dedup key; the second
	// claim of the same BTC tx and user (different generation script, different amount) must
	// still pass both gates and write its own key.
	require.NoError(t, f.r.checkDeposit("tx-multigen-old", depOld))
	recOld := testExec(t, f.r, rtypes.NameDepositAssetAction, depOld, nil, 0)
	applyStateKV(t, f.state, recOld.KV)

	require.NoError(t, f.r.checkDeposit("tx-multigen-new", depNew))
	recNew := testExec(t, f.r, rtypes.NameDepositAssetAction, depNew, nil, 0)
	applyStateKV(t, f.state, recNew.KV)

	_, err = f.state.Get(formatDepositUsedTxIDKey(txID.CloneBytes(), userAddr, 600))
	require.NoError(t, err)
	_, err = f.state.Get(formatDepositUsedTxIDKey(txID.CloneBytes(), userAddr, 700))
	require.NoError(t, err)
	// Replaying the same (txid, address, amount) is a duplicate; the sibling generation's
	// amount is not.
	require.Equal(t, ErrDuplicateDepositProof, f.r.checkDeposit("tx-multigen-old-replay", depOld))
	require.Equal(t, ErrDuplicateDepositProof, f.r.checkDeposit("tx-multigen-new-replay", depNew))

	depEqual := &rtypes.DepositAsset{Amount: 600, DepositAddress: userAddr, AssetSymbol: "btc",
		TxProof: &rtypes.BtcTxProof{
			TxData: rawEqual.Bytes(), BlockHeight: 101, BlockHash: "dedup-multigen-equal-block",
			TxIndex: 0, MerkleProof: equalBranch,
		}}
	require.Equal(t, ErrDepositGenerationAmbiguous, f.r.checkDeposit("tx-multigen-equal", depEqual))
}

// Test_ThresholdRotation_Rgb20MetaBackfilledAfterApproval covers the ordering where a rotation
// is approved before crossChainAssetMeta backfills the RGB20 seal version: the approved
// generation's audit snapshot stays 0, but the effective info after activation must carry the
// backfilled top-level version so RGB deposit identity validation keeps passing.
func Test_ThresholdRotation_Rgb20MetaBackfilledAfterApproval(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	guardianAddr, guardianPriv := util.Genaddress()
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).
		Return(&types.ReplyString{Data: "testnet3"}, nil)
	api.On("Query", paratypes.ParaX, "GetNodeGroupStatus", mock.Anything).
		Return(&paratypes.ParaNodeGroupStatus{TargetAddrs: guardianAddr}, nil)
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)

	setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
		rtypes.PrecisionUnknown, newP2WSHDepositFixture(t, frozenVectorA).tssPub)
	height := int64(100)
	r.SetEnv(height, 0, 0)

	addr, pkScript, pubkey := newTestnetWitnessAddrAndPub(t)
	activation := height + thresholdRotationTimelockBlocks
	apply := &rtypes.ThresholdRotationApply{
		AssetSymbol:      rtypes.RGB20USDTSymbol,
		Generation:       1,
		TssAddress:       addr,
		PkScript:         pkScript,
		Pubkey:           pubkey,
		ActivationHeight: activation,
	}
	recApply, err := r.Exec_ThresholdRotationApply(apply, signedTxBy(t, guardianPriv, "rgb20-rotate-apply"), 0)
	require.NoError(t, err)
	applyStateKV(t, state, recApply.KV)

	recApprove, err := r.Exec_ThresholdRotationApprove(&rtypes.ThresholdRotationApprove{
		ApplyId: rtypes.ThresholdRotationApplyID(apply), AutonomyItemId: "item-1",
	}, signedTxBy(t, guardianPriv, "rgb20-rotate-approve"), 0)
	require.NoError(t, err)
	applyStateKV(t, state, recApprove.KV)

	rawBefore, err := r.readCrossChainInfoRaw(rtypes.RGB20USDTSymbol)
	require.NoError(t, err)
	require.Len(t, rawBefore.GetGenerations(), 1)
	require.Equal(t, uint32(0), rawBefore.GetGenerations()[0].GetRgbSealScriptVersion(),
		"seal version was still unset when the rotation was approved")

	meta := &rtypes.CrossChainAssetMeta{
		AssetSymbol:          rtypes.RGB20USDTSymbol,
		Precision:            6,
		ContractId:           []byte("contract-id"),
		SchemaId:             []byte("schema-id"),
		RgbSealScriptVersion: rtypes.RgbSealScriptVersionV1,
	}
	metaTx := signedTxBy(t, guardianPriv, "rgb20-meta")
	require.NoError(t, r.checkCrossChainMeta(hex.EncodeToString(metaTx.Hash()), metaTx.From(), meta))
	recMeta, err := r.Exec_CrossChainMeta(meta, metaTx, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recMeta.KV)

	// Before activation the base generation already reads the shared top-level version.
	eff0, err := r.getCrossChainInfo(rtypes.RGB20USDTSymbol)
	require.NoError(t, err)
	require.Equal(t, uint64(0), eff0.GetGeneration())
	require.Equal(t, rtypes.RgbSealScriptVersionV1, eff0.GetRgbSealScriptVersion())

	r.SetEnv(activation, 0, 0)
	eff1, err := r.getCrossChainInfo(rtypes.RGB20USDTSymbol)
	require.NoError(t, err)
	require.Equal(t, uint64(1), eff1.GetGeneration())
	require.Equal(t, rtypes.RgbSealScriptVersionV1, eff1.GetRgbSealScriptVersion(),
		"effective info must use the shared top-level version, not the generation snapshot")
	require.NoError(t, checkRgbAssetIdentity("tx", eff1))

	// The generation record keeps the approval-time snapshot for audit.
	rawAfter, err := r.readCrossChainInfoRaw(rtypes.RGB20USDTSymbol)
	require.NoError(t, err)
	require.Equal(t, uint32(0), rawAfter.GetGenerations()[0].GetRgbSealScriptVersion())
}

func buildBtcTxWithOutputs(pkScript []byte, value int64) *wire.MsgTx {
	btcTx := &wire.MsgTx{}
	btcTx.TxOut = append(btcTx.TxOut, wire.NewTxOut(value, pkScript))
	return btcTx
}

func Test_validateWithdrawTxContent_usesWithdrawalGeneration(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).
		Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetEnv(200, 0, 0)
	tss0 := []byte{0x51, 0x20, 0x01, 0x02}
	tss1 := []byte{0x51, 0x20, 0x03, 0x04}
	require.NoError(t, state.Set(formatCrossChainInfoKey("btc"), types.Encode(&rtypes.CrossChainInfo{
		AssetSymbol: "BTC",
		PkScript:    tss0,
		Generation:  0,
		Generations: []*rtypes.CrossChainGeneration{
			{Generation: 1, PkScript: tss1, ActivationHeight: 100},
		},
	})))

	destAddr, destScript := newTestnetWitnessAddr(t)
	pendingGen1 := &rtypes.PendingTx{AssetSymbol: "btc", TargetAddress: destAddr, Amount: 50000, Generation: 1}
	txGen1 := &wire.MsgTx{}
	txGen1.TxOut = append(txGen1.TxOut,
		wire.NewTxOut(40000, destScript),
		wire.NewTxOut(10000, tss1),
	)
	require.NoError(t, r.validateWithdrawTxContent("h1", pendingGen1, txGen1))

	// The frame must pay the generation recorded at lock time, not the current one.
	txGen0 := &wire.MsgTx{}
	txGen0.TxOut = append(txGen0.TxOut,
		wire.NewTxOut(40000, destScript),
		wire.NewTxOut(10000, tss0),
	)
	require.Equal(t, ErrInvalidWithdrawDestinationScript,
		r.validateWithdrawTxContent("h1", pendingGen1, txGen0))

	// Consensus payload takes precedence over the local pending record.
	burnHash := []byte("burn-tx-hash")
	require.NoError(t, state.Set(formatPayloadKey(burnHash), types.Encode(&rtypes.WithdrawAsset{
		AssetSymbol: "btc", Generation: 0,
	})))
	pendingWithHash := &rtypes.PendingTx{
		AssetSymbol: "btc", TargetAddress: destAddr, Amount: 50000,
		TxHash: burnHash, Generation: 1,
	}
	require.NoError(t, r.validateWithdrawTxContent("h1", pendingWithHash, txGen0))
}
