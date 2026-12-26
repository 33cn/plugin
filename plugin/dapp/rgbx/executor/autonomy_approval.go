package executor

import (
	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	auty "github.com/33cn/plugin/plugin/dapp/autonomy/types"
)

// autonomyItemKeyPrefix mirrors the autonomy executor's propItemID key layout
// ("mavl-" + AutonomyX + "-item-" + proposalID).
var autonomyItemKeyPrefix = "mavl-" + auty.AutonomyX + "-item-"

func formatAutonomyItemKey(itemID string) []byte {
	return []byte(autonomyItemKeyPrefix + itemID)
}

// checkAutonomyApprovedItem validates that the autonomy item identified by itemID exists in
// consensus state, belongs to applyID, and finished board voting with a pass verdict.
//
// It mirrors the autonomy executor's IsAutonomyApprovedItem over the executing block's statedb
// instead of calling that query through QueryChain (which resolves against the node tip and is
// not replay-stable). Absent, corrupt or non-approved records fail closed.
func checkAutonomyApprovedItem(kdb db.KV, itemID, applyID string) error {
	if kdb == nil || itemID == "" || applyID == "" {
		return types.ErrInvalidParam
	}
	item := &auty.AutonomyProposalItem{}
	if err := readDB(kdb, formatAutonomyItemKey(itemID), item); err != nil {
		return err
	}
	if item.GetProposalID() != itemID {
		return types.ErrInvalidParam
	}
	if item.GetPropItem().GetItemTxHash() != applyID {
		return types.ErrInvalidParam
	}
	if item.GetStatus() != auty.AutonomyStatusTmintPropItem {
		return types.ErrNotAllow
	}
	if !item.GetBoardVoteRes().GetPass() {
		return types.ErrNotAllow
	}
	return nil
}
