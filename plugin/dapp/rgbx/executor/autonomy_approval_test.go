package executor

import (
	"testing"

	"github.com/33cn/chain33/client/mocks"
	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	auty "github.com/33cn/plugin/plugin/dapp/autonomy/types"
	"github.com/stretchr/testify/require"
)

func newAutonomyApprovalTestState(t *testing.T) dbm.DB {
	t.Helper()
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	// Ensure the test config is loaded through a normal rgbx instance.
	r := newRgbx()
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	r.SetAPI(api)
	r.SetStateDB(state)
	return state
}

func Test_checkAutonomyApprovedItem(t *testing.T) {
	state := newAutonomyApprovalTestState(t)
	const itemID = "proposal-1"
	const applyID = "apply-1"

	// Absent record fails closed.
	require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrNotFound)

	// Corrupt record fails closed.
	require.NoError(t, state.Set(formatAutonomyItemKey(itemID), []byte("not-a-proposal")))
	require.Error(t, checkAutonomyApprovedItem(state, itemID, applyID))

	write := func(item *auty.AutonomyProposalItem) {
		t.Helper()
		require.NoError(t, state.Set(formatAutonomyItemKey(itemID), types.Encode(item)))
	}
	base := func() *auty.AutonomyProposalItem {
		return &auty.AutonomyProposalItem{
			PropItem:     &auty.ProposalItem{ItemTxHash: applyID},
			ProposalID:   itemID,
			Status:       auty.AutonomyStatusTmintPropItem,
			BoardVoteRes: &auty.VoteResult{Pass: true},
		}
	}

	write(base())
	require.NoError(t, checkAutonomyApprovedItem(state, itemID, applyID))

	// Proposal ID mismatch.
	item := base()
	item.ProposalID = "other-proposal"
	write(item)
	require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrInvalidParam)

	// Item tx hash (apply id) mismatch.
	item = base()
	item.PropItem.ItemTxHash = "other-apply"
	write(item)
	require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrInvalidParam)

	// Not in the terminated state.
	for _, status := range []int32{auty.AutonomyStatusProposalItem, auty.AutonomyStatusRvkPropItem, auty.AutonomyStatusVotePropItem} {
		item = base()
		item.Status = status
		write(item)
		require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrNotAllow)
	}

	// Terminated but board vote did not pass.
	item = base()
	item.BoardVoteRes = &auty.VoteResult{Pass: false}
	write(item)
	require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrNotAllow)

	// Terminated with missing vote result.
	item = base()
	item.BoardVoteRes = nil
	write(item)
	require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrNotAllow)

	// Empty parameters fail closed.
	write(base())
	require.ErrorIs(t, checkAutonomyApprovedItem(state, "", applyID), types.ErrInvalidParam)
	require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, ""), types.ErrInvalidParam)
}
