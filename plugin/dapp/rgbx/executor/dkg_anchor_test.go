package executor

import (
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func newDKGAnchorTestExec(t *testing.T) (*rgbx, db.DB, string, string, *types.Transaction, *types.Transaction) {
	t.Helper()
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })

	addrA, privA := util.Genaddress()
	addrB, privB := util.Genaddress()
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).
		Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetAPI(api)
	r.SetStateDB(state)
	setBtcNetNameForTest(t, state, "testnet3")
	setGuardianStatusForTest(t, state, addrA+","+addrB)
	r.SetEnv(1000, 0, 0)

	txA := &types.Transaction{}
	txA.Sign(types.SECP256K1, privA)
	txB := &types.Transaction{}
	txB.Sign(types.SECP256K1, privB)
	return r, state, addrA, addrB, txA, txB
}

func btcAnchorInfo(t *testing.T, baseActivation, gen1Activation int64,
	baseAddr string, basePk, basePub []byte, gen1Addr string, gen1Pk, gen1Pub []byte) *rtypes.CrossChainInfo {
	t.Helper()
	return &rtypes.CrossChainInfo{
		AssetSymbol:             "BTC",
		WrappedSymbol:           "XBTC",
		TssAddress:              baseAddr,
		PkScript:                basePk,
		Pubkey:                  basePub,
		AssetKind:               uint32(rtypes.CrossChainAssetBtc),
		Precision:               rtypes.BTCChainPrecision,
		BtcDepositScriptVersion: rtypes.BtcDepositScriptVersionV1,
		Generation:              0,
		ActivationHeight:        baseActivation,
		Generations: []*rtypes.CrossChainGeneration{{
			Generation:              1,
			TssAddress:              gen1Addr,
			PkScript:                gen1Pk,
			Pubkey:                  gen1Pub,
			ActivationHeight:        gen1Activation,
			BtcDepositScriptVersion: rtypes.BtcDepositScriptVersionV1,
		}},
	}
}

// Test_CommitDKG_anchorsNewSymbolToLatestBTCGeneration verifies that a new non-BTC symbol's
// first CommitDKG records the highest BTC generation directly (no gen0/rotation replay) when
// its key material matches that BTC generation. A pending BTC anchor copies its activation
// height; an already active anchor activates at the completion height.
func Test_CommitDKG_anchorsNewSymbolToLatestBTCGeneration(t *testing.T) {
	for _, tc := range []struct {
		name             string
		anchorActivation int64
		wantActivation   int64
	}{
		{name: "pending anchor activation copied", anchorActivation: 1200, wantActivation: 1200},
		{name: "active anchor activates at completion height", anchorActivation: 500, wantActivation: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, state, _, addrB, txA, txB := newDKGAnchorTestExec(t)
			baseAddr, basePk, basePub := newTestnetWitnessAddrAndPub(t)
			gen1Addr, gen1Pk, gen1Pub := newTestnetWitnessAddrAndPub(t)
			btcInfo := btcAnchorInfo(t, 100, tc.anchorActivation,
				baseAddr, basePk, basePub, gen1Addr, gen1Pk, gen1Pub)
			require.NoError(t, state.Set(formatCrossChainInfoKey("BTC"), types.Encode(btcInfo)))

			commit := &rtypes.CommitDKG{
				AssetSymbol: rtypes.RGB20USDTSymbol,
				DkgAddress:  gen1Addr,
				PkScript:    gen1Pk,
				Pubkey:      gen1Pub,
				AssetKind:   uint32(rtypes.CrossChainAssetRgb20),
				Precision:   rtypes.PrecisionUnknown,
			}
			require.NoError(t, r.checkCommitDKG("txA", txA.From(), commit))

			recA, err := r.Exec_CommitDKG(commit, txA, 0)
			require.NoError(t, err)
			applyStateKV(t, state, recA.KV)
			snap := &dkgConfirmations{}
			require.NoError(t, readDkgConfirmations(state, formatDkgConfirmationsKey(commit.AssetSymbol, gen1Addr), snap))
			require.Equal(t, uint64(1), snap.Generation)
			require.Equal(t, tc.anchorActivation, snap.AnchorActivationHeight)
			if raw, _ := state.Get(formatCrossChainInfoKey(commit.AssetSymbol)); raw != nil {
				t.Fatal("one commit must not complete the DKG")
			}

			// Second guardian commit validates the same anchor generation and completes.
			require.NoError(t, r.checkCommitDKG("txB", addrB, commit))
			recB, err := r.Exec_CommitDKG(commit, txB, 0)
			require.NoError(t, err)
			applyStateKV(t, state, recB.KV)

			info := &rtypes.CrossChainInfo{}
			require.NoError(t, readDB(state, formatCrossChainInfoKey(commit.AssetSymbol), info))
			require.Equal(t, uint64(1), info.GetGeneration())
			require.Equal(t, tc.wantActivation, info.GetActivationHeight())
			require.Equal(t, gen1Addr, info.GetTssAddress())
			require.Equal(t, gen1Pk, info.GetPkScript())
			require.Equal(t, gen1Pub, info.GetPubkey())
		})
	}
}

// Test_CommitDKG_rejectsAnchorKeyMismatch verifies that a new non-BTC symbol cannot onboard
// with material other than BTC's highest recorded generation.
func Test_CommitDKG_rejectsAnchorKeyMismatch(t *testing.T) {
	r, state, _, addrB, txA, txB := newDKGAnchorTestExec(t)
	baseAddr, basePk, basePub := newTestnetWitnessAddrAndPub(t)
	gen1Addr, gen1Pk, gen1Pub := newTestnetWitnessAddrAndPub(t)
	btcInfo := btcAnchorInfo(t, 100, 500, baseAddr, basePk, basePub, gen1Addr, gen1Pk, gen1Pub)
	require.NoError(t, state.Set(formatCrossChainInfoKey("BTC"), types.Encode(btcInfo)))

	// Submitting the older BTC generation 0 key (not the latest generation 1) must be rejected.
	wrongCommit := &rtypes.CommitDKG{
		AssetSymbol: rtypes.RGB20USDTSymbol,
		DkgAddress:  baseAddr,
		PkScript:    basePk,
		Pubkey:      basePub,
		AssetKind:   uint32(rtypes.CrossChainAssetRgb20),
		Precision:   rtypes.PrecisionUnknown,
	}
	require.Equal(t, ErrDkgAnchorKeyMismatch, r.checkCommitDKG("txA", txA.From(), wrongCommit))
	_, err := r.Exec_CommitDKG(wrongCommit, txA, 0)
	require.Equal(t, ErrDkgAnchorKeyMismatch, err)
	require.Equal(t, ErrDkgAnchorKeyMismatch, r.checkCommitDKG("txB", addrB, wrongCommit))
	_, err = r.Exec_CommitDKG(wrongCommit, txB, 0)
	require.Equal(t, ErrDkgAnchorKeyMismatch, err)
	if raw, _ := state.Get(formatCrossChainInfoKey(wrongCommit.AssetSymbol)); raw != nil {
		t.Fatal("anchor mismatch must not create CrossChainInfo")
	}
}

// Test_CommitDKG_rejectsAnchorGenerationChange verifies that if BTC's latest recorded
// generation advances after the first guardian snapshotted the anchor, later commits fail
// closed with a generation mismatch instead of completing a stale record.
func Test_CommitDKG_rejectsAnchorGenerationChange(t *testing.T) {
	r, state, _, addrB, txA, txB := newDKGAnchorTestExec(t)
	baseAddr, basePk, basePub := newTestnetWitnessAddrAndPub(t)
	gen1Addr, gen1Pk, gen1Pub := newTestnetWitnessAddrAndPub(t)
	btcInfo := btcAnchorInfo(t, 100, 500, baseAddr, basePk, basePub, gen1Addr, gen1Pk, gen1Pub)
	require.NoError(t, state.Set(formatCrossChainInfoKey("BTC"), types.Encode(btcInfo)))

	commit := &rtypes.CommitDKG{
		AssetSymbol: rtypes.RGB20USDTSymbol,
		DkgAddress:  gen1Addr,
		PkScript:    gen1Pk,
		Pubkey:      gen1Pub,
		AssetKind:   uint32(rtypes.CrossChainAssetRgb20),
		Precision:   rtypes.PrecisionUnknown,
	}
	recA, err := r.Exec_CommitDKG(commit, txA, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recA.KV)

	// BTC records generation 2 (fabricated with the same key material to isolate the
	// generation check): the first commit is now stale.
	btcInfo.Generations = append(btcInfo.Generations, &rtypes.CrossChainGeneration{
		Generation:              2,
		TssAddress:              gen1Addr,
		PkScript:                gen1Pk,
		Pubkey:                  gen1Pub,
		ActivationHeight:        800,
		BtcDepositScriptVersion: rtypes.BtcDepositScriptVersionV1,
	})
	require.NoError(t, state.Set(formatCrossChainInfoKey("BTC"), types.Encode(btcInfo)))

	require.Equal(t, ErrDkgGenerationMismatch, r.checkCommitDKG("txB", addrB, commit))
	_, err = r.Exec_CommitDKG(commit, txB, 0)
	require.Equal(t, ErrDkgGenerationMismatch, err)
	if raw, _ := state.Get(formatCrossChainInfoKey(commit.AssetSymbol)); raw != nil {
		t.Fatal("stale anchor generation must not create CrossChainInfo")
	}
}

// Test_CommitDKG_btcBootstrapStaysGeneration0 verifies BTC bootstrap (or no BTC anchor)
// keeps the base generation at 0 with activation at the completion height.
func Test_CommitDKG_btcBootstrapStaysGeneration0(t *testing.T) {
	r, state, addrA, addrB, txA, txB := newDKGAnchorTestExec(t)
	dkgAddr, pkScript, pub := newTestnetWitnessAddrAndPub(t)
	commit := &rtypes.CommitDKG{
		AssetSymbol: rtypes.BTCSymbol,
		DkgAddress:  dkgAddr,
		PkScript:    pkScript,
		Pubkey:      pub,
		AssetKind:   uint32(rtypes.CrossChainAssetBtc),
		Precision:   rtypes.BTCChainPrecision,
	}
	require.NoError(t, r.checkCommitDKG("txA", addrA, commit))
	recA, err := r.Exec_CommitDKG(commit, txA, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recA.KV)
	require.NoError(t, r.checkCommitDKG("txB", addrB, commit))
	recB, err := r.Exec_CommitDKG(commit, txB, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recB.KV)

	info := &rtypes.CrossChainInfo{}
	require.NoError(t, readDB(state, formatCrossChainInfoKey(rtypes.BTCSymbol), info))
	require.Equal(t, uint64(0), info.GetGeneration())
	require.Equal(t, int64(1000), info.GetActivationHeight())
}

// Test_generationBaseUsesStoredGenerationNumber verifies generation helpers treat the base
// generation number from CrossChainInfo.generation instead of assuming zero.
func Test_generationBaseUsesStoredGenerationNumber(t *testing.T) {
	info := &rtypes.CrossChainInfo{
		AssetSymbol:      "RGB20_NEW",
		Generation:       2,
		ActivationHeight: 10,
		TssAddress:       "addr2",
		Generations: []*rtypes.CrossChainGeneration{{
			Generation: 3, TssAddress: "addr3", ActivationHeight: 20,
		}},
	}
	gens := allCrossChainGenerations(info)
	require.Len(t, gens, 2)
	require.Equal(t, uint64(2), gens[0].GetGeneration())
	require.Equal(t, uint64(3), gens[1].GetGeneration())
	require.Equal(t, uint64(3), maxCrossChainGeneration(info))
	require.Equal(t, uint64(4), nextCrossChainGeneration(info))

	gen, err := selectGenerationAt(info, 15)
	require.NoError(t, err)
	require.Equal(t, uint64(2), gen.GetGeneration())
	eff, err := effectiveCrossChainInfo(info, 15)
	require.NoError(t, err)
	require.Equal(t, uint64(2), eff.GetGeneration())
	require.Equal(t, "addr2", eff.GetTssAddress())
}
