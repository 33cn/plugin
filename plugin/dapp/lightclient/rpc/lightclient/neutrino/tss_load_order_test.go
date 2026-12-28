package neutrino

import (
	"testing"

	"github.com/33cn/chain33/system/crypto/tss/cggmp"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

// TestCompleteLoadedGenerationMaterial_refreshBeforeVerify covers finding 4: a persisted DKG
// with its root share but no refresh record is recoverable; on restart the refresh must be
// created before on-chain verification requires usable material for an absent new symbol.
func TestCompleteLoadedGenerationMaterial_refreshBeforeVerify(t *testing.T) {
	client, _ := newTssStripTestClient(t)
	dkg := stripTestDKG(t, []byte("rid-load-order"))
	writer := &tssService{
		client:         client,
		materialsByGen: make(map[uint64]*generationKeyMaterial),
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	mat, err := writer.buildGenerationMaterial(1, dkg, nil)
	require.NoError(t, err)
	require.False(t, mat.readyForSign(), "premise: persisted DKG has share but no refresh yet")
	require.NoError(t, writer.persistGenerationMaterial(mat))

	svc := &tssService{
		client: client,
		cfg:    tssConfig{Generation: 1, Threshold: 2, Peers: []string{"peer-a", "peer-b"}},
	}
	require.NoError(t, svc.loadDKGFromDB())
	loaded := svc.materialForGeneration(1)
	require.NotNil(t, loaded)
	require.False(t, loaded.readyForSign(), "premise: refresh record is absent on reload")

	var refreshRuns int
	stubRefresh(t, func(peers []string, threshold uint32, dkgRes *cggmp.DKGResult,
		sessionID string, opts ...cggmp.Option) (*cggmp.RefreshResult, error) {
		refreshRuns++
		return &cggmp.RefreshResult{Share: []byte{0x09}}, nil
	})

	verifyCalled := false
	err = svc.completeLoadedGenerationMaterial(func(target *generationKeyMaterial) error {
		verifyCalled = true
		if !target.readyForSign() {
			return &errGenerationDKGRefused{
				Symbol: "RGB20_NEW", Generation: 1,
				Reason: "absent symbol onboarding requires usable target material",
			}
		}
		// Exercise the absent-symbol anchor pre-check with the recovered material.
		anchorItems := []*rtypes.CrossChainGenerationInfo{{
			Generation: 1, Pubkey: target.pubBytes(),
			TssAddress: target.Address.EncodeAddress(), PkScript: target.PkScript, Status: "active",
		}}
		return checkAbsentSymbolAnchor("RGB20_NEW", target,
			func(string) ([]*rtypes.CrossChainGenerationInfo, error) { return anchorItems, nil }, nil)
	})
	require.NoError(t, err)
	require.True(t, verifyCalled, "on-chain verification must run after refresh recovery")
	require.Equal(t, 1, refreshRuns, "recoverable refresh must run once before verification")
	require.True(t, loaded.readyForSign(), "target material must be usable when verification runs")
	require.Equal(t, []byte{0x09}, svc.refreshResult.Share)
	// The recovered refresh is persisted and can be loaded by a fresh service.
	reloaded := &tssService{client: client}
	require.NoError(t, reloaded.loadDKGFromDB())
	require.NoError(t, reloaded.loadRefreshFromDB())
	require.Equal(t, []byte{0x09}, reloaded.refreshResult.Share)
}

// TestCompleteLoadedGenerationMaterial_unrecoverableStillFailsClosed verifies the reordering
// does not weaken fail-closed handling when the root share is already gone and no refresh
// record exists: verification is never reached.
func TestCompleteLoadedGenerationMaterial_unrecoverableStillFailsClosed(t *testing.T) {
	client, _ := newTssStripTestClient(t)
	dkg := stripTestDKG(t, []byte("rid-load-lost"))
	dkg.Share = nil
	writer := &tssService{
		client:         client,
		materialsByGen: make(map[uint64]*generationKeyMaterial),
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	mat, err := writer.buildGenerationMaterial(1, dkg, nil)
	require.NoError(t, err)
	require.NoError(t, writer.persistGenerationMaterial(mat))

	svc := &tssService{
		client: client,
		cfg:    tssConfig{Generation: 1, Threshold: 2, Peers: []string{"peer-a", "peer-b"}},
	}
	require.NoError(t, svc.loadDKGFromDB())
	stubRefresh(t, func(peers []string, threshold uint32, dkgRes *cggmp.DKGResult,
		sessionID string, opts ...cggmp.Option) (*cggmp.RefreshResult, error) {
		t.Fatal("refresh cannot run without the root share")
		return nil, nil
	})
	verifyCalled := false
	err = svc.completeLoadedGenerationMaterial(func(*generationKeyMaterial) error {
		verifyCalled = true
		return nil
	})
	require.ErrorIs(t, err, errTssKeyMaterialLost)
	require.False(t, verifyCalled, "unrecoverable material must fail closed before verification")
}
