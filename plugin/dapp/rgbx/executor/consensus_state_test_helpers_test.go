package executor

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	auty "github.com/33cn/plugin/plugin/dapp/autonomy/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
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

// newTestBtcHeader builds a complete, wire-consistent BTC header whose Hash matches its
// 80-byte header payload, so it can be encoded with ltypes.EncodeBtcHeaderState.
func newTestBtcHeader(t *testing.T, height uint64, merkleRoot, salt string) *ltypes.BtcHeader {
	t.Helper()
	merkle, err := chainhash.NewHashFromStr(merkleRoot)
	require.NoError(t, err)
	prev := chainhash.DoubleHashH([]byte(fmt.Sprintf("rgbx-test-prev-%d-%s", height, salt)))
	nonceHash := chainhash.DoubleHashH([]byte(fmt.Sprintf("rgbx-test-nonce-%d-%s", height, salt)))
	w := &wire.BlockHeader{
		Version:    2,
		PrevBlock:  prev,
		MerkleRoot: *merkle,
		Timestamp:  time.Unix(1700000000+int64(height), 0),
		Bits:       0x207fffff,
		Nonce:      binary.BigEndian.Uint32(nonceHash[:4]),
	}
	return &ltypes.BtcHeader{
		Hash:         w.BlockHash().String(),
		Height:       height,
		Version:      uint32(w.Version),
		MerkleRoot:   w.MerkleRoot.String(),
		Time:         w.Timestamp.Unix(),
		Nonce:        uint64(w.Nonce),
		Bits:         int64(w.Bits),
		PreviousHash: w.PrevBlock.String(),
	}
}

// setBtcHeaderForTest writes a canonical BTC header in lightclient's compact consensus-state
// encoding at BtcHeaderStateKey(height). The caller's partial header supplies Height,
// MerkleRoot and a salt (its Hash field is only used as salt so distinct test headers get
// distinct hashes); the returned header carries the resulting wire-consistent Hash.
func setBtcHeaderForTest(t *testing.T, state kvSetter, header *ltypes.BtcHeader) *ltypes.BtcHeader {
	t.Helper()
	full := newTestBtcHeader(t, header.GetHeight(), header.GetMerkleRoot(), header.GetHash())
	encoded, err := ltypes.EncodeBtcHeaderState(full)
	require.NoError(t, err)
	require.NoError(t, state.Set(ltypes.BtcHeaderStateKey(full.GetHeight()), encoded))
	return full
}

// setBtcHeaderStateForTest writes a full header in lightclient's compact encoding at the
// given state key height (which may differ from header.Height for mismatch tests).
func setBtcHeaderStateForTest(t *testing.T, state kvSetter, keyHeight uint64, header *ltypes.BtcHeader) {
	t.Helper()
	encoded, err := ltypes.EncodeBtcHeaderState(header)
	require.NoError(t, err)
	require.NoError(t, state.Set(ltypes.BtcHeaderStateKey(keyHeight), encoded))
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
