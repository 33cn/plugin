package executor

import (
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	paratypes "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Test_CommitDKG_rejectsMismatchedSubsequentCommits covers F3: the first guardian's commit
// snapshots (pubkey, pkScript, assetKind, precision); later guardians must match it, otherwise
// the last submitter could flip the asset class (which selects deposit/withdraw validation).
func Test_CommitDKG_rejectsMismatchedSubsequentCommits(t *testing.T) {
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })

	addrA, privA := util.Genaddress()
	addrB, privB := util.Genaddress()
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).
		Return(&types.ReplyString{Data: "testnet3"}, nil)
	api.On("Query", paratypes.ParaX, "GetNodeGroupStatus", mock.Anything).Return(
		&paratypes.ParaNodeGroupStatus{TargetAddrs: addrA + "," + addrB}, nil)
	r.SetAPI(api)
	r.SetStateDB(state)

	txA := &types.Transaction{}
	txA.Sign(types.SECP256K1, privA)
	txB := &types.Transaction{}
	txB.Sign(types.SECP256K1, privB)

	dkgAddr, pkScript, pub := newTestnetWitnessAddrAndPub(t)
	symbol := rtypes.RGB20USDTSymbol
	commitA := &rtypes.CommitDKG{
		AssetSymbol: symbol, DkgAddress: dkgAddr, PkScript: pkScript, Pubkey: pub,
		AssetKind: uint32(rtypes.CrossChainAssetBtc), Precision: rtypes.BTCChainPrecision,
	}
	require.NoError(t, r.checkCommitDKG("txA", addrA, commitA))
	recA, err := r.Exec_CommitDKG(commitA, txA, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recA.KV)

	// Second guardian flips the asset class to RGB20: CheckTx and Exec must both reject.
	commitBMismatch := &rtypes.CommitDKG{
		AssetSymbol: symbol, DkgAddress: dkgAddr, PkScript: pkScript, Pubkey: pub,
		AssetKind: uint32(rtypes.CrossChainAssetRgb20), Precision: rtypes.PrecisionUnknown,
	}
	require.Equal(t, ErrDkgCommitMismatch, r.checkCommitDKG("txB", addrB, commitBMismatch))
	_, err = r.Exec_CommitDKG(commitBMismatch, txB, 0)
	require.Equal(t, ErrDkgCommitMismatch, err)
	if raw, _ := state.Get(formatCrossChainInfoKey(symbol)); raw != nil {
		t.Fatal("rejected second commit must not create CrossChainInfo")
	}

	// A precision that does not match the class is rejected by the pairing rule in CheckTx,
	// and the snapshot check in Exec rejects a class/precision changed out from under it.
	commitBPrecision := &rtypes.CommitDKG{
		AssetSymbol: symbol, DkgAddress: dkgAddr, PkScript: pkScript, Pubkey: pub,
		AssetKind: uint32(rtypes.CrossChainAssetBtc), Precision: 6,
	}
	require.Equal(t, ErrInvalidAssetPrecision, r.checkCommitDKG("txB2", addrB, commitBPrecision))
	_, err = r.Exec_CommitDKG(commitBPrecision, txB, 0)
	require.Equal(t, ErrDkgCommitMismatch, err)

	// A matching second commit completes the threshold and records the snapshotted fields.
	commitB := &rtypes.CommitDKG{
		AssetSymbol: symbol, DkgAddress: dkgAddr, PkScript: pkScript, Pubkey: pub,
		AssetKind: uint32(rtypes.CrossChainAssetBtc), Precision: rtypes.BTCChainPrecision,
	}
	require.NoError(t, r.checkCommitDKG("txB3", addrB, commitB))
	recB, err := r.Exec_CommitDKG(commitB, txB, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recB.KV)
	info := &rtypes.CrossChainInfo{}
	require.NoError(t, readDB(state, formatCrossChainInfoKey(symbol), info))
	require.Equal(t, uint32(rtypes.CrossChainAssetBtc), info.GetAssetKind())
	require.Equal(t, rtypes.BTCChainPrecision, info.GetPrecision())
	require.Equal(t, pub, info.GetPubkey())
	require.Equal(t, rtypes.BtcDepositScriptVersionV1, info.GetBtcDepositScriptVersion())
}

func Test_isGuardianAddress_exactMatch(t *testing.T) {
	require.True(t, isGuardianAddress("addr-one, addr-two", "addr-one"))
	require.True(t, isGuardianAddress("addr-one,addr-two", "addr-two"))
	require.False(t, isGuardianAddress("addr-one-long,addr-two", "addr-one"))
	require.False(t, isGuardianAddress("addr-one,addr-two", "addr"))
	require.False(t, isGuardianAddress("", "addr-one"))
}
