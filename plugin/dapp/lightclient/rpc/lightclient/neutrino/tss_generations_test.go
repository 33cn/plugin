package neutrino

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/33cn/chain33/system/crypto/tss"
	"github.com/33cn/chain33/system/crypto/tss/cggmp"
	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newGenerationFixture(t *testing.T, userID, seed string) *p2wshSignFixture {
	t.Helper()
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub := priv.PubKey().SerializeCompressed()
	ws, err := rtypes.DeriveDepositWitnessScript(userID, pub)
	require.NoError(t, err)
	pk, err := rtypes.DeriveDepositPkScript(userID, pub)
	require.NoError(t, err)
	addr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(pub), &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	pool, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	f := &p2wshSignFixture{
		userID:         userID,
		groupPub:       pub,
		groupPriv:      priv,
		witnessScript:  ws,
		pkScript:       pk,
		value:          50_000,
		mainPoolScript: pool,
	}
	f.fundingTx = wire.NewMsgTx(wire.TxVersion)
	f.fundingTx.AddTxIn(wire.NewTxIn(
		&wire.OutPoint{Hash: chainhash.DoubleHashH([]byte(seed)), Index: 0}, nil, nil))
	f.fundingTx.AddTxOut(wire.NewTxOut(f.value, pk))
	return f
}

func generationMaterialFromFixture(t *testing.T, gen uint64, f *p2wshSignFixture, chainParams *chaincfg.Params) *generationKeyMaterial {
	t.Helper()
	pub, err := btcec.ParsePubKey(f.groupPub)
	require.NoError(t, err)
	addr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(f.groupPub), chainParams)
	require.NoError(t, err)
	pool, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	return &generationKeyMaterial{
		Generation: gen,
		DKG:        &cggmp.DKGResult{PubX: pub.X().Bytes(), PubY: pub.Y().Bytes()},
		Refresh:    &cggmp.RefreshResult{Share: []byte{0x01}},
		PublicKey:  pub,
		Address:    addr,
		PkScript:   pool,
	}
}

// TestSweepPsbt_OldAndNewGenerationsSignPerInput proves that one sweep PSBT spanning an old
// generation's user deposit script and the current generation's user script signs each input
// with the matching generation key and verifies end to end.
func TestSweepPsbt_OldAndNewGenerationsSignPerInput(t *testing.T) {
	oldGen := newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u", "old-gen")
	newGen := newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "new-gen")

	oldMat := generationMaterialFromFixture(t, 0, oldGen, &chaincfg.RegressionNetParams)
	newMat := generationMaterialFromFixture(t, 1, newGen, &chaincfg.RegressionNetParams)
	svc := &tssService{
		tssPublicKey:   newMat.PublicKey,
		pkScript:       newMat.PkScript,
		tssAddress:     newMat.Address,
		currentGen:     1,
		materialsByGen: map[uint64]*generationKeyMaterial{0: oldMat, 1: newMat},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}

	inOld := psbtInputSpec{
		outpoint:      wire.OutPoint{Hash: oldGen.fundingTx.TxHash(), Index: 0},
		pkScript:      oldGen.pkScript,
		value:         oldGen.value,
		witnessScript: oldGen.witnessScript,
	}
	inNew := psbtInputSpec{
		outpoint:      wire.OutPoint{Hash: newGen.fundingTx.TxHash(), Index: 0},
		pkScript:      newGen.pkScript,
		value:         newGen.value,
		witnessScript: newGen.witnessScript,
	}
	total := inOld.value + inNew.value
	// Sweep pays the current generation's main pool.
	p, _ := psbtFor(t, []psbtInputSpec{inOld, inNew}, []*wire.TxOut{
		wire.NewTxOut(total-1500, newMat.PkScript),
	})

	var signedGenerations []uint64
	signFn := func(generation uint64, sigHash []byte, _ string) *signResult {
		signedGenerations = append(signedGenerations, generation)
		var priv *btcec.PrivateKey
		switch generation {
		case 0:
			priv = oldGen.groupPriv
		case 1:
			priv = newGen.groupPriv
		default:
			return &signResult{err: fmt.Errorf("unexpected generation %d", generation)}
		}
		return &signResult{sig: ecdsa.Sign(priv, sigHash).Serialize()}
	}
	signed, err := svc.signPsbtWithSigners(p, []string{"self"}, 1, signFn)
	require.NoError(t, err)
	require.Equal(t, []uint64{0, 1}, signedGenerations,
		"each PSBT input must be signed with the generation embedded in its witnessScript")

	sp, err := psbt.NewFromRawBytes(bytes.NewReader(signed), false)
	require.NoError(t, err)
	tx, err := psbt.Extract(sp)
	require.NoError(t, err)
	require.NoError(t, verifyInputWithEngine(t, tx, 0, inOld.pkScript, inOld.value),
		"old-generation sweep input must verify with the old group key")
	require.NoError(t, verifyInputWithEngine(t, tx, 1, inNew.pkScript, inNew.value),
		"new-generation sweep input must verify with the new group key")
}

// TestKeyring_PersistLoadMultipleGenerations stores two generations (legacy gen0 + keyring
// gen1), reloads them, and verifies the target generation is selected while the old one is
// retained for signing/sweep routing.
func TestKeyring_PersistLoadMultipleGenerations(t *testing.T) {
	client, _ := newTssStripTestClient(t)
	svc := &tssService{
		client:         client,
		cfg:            tssConfig{Threshold: 2},
		materialsByGen: make(map[uint64]*generationKeyMaterial),
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	dkg0 := stripTestDKG(t, []byte("rid-gen0"))
	ref0 := &cggmp.RefreshResult{Share: []byte{0x01}}
	mat0, err := svc.buildGenerationMaterial(0, dkg0, ref0)
	require.NoError(t, err)
	dkg1 := stripTestDKG(t, []byte("rid-gen1"))
	ref1 := &cggmp.RefreshResult{Share: []byte{0x02}}
	mat1, err := svc.buildGenerationMaterial(1, dkg1, ref1)
	require.NoError(t, err)
	require.NoError(t, svc.persistGenerationMaterial(mat0))
	require.NoError(t, svc.persistGenerationMaterial(mat1))
	svc.mirrorMaterialAsLegacy(mat0)

	// Reload targeting generation 1: both materials load, generation 1 becomes active.
	reloaded := &tssService{client: client, cfg: tssConfig{Threshold: 2, Generation: 1}}
	require.NoError(t, reloaded.loadDKGFromDB())
	require.Equal(t, uint64(1), reloaded.activeGeneration())
	require.NotNil(t, reloaded.materialForGeneration(0))
	require.NotNil(t, reloaded.materialForGeneration(1))
	require.Len(t, reloaded.localGroupPubKeys(), 2)
	require.NoError(t, reloaded.loadRefreshFromDB())
	require.Equal(t, []byte{0x02}, reloaded.refreshResult.Share)

	// Startup self-check accepts a node that only holds the OLD generation while chain has
	// both generations (old share still needed for sweep/withdraw routing).
	oldPub := mat0.PublicKey
	mismatches := checkShareAgainstChainGenerations([]*btcec.PublicKey{oldPub},
		[]string{rtypes.BTCSymbol}, func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
			return []*rtypes.CrossChainGenerationInfo{
				{Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(), Status: "active"},
				{Generation: 1, Pubkey: mat1.pubBytes(), TssAddress: mat1.Address.EncodeAddress(), Status: "pending"},
			}, nil
		})
	require.Empty(t, mismatches)

	// An unrelated key still fails closed.
	otherPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	mismatches = checkShareAgainstChainGenerations([]*btcec.PublicKey{otherPriv.PubKey()},
		[]string{rtypes.BTCSymbol}, func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
			return []*rtypes.CrossChainGenerationInfo{
				{Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(), Status: "active"},
				{Generation: 1, Pubkey: mat1.pubBytes(), TssAddress: mat1.Address.EncodeAddress(), Status: "pending"},
			}, nil
		})
	require.Len(t, mismatches, 1)
	require.Contains(t, mismatches[0], "localGroupPubkeys")
}

// Test_pkScriptForGeneration checks the bridge picks the pool script by generation.
func Test_pkScriptForGeneration(t *testing.T) {
	oldGen := newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u", "pk-old")
	newGen := newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "pk-new")
	oldMat := generationMaterialFromFixture(t, 0, oldGen, &chaincfg.RegressionNetParams)
	newMat := generationMaterialFromFixture(t, 1, newGen, &chaincfg.RegressionNetParams)
	svc := &tssService{
		materialsByGen: map[uint64]*generationKeyMaterial{0: oldMat, 1: newMat},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	require.Equal(t, oldMat.PkScript, svc.pkScriptForGeneration(0))
	require.Equal(t, newMat.PkScript, svc.pkScriptForGeneration(1))
	require.NotEqual(t, oldMat.PkScript, newMat.PkScript)
}

// Test_verifyGenerationOnChain_TargetGenerationMissingSubmits: restarting with local
// {gen0, gen1} and cfg.Generation=1 while the chain only records gen0 must submit the rotation
// apply for gen1; once gen1 is on chain it must not submit again.
func Test_verifyGenerationOnChain_TargetGenerationMissingSubmits(t *testing.T) {
	oldGen := newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "ensure-old")
	newGen := newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "ensure-new")
	mat0 := generationMaterialFromFixture(t, 0, oldGen, &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1, newGen, &chaincfg.RegressionNetParams)
	svc := &tssService{
		tssPublicKey:   mat1.PublicKey,
		tssAddress:     mat1.Address,
		pkScript:       mat1.PkScript,
		currentGen:     1,
		cfg:            tssConfig{Generation: 1, RotationActivationHeight: 15000},
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}

	var submitted []*rtypes.ThresholdRotationApply
	submit := func(_ string, _ string, payload types.Message) (string, error) {
		apply, ok := payload.(*rtypes.ThresholdRotationApply)
		require.True(t, ok)
		submitted = append(submitted, apply)
		return "txhash", nil
	}
	chainOnlyGen0 := func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
		return []*rtypes.CrossChainGenerationInfo{{
			Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
			PkScript: mat0.PkScript, Status: "active",
		}}, nil
	}
	deps := generationRotationDeps{
		symbols:             []string{rtypes.BTCSymbol},
		queryGenerations:    chainOnlyGen0,
		submit:              submit,
		submittedApplies:    make(map[string]time.Time),
		selectedActivations: make(map[string]int64),
	}
	require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
	require.Len(t, submitted, 1, "missing target generation must trigger a rotation apply")
	require.Equal(t, uint64(1), submitted[0].GetGeneration())
	require.Equal(t, mat1.pubBytes(), submitted[0].GetPubkey())
	require.Equal(t, int64(15000), submitted[0].GetActivationHeight())

	// Immediate retry while the apply awaits approval must not resubmit.
	require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
	require.Len(t, submitted, 1, "an accepted apply must not be resubmitted before approval")

	// A failed submission is reported so the caller retries.
	failingDeps := generationRotationDeps{
		symbols:             []string{rtypes.BTCSymbol},
		queryGenerations:    chainOnlyGen0,
		submit:              func(string, string, types.Message) (string, error) { return "", fmt.Errorf("mempool unavailable") },
		submittedApplies:    make(map[string]time.Time),
		selectedActivations: make(map[string]int64),
	}
	err := svc.verifyGenerationOnChainWith(mat1, failingDeps)
	require.ErrorContains(t, err, "mempool unavailable")

	submitted = nil
	chainBoth := func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
		return []*rtypes.CrossChainGenerationInfo{
			{Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
				PkScript: mat0.PkScript, Status: "active"},
			{Generation: 1, Pubkey: mat1.pubBytes(), TssAddress: mat1.Address.EncodeAddress(),
				PkScript: mat1.PkScript, Status: "pending"},
		}, nil
	}
	deps.queryGenerations = chainBoth
	require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
	require.Empty(t, submitted, "a target generation already on chain must not be resubmitted")
}

// TestResolveMaterialGenerations_RebuildsIndexMaps: renumbering a material must not leave the
// old generation key pointing at the remapped material.
func TestResolveMaterialGenerations_RebuildsIndexMaps(t *testing.T) {
	oldGen := newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u", "resolve-old")
	newGen := newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "resolve-new")
	matA := generationMaterialFromFixture(t, 0, oldGen, &chaincfg.RegressionNetParams)
	matB := generationMaterialFromFixture(t, 1, newGen, &chaincfg.RegressionNetParams)
	matA.DKG, matB.DKG = &cggmp.DKGResult{Rid: []byte("resolve-a")}, &cggmp.DKGResult{Rid: []byte("resolve-b")}
	matB.Generation = 1
	client, _ := newTssStripTestClient(t)
	svc := &tssService{
		client:         client,
		materialsByGen: map[uint64]*generationKeyMaterial{0: matA, 1: matB},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	svc.resolveMaterialGenerationsWith(func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
		return []*rtypes.CrossChainGenerationInfo{
			{Generation: 1, Pubkey: matA.pubBytes(), Status: "active"},
			{Generation: 2, Pubkey: matB.pubBytes(), Status: "pending"},
		}, nil
	})
	require.Same(t, matA, svc.materialForGeneration(1))
	require.Same(t, matB, svc.materialForGeneration(2))
	require.Nil(t, svc.materialForGeneration(0),
		"old generation key must not resolve to the remapped material")
	require.Equal(t, uint64(1), svc.activeGeneration())
	require.Len(t, svc.allGenerationMaterials(), 2)
}

// TestMaterialForPsbtInput_FailsClosedOnScriptMismatch: a keyring-backed service (even with a
// single material) must not fall back to that material when the input script does not match.
func TestMaterialForPsbtInput_FailsClosedOnScriptMismatch(t *testing.T) {
	oldGen := newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u", "psbt-old")
	newGen := newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "psbt-new")
	mat0 := generationMaterialFromFixture(t, 0, oldGen, &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1, newGen, &chaincfg.RegressionNetParams)
	svc := &tssService{
		tssPublicKey:   mat1.PublicKey,
		pkScript:       mat1.PkScript,
		tssAddress:     mat1.Address,
		currentGen:     1,
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	got, err := svc.materialForPsbtInput(oldGen.witnessScript, oldGen.pkScript)
	require.NoError(t, err)
	require.Same(t, mat0, got)
	got, err = svc.materialForPsbtInput(nil, mat1.PkScript)
	require.NoError(t, err)
	require.Same(t, mat1, got)
	_, err = svc.materialForPsbtInput([]byte{0x01, 0x02}, []byte{0x00, 0x14, 0x03})
	require.ErrorContains(t, err, "no tss key generation matches")

	// Single material in the keyring still fails closed for an unknown script.
	single := &tssService{
		tssPublicKey:   mat0.PublicKey,
		pkScript:       mat0.PkScript,
		tssAddress:     mat0.Address,
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	_, err = single.materialForPsbtInput([]byte{0x01, 0x02}, []byte{0x00, 0x14, 0x03})
	require.Error(t, err)

	// Explicit legacy path (no keyring loaded) may use the cached tssPub material.
	legacy := &tssService{tssPublicKey: mat0.PublicKey, pkScript: mat0.PkScript, tssAddress: mat0.Address}
	got, err = legacy.materialForPsbtInput(nil, []byte{0x00, 0x14, 0x03})
	require.NoError(t, err)
	require.Equal(t, uint64(0), got.Generation)
}

func generationTestMaterialWithBks(t *testing.T, gen uint64, seed string, ranks map[string]uint32) *generationKeyMaterial {
	t.Helper()
	f := newGenerationFixture(t, fmt.Sprintf("user-%d-%s", gen, seed), seed)
	mat := generationMaterialFromFixture(t, gen, f, &chaincfg.RegressionNetParams)
	mat.DKG.Bks = bksFromRanks(ranks)
	mat.Refresh = &cggmp.RefreshResult{Share: []byte{0x01}}
	mat.Generation = gen
	return mat
}

// TestSignBtcTxForGeneration_UsesTargetGenerationSigners: with active=gen1, an old-generation
// withdrawal (gen0) selects and accepts gen0's signer set and rejects a gen1-only set.
func TestSignBtcTxForGeneration_UsesTargetGenerationSigners(t *testing.T) {
	mat0 := generationTestMaterialWithBks(t, 0, "btc-old", map[string]uint32{
		"peer-a": 0, "peer-b": 1, "peer-c": 1,
	})
	mat1 := generationTestMaterialWithBks(t, 1, "btc-new", map[string]uint32{
		"peer-c": 0, "peer-d": 1, "peer-e": 1,
	})
	svc := &tssService{
		tssPublicKey:   mat1.PublicKey,
		pkScript:       mat1.PkScript,
		tssAddress:     mat1.Address,
		currentGen:     1,
		cfg:            tssConfig{Threshold: 2},
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}

	connected := []string{"peer-a", "peer-b", "peer-c", "peer-d", "peer-e"}
	oldSigners, err := svc.pickSignersForGeneration(0, connected)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"peer-a", "peer-b"}, oldSigners)
	newSigners, err := svc.pickSignersForGeneration(1, connected)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"peer-c", "peer-d"}, newSigners)

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x01}, Index: 0}, nil, nil))
	ch := make(chan *signTask, 1)
	svc.signTaskCh = ch
	go func() {
		task := <-ch
		task.result <- &signResult{sig: []byte{0x30, 0x01}}
	}()
	require.NoError(t, svc.signBtcTxForGeneration(tx, []int64{10_000}, oldSigners, 1, 0))
	require.Len(t, tx.TxIn[0].Witness, 2)

	err = svc.signBtcTxForGeneration(tx, []int64{10_000}, newSigners, 2, 0)
	require.ErrorContains(t, err, "invalid signers for generation 0",
		"signers valid only for the active generation must be rejected for an old generation")

	res := svc.signMsgForGeneration(0, []byte("msg"), "session", newSigners)
	require.ErrorContains(t, res.err, "invalid signers for generation 0")
}

// TestSelectSignerCombinationForMaterials requires one signer set valid for every generation's
// Birkhoff table, and returns nil when no common combination exists.
func TestSelectSignerCombinationForMaterials(t *testing.T) {
	bks0 := bksFromRanks(map[string]uint32{"p0": 0, "p1": 1, "p2": 1})
	bks1 := bksFromRanks(map[string]uint32{"p0": 0, "p1": 1, "p2": 1, "p3": 1})
	chosen := selectSignerCombinationForMaterials(
		[]string{"p0", "p1", "p2", "p3"}, []map[string]*tss.BK{bks0, bks1}, 2)
	require.Len(t, chosen, 2)
	require.NoError(t, validateSignerCombinationForMaterials(chosen, []map[string]*tss.BK{bks0, bks1}, 2))

	disjoint := bksFromRanks(map[string]uint32{"q0": 0, "q1": 1})
	require.Nil(t, selectSignerCombinationForMaterials(
		[]string{"p0", "p1", "q0", "q1"}, []map[string]*tss.BK{bks0, disjoint}, 2))
}

// TestBuildWithdrawTx_MissingGenerationFailsClosed: an unknown pending generation must fail
// before selecting/leasing any UTXO (and must never create a nil change script).
func TestBuildWithdrawTx_MissingGenerationFailsClosed(t *testing.T) {
	oldGen := newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u", "withdraw-old")
	mat0 := generationMaterialFromFixture(t, 0, oldGen, &chaincfg.RegressionNetParams)
	tss := &tssService{
		tssPublicKey:   mat0.PublicKey,
		pkScript:       mat0.PkScript,
		tssAddress:     mat0.Address,
		currentGen:     0,
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	leaseCalled := false
	w := &btcWallet{
		chainParams: chaincfg.RegressionNetParams,
		tssPkScript: mat0.PkScript,
		client:      &neutrinoClient{tss: tss, deposits: newDepositScriptSet()},
		selectInputsFn: func(target, feeRate btcutil.Amount, sticky *UTXO) ([]*UTXO, btcutil.Amount, error) {
			leaseCalled = true
			return nil, 0, fmt.Errorf("must not select inputs")
		},
	}
	req := &withdrawRequest{
		chain33WithdrawHash: bytes.Repeat([]byte{0x07}, 32),
		amount:              10_000,
		toAddress:           bumpTestAddress,
		feeRate:             1,
		generation:          5,
	}
	_, _, _, err := w.buildWithdrawTx(req)
	require.ErrorContains(t, err, "no main pool script for generation 5")
	require.False(t, leaseCalled, "missing generation must fail before selecting/leasing UTXOs")

	// Replacement path must fail closed the same way.
	_, _, _, err = w.buildWithdrawReplacementTx(&withdrawRequest{
		chain33WithdrawHash: bytes.Repeat([]byte{0x07}, 32),
		amount:              10_000,
		toAddress:           bumpTestAddress,
		feeRate:             2,
		generation:          5,
		stickyUTXO:          bumpTestUTXO(1, 20_000),
		bump: &withdrawBumpContext{
			requestedFeeRate: 2,
			appliedFeeRate:   1,
		},
	}, []*wire.TxOut{{Value: 10_000, PkScript: make([]byte, 22)}})
	require.ErrorContains(t, err, "no main pool script for generation 5")
	require.False(t, leaseCalled, "replacement must fail before selecting/leasing UTXOs")

	_, _, err = w.buildTransactionFromInputsForPool(
		[]*wire.TxOut{{Value: 1_000, PkScript: make([]byte, 22)}},
		[]*UTXO{bumpTestUTXO(2, 2_000)}, 2_000, 1, true, []byte{0x01}, nil)
	require.ErrorContains(t, err, "target-generation pool script")
}

// Test_queryChainGenerations_emptyClassifiedNotOnChain proves I7: an empty
// GetCrossChainGenerations reply (the executor's answer for an absent symbol) is classified as
// errCrossChainInfoNotOnChain so callers treat it as "establish initial info" instead of
// spinning in the retry loop forever.
func Test_queryChainGenerations_emptyClassifiedNotOnChain(t *testing.T) {
	n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: newChainInfoMock(nil)}
	_, err := n.queryChainGenerations("RGB20_NEW")
	require.Error(t, err)
	require.ErrorIs(t, err, errCrossChainInfoNotOnChain)
}

// Test_validateGenerationDKGStart covers I8's pre-DKG gate: only the next sequential
// generation may be created, and only when the target generation does not already exist.
func Test_validateGenerationDKGStart(t *testing.T) {
	gen0Fix := newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "gate-gen0")
	wrongFix := newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "gate-wrong")
	mat0 := generationMaterialFromFixture(t, 0, gen0Fix, &chaincfg.RegressionNetParams)
	wrong := generationMaterialFromFixture(t, 1, wrongFix, &chaincfg.RegressionNetParams)
	gen0Item := &rtypes.CrossChainGenerationInfo{
		Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
		PkScript: mat0.PkScript, Status: "active",
	}
	gen1WrongItem := &rtypes.CrossChainGenerationInfo{
		Generation: 1, Pubkey: wrong.pubBytes(), TssAddress: wrong.Address.EncodeAddress(),
		PkScript: wrong.PkScript, Status: "pending",
	}

	cases := []struct {
		name      string
		items     []*rtypes.CrossChainGenerationInfo
		absent    bool
		targetGen uint64
		wantErr   bool
	}{
		// Absent symbols must not require pre-existing target material before DKG: a node
		// configured for gen N runs the DKG because that material does not exist yet.
		{name: "absent symbol gen 1 allowed without local material", absent: true, targetGen: 1, wantErr: false},
		{name: "absent symbol gen 2 allowed without local material", absent: true, targetGen: 2, wantErr: false},
		{name: "next generation after gen0 allowed", items: []*rtypes.CrossChainGenerationInfo{gen0Item}, targetGen: 1, wantErr: false},
		{name: "non-sequential generation refused", items: []*rtypes.CrossChainGenerationInfo{gen0Item}, targetGen: 2, wantErr: true},
		{name: "existing target generation refused", items: []*rtypes.CrossChainGenerationInfo{gen0Item, gen1WrongItem}, targetGen: 1, wantErr: true},
		{name: "next generation after gen1 allowed", items: []*rtypes.CrossChainGenerationInfo{gen0Item, gen1WrongItem}, targetGen: 2, wantErr: false},
		{name: "advanced chain above target refused", items: []*rtypes.CrossChainGenerationInfo{
			gen0Item,
			{Generation: 1, Pubkey: wrong.pubBytes(), Status: "pending"},
			{Generation: 2, Pubkey: bytes.Repeat([]byte{0x02}, 33), Status: "pending"},
		}, targetGen: 1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateGenerationDKGStart("BTC", tc.items, tc.absent, tc.targetGen)
			if tc.wantErr {
				require.Error(t, err)
				var refusal *errGenerationDKGRefused
				require.ErrorAs(t, err, &refusal)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Test_generationDKGStartCheck_separatesRefusalFromQueryError ensures transient chain query
// failures are retryable while deterministic refusals fail closed.
func Test_generationDKGStartCheck_separatesRefusalFromQueryError(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "gate-check"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "gate-check-1"), &chaincfg.RegressionNetParams)
	gen0Item := &rtypes.CrossChainGenerationInfo{
		Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
		PkScript: mat0.PkScript, Status: "active",
	}
	svc := &tssService{materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1}}
	query := func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error) {
		switch symbol {
		case rtypes.BTCSymbol:
			return []*rtypes.CrossChainGenerationInfo{gen0Item}, nil
		case "RGB20_NEW":
			return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, symbol)
		default:
			return nil, errors.New("rpc timeout")
		}
	}

	refusal, qerr := svc.generationDKGStartCheck(1, []string{rtypes.BTCSymbol, "RGB20_NEW"}, query)
	require.NoError(t, refusal)
	require.NoError(t, qerr)

	refusal, qerr = svc.generationDKGStartCheck(2, []string{rtypes.BTCSymbol, "RGB20_NEW"}, query)
	require.Error(t, refusal)
	require.NoError(t, qerr)

	refusal, qerr = svc.generationDKGStartCheck(1, []string{rtypes.BTCSymbol, "OTHER"}, query)
	require.NoError(t, refusal)
	require.ErrorContains(t, qerr, "rpc timeout")
}

// Test_planTargetGenerationOnChain covers target present/mismatch/reuse/non-sequential checks.
func Test_planTargetGenerationOnChain(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "plan-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "plan-new"), &chaincfg.RegressionNetParams)
	other := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "plan-other"), &chaincfg.RegressionNetParams)
	mat2 := generationMaterialFromFixture(t, 2,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "plan-gen2"), &chaincfg.RegressionNetParams)
	item0 := &rtypes.CrossChainGenerationInfo{Generation: 0, Pubkey: mat0.pubBytes()}
	item1 := &rtypes.CrossChainGenerationInfo{Generation: 1, Pubkey: mat1.pubBytes()}

	t.Run("target present matching", func(t *testing.T) {
		plan, err := planTargetGenerationOnChain("BTC", []*rtypes.CrossChainGenerationInfo{item0, item1}, mat1)
		require.NoError(t, err)
		require.True(t, plan.targetPresent)
		require.False(t, plan.nextGeneration)
	})
	t.Run("same generation different pubkey refused", func(t *testing.T) {
		_, err := planTargetGenerationOnChain("BTC", []*rtypes.CrossChainGenerationInfo{item0, item1}, other)
		require.Error(t, err)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})
	t.Run("target pubkey reused at another generation refused", func(t *testing.T) {
		_, err := planTargetGenerationOnChain("BTC", []*rtypes.CrossChainGenerationInfo{
			{Generation: 0, Pubkey: mat1.pubBytes()},
		}, mat1)
		require.Error(t, err)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})
	t.Run("legitimate next generation", func(t *testing.T) {
		plan, err := planTargetGenerationOnChain("BTC", []*rtypes.CrossChainGenerationInfo{item0}, mat1)
		require.NoError(t, err)
		require.False(t, plan.targetPresent)
		require.True(t, plan.nextGeneration)
	})
	t.Run("non-sequential generation refused", func(t *testing.T) {
		_, err := planTargetGenerationOnChain("BTC", []*rtypes.CrossChainGenerationInfo{item0}, mat2)
		require.Error(t, err)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})
}

// Test_nextGenerationApplyMaterial walks intermediate generations when local material exists.
func Test_nextGenerationApplyMaterial(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "step-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "step-mid"), &chaincfg.RegressionNetParams)
	mat2 := generationMaterialFromFixture(t, 2,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "step-new"), &chaincfg.RegressionNetParams)
	items := []*rtypes.CrossChainGenerationInfo{{Generation: 0, Pubkey: mat0.pubBytes()}}

	withMid := &tssService{materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1, 2: mat2}}
	next, present, err := withMid.nextGenerationApplyMaterial("BTC", items, mat2)
	require.NoError(t, err)
	require.False(t, present)
	require.Same(t, mat1, next, "must apply the next sequential generation before the target")

	withoutMid := &tssService{materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 2: mat2}}
	_, _, err = withoutMid.nextGenerationApplyMaterial("BTC", items, mat2)
	require.Error(t, err)
	var refusal *errGenerationDKGRefused
	require.ErrorAs(t, err, &refusal)
}

// Test_verifyGenerationOnChain_newSymbolDirectLatestGeneration covers I7 with direct
// latest-generation onboarding on the production verification path: with tss.generation=1 and
// BTC already recording generation 1, a newly configured symbol with no CrossChainInfo is
// established by a single CommitDKG carrying the target generation 1 material (matching the BTC
// anchor); no generation 0 commit or rotation apply is replayed.
func Test_verifyGenerationOnChain_newSymbolDirectLatestGeneration(t *testing.T) {
	oldCommit := commitDKGRetryInterval
	commitDKGRetryInterval = time.Millisecond
	defer func() { commitDKGRetryInterval = oldCommit }()

	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "i7-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "i7-new"), &chaincfg.RegressionNetParams)
	svc := &tssService{
		tssPublicKey:   mat1.PublicKey,
		tssAddress:     mat1.Address,
		pkScript:       mat1.PkScript,
		currentGen:     1,
		cfg:            tssConfig{Generation: 1, RotationActivationHeight: 15000},
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}

	chainItems := map[string][]*rtypes.CrossChainGenerationInfo{
		rtypes.BTCSymbol: {
			{Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
				PkScript: mat0.PkScript, Status: "active"},
			{Generation: 1, Pubkey: mat1.pubBytes(), TssAddress: mat1.Address.EncodeAddress(),
				PkScript: mat1.PkScript, Status: "active"},
		},
	}
	chainInfos := map[string]*rtypes.CrossChainInfo{}
	var committed []*rtypes.CommitDKG
	var applied []*rtypes.ThresholdRotationApply

	queryGenerations := func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error) {
		if items := chainItems[symbol]; len(items) > 0 {
			return items, nil
		}
		return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, symbol)
	}
	queryInfo := func(symbol string) (*rtypes.CrossChainInfo, error) {
		if info := chainInfos[symbol]; info != nil {
			return info, nil
		}
		return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, symbol)
	}
	submitDKG := func(_ string, _ string, payload *rtypes.CommitDKG) (string, error) {
		committed = append(committed, payload)
		chainInfos[payload.GetAssetSymbol()] = &rtypes.CrossChainInfo{
			AssetSymbol: payload.GetAssetSymbol(),
			TssAddress:  payload.GetDkgAddress(),
			PkScript:    payload.GetPkScript(),
			Pubkey:      payload.GetPubkey(),
			Generation:  1,
		}
		chainItems[payload.GetAssetSymbol()] = []*rtypes.CrossChainGenerationInfo{{
			Generation: 1, Pubkey: payload.GetPubkey(), TssAddress: payload.GetDkgAddress(),
			PkScript: payload.GetPkScript(), Status: "active",
		}}
		return "dkg-tx", nil
	}
	submit := func(_ string, _ string, payload types.Message) (string, error) {
		apply, ok := payload.(*rtypes.ThresholdRotationApply)
		require.True(t, ok)
		applied = append(applied, apply)
		return "apply-tx", nil
	}
	deps := generationRotationDeps{
		symbols:             []string{rtypes.BTCSymbol, "RGB20_NEW"},
		queryGenerations:    queryGenerations,
		queryInfo:           queryInfo,
		submitDKG:           submitDKG,
		submit:              submit,
		submittedApplies:    make(map[string]time.Time),
		selectedActivations: make(map[string]int64),
	}
	require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))

	require.Len(t, committed, 1, "the missing symbol must get one initial CommitDKG")
	require.Equal(t, "RGB20_NEW", committed[0].GetAssetSymbol())
	require.Equal(t, mat1.pubBytes(), committed[0].GetPubkey(),
		"initial CommitDKG must use the target generation 1 material matching the BTC anchor")
	require.Equal(t, mat1.Address.EncodeAddress(), committed[0].GetDkgAddress())
	require.Len(t, applied, 0, "onboarding at the target generation must not replay rotation applies")

	// A retry pass must not resubmit the CommitDKG (the symbol now exists on chain).
	require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
	require.Len(t, committed, 1)
	require.Len(t, applied, 0)
}

// Test_verifyGenerationOnChain covers I8's post-DKG verification: a mismatched or
// non-sequential chain generation fails closed, the legitimate next generation submits the
// rotation apply, and a missing symbol is established with generation 0 first.
func Test_verifyGenerationOnChain(t *testing.T) {
	oldCommit := commitDKGRetryInterval
	commitDKGRetryInterval = time.Millisecond
	defer func() { commitDKGRetryInterval = oldCommit }()

	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "ver-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "ver-new"), &chaincfg.RegressionNetParams)
	other := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "ver-other"), &chaincfg.RegressionNetParams)
	mat2 := generationMaterialFromFixture(t, 2,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "ver-gen2"), &chaincfg.RegressionNetParams)

	item0 := &rtypes.CrossChainGenerationInfo{Generation: 0, Pubkey: mat0.pubBytes()}
	item1 := &rtypes.CrossChainGenerationInfo{Generation: 1, Pubkey: mat1.pubBytes()}
	item1Other := &rtypes.CrossChainGenerationInfo{Generation: 1, Pubkey: other.pubBytes()}

	newDeps := func(items []*rtypes.CrossChainGenerationInfo,
		submit func(string, string, types.Message) (string, error)) generationRotationDeps {
		return generationRotationDeps{
			symbols: []string{rtypes.BTCSymbol},
			queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
				return items, nil
			},
			submit: submit,
		}
	}

	t.Run("target already present", func(t *testing.T) {
		submitCalled := false
		deps := newDeps([]*rtypes.CrossChainGenerationInfo{item0, item1},
			func(string, string, types.Message) (string, error) {
				submitCalled = true
				return "", nil
			})
		require.NoError(t, (&tssService{}).verifyGenerationOnChainWith(mat1, deps))
		require.False(t, submitCalled)
	})

	t.Run("existing generation with different pubkey refused", func(t *testing.T) {
		submitCalled := false
		deps := newDeps([]*rtypes.CrossChainGenerationInfo{item0, item1},
			func(string, string, types.Message) (string, error) {
				submitCalled = true
				return "", nil
			})
		// Target is "other" pubkey at generation 1 while chain already has mat1 at gen 1.
		err := (&tssService{}).verifyGenerationOnChainWith(other, deps)
		require.Error(t, err)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
		require.False(t, submitCalled)
	})

	t.Run("chain generation 1 other pubkey refuses target", func(t *testing.T) {
		deps := newDeps([]*rtypes.CrossChainGenerationInfo{item0, item1Other},
			func(string, string, types.Message) (string, error) {
				t.Fatal("must not submit when chain holds another pubkey")
				return "", nil
			})
		err := (&tssService{}).verifyGenerationOnChainWith(mat1, deps)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})

	t.Run("non-sequential generation refused", func(t *testing.T) {
		deps := newDeps([]*rtypes.CrossChainGenerationInfo{item0},
			func(string, string, types.Message) (string, error) {
				t.Fatal("must not submit a skipped generation")
				return "", nil
			})
		err := (&tssService{}).verifyGenerationOnChainWith(mat2, deps)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})

	t.Run("legitimate next generation submits apply", func(t *testing.T) {
		var applied *rtypes.ThresholdRotationApply
		svc := &tssService{cfg: tssConfig{RotationActivationHeight: 12000}}
		deps := newDeps([]*rtypes.CrossChainGenerationInfo{item0},
			func(_ string, _ string, payload types.Message) (string, error) {
				apply, ok := payload.(*rtypes.ThresholdRotationApply)
				require.True(t, ok)
				applied = apply
				return "tx", nil
			})
		require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
		require.NotNil(t, applied)
		require.Equal(t, uint64(1), applied.GetGeneration())
		require.Equal(t, mat1.pubBytes(), applied.GetPubkey())
		require.Equal(t, rotationActivationTimelockBlocks, applied.GetActivationHeight())
	})

	t.Run("permanent rotation rejection fails closed", func(t *testing.T) {
		svc := &tssService{cfg: tssConfig{RotationActivationHeight: 12000}}
		deps := newDeps([]*rtypes.CrossChainGenerationInfo{item0},
			func(string, string, types.Message) (string, error) {
				return "", errors.New("threshold rotation reuses existing key material")
			})
		err := svc.verifyGenerationOnChainWith(mat1, deps)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})

	t.Run("unconfigured activation height fails closed", func(t *testing.T) {
		svc := &tssService{}
		deps := newDeps([]*rtypes.CrossChainGenerationInfo{item0},
			func(string, string, types.Message) (string, error) {
				t.Fatal("must not submit without an activation height")
				return "", nil
			})
		err := svc.verifyGenerationOnChainWith(mat1, deps)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})

	t.Run("missing symbol onboarded directly at target generation", func(t *testing.T) {
		svc := &tssService{
			cfg:            tssConfig{Generation: 1, RotationActivationHeight: 12000},
			materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1},
			materialsByPub: make(map[string]*generationKeyMaterial),
		}
		anchorItems := []*rtypes.CrossChainGenerationInfo{{
			Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
			PkScript: mat0.PkScript,
		}, {
			Generation: 1, Pubkey: mat1.pubBytes(), TssAddress: mat1.Address.EncodeAddress(),
			PkScript: mat1.PkScript,
		}}
		var committed *rtypes.CommitDKG
		absent := true
		deps := generationRotationDeps{
			symbols: []string{"RGB20_NEW"},
			queryGenerations: func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error) {
				if symbol == rtypes.BTCSymbol {
					return anchorItems, nil
				}
				if absent {
					return nil, fmt.Errorf("%w", errCrossChainInfoNotOnChain)
				}
				return []*rtypes.CrossChainGenerationInfo{{
					Generation: 1, Pubkey: mat1.pubBytes(), TssAddress: mat1.Address.EncodeAddress(),
					PkScript: mat1.PkScript,
				}}, nil
			},
			queryInfo: func(string) (*rtypes.CrossChainInfo, error) {
				if absent {
					return nil, fmt.Errorf("%w", errCrossChainInfoNotOnChain)
				}
				return &rtypes.CrossChainInfo{
					TssAddress: mat1.Address.EncodeAddress(), PkScript: mat1.PkScript,
					Pubkey: mat1.pubBytes(), Generation: 1,
				}, nil
			},
			submitDKG: func(_ string, _ string, payload *rtypes.CommitDKG) (string, error) {
				committed = payload
				absent = false
				return "dkg", nil
			},
			submit: func(string, string, types.Message) (string, error) {
				t.Fatal("missing symbol onboarded at target generation must not submit rotation applies")
				return "", nil
			},
		}
		require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
		require.NotNil(t, committed)
		require.Equal(t, mat1.pubBytes(), committed.GetPubkey())
		require.Equal(t, mat1.Address.EncodeAddress(), committed.GetDkgAddress())
	})

	t.Run("missing symbol without usable target material fails closed", func(t *testing.T) {
		publicOnly := *mat1
		publicOnly.Refresh = nil
		svc := &tssService{
			cfg:            tssConfig{Generation: 1, RotationActivationHeight: 12000},
			materialsByGen: map[uint64]*generationKeyMaterial{1: mat1},
			materialsByPub: make(map[string]*generationKeyMaterial),
		}
		anchorItems := []*rtypes.CrossChainGenerationInfo{{
			Generation: 1, Pubkey: mat1.pubBytes(), TssAddress: mat1.Address.EncodeAddress(),
			PkScript: mat1.PkScript,
		}}
		deps := generationRotationDeps{
			symbols: []string{"RGB20_NEW"},
			queryGenerations: func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error) {
				if symbol == rtypes.BTCSymbol {
					return anchorItems, nil
				}
				return nil, fmt.Errorf("%w", errCrossChainInfoNotOnChain)
			},
			queryInfo: func(string) (*rtypes.CrossChainInfo, error) {
				return nil, fmt.Errorf("%w", errCrossChainInfoNotOnChain)
			},
			submitDKG: func(string, string, *rtypes.CommitDKG) (string, error) {
				t.Fatal("must not commit without usable target material")
				return "", nil
			},
			submit: func(string, string, types.Message) (string, error) { return "", nil },
		}
		err := svc.verifyGenerationOnChainWith(&publicOnly, deps)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})
}

// Test_restartPersistedGenerationFailsClosed covers the restart path follow-up: a previously
// persisted generation>0 key material that the chain has not accepted must be refused again on
// startup (activation height unset, generation/pubkey mismatch, rejected apply), instead of
// loading material and marking DKG complete.
func Test_restartPersistedGenerationFailsClosed(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "restart-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "restart-new"), &chaincfg.RegressionNetParams)
	other := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "restart-other"), &chaincfg.RegressionNetParams)
	item0 := &rtypes.CrossChainGenerationInfo{Generation: 0, Pubkey: mat0.pubBytes()}

	persisted := func(activation int64) *tssService {
		return &tssService{
			cfg:            tssConfig{Generation: 1, RotationActivationHeight: activation},
			materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1},
			materialsByPub: make(map[string]*generationKeyMaterial),
		}
	}
	depsFor := func(items []*rtypes.CrossChainGenerationInfo,
		submit func(string, string, types.Message) (string, error)) generationRotationDeps {
		return generationRotationDeps{
			symbols: []string{rtypes.BTCSymbol},
			queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
				return items, nil
			},
			submit: submit,
		}
	}

	t.Run("rotationActivationHeight unset refuses on restart", func(t *testing.T) {
		err := persisted(0).verifyGenerationOnChainWith(mat1,
			depsFor([]*rtypes.CrossChainGenerationInfo{item0}, func(string, string, types.Message) (string, error) {
				t.Fatal("must not submit without an activation height")
				return "", nil
			}))
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
		require.Contains(t, err.Error(), "rotationActivationHeight")
	})

	t.Run("chain generation with different pubkey refuses on restart", func(t *testing.T) {
		items := []*rtypes.CrossChainGenerationInfo{
			item0,
			{Generation: 1, Pubkey: other.pubBytes()},
		}
		err := persisted(12000).verifyGenerationOnChainWith(mat1,
			depsFor(items, func(string, string, types.Message) (string, error) {
				t.Fatal("must not submit against a conflicting on-chain generation")
				return "", nil
			}))
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})

	t.Run("rejected apply refuses on restart", func(t *testing.T) {
		err := persisted(12000).verifyGenerationOnChainWith(mat1,
			depsFor([]*rtypes.CrossChainGenerationInfo{item0}, func(string, string, types.Message) (string, error) {
				return "", errors.New("threshold rotation generation invalid")
			}))
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})

	t.Run("non-sequential target refuses on restart", func(t *testing.T) {
		// Target generation 2 without local intermediate generation 1 material: the chain
		// cannot be advanced sequentially, so verification must refuse.
		svc := &tssService{
			cfg:            tssConfig{Generation: 2, RotationActivationHeight: 12000},
			materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 2: mat2ForRestart(t)},
			materialsByPub: make(map[string]*generationKeyMaterial),
		}
		err := svc.verifyGenerationOnChainWith(svc.materialForGeneration(2),
			depsFor([]*rtypes.CrossChainGenerationInfo{item0}, func(string, string, types.Message) (string, error) {
				t.Fatal("must not submit a skipped generation")
				return "", nil
			}))
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})
}

func mat2ForRestart(t *testing.T) *generationKeyMaterial {
	t.Helper()
	return generationMaterialFromFixture(t, 2,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "restart-gen2"), &chaincfg.RegressionNetParams)
}

// Test_verifyGenerationOnChain_missingSymbolGeneration2 verifies direct latest-generation
// onboarding: a missing symbol with target generation 2 is established by ONE CommitDKG with the
// generation 2 target material when BTC already records generation 2 with that exact anchor key
// material; no generation 0 commit and no sequential rotation applies are replayed. It also
// covers waiting while BTC has not reached generation 2, and refusing when the BTC anchor is
// ahead or carries different key material.
func Test_verifyGenerationOnChain_missingSymbolGeneration2(t *testing.T) {
	oldCommit := commitDKGRetryInterval
	commitDKGRetryInterval = time.Millisecond
	defer func() { commitDKGRetryInterval = oldCommit }()

	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "q1-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "q1-mid"), &chaincfg.RegressionNetParams)
	mat2 := generationMaterialFromFixture(t, 2,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "q1-new"), &chaincfg.RegressionNetParams)
	other2 := generationMaterialFromFixture(t, 2,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "q1-other2"), &chaincfg.RegressionNetParams)
	other3 := generationMaterialFromFixture(t, 3,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "q1-other3"), &chaincfg.RegressionNetParams)
	svc := &tssService{
		cfg:            tssConfig{Generation: 2, RotationActivationHeight: 12000},
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1, 2: mat2},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}

	const symbol = "RGB20_NEW"
	genItem := func(gen uint64, mat *generationKeyMaterial) *rtypes.CrossChainGenerationInfo {
		return &rtypes.CrossChainGenerationInfo{
			Generation: gen, Pubkey: mat.pubBytes(),
			TssAddress: mat.Address.EncodeAddress(), PkScript: mat.PkScript,
		}
	}
	btcItems := []*rtypes.CrossChainGenerationInfo{
		genItem(0, mat0), genItem(1, mat1), genItem(2, mat2),
	}

	t.Run("single CommitDKG at target generation with BTC anchor", func(t *testing.T) {
		absent := true
		var items []*rtypes.CrossChainGenerationInfo
		var committed []*rtypes.CommitDKG
		deps := generationRotationDeps{
			symbols: []string{symbol},
			queryGenerations: func(sym string) ([]*rtypes.CrossChainGenerationInfo, error) {
				if sym == rtypes.BTCSymbol {
					return btcItems, nil
				}
				if absent {
					return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, sym)
				}
				return items, nil
			},
			queryInfo: func(sym string) (*rtypes.CrossChainInfo, error) {
				if absent {
					return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, sym)
				}
				return &rtypes.CrossChainInfo{
					TssAddress: mat2.Address.EncodeAddress(),
					PkScript:   mat2.PkScript,
					Pubkey:     mat2.pubBytes(),
					Generation: 2,
				}, nil
			},
			submitDKG: func(_ string, _ string, payload *rtypes.CommitDKG) (string, error) {
				committed = append(committed, payload)
				absent = false
				items = []*rtypes.CrossChainGenerationInfo{genItem(2, mat2)}
				return "dkg-tx", nil
			},
			submit: func(string, string, types.Message) (string, error) {
				t.Fatal("direct target onboarding must not submit rotation applies")
				return "", nil
			},
			submittedApplies: make(map[string]time.Time),
		}

		require.NoError(t, svc.verifyGenerationOnChainWith(mat2, deps))
		require.Len(t, committed, 1)
		require.Equal(t, mat2.pubBytes(), committed[0].GetPubkey())
		require.Equal(t, mat2.Address.EncodeAddress(), committed[0].GetDkgAddress())
		require.Equal(t, mat2.PkScript, committed[0].GetPkScript())

		// Verification succeeds again without resubmitting.
		require.NoError(t, svc.verifyGenerationOnChainWith(mat2, deps))
		require.Len(t, committed, 1)
	})

	t.Run("waits retryably while BTC anchor lacks target generation", func(t *testing.T) {
		deps := generationRotationDeps{
			symbols: []string{symbol},
			queryGenerations: func(sym string) ([]*rtypes.CrossChainGenerationInfo, error) {
				if sym == rtypes.BTCSymbol {
					return []*rtypes.CrossChainGenerationInfo{genItem(0, mat0), genItem(1, mat1)}, nil
				}
				return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, sym)
			},
			queryInfo: func(string) (*rtypes.CrossChainInfo, error) {
				return nil, fmt.Errorf("%w", errCrossChainInfoNotOnChain)
			},
			submitDKG: func(string, string, *rtypes.CommitDKG) (string, error) {
				t.Fatal("must not commit before BTC anchor records the target generation")
				return "", nil
			},
			submit: func(string, string, types.Message) (string, error) { return "", nil },
		}
		err := svc.verifyGenerationOnChainWith(mat2, deps)
		require.Error(t, err)
		var refusal *errGenerationDKGRefused
		require.False(t, errors.As(err, &refusal), "waiting for BTC anchor must be retryable, not fatal")
		require.Contains(t, err.Error(), "BTC anchor generation 2 not yet active")
	})

	t.Run("waits retryably while target BTC generation is pending", func(t *testing.T) {
		pendingGen2 := genItem(2, mat2)
		pendingGen2.Status = "pending"
		pendingGen2.ActivationHeight = 1200
		deps := generationRotationDeps{
			symbols: []string{symbol},
			queryGenerations: func(sym string) ([]*rtypes.CrossChainGenerationInfo, error) {
				if sym == rtypes.BTCSymbol {
					return []*rtypes.CrossChainGenerationInfo{genItem(0, mat0), genItem(1, mat1), pendingGen2}, nil
				}
				return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, sym)
			},
			queryHeight: func() (int64, error) { return 1000, nil },
			submitDKG: func(string, string, *rtypes.CommitDKG) (string, error) {
				t.Fatal("must not commit while the target BTC generation is still pending")
				return "", nil
			},
			submit: func(string, string, types.Message) (string, error) { return "", nil },
		}
		err := svc.verifyGenerationOnChainWith(mat2, deps)
		require.Error(t, err)
		var refusal *errGenerationDKGRefused
		require.False(t, errors.As(err, &refusal), "pending BTC anchor must be retryable wait, not fatal")
		require.Contains(t, err.Error(), "not yet active")
	})

	t.Run("refuses when BTC anchor is ahead", func(t *testing.T) {
		deps := generationRotationDeps{
			symbols: []string{symbol},
			queryGenerations: func(sym string) ([]*rtypes.CrossChainGenerationInfo, error) {
				if sym == rtypes.BTCSymbol {
					return []*rtypes.CrossChainGenerationInfo{
						genItem(0, mat0), genItem(1, mat1), genItem(2, mat2), genItem(3, other3),
					}, nil
				}
				return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, sym)
			},
			submitDKG: func(string, string, *rtypes.CommitDKG) (string, error) {
				t.Fatal("must not commit when BTC anchor is ahead")
				return "", nil
			},
			submit: func(string, string, types.Message) (string, error) { return "", nil },
		}
		err := svc.verifyGenerationOnChainWith(mat2, deps)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})

	t.Run("refuses when BTC anchor key material mismatches", func(t *testing.T) {
		deps := generationRotationDeps{
			symbols: []string{symbol},
			queryGenerations: func(sym string) ([]*rtypes.CrossChainGenerationInfo, error) {
				if sym == rtypes.BTCSymbol {
					return []*rtypes.CrossChainGenerationInfo{genItem(0, mat0), genItem(1, mat1), genItem(2, other2)}, nil
				}
				return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, sym)
			},
			submitDKG: func(string, string, *rtypes.CommitDKG) (string, error) {
				t.Fatal("must not commit when BTC anchor key material mismatches")
				return "", nil
			},
			submit: func(string, string, types.Message) (string, error) { return "", nil },
		}
		err := svc.verifyGenerationOnChainWith(mat2, deps)
		var refusal *errGenerationDKGRefused
		require.ErrorAs(t, err, &refusal)
	})
}

// Test_generationDKGStartCheck_generation2AbsentSymbol verifies the pre-DKG gate accepts a
// fresh gen2 DKG even when a missing symbol has no local generation 2 material yet: the DKG
// creates that material, and the usable-material check runs after DKG before CommitDKG.
func Test_generationDKGStartCheck_generation2AbsentSymbol(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "q1-gate-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "q1-gate-mid"), &chaincfg.RegressionNetParams)
	mat2 := generationMaterialFromFixture(t, 2,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "q1-gate-new"), &chaincfg.RegressionNetParams)
	gen0Item := &rtypes.CrossChainGenerationInfo{
		Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
		PkScript: mat0.PkScript, Status: "active",
	}
	gen1Item := &rtypes.CrossChainGenerationInfo{
		Generation: 1, Pubkey: mat1.pubBytes(), TssAddress: mat1.Address.EncodeAddress(),
		PkScript: mat1.PkScript, Status: "active",
	}
	query := func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error) {
		if symbol == rtypes.BTCSymbol {
			// BTC already recorded generation 1, so generation 2 is the next sequential one.
			return []*rtypes.CrossChainGenerationInfo{gen0Item, gen1Item}, nil
		}
		return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, symbol)
	}

	withTarget := &tssService{materialsByGen: map[uint64]*generationKeyMaterial{2: mat2}}
	refusal, qerr := withTarget.generationDKGStartCheck(2, []string{rtypes.BTCSymbol, "RGB20_NEW"}, query)
	require.NoError(t, refusal)
	require.NoError(t, qerr)

	withoutTarget := &tssService{materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1}}
	refusal, qerr = withoutTarget.generationDKGStartCheck(2, []string{rtypes.BTCSymbol, "RGB20_NEW"}, query)
	require.NoError(t, refusal)
	require.NoError(t, qerr)
}

// Test_verifyGenerationOnChain_intermediateAcceptedResubmits covers F3 on the DKG retry loop:
// an accepted intermediate generation apply that never lands is resubmitted after the retry
// interval; immediate next rounds stay throttled (existing ordering behavior preserved).
func Test_verifyGenerationOnChain_intermediateAcceptedResubmits(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "f3-mid-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "f3-mid-1"), &chaincfg.RegressionNetParams)
	mat2 := generationMaterialFromFixture(t, 2,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "f3-mid-2"), &chaincfg.RegressionNetParams)
	svc := &tssService{
		cfg:            tssConfig{Generation: 2, RotationActivationHeight: 12000},
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1, 2: mat2},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	now := time.Unix(1_700_000_000, 0)
	item0 := &rtypes.CrossChainGenerationInfo{Generation: 0, Pubkey: mat0.pubBytes()}
	var applied []*rtypes.ThresholdRotationApply
	deps := generationRotationDeps{
		symbols: []string{rtypes.BTCSymbol},
		queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
			// Chain never records generation 1.
			return []*rtypes.CrossChainGenerationInfo{item0}, nil
		},
		submit: func(_ string, _ string, payload types.Message) (string, error) {
			apply, ok := payload.(*rtypes.ThresholdRotationApply)
			require.True(t, ok)
			applied = append(applied, apply)
			return "apply-tx", nil
		},
		submittedApplies: make(map[string]time.Time),
		now:              func() time.Time { return now },
		retryInterval:    time.Minute,
	}

	err := svc.verifyGenerationOnChainWith(mat2, deps)
	require.Error(t, err)
	require.Len(t, applied, 1)
	require.Equal(t, uint64(1), applied[0].GetGeneration())

	// Immediate next round stays throttled.
	err = svc.verifyGenerationOnChainWith(mat2, deps)
	require.Error(t, err)
	require.Len(t, applied, 1)

	// After the retry interval the accepted-but-unmined intermediate apply is resubmitted.
	now = now.Add(time.Minute)
	err = svc.verifyGenerationOnChainWith(mat2, deps)
	require.Error(t, err)
	require.Len(t, applied, 2)
	require.Equal(t, uint64(1), applied[1].GetGeneration())

	// Duplicate-tx rejection is treated as an accepted submission.
	deps.submit = func(_ string, _ string, payload types.Message) (string, error) {
		apply, ok := payload.(*rtypes.ThresholdRotationApply)
		require.True(t, ok)
		applied = append(applied, apply)
		return "", errors.New("ErrDupTx: duplicate transaction")
	}
	now = now.Add(time.Minute)
	err = svc.verifyGenerationOnChainWith(mat2, deps)
	require.Error(t, err)
	require.Len(t, applied, 3)
	var refusal *errGenerationDKGRefused
	require.False(t, errors.As(err, &refusal), "duplicate must not be a permanent refusal")
}

// Test_rotationActivationHeightDeterministicAndTimelocked covers N1: activation heights are
// derived from chain state, strictly increase per generation, and satisfy the executor
// timelock at apply and at a later approval, while nearby heights agree deterministically.
func Test_rotationActivationHeightDeterministicAndTimelocked(t *testing.T) {
	const height = int64(1000)
	a := computeRotationActivationHeight(12000, 0, height, true)
	b := computeRotationActivationHeight(12000, 0, height+1, true)
	require.Equal(t, a, b, "nodes observing adjacent heights must compute the same activation")
	require.Greater(t, a, int64(0))
	require.GreaterOrEqual(t, a, height+rotationActivationTimelockBlocks)
	require.GreaterOrEqual(t, a, height+1+rotationActivationTimelockBlocks)
	require.GreaterOrEqual(t, a, height+rotationActivationLeadBlocks,
		"must leave approval headroom beyond the apply timelock")

	z1 := computeRotationActivationHeight(12000, 0, 100002, true)
	z2 := computeRotationActivationHeight(12000, 0, 100003, true)
	require.Equal(t, z1, z2)

	next := computeRotationActivationHeight(12000, a, height+100, true)
	require.Greater(t, next, a, "next generation activation must be strictly greater")
	require.GreaterOrEqual(t, next, height+100+rotationActivationTimelockBlocks)
	// Previous activation remains the deterministic anchor once it dominates.
	anchored := computeRotationActivationHeight(12000, z1, height, true)
	require.Greater(t, anchored, z1)

	// Normal sequential catch-up: previous activation >= current height ⇒ prev+t, independent
	// of node tip (no height-grid rounding).
	prevFuture := int64(20000)
	for _, h := range []int64{1000, 1001, 19999, 20000} {
		got := computeRotationActivationHeight(12000, prevFuture, h, true)
		require.Equal(t, prevFuture+rotationActivationTimelockBlocks, got, "height=%d", h)
	}

	// Exact grid boundary: when the window was missed, a need equal to a multiple of the
	// timelock stays on that multiple (ceil must not advance an extra grid slot).
	h := rotationActivationTimelockBlocks // need = h + 2*t = 3*t
	got := computeRotationActivationHeight(0, 0, h, true)
	require.Equal(t, h+rotationActivationLeadBlocks, got)
	require.Zero(t, got%rotationActivationTimelockBlocks)
}

// Test_verifyGenerationOnChain_reusesAcceptedActivation covers N1 payload stability: an
// accepted-but-unrecorded apply must be resubmitted with the SAME activation height/applyId
// across retry ticks while the chosen height still satisfies the timelock; a new activation
// is computed only after the old one would violate currentHeight+timelock.
func Test_verifyGenerationOnChain_reusesAcceptedActivation(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "n1-reuse-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "n1-reuse-new"), &chaincfg.RegressionNetParams)
	svc := &tssService{
		cfg:            tssConfig{Generation: 1, RotationActivationHeight: 12000},
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	height := int64(1000)
	now := time.Unix(1_700_000_000, 0)
	var applied []*rtypes.ThresholdRotationApply
	deps := generationRotationDeps{
		symbols: []string{rtypes.BTCSymbol},
		queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
			return []*rtypes.CrossChainGenerationInfo{{
				Generation: 0, Pubkey: mat0.pubBytes(),
				TssAddress: mat0.Address.EncodeAddress(), PkScript: mat0.PkScript, Status: "active",
			}}, nil
		},
		queryHeight: func() (int64, error) { return height, nil },
		submit: func(_ string, _ string, payload types.Message) (string, error) {
			apply, ok := payload.(*rtypes.ThresholdRotationApply)
			require.True(t, ok)
			applied = append(applied, apply)
			return "apply-tx", nil
		},
		submittedApplies:    make(map[string]time.Time),
		selectedActivations: make(map[string]int64),
		now:                 func() time.Time { return now },
		retryInterval:       time.Minute,
	}

	// Height 1000 misses the old window ⇒ first chosen activation is the grid slot 43200.
	require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
	require.Len(t, applied, 1)
	firstActivation := applied[0].GetActivationHeight()
	require.Equal(t, 3*rotationActivationTimelockBlocks, firstActivation)

	// After the retry interval the node observes height 15000: recomputing from height would
	// produce a new grid slot (57600), but the chosen 43200 is still >= height+timelock, so
	// the retry must reuse the same activation and apply payload.
	height = 15000
	now = now.Add(time.Minute)
	require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
	require.Len(t, applied, 2)
	require.Equal(t, firstActivation, applied[1].GetActivationHeight(),
		"retry must reuse chosen activation instead of recomputing at a grid boundary")
	require.Equal(t, applied[0].GetPubkey(), applied[1].GetPubkey())

	// At height 40000 the old 43200 would violate 40000+timelock ⇒ recompute a new activation.
	height = 40000
	now = now.Add(time.Minute)
	require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
	require.Len(t, applied, 3)
	require.Greater(t, applied[2].GetActivationHeight(), firstActivation)
	require.GreaterOrEqual(t, applied[2].GetActivationHeight(),
		height+rotationActivationTimelockBlocks)
}

// Test_verifyGenerationOnChain_SequentialCatchupTimelock covers N1 end to end with a
// submit stub that enforces the executor's validateRotationApplyState rules: activation must
// be strictly increasing and >= current height + timelock at both apply and a simulated later
// approval height. Successive generations gen1 -> gen2 -> gen3 must be submitted and recorded.
func Test_verifyGenerationOnChain_SequentialCatchupTimelock(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "n1-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "n1-1"), &chaincfg.RegressionNetParams)
	mat2 := generationMaterialFromFixture(t, 2,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "n1-2"), &chaincfg.RegressionNetParams)
	mat3 := generationMaterialFromFixture(t, 3,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "n1-3"), &chaincfg.RegressionNetParams)
	svc := &tssService{
		cfg: tssConfig{Generation: 3, RotationActivationHeight: 12000},
		materialsByGen: map[uint64]*generationKeyMaterial{
			0: mat0, 1: mat1, 2: mat2, 3: mat3,
		},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}

	items := []*rtypes.CrossChainGenerationInfo{{
		Generation: 0, Pubkey: mat0.pubBytes(),
		TssAddress: mat0.Address.EncodeAddress(), PkScript: mat0.PkScript,
		ActivationHeight: 0, Status: "active",
	}}
	height := int64(1000)
	timelock := rotationActivationTimelockBlocks
	var submitted []*rtypes.ThresholdRotationApply
	pending := make(map[uint64]*rtypes.ThresholdRotationApply)

	latest := func() *rtypes.CrossChainGenerationInfo {
		var out *rtypes.CrossChainGenerationInfo
		for _, it := range items {
			if out == nil || it.GetGeneration() > out.GetGeneration() {
				out = it
			}
		}
		return out
	}

	deps := generationRotationDeps{
		symbols: []string{rtypes.BTCSymbol},
		queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
			return items, nil
		},
		queryHeight:         func() (int64, error) { return height, nil },
		submittedApplies:    make(map[string]time.Time),
		selectedActivations: make(map[string]int64),
		retryInterval:       time.Millisecond,
		submit: func(_ string, _ string, payload types.Message) (string, error) {
			apply, ok := payload.(*rtypes.ThresholdRotationApply)
			require.True(t, ok)
			prev := latest()
			if apply.GetGeneration() != prev.GetGeneration()+1 {
				return "", fmt.Errorf("threshold rotation generation invalid: got %d want %d",
					apply.GetGeneration(), prev.GetGeneration()+1)
			}
			if apply.GetActivationHeight() <= prev.GetActivationHeight() {
				return "", fmt.Errorf("threshold rotation activation height invalid: %d <= previous %d",
					apply.GetActivationHeight(), prev.GetActivationHeight())
			}
			if apply.GetActivationHeight() < height+timelock {
				return "", fmt.Errorf("threshold rotation activation height invalid: %d < height %d + timelock %d",
					apply.GetActivationHeight(), height, timelock)
			}
			submitted = append(submitted, apply)
			pending[apply.GetGeneration()] = apply
			return fmt.Sprintf("apply-tx-%d", apply.GetGeneration()), nil
		},
	}
	approve := func(gen uint64) {
		t.Helper()
		apply := pending[gen]
		require.NotNil(t, apply, "generation %d must have a pending apply", gen)
		// Approval executes at a later height; the executor re-checks the timelock.
		height += 100
		prev := latest()
		require.Greater(t, apply.GetActivationHeight(), prev.GetActivationHeight(),
			"approval: activation must exceed previous generation")
		require.GreaterOrEqual(t, apply.GetActivationHeight(), height+timelock,
			"approval height %d must remain inside the timelock headroom", height)
		items = append(items, &rtypes.CrossChainGenerationInfo{
			Generation:       apply.GetGeneration(),
			TssAddress:       apply.GetTssAddress(),
			PkScript:         append([]byte(nil), apply.GetPkScript()...),
			Pubkey:           append([]byte(nil), apply.GetPubkey()...),
			ActivationHeight: apply.GetActivationHeight(),
			Status:           "pending",
		})
	}

	for gen := uint64(1); gen <= 3; gen++ {
		deps.now = func() time.Time { return time.Unix(1_700_000_000+height, 0) }
		err := svc.verifyGenerationOnChainWith(mat3, deps)
		if gen < 3 {
			require.Error(t, err, "intermediate generation %d apply must report retryable incomplete", gen)
		} else {
			require.NoError(t, err, "target generation 3 apply accepted")
		}
		require.Len(t, submitted, int(gen), "generation %d must be submitted sequentially", gen)
		require.Equal(t, gen, submitted[gen-1].GetGeneration())
		approve(gen)
	}

	// Once generation 3 is recorded on chain, no further apply is submitted.
	deps.now = func() time.Time { return time.Unix(1_700_000_000+height, 0) }
	require.NoError(t, svc.verifyGenerationOnChainWith(mat3, deps))
	require.Len(t, submitted, 3, "recorded target generation must not be resubmitted")
}

// Test_generationDKGStartCheck_absentSymbolDoesNotRequireLocalMaterial reproduces the pre-DKG
// deadlock: local gen0 material exists, cfg.Generation=1 (target material absent by definition,
// because the DKG is about to create it), and a new symbol has no CrossChainInfo yet. The gate
// must allow the DKG to start; the usable-material check runs only after DKG, in the absent
// CommitDKG path (see the post-DKG public-only refusal test in Test_verifyGenerationOnChain).
func Test_generationDKGStartCheck_absentSymbolDoesNotRequireLocalMaterial(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "gate-deadlock-0"), &chaincfg.RegressionNetParams)
	gen0Item := &rtypes.CrossChainGenerationInfo{
		Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
		PkScript: mat0.PkScript, Status: "active",
	}
	query := func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error) {
		if symbol == rtypes.BTCSymbol {
			return []*rtypes.CrossChainGenerationInfo{gen0Item}, nil
		}
		return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, symbol)
	}
	svc := &tssService{
		cfg:            tssConfig{Generation: 1},
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0},
	}

	// Direct gate check plus the full production ensureGenerationDKGAllowed path with an
	// active fork gate and a chain query answering BTC=gen0 / new symbol=absent.
	refusal, qerr := svc.generationDKGStartCheck(1, []string{rtypes.BTCSymbol, "RGB20_NEW"}, query)
	require.NoError(t, refusal)
	require.NoError(t, qerr)

	chain := &typesmocks.Chain33Client{}
	chain.On("QueryChain", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
			req := &rtypes.ReqCrossChainGenerations{}
			require.NoError(t, types.Decode(in.GetParam(), req))
			list := &rtypes.CrossChainGenerations{AssetSymbol: req.GetAssetSymbol()}
			if req.GetAssetSymbol() == rtypes.BTCSymbol {
				list.Items = []*rtypes.CrossChainGenerationInfo{gen0Item}
			}
			return &types.Reply{IsOk: true, Msg: types.Encode(list)}, nil
		})
	svc.client = &neutrinoClient{
		ctx:               context.Background(),
		cfg:               config{Rgb20: rgb20Config{Contracts: []rgb20Contract{{Symbol: "RGB20_NEW"}}}},
		mainChainGrpc:     chain,
		mainChainForkGate: newTestActiveForkGate(),
	}
	require.NoError(t, svc.ensureGenerationDKGAllowed(1))
}

// Test_targetGenerationApplyRetry_AcceptedButUnrecorded covers the F3 follow-up: an accepted
// target generation apply is not terminal. A background retry loop resubmits the same apply
// after the retry interval while the chain has not recorded the generation, suppresses
// duplicate loops per symbol:generation, stops once the target generation is recorded, and
// honors context cancellation.
func Test_targetGenerationApplyRetry_AcceptedButUnrecorded(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "bg-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "bg-new"), &chaincfg.RegressionNetParams)
	gen0Item := &rtypes.CrossChainGenerationInfo{
		Generation: 0, Pubkey: mat0.pubBytes(),
		TssAddress: mat0.Address.EncodeAddress(), PkScript: mat0.PkScript, Status: "active",
	}
	gen1Item := &rtypes.CrossChainGenerationInfo{
		Generation: 1, Pubkey: mat1.pubBytes(),
		TssAddress: mat1.Address.EncodeAddress(), PkScript: mat1.PkScript, Status: "pending",
	}

	t.Run("resubmits until recorded then stops", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		svc := &tssService{client: &neutrinoClient{ctx: ctx}, cfg: tssConfig{RotationActivationHeight: 15000}}
		var mu sync.Mutex
		items := []*rtypes.CrossChainGenerationInfo{gen0Item}
		var submitted []*rtypes.ThresholdRotationApply
		deps := generationRotationDeps{
			symbols: []string{rtypes.BTCSymbol},
			queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
				mu.Lock()
				defer mu.Unlock()
				return append([]*rtypes.CrossChainGenerationInfo(nil), items...), nil
			},
			queryHeight: func() (int64, error) { return 1000, nil },
			submit: func(_ string, _ string, payload types.Message) (string, error) {
				apply, ok := payload.(*rtypes.ThresholdRotationApply)
				require.True(t, ok)
				mu.Lock()
				submitted = append(submitted, apply)
				mu.Unlock()
				return "tx", nil
			},
			retryInterval:    5 * time.Millisecond,
			submittedApplies: make(map[string]time.Time),
		}

		// Initial verification accepts the target apply and returns success (does not block
		// startup on governance approval).
		require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
		require.Len(t, submitted, 1)

		svc.startTargetGenerationApplyRetry(mat1, deps)
		svc.startTargetGenerationApplyRetry(mat1, deps) // duplicate loop must be suppressed
		key := generationSubmitKey(rtypes.BTCSymbol, 1)
		require.True(t, svc.hasTargetRetryKey(key))
		require.False(t, svc.claimTargetRetryKey(key), "one retry loop per symbol:generation")

		// Accepted is not terminal: the same apply is resubmitted after the retry interval.
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(submitted) >= 2
		}, 2*time.Second, 5*time.Millisecond, "accepted-but-unrecorded target apply must be resubmitted")
		mu.Lock()
		require.Equal(t, submitted[0].GetGeneration(), submitted[1].GetGeneration())
		require.Equal(t, submitted[0].GetActivationHeight(), submitted[1].GetActivationHeight())
		require.Equal(t, submitted[0].GetPubkey(), submitted[1].GetPubkey())
		mu.Unlock()

		// Keeps retrying across intervals.
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(submitted) >= 3
		}, 2*time.Second, 5*time.Millisecond)

		// Once the chain records the target generation, the loop exits and stops resubmitting.
		mu.Lock()
		items = append(items, gen1Item)
		mu.Unlock()
		require.Eventually(t, func() bool { return !svc.hasTargetRetryKey(key) },
			2*time.Second, 5*time.Millisecond, "retry loop must stop once target generation is recorded")
		mu.Lock()
		count := len(submitted)
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		require.Equal(t, count, len(submitted), "no resubmission after target generation is recorded")
		mu.Unlock()
	})

	t.Run("context cancellation stops retry loop", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		svc := &tssService{client: &neutrinoClient{ctx: ctx}, cfg: tssConfig{RotationActivationHeight: 15000}}
		var mu sync.Mutex
		count := 0
		deps := generationRotationDeps{
			symbols: []string{rtypes.BTCSymbol},
			queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
				return []*rtypes.CrossChainGenerationInfo{gen0Item}, nil
			},
			queryHeight: func() (int64, error) { return 1000, nil },
			submit: func(_ string, _ string, payload types.Message) (string, error) {
				mu.Lock()
				count++
				mu.Unlock()
				return "tx", nil
			},
			retryInterval:    5 * time.Millisecond,
			submittedApplies: make(map[string]time.Time),
		}
		require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
		svc.startTargetGenerationApplyRetry(mat1, deps)
		key := generationSubmitKey(rtypes.BTCSymbol, 1)
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return count >= 2
		}, 2*time.Second, 5*time.Millisecond)
		cancel()
		require.Eventually(t, func() bool { return !svc.hasTargetRetryKey(key) },
			2*time.Second, 5*time.Millisecond, "context cancellation must stop the retry loop")
		mu.Lock()
		stoppedAt := count
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		require.Equal(t, stoppedAt, count, "cancelled retry loop must not submit again")
		mu.Unlock()
	})
}

// Test_isDuplicateRotationSubmitError_OnlyCanonicalErrDupTx ensures only chain33 ErrDupTx
// (sentinel or gRPC-wrapped text) is treated as an idempotent duplicate; a deterministic
// executor error whose text merely contains "duplicate" must not be swallowed.
func Test_isDuplicateRotationSubmitError_OnlyCanonicalErrDupTx(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "bare duplicate text", err: errors.New("duplicate transaction"), want: false},
		{name: "business error containing duplicate", err: errors.New("duplicate asset symbol"), want: false},
		{name: "sentinel ErrDupTx", err: types.ErrDupTx, want: true},
		{name: "wrapped ErrDupTx", err: fmt.Errorf("submit: %w", types.ErrDupTx), want: true},
		{name: "text ErrDupTx with suffix", err: errors.New("ErrDupTx: duplicate transaction"), want: true},
		{name: "grpc desc ErrDupTx", err: status.Error(codes.Unknown, types.ErrDupTx.Error()), want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isDuplicateRotationSubmitError(tc.err))
		})
	}
}

// Test_checkAbsentSymbolAnchor_nilTarget ensures a nil target material is refused without
// dereferencing it, while still keeping the target generation in the refusal when only the
// public key is missing.
func Test_checkAbsentSymbolAnchor_nilTarget(t *testing.T) {
	err := checkAbsentSymbolAnchor("RGB20_NEW", nil, nil, nil)
	require.Error(t, err)
	var refusal *errGenerationDKGRefused
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, "RGB20_NEW", refusal.Symbol)
	require.Equal(t, uint64(0), refusal.Generation)
	require.Equal(t, "target generation material is missing", refusal.Reason)

	err = checkAbsentSymbolAnchor("RGB20_NEW", &generationKeyMaterial{Generation: 3}, nil, nil)
	require.Error(t, err)
	var keyRefusal *errGenerationDKGRefused
	require.ErrorAs(t, err, &keyRefusal)
	require.Equal(t, uint64(3), keyRefusal.Generation)
	require.Equal(t, "target generation material is missing", keyRefusal.Reason)
}

// Test_recordedSignersOnlineForGeneration_F1Regression pins the F1 fix: the confirm round must
// reuse exactly the signers recorded with the signed payout record. [A,B,C] is a valid Birkhoff
// combination while current connected peers are [A,B,D] (C offline): it must fail naming C and
// never silently substitute D.
func Test_recordedSignersOnlineForGeneration_F1Regression(t *testing.T) {
	bks := bksFromRanks(map[string]uint32{
		"peer-a": 0,
		"peer-b": 1,
		"peer-c": 1,
		"peer-d": 1,
	})
	recorded := []string{"peer-a", "peer-b", "peer-c"}

	// C offline, D online: must error and name the missing recorded signer C.
	got, err := recordedSignersOnlineForGeneration(recorded, []string{"peer-a", "peer-b", "peer-d"}, bks, 3)
	require.Error(t, err)
	require.Contains(t, err.Error(), "peer-c", "error must identify the missing recorded signer")
	require.Nil(t, got, "must never substitute another online peer")

	// All recorded signers online: exact recorded set in recorded order.
	got, err = recordedSignersOnlineForGeneration(recorded, []string{"peer-d", "peer-c", "peer-b", "peer-a"}, bks, 3)
	require.NoError(t, err)
	require.Equal(t, recorded, got)

	reordered := []string{"peer-c", "peer-a", "peer-b"}
	got, err = recordedSignersOnlineForGeneration(reordered, []string{"peer-a", "peer-b", "peer-c"}, bks, 3)
	require.NoError(t, err)
	require.Equal(t, reordered, got, "recorded order must be preserved")

	// Invalid recorded combination: [B,C,D] has no rank-0 signer.
	got, err = recordedSignersOnlineForGeneration([]string{"peer-b", "peer-c", "peer-d"},
		[]string{"peer-a", "peer-b", "peer-c", "peer-d"}, bks, 3)
	require.ErrorContains(t, err, "recorded payout signers invalid for generation")
	require.Nil(t, got)
}

// Test_waitForRecordedSignersForGeneration_validation checks the service method rejects an
// invalid recorded combination up front and preserves nil/nil when no key material exists.
func Test_waitForRecordedSignersForGeneration_validation(t *testing.T) {
	svc := &tssService{
		client: &neutrinoClient{ctx: context.Background()},
		cfg:    tssConfig{Threshold: 3},
		materialsByGen: map[uint64]*generationKeyMaterial{
			2: {
				Generation: 2,
				DKG: &cggmp.DKGResult{Bks: bksFromRanks(map[string]uint32{
					"peer-a": 0, "peer-b": 1, "peer-c": 1, "peer-d": 1,
				})},
				Refresh: &cggmp.RefreshResult{Share: []byte{0x01}},
			},
		},
	}
	got, err := svc.waitForRecordedSignersForGeneration(2,
		[]string{"peer-b", "peer-c", "peer-d"})
	require.ErrorContains(t, err, "recorded payout signers invalid for generation 2")
	require.Nil(t, got)

	// Unknown generation with no material keeps the legacy "no signers" path.
	empty := &tssService{client: &neutrinoClient{ctx: context.Background()},
		materialsByGen: map[uint64]*generationKeyMaterial{2: {}}}
	got, err = empty.waitForRecordedSignersForGeneration(2, []string{"peer-a", "peer-b", "peer-c"})
	require.NoError(t, err)
	require.Nil(t, got)
}

// Test_waitForRecordedSignersForGeneration_offlineReturnsError proves the confirm signer check
// performs one bounded peer fetch and returns an error for an offline recorded signer instead of
// looping forever.
func Test_waitForRecordedSignersForGeneration_offlineReturnsError(t *testing.T) {
	fetchCalls := 0
	svc := &tssService{
		client: &neutrinoClient{ctx: context.Background()},
		cfg:    tssConfig{Threshold: 3},
		materialsByGen: map[uint64]*generationKeyMaterial{
			2: {
				Generation: 2,
				DKG: &cggmp.DKGResult{Bks: bksFromRanks(map[string]uint32{
					"peer-a": 0, "peer-b": 1, "peer-c": 1, "peer-d": 1,
				})},
				Refresh: &cggmp.RefreshResult{Share: []byte{0x01}},
			},
		},
		fetchPeersFn: func(time.Duration) ([]*types.Peer, error) {
			fetchCalls++
			return []*types.Peer{{Name: "peer-a"}, {Name: "peer-b"}, {Name: "peer-d"}}, nil
		},
	}
	recorded := []string{"peer-a", "peer-b", "peer-c"}
	got, err := svc.waitForRecordedSignersForGeneration(2, recorded)
	require.Error(t, err)
	require.Contains(t, err.Error(), "peer-c")
	require.Nil(t, got)
	require.Equal(t, 1, fetchCalls, "must perform exactly one bounded peer fetch, not loop")

	// All recorded signers online returns the exact recorded set.
	svc.fetchPeersFn = func(time.Duration) ([]*types.Peer, error) {
		return []*types.Peer{{Name: "peer-d"}, {Name: "peer-c"}, {Name: "peer-b"}, {Name: "peer-a"}}, nil
	}
	got, err = svc.waitForRecordedSignersForGeneration(2, recorded)
	require.NoError(t, err)
	require.Equal(t, recorded, got)

	// Peer fetch error is propagated (bounded, no retry loop).
	svc.fetchPeersFn = func(time.Duration) ([]*types.Peer, error) {
		return nil, errors.New("p2p down")
	}
	got, err = svc.waitForRecordedSignersForGeneration(2, recorded)
	require.ErrorContains(t, err, "p2p down")
	require.Nil(t, got)
}

// Test_waitForSufficientSignersForMaterials_boundedWait proves the multi-generation signer
// wait returns a clear timeout error instead of looping forever when no connected signer
// combination satisfies every involved generation.
func Test_waitForSufficientSignersForMaterials_boundedWait(t *testing.T) {
	oldTimeout := psbtSignerWaitTimeout
	psbtSignerWaitTimeout = 50 * time.Millisecond
	defer func() { psbtSignerWaitTimeout = oldTimeout }()

	fetchCalls := 0
	svc := &tssService{
		client: &neutrinoClient{ctx: context.Background()},
		cfg:    tssConfig{Threshold: 3},
		materialsByGen: map[uint64]*generationKeyMaterial{
			2: {
				Generation: 2,
				DKG: &cggmp.DKGResult{Bks: bksFromRanks(map[string]uint32{
					"peer-a": 0, "peer-b": 1, "peer-c": 1, "peer-d": 1,
				})},
				Refresh: &cggmp.RefreshResult{Share: []byte{0x01}},
			},
		},
		fetchPeersFn: func(time.Duration) ([]*types.Peer, error) {
			fetchCalls++
			return []*types.Peer{{Name: "peer-a"}, {Name: "peer-b"}}, nil
		},
	}
	mat := svc.materialsByGen[2]
	start := time.Now()
	got, err := svc.waitForSufficientSignersForMaterials([]*generationKeyMaterial{mat})
	require.ErrorContains(t, err, "timed out")
	require.GreaterOrEqual(t, fetchCalls, 1)
	require.Less(t, time.Since(start), 2*time.Second)
	require.Nil(t, got)

	// A valid connected combination returns immediately.
	svc.fetchPeersFn = func(time.Duration) ([]*types.Peer, error) {
		return []*types.Peer{{Name: "peer-a"}, {Name: "peer-b"}, {Name: "peer-c"}, {Name: "peer-d"}}, nil
	}
	got, err = svc.waitForSufficientSignersForMaterials([]*generationKeyMaterial{mat})
	require.NoError(t, err)
	require.Len(t, got, 3)
}

// Test_waitForSufficientSignersForMaterials_legacyBranch checks the single-generation
// (no materialsByGen) branch keeps its existing "no tss signers available" error path.
func Test_waitForSufficientSignersForMaterials_legacyBranch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc := &tssService{client: &neutrinoClient{ctx: ctx}}
	got, err := svc.waitForSufficientSignersForMaterials([]*generationKeyMaterial{{Generation: 1}})
	require.ErrorContains(t, err, "no tss signers available")
	require.Nil(t, got)
}

// Test_appendGenerationMaterial checks dedupe by generation and sorted order.
func Test_appendGenerationMaterial(t *testing.T) {
	m0 := &generationKeyMaterial{Generation: 0}
	m1 := &generationKeyMaterial{Generation: 1}
	m2 := &generationKeyMaterial{Generation: 2}
	m1New := &generationKeyMaterial{Generation: 1}

	got := appendGenerationMaterial([]*generationKeyMaterial{m2, m0}, m1)
	require.Equal(t, []*generationKeyMaterial{m0, m1, m2}, got)

	// Duplicate generation replaces the existing entry, no duplicate entry remains.
	got = appendGenerationMaterial([]*generationKeyMaterial{m0, m1, m2}, m1New)
	require.Equal(t, []*generationKeyMaterial{m0, m1New, m2}, got)

	// Nil input material and nil entries are skipped safely.
	require.Equal(t, []*generationKeyMaterial{m0}, appendGenerationMaterial([]*generationKeyMaterial{m0}, nil))
	require.Equal(t, []*generationKeyMaterial{m0}, appendGenerationMaterial([]*generationKeyMaterial{m0, nil}, nil))
}

// Test_validateSignersForGeneration_rejectsInvalidLockSigners proves a signer set invalid for
// the withdrawal's lock generation is rejected, and multigen missing material fails closed.
func Test_validateSignersForGeneration_rejectsInvalidLockSigners(t *testing.T) {
	svc := &tssService{
		cfg: tssConfig{Threshold: 3},
		materialsByGen: map[uint64]*generationKeyMaterial{
			2: {
				Generation: 2,
				DKG: &cggmp.DKGResult{Bks: bksFromRanks(map[string]uint32{
					"peer-a": 0, "peer-b": 1, "peer-c": 1, "peer-d": 1,
				})},
				Refresh: &cggmp.RefreshResult{Share: []byte{0x01}},
			},
		},
	}
	require.NoError(t, svc.validateSignersForGeneration([]string{"peer-a", "peer-b", "peer-c"}, 2))
	err := svc.validateSignersForGeneration([]string{"peer-b", "peer-c", "peer-d"}, 2)
	require.ErrorContains(t, err, "invalid signers for generation 2")
	require.ErrorContains(t, err, "invalid birkhoff rank combination")
	// Missing generation in keyring-backed mode fails closed.
	require.ErrorContains(t, svc.validateSignersForGeneration([]string{"peer-a", "peer-b", "peer-c"}, 9),
		"no tss key material for generation 9")

	// Legacy single-generation mode with no material/Bks skips the check.
	legacy := &tssService{}
	require.NoError(t, legacy.validateSignersForGeneration([]string{"peer-a"}, 0))
}
