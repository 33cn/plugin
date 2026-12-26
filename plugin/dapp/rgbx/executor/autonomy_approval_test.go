package executor

import (
	"strings"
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

// Real autonomy item ids / apply tx hashes are 32-byte hex strings (64 hex chars): autonomy
// stores the item under "0x"+lower-case hex (propItemID(common.ToHex(txhash))) while the rgbx
// approve actions carry a bare lower-case hex apply id.
const (
	testAutonomyItemHex    = "aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899"
	testAutonomyApplyHex   = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	testAutonomyOtherHex   = "ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100"
	testAutonomyItemWith0x = "0x" + testAutonomyItemHex
)

func Test_checkAutonomyApprovedItem(t *testing.T) {
	state := newAutonomyApprovalTestState(t)
	const itemID = testAutonomyItemWith0x
	const applyID = testAutonomyApplyHex

	base := func() *auty.AutonomyProposalItem {
		return &auty.AutonomyProposalItem{
			PropItem:     &auty.ProposalItem{ItemTxHash: applyID},
			ProposalID:   itemID,
			Status:       auty.AutonomyStatusTmintPropItem,
			BoardVoteRes: &auty.VoteResult{Pass: true},
		}
	}
	write := func(item *auty.AutonomyProposalItem) {
		t.Helper()
		require.NoError(t, state.Set(formatAutonomyItemKey(itemID), types.Encode(item)))
	}
	writeRealKey := func(key string, item *auty.AutonomyProposalItem) {
		t.Helper()
		require.NoError(t, state.Set(formatAutonomyItemKey(key), types.Encode(item)))
	}

	t.Run("absent record fails closed", func(t *testing.T) {
		require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrNotFound)
	})

	t.Run("corrupt record fails closed", func(t *testing.T) {
		require.NoError(t, state.Set(formatAutonomyItemKey(itemID), []byte("not-a-proposal")))
		require.Error(t, checkAutonomyApprovedItem(state, itemID, applyID))
		// Restore a valid record for the remaining subtests.
		write(base())
	})

	t.Run("item id lookup accepts canonical, bare, upper and mixed forms", func(t *testing.T) {
		write(base())
		for _, queryItemID := range []string{
			itemID,
			testAutonomyItemHex,
			"0X" + strings.ToUpper(testAutonomyItemHex),
			"0x" + strings.ToUpper(testAutonomyItemHex),
			" " + itemID + " ",
		} {
			require.NoError(t, checkAutonomyApprovedItem(state, queryItemID, applyID),
				"itemID variant %q must resolve the canonical key", queryItemID)
		}
	})

	t.Run("apply id comparison normalizes 0x prefix and case", func(t *testing.T) {
		cases := []struct {
			name      string
			itemHash  string
			applyQW   string
			wantError bool
		}{
			{"item stores 0x+mixed upper, approve bare lower", "0x" + strings.ToUpper(applyID), applyID, false},
			{"item stores 0x+mixed, approve bare upper", "0x" + applyID, strings.ToUpper(applyID), false},
			{"item stores bare lower, approve 0x+upper", applyID, "0x" + strings.ToUpper(applyID), false},
			{"item stores 0x+lower, approve 0X+upper", "0x" + applyID, "0X" + strings.ToUpper(applyID), false},
			{"item stores bare lower, approve bare lower", applyID, applyID, false},
			{"different valid 64-hex hash is rejected", testAutonomyOtherHex, applyID, true},
			{"different 0x-prefixed valid hash is rejected", "0x" + testAutonomyOtherHex, applyID, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				item := base()
				item.PropItem.ItemTxHash = tc.itemHash
				write(item)
				err := checkAutonomyApprovedItem(state, itemID, tc.applyQW)
				if tc.wantError {
					require.ErrorIs(t, err, types.ErrInvalidParam)
				} else {
					require.NoError(t, err)
				}
			})
		}
	})

	t.Run("key stored only in canonical 0x form is found via normalized fallback", func(t *testing.T) {
		// Write only the canonical "0x"+lower-case key: the direct lookup for bare/upper itemIDs
		// misses and must fall back to the canonical key.
		writeRealKey(itemID, base())
		for _, queryItemID := range []string{
			testAutonomyItemHex,
			strings.ToUpper(testAutonomyItemHex),
			"0x" + strings.ToUpper(testAutonomyItemHex),
		} {
			require.NoError(t, checkAutonomyApprovedItem(state, queryItemID, applyID),
				"query itemID %q must fall back to the canonical 0x key", queryItemID)
		}
		// A different valid hex id has no record and must fail closed as not found.
		require.ErrorIs(t, checkAutonomyApprovedItem(state, testAutonomyOtherHex, applyID), types.ErrNotFound)
		require.ErrorIs(t, checkAutonomyApprovedItem(state, "0x"+testAutonomyOtherHex, applyID), types.ErrNotFound)
	})

	t.Run("proposal id mismatch is rejected", func(t *testing.T) {
		item := base()
		item.ProposalID = "0x" + testAutonomyOtherHex
		write(item)
		require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrInvalidParam)
	})

	t.Run("non-terminated statuses are rejected", func(t *testing.T) {
		for _, status := range []int32{auty.AutonomyStatusProposalItem, auty.AutonomyStatusRvkPropItem, auty.AutonomyStatusVotePropItem} {
			item := base()
			item.Status = status
			write(item)
			require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrNotAllow)
		}
	})

	t.Run("terminated without pass vote is rejected", func(t *testing.T) {
		item := base()
		item.BoardVoteRes = &auty.VoteResult{Pass: false}
		write(item)
		require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrNotAllow)

		item = base()
		item.BoardVoteRes = nil
		write(item)
		require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, applyID), types.ErrNotAllow)
	})

	t.Run("empty and prefix-only parameters fail closed", func(t *testing.T) {
		write(base())
		require.ErrorIs(t, checkAutonomyApprovedItem(state, "", applyID), types.ErrInvalidParam)
		require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, ""), types.ErrInvalidParam)
		require.ErrorIs(t, checkAutonomyApprovedItem(state, "0x", applyID), types.ErrInvalidParam)
		require.ErrorIs(t, checkAutonomyApprovedItem(state, itemID, "0X"), types.ErrInvalidParam)
	})
}
