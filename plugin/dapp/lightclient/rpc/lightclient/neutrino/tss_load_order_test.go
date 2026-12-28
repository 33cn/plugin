package neutrino

import (
	"context"
	"errors"
	"testing"

	"github.com/33cn/chain33/system/crypto/tss/cggmp"
	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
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

// loadOrderChainMock returns a chain gRPC mock that answers GetCrossChainGenerations and
// GetLastHeader for the load/recovery ordering tests.
func loadOrderChainMock(btcItems []*rtypes.CrossChainGenerationInfo,
	extra map[string][]*rtypes.CrossChainGenerationInfo) *typesmocks.Chain33Client {
	chain := &typesmocks.Chain33Client{}
	chain.On("QueryChain", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
			req := &rtypes.ReqCrossChainGenerations{}
			if err := types.Decode(in.GetParam(), req); err != nil {
				return &types.Reply{IsOk: false, Msg: []byte(err.Error())}, nil
			}
			list := &rtypes.CrossChainGenerations{AssetSymbol: req.GetAssetSymbol()}
			if req.GetAssetSymbol() == rtypes.BTCSymbol {
				list.Items = btcItems
			} else {
				list.Items = extra[req.GetAssetSymbol()]
			}
			return &types.Reply{IsOk: true, Msg: types.Encode(list)}, nil
		}, nil)
	chain.On("GetLastHeader", mock.Anything, mock.Anything).Return(&types.Header{Height: 100}, nil)
	return chain
}

// TestInitLoadResolveRecoversTargetRefreshDespiteOlderActiveChain covers finding 1 with the
// real ordering loadDKGFromDB -> resolveMaterialGenerations -> completeLoadedGenerationMaterial:
// persisted gen0+gen1 DKGs, gen1 refresh missing, chain active gen0, target gen1 and an absent
// new symbol. Resolve points active at gen0; target recovery must still refresh gen1 itself,
// pass usable material to verification, and restore/resolve active back to gen0.
func TestInitLoadResolveRecoversTargetRefreshDespiteOlderActiveChain(t *testing.T) {
	client, _ := newTssStripTestClient(t)
	writer := &tssService{
		client:         client,
		materialsByGen: make(map[uint64]*generationKeyMaterial),
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	dkg0 := stripTestDKG(t, []byte("rid-order-gen0"))
	mat0, err := writer.buildGenerationMaterial(0, dkg0, &cggmp.RefreshResult{Share: []byte{0x01}})
	require.NoError(t, err)
	dkg1 := stripTestDKG(t, []byte("rid-order-gen1"))
	mat1, err := writer.buildGenerationMaterial(1, dkg1, nil)
	require.NoError(t, err)
	require.True(t, mat0.readyForSign())
	require.False(t, mat1.readyForSign(), "premise: gen1 DKG has root share but no refresh")
	require.NoError(t, writer.persistGenerationMaterial(mat0))
	require.NoError(t, writer.persistGenerationMaterial(mat1))

	chainItems := []*rtypes.CrossChainGenerationInfo{{
		Generation: 0, Pubkey: mat0.pubBytes(), TssAddress: mat0.Address.EncodeAddress(),
		PkScript: mat0.PkScript, ActivationHeight: 0, Status: "active",
	}}
	client.cfg = config{Rgb20: rgb20Config{Contracts: []rgb20Contract{{Symbol: "RGB20_NEW"}}}}
	client.mainChainGrpc = loadOrderChainMock(chainItems, nil)
	svc := &tssService{
		client: client,
		cfg:    tssConfig{Generation: 1, Threshold: 2, Peers: []string{"peer-a", "peer-b"}},
	}
	require.NoError(t, svc.loadDKGFromDB())
	svc.resolveMaterialGenerations()
	require.Equal(t, uint64(0), svc.activeGeneration(),
		"premise: chain-active gen0 must win resolve before target recovery")

	refreshRuns := 0
	stubRefresh(t, func(peers []string, threshold uint32, dkgRes *cggmp.DKGResult,
		sessionID string, opts ...cggmp.Option) (*cggmp.RefreshResult, error) {
		refreshRuns++
		require.Equal(t, dkg1.Rid, dkgRes.Rid, "refresh must target gen1's DKG, not active gen0")
		return &cggmp.RefreshResult{Share: []byte{0x09}}, nil
	})

	verifyCalled := false
	err = svc.completeLoadedGenerationMaterial(func(target *generationKeyMaterial) error {
		verifyCalled = true
		require.Equal(t, uint64(1), target.Generation)
		if !target.readyForSign() {
			return &errGenerationDKGRefused{Symbol: "RGB20_NEW", Generation: 1,
				Reason: "absent symbol onboarding requires usable target material"}
		}
		// Real absent-symbol anchor pre-check: BTC active is still gen0, so target gen1
		// verification returns the retryable "not yet active" wait (not a refusal panic).
		return checkAbsentSymbolAnchor("RGB20_NEW", target,
			svc.client.queryChainGenerations, svc.client.getMainChainHeightBounded)
	})
	require.True(t, verifyCalled, "verification must run after target refresh recovery")
	require.Equal(t, 1, refreshRuns)
	require.Error(t, err)
	var refusal *errGenerationDKGRefused
	require.False(t, errors.As(err, &refusal), "anchor wait must remain retryable, not a refusal")
	require.Contains(t, err.Error(), "BTC anchor generation 1 not yet active")
	require.True(t, svc.materialForGeneration(1).readyForSign(),
		"target gen1 material must be signable after recovery")
	require.Equal(t, uint64(0), svc.activeGeneration(),
		"active generation must be restored/re-resolved to chain-active gen0")

	reloaded := &tssService{client: client}
	require.NoError(t, reloaded.loadDKGFromDB())
	require.True(t, reloaded.materialForGeneration(1).readyForSign(),
		"recovered gen1 refresh must be persisted")
}

// TestCompleteLoadedGenerationMaterial_precheckRefusesBeforeRefresh covers finding 6: a target
// generation that conflicts with chain state is refused by the read-only pre-check before any
// refresh round runs or the DKG root share is stripped.
func TestCompleteLoadedGenerationMaterial_precheckRefusesBeforeRefresh(t *testing.T) {
	client, _ := newTssStripTestClient(t)
	writer := &tssService{
		client:         client,
		materialsByGen: make(map[uint64]*generationKeyMaterial),
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	dkg0 := stripTestDKG(t, []byte("rid-precheck-gen0"))
	mat0, err := writer.buildGenerationMaterial(0, dkg0, &cggmp.RefreshResult{Share: []byte{0x01}})
	require.NoError(t, err)
	dkg1 := stripTestDKG(t, []byte("rid-precheck-gen1"))
	mat1, err := writer.buildGenerationMaterial(1, dkg1, nil)
	require.NoError(t, err)
	require.NoError(t, writer.persistGenerationMaterial(mat0))
	require.NoError(t, writer.persistGenerationMaterial(mat1))

	// Chain records generation 1 with a DIFFERENT public key: target gen1 conflicts.
	otherDKG := stripTestDKG(t, []byte("rid-precheck-other"))
	otherMat, err := writer.buildGenerationMaterial(1, otherDKG, &cggmp.RefreshResult{Share: []byte{0x02}})
	require.NoError(t, err)
	chainItems := []*rtypes.CrossChainGenerationInfo{{
		Generation: 1, Pubkey: otherMat.pubBytes(), TssAddress: otherMat.Address.EncodeAddress(),
		PkScript: otherMat.PkScript, ActivationHeight: 0, Status: "active",
	}}
	client.cfg = config{Rgb20: rgb20Config{Contracts: []rgb20Contract{{Symbol: "RGB20_NEW"}}}}
	client.mainChainGrpc = loadOrderChainMock(chainItems, nil)
	svc := &tssService{
		client: client,
		cfg:    tssConfig{Generation: 1, Threshold: 2, Peers: []string{"peer-a", "peer-b"}},
	}
	require.NoError(t, svc.loadDKGFromDB())

	refreshCalled := false
	stubRefresh(t, func(peers []string, threshold uint32, dkgRes *cggmp.DKGResult,
		sessionID string, opts ...cggmp.Option) (*cggmp.RefreshResult, error) {
		refreshCalled = true
		return &cggmp.RefreshResult{Share: []byte{0x09}}, nil
	})
	verifyCalled := false
	err = svc.completeLoadedGenerationMaterial(func(*generationKeyMaterial) error {
		verifyCalled = true
		return nil
	})
	require.Error(t, err)
	var refusal *errGenerationDKGRefused
	require.ErrorAs(t, err, &refusal)
	require.False(t, refreshCalled, "chain conflict must be refused before running refresh")
	require.False(t, verifyCalled)
	target := svc.materialForGeneration(1)
	require.NotNil(t, target)
	require.NotNil(t, target.DKG)
	require.NotEmpty(t, target.DKG.Share, "root share must not be stripped before pre-check passes")
}
