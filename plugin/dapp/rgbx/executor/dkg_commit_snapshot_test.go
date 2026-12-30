package executor

import (
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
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
	r.SetAPI(api)
	r.SetStateDB(state)
	setBtcNetNameForTest(t, state, "testnet3")
	setGuardianStatusForTest(t, state, addrA+","+addrB)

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

// Test_CommitDKG_guardianSnapshotSurvivesJoin F3: a guardian joining during the DKG must not
// raise the threshold and stall completion — the set snapshotted at the first commit completes it.
func Test_CommitDKG_guardianSnapshotSurvivesJoin(t *testing.T) {
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })

	addrA, privA := util.Genaddress()
	addrB, privB := util.Genaddress()
	addrC, _ := util.Genaddress()
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).
		Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetAPI(api)
	r.SetStateDB(state)
	setBtcNetNameForTest(t, state, "testnet3")
	setGuardianStatusForTest(t, state, addrA+","+addrB)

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
	recA, err := r.Exec_CommitDKG(commitA, txA, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recA.KV)
	if raw, _ := state.Get(formatCrossChainInfoKey(symbol)); raw != nil {
		t.Fatal("DKG must not complete after a single commit")
	}

	// A new guardian joins mid-DKG: live count grows, snapshot stays {A, B}.
	setGuardianStatusForTest(t, state, addrA+","+addrB+","+addrC)

	recB, err := r.Exec_CommitDKG(commitA, txB, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recB.KV)
	info := &rtypes.CrossChainInfo{}
	require.NoError(t, readDB(state, formatCrossChainInfoKey(symbol), info),
		"all snapshotted guardians committed: the DKG must complete despite the join")
	require.Equal(t, pub, info.GetPubkey())
}

// Test_CommitDKG_guardianSnapshotBlocksReplacement F3: a guardian quitting and being replaced
// during the DKG must not let the replacement complete the record in place of the missing
// snapshotted guardian.
func Test_CommitDKG_guardianSnapshotBlocksReplacement(t *testing.T) {
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })

	addrA, privA := util.Genaddress()
	addrB, privB := util.Genaddress()
	addrC, privC := util.Genaddress()
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).
		Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetAPI(api)
	r.SetStateDB(state)
	setBtcNetNameForTest(t, state, "testnet3")
	setGuardianStatusForTest(t, state, addrA+","+addrB)

	txA := &types.Transaction{}
	txA.Sign(types.SECP256K1, privA)
	txB := &types.Transaction{}
	txB.Sign(types.SECP256K1, privB)
	txC := &types.Transaction{}
	txC.Sign(types.SECP256K1, privC)

	dkgAddr, pkScript, pub := newTestnetWitnessAddrAndPub(t)
	symbol := rtypes.RGB20USDTSymbol
	commit := &rtypes.CommitDKG{
		AssetSymbol: symbol, DkgAddress: dkgAddr, PkScript: pkScript, Pubkey: pub,
		AssetKind: uint32(rtypes.CrossChainAssetBtc), Precision: rtypes.BTCChainPrecision,
	}
	recA, err := r.Exec_CommitDKG(commit, txA, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recA.KV)

	// B quits and C joins: live guardian count (2) equals the committed count (A + C) after C
	// commits, but B from the snapshot has not committed.
	setGuardianStatusForTest(t, state, addrA+","+addrC)
	recC, err := r.Exec_CommitDKG(commit, txC, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recC.KV)
	if raw, _ := state.Get(formatCrossChainInfoKey(symbol)); raw != nil {
		t.Fatal("a replacement guardian must not complete the DKG in place of a snapshotted guardian")
	}

	// B rejoins and commits: the snapshot is now complete.
	setGuardianStatusForTest(t, state, addrA+","+addrB)
	recB, err := r.Exec_CommitDKG(commit, txB, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recB.KV)
	require.NoError(t, readDB(state, formatCrossChainInfoKey(symbol), &rtypes.CrossChainInfo{}))
}

// Test_CommitDKG_guardianSnapshotIgnoresDuplicateSubmit F3: a repeated commit from an already
// counted guardian neither duplicates its address nor advances completion; the snapshotted
// guardian set is persisted on the first commit.
func Test_CommitDKG_guardianSnapshotIgnoresDuplicateSubmit(t *testing.T) {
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

	txA := &types.Transaction{}
	txA.Sign(types.SECP256K1, privA)
	txB := &types.Transaction{}
	txB.Sign(types.SECP256K1, privB)

	dkgAddr, pkScript, pub := newTestnetWitnessAddrAndPub(t)
	symbol := rtypes.RGB20USDTSymbol
	commit := &rtypes.CommitDKG{
		AssetSymbol: symbol, DkgAddress: dkgAddr, PkScript: pkScript, Pubkey: pub,
		AssetKind: uint32(rtypes.CrossChainAssetBtc), Precision: rtypes.BTCChainPrecision,
	}
	recA, err := r.Exec_CommitDKG(commit, txA, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recA.KV)

	// Same guardian submits again: no duplicate address, no CrossChainInfo.
	recA2, err := r.Exec_CommitDKG(commit, txA, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recA2.KV)

	rec := &dkgConfirmations{}
	require.NoError(t, readDkgConfirmations(state, formatDkgConfirmationsKey(symbol, dkgAddr), rec))
	require.Equal(t, []string{addrA, addrB}, rec.Guardians)
	require.Equal(t, []string{addrA}, rec.Addrs)
	if raw, _ := state.Get(formatCrossChainInfoKey(symbol)); raw != nil {
		t.Fatal("duplicate commit must not complete the DKG")
	}

	recB, err := r.Exec_CommitDKG(commit, txB, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recB.KV)
	require.NoError(t, readDB(state, formatCrossChainInfoKey(symbol), &rtypes.CrossChainInfo{}))
}

// Test_dkgGuardiansComplete_legacyFallback keeps records written before the snapshot field
// on the original live-count rule.
func Test_dkgGuardiansComplete_legacyFallback(t *testing.T) {
	rec := &dkgConfirmations{Addrs: []string{"a", "b"}}
	require.True(t, dkgGuardiansComplete(rec, "a,b"))
	require.False(t, dkgGuardiansComplete(rec, "a,b,c"))
	require.False(t, dkgGuardiansComplete(nil, "a"))
}

func Test_isGuardianAddress_exactMatch(t *testing.T) {
	require.True(t, rtypes.IsGuardianAddress("addr-one, addr-two", "addr-one"))
	require.True(t, rtypes.IsGuardianAddress("addr-one,addr-two", "addr-two"))
	require.False(t, rtypes.IsGuardianAddress("addr-one-long,addr-two", "addr-one"))
	require.False(t, rtypes.IsGuardianAddress("addr-one,addr-two", "addr"))
	require.False(t, rtypes.IsGuardianAddress("", "addr-one"))
}

// Test_CommitDKG_guardianSnapshotSurvivesLiveGuardianReadFailure: once the first commit has
// snapshotted the guardian set, completion depends on the snapshot only. A live guardian table
// read failure must not block the remaining snapshotted guardian from completing the DKG.
func Test_CommitDKG_guardianSnapshotSurvivesLiveGuardianReadFailure(t *testing.T) {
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

	txA := &types.Transaction{}
	txA.Sign(types.SECP256K1, privA)
	txB := &types.Transaction{}
	txB.Sign(types.SECP256K1, privB)

	dkgAddr, pkScript, pub := newTestnetWitnessAddrAndPub(t)
	symbol := rtypes.RGB20USDTSymbol
	commit := &rtypes.CommitDKG{
		AssetSymbol: symbol, DkgAddress: dkgAddr, PkScript: pkScript, Pubkey: pub,
		AssetKind: uint32(rtypes.CrossChainAssetBtc), Precision: rtypes.BTCChainPrecision,
	}
	recA, err := r.Exec_CommitDKG(commit, txA, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recA.KV)

	// Remove the live guardian table so getGuardianNodeAddress would fail.
	require.NoError(t, state.Delete(rtypes.GuardianNodeGroupKey(rgbxCfg.GuardianParachainTitle)))
	_, liveErr := r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
	require.Error(t, liveErr, "premise: live guardian table is unreadable")

	// The second snapshotted guardian still completes the DKG from the persisted snapshot.
	recB, err := r.Exec_CommitDKG(commit, txB, 0)
	require.NoError(t, err)
	applyStateKV(t, state, recB.KV)
	info := &rtypes.CrossChainInfo{}
	require.NoError(t, readDB(state, formatCrossChainInfoKey(symbol), info))
	require.Equal(t, pub, info.GetPubkey())
}
