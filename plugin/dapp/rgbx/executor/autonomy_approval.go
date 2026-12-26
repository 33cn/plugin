package executor

import (
	"errors"
	"strings"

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

// normalizeAutonomyID canonicalizes an autonomy item id / apply tx hash for comparison:
// trims whitespace, strips an optional 0x/0X prefix and lowercases the hex text. The autonomy
// executor writes ProposalID as "0x" + lower-case hex (propItemID(common.ToHex(txhash))), while
// PropItem.ItemTxHash is passed through verbatim from the operator payload (possibly with 0x or
// mixed case); rgbx approve actions carry normalized bare lower-case hex apply ids.
func normalizeAutonomyID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) >= 2 && (id[:2] == "0x" || id[:2] == "0X") {
		id = id[2:]
	}
	return strings.ToLower(id)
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
	normItemID := normalizeAutonomyID(itemID)
	normApplyID := normalizeAutonomyID(applyID)
	if normItemID == "" || normApplyID == "" {
		return types.ErrInvalidParam
	}
	item := &auty.AutonomyProposalItem{}
	if err := readDB(kdb, formatAutonomyItemKey(itemID), item); err != nil {
		if !errors.Is(err, types.ErrNotFound) {
			return err
		}
		// Autonomy keys proposal items as "0x" + lower-case hex (propItemID(common.ToHex(txhash))).
		// Accept callers passing the bare hex (or mixed case) by retrying with the canonical key.
		canonicalItemID := "0x" + normItemID
		if canonicalItemID == itemID {
			return err
		}
		if retryErr := readDB(kdb, formatAutonomyItemKey(canonicalItemID), item); retryErr != nil {
			return retryErr
		}
	}
	if normalizeAutonomyID(item.GetProposalID()) != normItemID {
		return types.ErrInvalidParam
	}
	if normalizeAutonomyID(item.GetPropItem().GetItemTxHash()) != normApplyID {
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
