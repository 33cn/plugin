package neutrino

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/stretchr/testify/require"
)

// rescanRecordingChain is a chain.Interface fake that records the rescan restart call. The
// embedded interface supplies the methods the restart path does not use.
type rescanRecordingChain struct {
	chain.Interface
	called    bool
	start     chainhash.Hash
	addresses []btcutil.Address
	outpoints map[wire.OutPoint]btcutil.Address
}

func (c *rescanRecordingChain) GetBlockHeader(*chainhash.Hash) (*wire.BlockHeader, error) {
	// The persisted synced block is accepted as canonical; this test is about what the restart
	// watches, not about reorg fallback.
	return &wire.BlockHeader{}, nil
}

func (c *rescanRecordingChain) Rescan(start *chainhash.Hash, addrs []btcutil.Address,
	outpoints map[wire.OutPoint]btcutil.Address) error {
	c.called = true
	c.start = *start
	c.addresses = append(c.addresses, addrs...)
	c.outpoints = outpoints
	return nil
}

// TestRestartWalletRescanWatchesImportedDepositScripts pins the property the signet rescan
// watchdog depends on: when the dead rescan is restarted it must watch every relevant wallet
// address, not just the TSS fee address. An externally broadcast deposit is only credited when
// its per-user P2WSH address is in the restarted rescan's watch set.
func TestRestartWalletRescanWatchesImportedDepositScripts(t *testing.T) {
	vectors := loadDepositVectors(t)
	v := vectors[0]
	pub, err := btcec.ParsePubKey(vectorPub(t, v))
	require.NoError(t, err)

	b, _, _ := newTestWallet(t, pub, config{})
	// The chain client is not started in this unit test; importing the script only needs the
	// wallet-side registration plus a notification hook.
	b.notifyFn = func([]btcutil.Address) error { return nil }
	addrStr, err := b.ensureUserDepositScript(v.UserID)
	require.NoError(t, err, "import the user deposit script the bridge issues")
	depositAddr := mustWitnessAddr(t, addrStr)

	fake := &rescanRecordingChain{}
	b.chainClient = fake

	b.restartWalletRescan()

	require.True(t, fake.called, "a stalled rescan must be restarted through the chain client")
	require.Equal(t, b.Manager.SyncedTo().Hash, fake.start,
		"the restart must resume from the wallet's persisted synced tip")
	require.Contains(t, fake.addresses, depositAddr,
		"the restarted rescan must watch the imported per-user deposit script; "+
			"without it an externally broadcast deposit never re-enters the UTXO set")
	require.NotNil(t, fake.outpoints, "the restarted rescan must also receive the outpoint watch map")
}

// TestRestartWalletRescanSkipsWithoutChainClient keeps the restart hook a no-op during tests and
// early startup rather than panicking on a partially initialised wallet.
func TestRestartWalletRescanSkipsWithoutChainClient(t *testing.T) {
	b, _, _ := newTestWallet(t, nil, config{})
	b.chainClient = nil
	require.NotPanics(t, b.restartWalletRescan)
}

var _ chain.Interface = (*rescanRecordingChain)(nil)
