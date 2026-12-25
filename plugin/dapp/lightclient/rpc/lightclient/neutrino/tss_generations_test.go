package neutrino

import (
	"bytes"
	"fmt"
	"testing"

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
