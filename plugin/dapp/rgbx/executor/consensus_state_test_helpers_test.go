package executor

import (
	"strings"
	"testing"

	"github.com/33cn/chain33/types"
	auty "github.com/33cn/plugin/plugin/dapp/autonomy/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

// setGuardianStatusForTest writes the paracross dynamic node membership table into consensus
// state, which is where rgbx reads the guardian address set from.
func setGuardianStatusForTest(t *testing.T, state kvSetter, addrs string) {
	t.Helper()
	var list []string
	for _, item := range strings.Split(addrs, ",") {
		if item = strings.TrimSpace(item); item != "" {
			list = append(list, item)
		}
	}
	setGuardianNodesForTest(t, state, rgbxCfg.GuardianParachainTitle, list)
}

func setGuardianNodesForTest(t *testing.T, state kvSetter, title string, addrs []string) {
	t.Helper()
	key := rtypes.GuardianNodeGroupKey(title)
	item := &types.ConfigItem{
		Key:   string(key),
		Value: &types.ConfigItem_Arr{Arr: &types.ArrayConfig{Value: addrs}},
	}
	require.NoError(t, state.Set(key, types.Encode(item)))
}

// setBtcLastHeaderForTest writes the lightclient canonical BTC tip into consensus state.
func setBtcLastHeaderForTest(t *testing.T, state kvSetter, header *ltypes.BtcHeader) {
	t.Helper()
	require.NoError(t, state.Set(ltypes.BtcLastHeaderStateKey(), types.Encode(header)))
}

// setBtcHeaderForTest writes a canonical BTC header into the lightclient consensus header table.
func setBtcHeaderForTest(t *testing.T, state kvSetter, header *ltypes.BtcHeader) {
	t.Helper()
	require.NoError(t, state.Set(ltypes.BtcHeaderStateKey(header.GetHeight()), types.Encode(header)))
}

// setBtcNetNameForTest pins the BTC network name in rgbx consensus state.
func setBtcNetNameForTest(t *testing.T, state kvSetter, name string) {
	t.Helper()
	require.NoError(t, state.Set(formatBtcNetNameKey(), types.Encode(&types.ReplyString{Data: name})))
}

// setAutonomyApprovedItemForTest writes an approved autonomy proposal item into consensus state.
func setAutonomyApprovedItemForTest(t *testing.T, state kvSetter, itemID, applyTxHash string) {
	t.Helper()
	item := &auty.AutonomyProposalItem{
		PropItem:     &auty.ProposalItem{ItemTxHash: applyTxHash},
		ProposalID:   itemID,
		Status:       auty.AutonomyStatusTmintPropItem,
		BoardVoteRes: &auty.VoteResult{Pass: true},
	}
	require.NoError(t, state.Set(formatAutonomyItemKey(itemID), types.Encode(item)))
}
