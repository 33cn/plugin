package neutrino

import (
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/stretchr/testify/require"
)

// rescanRecordingChain is a chain.Interface fake that records the rescan restart call. The
// embedded interface supplies the methods the restart path does not use.
type rescanRecordingChain struct {
	chain.Interface
	called       bool
	notifyCalled bool
	notifyErr    error
	start        chainhash.Hash
	addresses    []btcutil.Address
	outpoints    map[wire.OutPoint]btcutil.Address
}

func (c *rescanRecordingChain) NotifyReceived([]btcutil.Address) error {
	c.notifyCalled = true
	return c.notifyErr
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

	// Persist a non-genesis synced tip so "resume from the wallet's tip" is distinguishable
	// from "start from genesis", which is also the zero hash.
	syncedHash := chainhash.Hash{0x01}
	require.NoError(t, walletdb.Update(b.db, func(tx walletdb.ReadWriteTx) error {
		return b.Manager.SetSyncedTo(tx.ReadWriteBucket([]byte(waddrmgrNamespaceKey)),
			&waddrmgr.BlockStamp{Height: 700, Hash: syncedHash, Timestamp: time.Now()})
	}))

	// Seed an unspent output the wallet already tracks: the restarted rescan must carry it
	// through in the outpoint watch map.
	creditTx := wire.NewMsgTx(wire.TxVersion)
	// A funding tx needs at least one input: with zero inputs the serializer produces the
	// segwit marker/flag pair (0x00 0x01) and the wtxmgr decoder misreads it.
	creditTx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x02}, Index: 0}, nil, nil))
	creditTx.AddTxOut(wire.NewTxOut(50_000, mustPkScriptOfAddr(t, addrStr, &b.chainParams)))
	credit, err := wtxmgr.NewTxRecordFromMsgTx(creditTx, time.Now())
	require.NoError(t, err)
	require.NoError(t, walletdb.Update(b.db, func(tx walletdb.ReadWriteTx) error {
		txmgrNs := tx.ReadWriteBucket(wtxmgrNamespaceKey)
		if err := b.TxStore.InsertTx(txmgrNs, credit, nil); err != nil {
			return err
		}
		return b.TxStore.AddCredit(txmgrNs, credit, nil, 0, false)
	}))
	creditOutpoint := wire.OutPoint{Hash: credit.Hash, Index: 0}

	fake := &rescanRecordingChain{}
	b.chainClient = fake

	b.restartWalletRescan()

	require.True(t, fake.called, "a stalled rescan must be restarted through the chain client")
	require.Equal(t, syncedHash, fake.start,
		"the restart must resume from the wallet's persisted synced tip, not genesis")
	require.Contains(t, fake.addresses, depositAddr,
		"the restarted rescan must watch the imported per-user deposit script; "+
			"without it an externally broadcast deposit never re-enters the UTXO set")
	require.Equal(t, depositAddr, fake.outpoints[creditOutpoint],
		"the restarted rescan must also watch the wallet's known unspent outputs")
}

// TestRestartWalletRescanSkipsWithoutChainClient keeps the restart hook a no-op during tests and
// early startup rather than panicking on a partially initialised wallet.
func TestRestartWalletRescanSkipsWithoutChainClient(t *testing.T) {
	vectors := loadDepositVectors(t)
	pub, err := btcec.ParsePubKey(vectorPub(t, vectors[0]))
	require.NoError(t, err)

	b, _, _ := newTestWallet(t, pub, config{})
	// Make the watch set non-empty so restartWalletRescan advances past the empty-wallet
	// early return and actually reaches the chain-client use. Without the nil guard the call
	// dereferences the missing client.
	b.tssAddress = mustWitnessAddr(t, vectors[0].Addresses["regtest"])
	b.chainClient = nil
	addrs, _, err := b.rescanWatchData()
	require.NoError(t, err)
	require.NotEmpty(t, addrs, "setup: the restart must have work to do before the nil guard")

	require.NotPanics(t, b.restartWalletRescan,
		"a wallet without a chain client must skip the restart instead of panicking")
}

// TestNotifyAddrsRestartsRescanAfterAlreadyDone pins the deposit registration recovery path:
// btcwallet's neutrino client never leaves its "rescan finished" state, so NotifyReceived for a
// newly imported deposit address is rejected. The wallet must restart the rescan from its synced
// tip with the full watch set (including the address just imported) instead of failing the
// registration.
func TestNotifyAddrsRestartsRescanAfterAlreadyDone(t *testing.T) {
	vectors := loadDepositVectors(t)
	v := vectors[0]
	pub, err := btcec.ParsePubKey(vectorPub(t, v))
	require.NoError(t, err)

	b, _, _ := newTestWallet(t, pub, config{})
	syncedHash := chainhash.Hash{0x03}
	require.NoError(t, walletdb.Update(b.db, func(tx walletdb.ReadWriteTx) error {
		return b.Manager.SetSyncedTo(tx.ReadWriteBucket([]byte(waddrmgrNamespaceKey)),
			&waddrmgr.BlockStamp{Height: 700, Hash: syncedHash, Timestamp: time.Now()})
	}))
	fake := &rescanRecordingChain{
		notifyErr: errors.New("Rescan is already done and cannot be updated. " +
			"It returned error: did not get response before timeout"),
	}
	b.chainClient = fake

	addrStr, err := b.ensureUserDepositScript(v.UserID)
	require.NoError(t, err, "registration must recover by restarting the finished rescan")
	depositAddr := mustWitnessAddr(t, addrStr)
	require.True(t, fake.notifyCalled, "the new address must still be submitted to the chain client")
	require.True(t, fake.called, "a finished rescan must be restarted through the chain client")
	require.Equal(t, syncedHash, fake.start,
		"the restarted rescan must resume from the wallet's synced tip")
	require.Contains(t, fake.addresses, depositAddr,
		"the restarted rescan must watch the newly imported deposit address")
}

// TestNotifyAddrsPropagatesOtherChainErrors ensures only the "rescan already done" rejection is
// recovered; any other NotifyReceived error is returned unchanged and no rescan is started.
func TestNotifyAddrsPropagatesOtherChainErrors(t *testing.T) {
	vectors := loadDepositVectors(t)
	v := vectors[0]
	pub, err := btcec.ParsePubKey(vectorPub(t, v))
	require.NoError(t, err)

	b, _, _ := newTestWallet(t, pub, config{})
	fake := &rescanRecordingChain{notifyErr: errors.New("some other chain error")}
	b.chainClient = fake

	_, err = b.ensureUserDepositScript(v.UserID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "some other chain error")
	require.True(t, fake.notifyCalled)
	require.False(t, fake.called, "an unrelated NotifyReceived error must not trigger a rescan restart")
}

var _ chain.Interface = (*rescanRecordingChain)(nil)
