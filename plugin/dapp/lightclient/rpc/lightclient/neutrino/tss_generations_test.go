package neutrino

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/33cn/chain33/system/crypto/tss/cggmp"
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
