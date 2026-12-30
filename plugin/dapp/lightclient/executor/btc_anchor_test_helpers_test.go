package executor

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// btcHeaderFromWire builds a populated BtcHeader from a wire header at the given height.
func btcHeaderFromWire(t *testing.T, w *wire.BlockHeader, height uint64) *ltypes.BtcHeader {
	t.Helper()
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

// makeCheckpointHeader builds an un-mined header with deterministic unique fields for
// config/anchor tests (parse/validation never checks PoW for the trusted anchor header).
func makeCheckpointHeader(t *testing.T, seed byte, height uint64, bits uint32, ts time.Time) *ltypes.BtcHeader {
	t.Helper()
	var prev chainhash.Hash
	prev[0] = seed
	prev[1] = byte(height)
	merkle := chainhash.DoubleHashH([]byte{seed, byte(height), byte(height >> 8), byte(height >> 16)})
	w := &wire.BlockHeader{
		Version:    4,
		PrevBlock:  prev,
		MerkleRoot: merkle,
		Timestamp:  ts,
		Bits:       bits,
		Nonce:      uint32(seed)<<8 | uint32(height&0xff),
	}
	return btcHeaderFromWire(t, w, height)
}

// rawHeaderHex serializes a ltypes.BtcHeader into the config hex form.
func rawHeaderHex(t *testing.T, header *ltypes.BtcHeader) string {
	t.Helper()
	w, err := ltypes.BtcHeaderToWire(header)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, w.Serialize(&buf))
	require.Len(t, buf.Bytes(), 80)
	return hex.EncodeToString(buf.Bytes())
}

// checkpointConfigJSON builds a [exec.sub.lightclient] checkpoint sub-config.
func checkpointConfigJSON(netName string, height int64, hash, headerHex string) []byte {
	return []byte(fmt.Sprintf(`{"btcNetName":%q,"btcCheckpointHeight":%d,"btcCheckpointHash":%q,"btcCheckpointHeader":%q}`,
		netName, height, hash, headerHex))
}

// installTestBtcCheckpoints injects a test checkpoint table (hash + trusted header) for net
// and restores the previous globals when the test finishes.
func installTestBtcCheckpoints(t *testing.T, net wire.BitcoinNet, anchors map[uint64]*ltypes.BtcHeader) {
	t.Helper()
	table := make(map[uint64]string, len(anchors))
	headers := make(map[uint64]*ltypes.BtcHeader, len(anchors))
	for height, header := range anchors {
		require.NotNil(t, header)
		table[height] = header.GetHash()
		headers[height] = header
	}
	oldTable, hadTable := btcCheckpointTable[net]
	oldHeaders, hadHeaders := btcCheckpointHeaderTable[net]
	btcCheckpointTable[net] = table
	btcCheckpointHeaderTable[net] = headers
	t.Cleanup(func() {
		if hadTable {
			btcCheckpointTable[net] = oldTable
		} else {
			delete(btcCheckpointTable, net)
		}
		if hadHeaders {
			btcCheckpointHeaderTable[net] = oldHeaders
		} else {
			delete(btcCheckpointHeaderTable, net)
		}
	})
}

// configureTestBtcCheckpoint applies a deploy-time checkpoint config for netName and restores
// the checkpoint table and lightCfg.BtcNetName on cleanup.
func configureTestBtcCheckpoint(t *testing.T, netName string, anchorHeight uint64, header *ltypes.BtcHeader) {
	t.Helper()
	sub := checkpointConfigJSON(netName, int64(anchorHeight), header.GetHash(), rawHeaderHex(t, header))
	require.NoError(t, applyBtcCheckpointConfig(sub, netName))
	oldNet := lightCfg.BtcNetName
	lightCfg.BtcNetName = netName
	t.Cleanup(func() {
		lightCfg.BtcNetName = oldNet
		require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints))
	})
}

// newBtcNetTester creates a btcReorgTester running against netName.
func newBtcNetTester(t *testing.T, netName string) *btcReorgTester {
	t.Helper()
	e := newBtcReorgTester(t)
	e.cli.SetStateDB(e.stateDB)
	oldNet := lightCfg.BtcNetName
	lightCfg.BtcNetName = netName
	t.Cleanup(func() { lightCfg.BtcNetName = oldNet })
	return e
}
