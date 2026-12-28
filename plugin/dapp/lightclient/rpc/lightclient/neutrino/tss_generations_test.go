package neutrino

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/33cn/chain33/system/crypto/tss"
	"github.com/33cn/chain33/system/crypto/tss/cggmp"
	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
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

// TestEnsureLoadedGenerationsOnChain_TargetGenerationMissingResubmits: restarting with local
// {gen0, gen1} and cfg.Generation=1 while the chain only records gen0 must re-submit the
// rotation apply for gen1; once gen1 is on chain it must not submit again.
func TestEnsureLoadedGenerationsOnChain_TargetGenerationMissingResubmits(t *testing.T) {
	oldGen := newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u", "ensure-old")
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
	tracked := make(map[string]bool)
	require.NoError(t, svc.ensureLoadedGenerationsOnChainWith(
		[]string{rtypes.BTCSymbol}, chainOnlyGen0, submit, tracked))
	require.Len(t, submitted, 1, "missing target generation must trigger a rotation apply")
	require.Equal(t, uint64(1), submitted[0].GetGeneration())
	require.Equal(t, mat1.pubBytes(), submitted[0].GetPubkey())
	require.Equal(t, int64(15000), submitted[0].GetActivationHeight())

	// The same retry pass while the apply awaits approval must not resubmit.
	require.NoError(t, svc.ensureLoadedGenerationsOnChainWith(
		[]string{rtypes.BTCSymbol}, chainOnlyGen0, submit, tracked))
	require.Len(t, submitted, 1, "an accepted apply must not be resubmitted before approval")

	// A failed submission is reported so the caller retries.
	failing := func(string, string, types.Message) (string, error) {
		return "", fmt.Errorf("mempool unavailable")
	}
	err := svc.ensureLoadedGenerationsOnChainWith(
		[]string{rtypes.BTCSymbol}, chainOnlyGen0, failing, make(map[string]bool))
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
	require.NoError(t, svc.ensureLoadedGenerationsOnChainWith(
		[]string{rtypes.BTCSymbol}, chainBoth, submit, nil))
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
		localGens []uint64
		wantErr   bool
	}{
		{name: "absent symbol gen 1 allowed with gen0 material", absent: true, targetGen: 1, localGens: []uint64{0}, wantErr: false},
		{name: "absent symbol gen 1 refused without gen0 material", absent: true, targetGen: 1, wantErr: true},
		{name: "absent symbol gen 2 allowed with gen0 and gen1 material", absent: true, targetGen: 2, localGens: []uint64{0, 1}, wantErr: false},
		{name: "absent symbol gen 2 refused without intermediate gen1 material", absent: true, targetGen: 2, localGens: []uint64{0}, wantErr: true},
		{name: "absent symbol gen 2 refused without gen0 material", absent: true, targetGen: 2, localGens: []uint64{1}, wantErr: true},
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
			local := make(map[uint64]bool)
			for _, g := range tc.localGens {
				local[g] = true
			}
			hasMaterial := func(gen uint64) bool { return local[gen] }
			err := validateGenerationDKGStart("BTC", tc.items, tc.absent, tc.targetGen, hasMaterial)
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
	gen0Item := &rtypes.CrossChainGenerationInfo{
		Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
		PkScript: mat0.PkScript, Status: "active",
	}
	svc := &tssService{materialsByGen: map[uint64]*generationKeyMaterial{0: mat0}}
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

// Test_ensureLoadedGenerationsOnChain_newSymbolGenGtZero covers I7: with tss.generation=1 a
// newly configured symbol has no CrossChainInfo; it must be established with an initial
// CommitDKG using local generation 0 material and then receive the rotation apply for the
// target generation.
func Test_ensureLoadedGenerationsOnChain_newSymbolGenGtZero(t *testing.T) {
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
			Generation:  0,
		}
		chainItems[payload.GetAssetSymbol()] = []*rtypes.CrossChainGenerationInfo{{
			Generation: 0, Pubkey: payload.GetPubkey(), TssAddress: payload.GetDkgAddress(),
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
	deps := generationEnsureDeps{
		queryGenerations: queryGenerations,
		queryInfo:        queryInfo,
		submitDKG:        submitDKG,
		submit:           submit,
	}
	symbols := []string{rtypes.BTCSymbol, "RGB20_NEW"}
	tracked := make(map[string]bool)
	require.NoError(t, svc.ensureLoadedGenerationsOnChainDeps(symbols, deps, tracked))

	require.Len(t, committed, 1, "the missing symbol must get an initial CommitDKG")
	require.Equal(t, "RGB20_NEW", committed[0].GetAssetSymbol())
	require.Equal(t, mat0.pubBytes(), committed[0].GetPubkey(),
		"initial CommitDKG must use local generation 0 material")
	require.Equal(t, mat0.Address.EncodeAddress(), committed[0].GetDkgAddress())

	require.Len(t, applied, 2, "both symbols need the target generation 1 rotation apply")
	bySymbol := map[string]*rtypes.ThresholdRotationApply{}
	for _, a := range applied {
		bySymbol[a.GetAssetSymbol()] = a
	}
	for _, symbol := range symbols {
		apply := bySymbol[symbol]
		require.NotNil(t, apply, "rotation apply for %s", symbol)
		require.Equal(t, uint64(1), apply.GetGeneration())
		require.Equal(t, mat1.pubBytes(), apply.GetPubkey())
		require.Equal(t, int64(15000), apply.GetActivationHeight())
	}

	// A retry pass before governance approval must not resubmit the accepted apply or the
	// CommitDKG (the symbol now exists on chain).
	require.NoError(t, svc.ensureLoadedGenerationsOnChainDeps(symbols, deps, tracked))
	require.Len(t, committed, 1)
	require.Len(t, applied, 2)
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
		require.Equal(t, int64(12000), applied.GetActivationHeight())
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

	t.Run("missing symbol established via gen0 CommitDKG then rotated", func(t *testing.T) {
		svc := &tssService{
			cfg:            tssConfig{Generation: 1, RotationActivationHeight: 12000},
			materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1},
			materialsByPub: make(map[string]*generationKeyMaterial),
		}
		var committed *rtypes.CommitDKG
		var applied *rtypes.ThresholdRotationApply
		absent := true
		deps := generationRotationDeps{
			symbols: []string{"RGB20_NEW"},
			queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
				if absent {
					return nil, fmt.Errorf("%w", errCrossChainInfoNotOnChain)
				}
				return []*rtypes.CrossChainGenerationInfo{{
					Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
					PkScript: mat0.PkScript,
				}}, nil
			},
			queryInfo: func(string) (*rtypes.CrossChainInfo, error) {
				if absent {
					return nil, fmt.Errorf("%w", errCrossChainInfoNotOnChain)
				}
				return &rtypes.CrossChainInfo{
					TssAddress: mat0.Address.EncodeAddress(), PkScript: mat0.PkScript,
					Pubkey: mat0.pubBytes(),
				}, nil
			},
			submitDKG: func(_ string, _ string, payload *rtypes.CommitDKG) (string, error) {
				committed = payload
				absent = false
				return "dkg", nil
			},
			submit: func(_ string, _ string, payload types.Message) (string, error) {
				apply, ok := payload.(*rtypes.ThresholdRotationApply)
				require.True(t, ok)
				applied = apply
				return "apply", nil
			},
		}
		require.NoError(t, svc.verifyGenerationOnChainWith(mat1, deps))
		require.NotNil(t, committed)
		require.Equal(t, mat0.pubBytes(), committed.GetPubkey())
		require.NotNil(t, applied)
		require.Equal(t, uint64(1), applied.GetGeneration())
		require.Equal(t, mat1.pubBytes(), applied.GetPubkey())
	})

	t.Run("missing symbol without gen0 material fails closed", func(t *testing.T) {
		svc := &tssService{
			cfg:            tssConfig{Generation: 1, RotationActivationHeight: 12000},
			materialsByGen: map[uint64]*generationKeyMaterial{1: mat1},
			materialsByPub: make(map[string]*generationKeyMaterial),
		}
		deps := generationRotationDeps{
			symbols: []string{"RGB20_NEW"},
			queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
				return nil, fmt.Errorf("%w", errCrossChainInfoNotOnChain)
			},
			queryInfo: func(string) (*rtypes.CrossChainInfo, error) {
				return nil, fmt.Errorf("%w", errCrossChainInfoNotOnChain)
			},
			submitDKG: func(string, string, *rtypes.CommitDKG) (string, error) {
				t.Fatal("must not commit without local generation 0 material")
				return "", nil
			},
			submit: func(string, string, types.Message) (string, error) { return "", nil },
		}
		err := svc.verifyGenerationOnChainWith(mat1, deps)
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

	t.Run("ensureLoaded treats unset activation height as failure", func(t *testing.T) {
		svc := persisted(0)
		deps := generationEnsureDeps{
			queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
				return []*rtypes.CrossChainGenerationInfo{item0}, nil
			},
			submit: func(string, string, types.Message) (string, error) {
				t.Fatal("must not submit without an activation height")
				return "", nil
			},
		}
		err := svc.ensureLoadedGenerationsOnChainDeps([]string{rtypes.BTCSymbol}, deps, nil)
		require.Error(t, err)
		require.ErrorIs(t, err, errRotationActivationNotConfigured)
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

// Test_verifyGenerationOnChain_missingSymbolGeneration2 tightens Q1: a missing symbol with
// target generation 2 is established via generation 0 CommitDKG, then walks sequential
// rotation applies: an accepted intermediate generation 1 apply must not be reported as
// success; only after the chain records generation 1 is generation 2 applied; once chain has
// generation 2 with the target pubkey verification succeeds without resubmitting.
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
	svc := &tssService{
		cfg:            tssConfig{Generation: 2, RotationActivationHeight: 12000},
		materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1, 2: mat2},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}

	const symbol = "RGB20_NEW"
	absent := true
	var items []*rtypes.CrossChainGenerationInfo
	var committed []*rtypes.CommitDKG
	var applied []*rtypes.ThresholdRotationApply

	deps := generationRotationDeps{
		symbols: []string{symbol},
		queryGenerations: func(string) ([]*rtypes.CrossChainGenerationInfo, error) {
			if absent {
				return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, symbol)
			}
			return items, nil
		},
		queryInfo: func(string) (*rtypes.CrossChainInfo, error) {
			if absent {
				return nil, fmt.Errorf("%w: %s", errCrossChainInfoNotOnChain, symbol)
			}
			return &rtypes.CrossChainInfo{
				TssAddress: mat0.Address.EncodeAddress(),
				PkScript:   mat0.PkScript,
				Pubkey:     mat0.pubBytes(),
				Generation: 0,
			}, nil
		},
		submitDKG: func(_ string, _ string, payload *rtypes.CommitDKG) (string, error) {
			committed = append(committed, payload)
			absent = false
			items = []*rtypes.CrossChainGenerationInfo{{
				Generation: 0, Pubkey: mat0.pubBytes(),
				TssAddress: mat0.Address.EncodeAddress(), PkScript: mat0.PkScript,
			}}
			return "dkg-tx", nil
		},
		submit: func(_ string, _ string, payload types.Message) (string, error) {
			apply, ok := payload.(*rtypes.ThresholdRotationApply)
			require.True(t, ok)
			applied = append(applied, apply)
			return "apply-tx", nil
		},
		submittedApplies: make(map[string]bool),
	}

	// First pass: CommitDKG creates gen0, then the next sequential apply (gen1) is submitted.
	// It must not succeed yet because the target (gen2) is not accepted.
	err := svc.verifyGenerationOnChainWith(mat2, deps)
	require.Error(t, err, "intermediate apply acceptance must not be treated as success")
	var refusal *errGenerationDKGRefused
	require.False(t, errors.As(err, &refusal), "intermediate await must be retryable, not fatal")
	require.Len(t, committed, 1)
	require.Equal(t, mat0.pubBytes(), committed[0].GetPubkey())
	require.Len(t, applied, 1)
	require.Equal(t, uint64(1), applied[0].GetGeneration())
	require.Equal(t, mat1.pubBytes(), applied[0].GetPubkey())

	// While gen1 is still awaiting on-chain recording the same intermediate apply is not
	// resubmitted and the next generation is not applied.
	err = svc.verifyGenerationOnChainWith(mat2, deps)
	require.Error(t, err)
	require.Len(t, applied, 1)

	// Once the chain records generation 1, the target generation 2 apply is submitted.
	items = append(items, &rtypes.CrossChainGenerationInfo{
		Generation: 1, Pubkey: mat1.pubBytes(),
		TssAddress: mat1.Address.EncodeAddress(), PkScript: mat1.PkScript,
	})
	require.NoError(t, svc.verifyGenerationOnChainWith(mat2, deps))
	require.Len(t, applied, 2)
	require.Equal(t, uint64(2), applied[1].GetGeneration())
	require.Equal(t, mat2.pubBytes(), applied[1].GetPubkey())

	// Once the chain records generation 2 with the matching pubkey, verification succeeds
	// without another submission.
	items = append(items, &rtypes.CrossChainGenerationInfo{
		Generation: 2, Pubkey: mat2.pubBytes(),
		TssAddress: mat2.Address.EncodeAddress(), PkScript: mat2.PkScript,
	})
	require.NoError(t, svc.verifyGenerationOnChainWith(mat2, deps))
	require.Len(t, applied, 2)
}

// Test_generationDKGStartCheck_generation2AbsentSymbol verifies the pre-DKG gate accepts a
// fresh gen2 DKG when a missing symbol can be onboarded using local gen0/gen1 materials, and
// refuses when the intermediate material is missing.
func Test_generationDKGStartCheck_generation2AbsentSymbol(t *testing.T) {
	mat0 := generationMaterialFromFixture(t, 0,
		newGenerationFixture(t, "1AmRYcURfDGxBhiaJAvEGRkvkoM7ztn1u", "q1-gate-old"), &chaincfg.RegressionNetParams)
	mat1 := generationMaterialFromFixture(t, 1,
		newGenerationFixture(t, "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", "q1-gate-mid"), &chaincfg.RegressionNetParams)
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

	withIntermediate := &tssService{materialsByGen: map[uint64]*generationKeyMaterial{0: mat0, 1: mat1}}
	refusal, qerr := withIntermediate.generationDKGStartCheck(2, []string{rtypes.BTCSymbol, "RGB20_NEW"}, query)
	require.NoError(t, refusal)
	require.NoError(t, qerr)

	withoutIntermediate := &tssService{materialsByGen: map[uint64]*generationKeyMaterial{0: mat0}}
	refusal, qerr = withoutIntermediate.generationDKGStartCheck(2, []string{rtypes.BTCSymbol, "RGB20_NEW"}, query)
	require.Error(t, refusal)
	require.NoError(t, qerr)
}
