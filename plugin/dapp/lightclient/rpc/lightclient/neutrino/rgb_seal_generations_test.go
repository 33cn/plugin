package neutrino

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// newChainGenerationsMock returns a main-chain gRPC stub answering GetCrossChainGenerations
// with gens; when genErr is non-nil every query fails (including the CrossChainInfo fallback).
func newChainGenerationsMock(gens []*rtypes.CrossChainGenerationInfo, genErr error) *typesmocks.Chain33Client {
	m := &typesmocks.Chain33Client{}
	m.On("QueryChain", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
			if in.GetFuncName() == "GetCrossChainGenerations" {
				if genErr != nil {
					return nil, genErr
				}
				return &types.Reply{IsOk: true, Msg: types.Encode(&rtypes.CrossChainGenerations{Items: gens})}, nil
			}
			return &types.Reply{IsOk: false, Msg: []byte("not found")}, nil
		}, nil)
	return m
}

func Test_RgbSealPkScripts_FiltersActiveWindow(t *testing.T) {
	const userID = testDepositUserA
	svc, oldMat, newMat := multiGenerationTss(t, userID)

	pendingFixture := newGenerationFixture(t, userID, "pending-gen")
	pendingMat := generationMaterialFromFixture(t, 2, pendingFixture, &chaincfg.RegressionNetParams)
	retiredFixture := newGenerationFixture(t, userID, "retired-gen")
	retiredMat := generationMaterialFromFixture(t, 3, retiredFixture, &chaincfg.RegressionNetParams)

	gens := []*rtypes.CrossChainGenerationInfo{
		{Generation: 0, Pubkey: oldMat.pubBytes(), Status: "active"},
		{Generation: 1, Pubkey: newMat.pubBytes(), Status: "active"},
		{Generation: 2, Pubkey: pendingMat.pubBytes(), Status: "pending"},
		{Generation: 3, Pubkey: retiredMat.pubBytes(), Status: "retired"},
	}
	n := &neutrinoClient{ctx: context.Background(), tss: svc,
		mainChainGrpc: newChainGenerationsMock(gens, nil)}

	scripts, err := n.RgbSealPkScripts(userID)
	require.NoError(t, err)
	require.Len(t, scripts, 2, "only active-window generations are accepted")
	require.Equal(t, derivedRgbSealForTest(t, userID, newMat.pubBytes()), scripts[0],
		"effective (current) generation comes first")
	require.Equal(t, derivedRgbSealForTest(t, userID, oldMat.pubBytes()), scripts[1])
}

func Test_RgbSealPkScripts_FailsClosed(t *testing.T) {
	const userID = testDepositUserA
	svc, _, newMat := multiGenerationTss(t, userID)

	t.Run("query unavailable", func(t *testing.T) {
		n := &neutrinoClient{ctx: context.Background(), tss: svc,
			mainChainGrpc: newChainGenerationsMock(nil, errors.New("rpc down"))}
		_, err := n.RgbSealPkScripts(userID)
		require.Error(t, err)
	})
	t.Run("malformed active pubkey", func(t *testing.T) {
		gens := []*rtypes.CrossChainGenerationInfo{
			{Generation: 1, Pubkey: newMat.pubBytes()[:16], Status: "active"},
		}
		n := &neutrinoClient{ctx: context.Background(), tss: svc,
			mainChainGrpc: newChainGenerationsMock(gens, nil)}
		_, err := n.RgbSealPkScripts(userID)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid tss pubkey")
	})
}

func Test_rgbSealSignGeneration(t *testing.T) {
	const userID = testDepositUserA
	svc, oldMat, newMat := multiGenerationTss(t, userID)
	oldSeal := derivedRgbSealForTest(t, userID, oldMat.pubBytes())
	newSeal := derivedRgbSealForTest(t, userID, newMat.pubBytes())

	activeBoth := []*rtypes.CrossChainGenerationInfo{
		{Generation: 0, Pubkey: oldMat.pubBytes(), Status: "active"},
		{Generation: 1, Pubkey: newMat.pubBytes(), Status: "active"},
	}
	n := &neutrinoClient{ctx: context.Background(), tss: svc,
		mainChainGrpc: newChainGenerationsMock(activeBoth, nil)}

	gen, mat, err := n.rgbSealSignGeneration(userID, oldSeal)
	require.NoError(t, err)
	require.Equal(t, uint64(0), gen)
	require.Equal(t, oldMat.pubBytes(), mat.pubBytes())

	gen, mat, err = n.rgbSealSignGeneration(userID, newSeal)
	require.NoError(t, err)
	require.Equal(t, uint64(1), gen)
	require.Equal(t, newMat.pubBytes(), mat.pubBytes())

	// Unknown script fails closed.
	bad := append([]byte(nil), oldSeal...)
	bad[2] ^= 0x01
	_, _, err = n.rgbSealSignGeneration(userID, bad)
	require.Error(t, err)
	require.Contains(t, err.Error(), "matches no active on-chain generation")

	// Retired old generation is out of the window: fails closed.
	n.mainChainGrpc = newChainGenerationsMock([]*rtypes.CrossChainGenerationInfo{
		{Generation: 1, Pubkey: newMat.pubBytes(), Status: "active"},
		{Generation: 0, Pubkey: oldMat.pubBytes(), Status: "retired"},
	}, nil)
	_, _, err = n.rgbSealSignGeneration(userID, oldSeal)
	require.Error(t, err)
	require.Contains(t, err.Error(), "matches no active on-chain generation")

	// Active generation whose local key material is missing fails closed with a clear error.
	externalFixture := newGenerationFixture(t, userID, "external-gen")
	externalMat := generationMaterialFromFixture(t, 2, externalFixture, &chaincfg.RegressionNetParams)
	n.mainChainGrpc = newChainGenerationsMock([]*rtypes.CrossChainGenerationInfo{
		{Generation: 0, Pubkey: oldMat.pubBytes(), Status: "active"},
		{Generation: 2, Pubkey: externalMat.pubBytes(), Status: "active"},
	}, nil)
	externalSeal := derivedRgbSealForTest(t, userID, externalMat.pubBytes())
	_, _, err = n.rgbSealSignGeneration(userID, externalSeal)
	require.Error(t, err)
	require.Contains(t, err.Error(), "local tss key material for rgb seal generation 2 is unavailable")
}

func Test_rgbDepositSigningGeneration_SelectsSealGeneration(t *testing.T) {
	const userID = testDepositUserA
	svc, oldMat, newMat := multiGenerationTss(t, userID)
	oldSeal := derivedRgbSealForTest(t, userID, oldMat.pubBytes())
	gens := []*rtypes.CrossChainGenerationInfo{
		{Generation: 0, Pubkey: oldMat.pubBytes(), Status: "active"},
		{Generation: 1, Pubkey: newMat.pubBytes(), Status: "active"},
	}
	n := &neutrinoClient{ctx: context.Background(), tss: svc,
		mainChainGrpc: newChainGenerationsMock(gens, nil)}

	payload := &rgb20.DepositSignPayload{Deposit: &rtypes.DepositAsset{
		DepositAddress: userID, SealScript: oldSeal,
	}}
	gen, err := (&tssService{client: n}).rgbDepositSigningGeneration(payload)
	require.NoError(t, err)
	require.Equal(t, uint64(0), gen)

	// Missing client or nil payload fails closed.
	_, err = (&tssService{}).rgbDepositSigningGeneration(payload)
	require.Error(t, err)
	_, err = (&tssService{client: n}).rgbDepositSigningGeneration(&rgb20.DepositSignPayload{})
	require.Error(t, err)
}

func derivedRgbSealForTest(t *testing.T, userID string, pub []byte) []byte {
	t.Helper()
	script, err := rtypes.DeriveRgbSealPkScript(userID, pub)
	require.NoError(t, err)
	return script
}

func TestQueryChainGenerations(t *testing.T) {
	const symbol = rtypes.BTCSymbol
	active0 := &rtypes.CrossChainGenerationInfo{
		Generation: 0, TssAddress: "addr0", PkScript: []byte{0x51}, Pubkey: []byte{1}, Status: "active",
	}
	active1 := &rtypes.CrossChainGenerationInfo{
		Generation: 1, TssAddress: "addr1", PkScript: []byte{0x52}, Pubkey: []byte{2}, Status: "active",
	}

	t.Run("valid list returns all generations", func(t *testing.T) {
		gens := []*rtypes.CrossChainGenerationInfo{
			active0, active1,
			{Generation: 2, Pubkey: []byte{3}, Status: "pending"},
			{Generation: 3, Pubkey: []byte{4}, Status: "retired"},
		}
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: newChainGenerationsMock(gens, nil)}
		got, err := n.queryChainGenerations(symbol)
		require.NoError(t, err)
		require.Len(t, got, len(gens))
		for i := range gens {
			require.Equal(t, gens[i].GetGeneration(), got[i].GetGeneration())
			require.Equal(t, gens[i].GetStatus(), got[i].GetStatus())
			require.Equal(t, gens[i].GetPubkey(), got[i].GetPubkey())
		}
	})

	t.Run("unsupported method falls back to single generation", func(t *testing.T) {
		m := &typesmocks.Chain33Client{}
		m.On("QueryChain", mock.Anything, mock.Anything).Return(
			func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
				if in.GetFuncName() == "GetCrossChainGenerations" {
					return nil, fmt.Errorf("query failed: %s", types.ErrActionNotSupport.Error())
				}
				return &types.Reply{IsOk: true, Msg: types.Encode(&rtypes.CrossChainInfo{
					Generation: 3, TssAddress: "addr3", PkScript: []byte{0x53},
					Pubkey: []byte{5}, ActivationHeight: 42,
				})}, nil
			}, nil)
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: m}
		got, err := n.queryChainGenerations(symbol)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, uint64(3), got[0].GetGeneration())
		require.Equal(t, "addr3", got[0].GetTssAddress())
		require.Equal(t, []byte{5}, got[0].GetPubkey())
		require.Equal(t, int64(42), got[0].GetActivationHeight())
		require.Equal(t, "active", got[0].GetStatus())
	})

	t.Run("transient error does not fall back", func(t *testing.T) {
		fallbackCalls := 0
		m := &typesmocks.Chain33Client{}
		m.On("QueryChain", mock.Anything, mock.Anything).Return(
			func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
				if in.GetFuncName() == "GetCrossChainGenerations" {
					return nil, errors.New("rpc timeout")
				}
				fallbackCalls++
				return &types.Reply{IsOk: true, Msg: types.Encode(&rtypes.CrossChainInfo{
					TssAddress: "corrupt-fallback", Pubkey: []byte{9},
				})}, nil
			}, nil)
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: m}
		_, err := n.queryChainGenerations(symbol)
		require.Error(t, err)
		require.Equal(t, 0, fallbackCalls, "transient failures must fail closed, not fall back")
	})

	t.Run("decode error fails closed", func(t *testing.T) {
		fallbackCalls := 0
		m := &typesmocks.Chain33Client{}
		m.On("QueryChain", mock.Anything, mock.Anything).Return(
			func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
				if in.GetFuncName() == "GetCrossChainGenerations" {
					return &types.Reply{IsOk: true, Msg: []byte{0xff, 0xff}}, nil
				}
				fallbackCalls++
				return &types.Reply{IsOk: true, Msg: types.Encode(&rtypes.CrossChainInfo{
					TssAddress: "corrupt-fallback", Pubkey: []byte{9},
				})}, nil
			}, nil)
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: m}
		_, err := n.queryChainGenerations(symbol)
		require.Error(t, err)
		require.Equal(t, 0, fallbackCalls)
	})

	t.Run("empty list fails closed", func(t *testing.T) {
		m := &typesmocks.Chain33Client{}
		m.On("QueryChain", mock.Anything, mock.Anything).Return(
			func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
				if in.GetFuncName() == "GetCrossChainGenerations" {
					return &types.Reply{IsOk: true, Msg: types.Encode(&rtypes.CrossChainGenerations{})}, nil
				}
				return &types.Reply{IsOk: true, Msg: types.Encode(&rtypes.CrossChainInfo{
					TssAddress: "corrupt-fallback", Pubkey: []byte{9},
				})}, nil
			}, nil)
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: m}
		_, err := n.queryChainGenerations(symbol)
		require.Error(t, err)
	})
}
