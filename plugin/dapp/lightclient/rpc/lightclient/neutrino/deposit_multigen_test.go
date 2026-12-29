package neutrino

import (
	"context"
	"encoding/hex"
	"testing"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightninglabs/neutrino"
	"github.com/stretchr/testify/require"
)

// multiGenerationTss builds a two-generation keyring (generation 0 old, generation 1 active).
func multiGenerationTss(t *testing.T, userID string) (*tssService, *generationKeyMaterial, *generationKeyMaterial) {
	t.Helper()
	oldGen := newGenerationFixture(t, userID, "multigen-old")
	newGen := newGenerationFixture(t, userID, "multigen-new")
	oldMat := generationMaterialFromFixture(t, 0, oldGen, &chaincfg.RegressionNetParams)
	newMat := generationMaterialFromFixture(t, 1, newGen, &chaincfg.RegressionNetParams)
	svc := &tssService{
		tssPublicKey:   newMat.PublicKey,
		tssAddress:     newMat.Address,
		pkScript:       newMat.PkScript,
		currentGen:     1,
		materialsByGen: map[uint64]*generationKeyMaterial{0: oldMat, 1: newMat},
		materialsByPub: make(map[string]*generationKeyMaterial),
	}
	return svc, oldMat, newMat
}

func multiGenEntries(t *testing.T, userID string, pub []byte) (btcPk, rgbPk []byte) {
	t.Helper()
	btc, err := rtypes.DeriveDepositPkScript(userID, pub)
	require.NoError(t, err)
	rgb, err := rtypes.DeriveRgbSealPkScript(userID, pub)
	require.NoError(t, err)
	return btc, rgb
}

// TestEnsureUserDepositScript_multiGenerationCoexistsAndReloads: the same user registers in
// generation 0 and then generation 1; both generations' BTC and RGB seal scripts must coexist in
// the watch set and survive a restart reload.
func TestEnsureUserDepositScript_multiGenerationCoexistsAndReloads(t *testing.T) {
	const userID = testDepositUserA
	svc, oldMat, newMat := multiGenerationTss(t, userID)
	params := chaincfg.RegressionNetParams

	b, walletDB, neutrinoDB := newTestWallet(t, newMat.PublicKey, config{})
	b.client.tss = svc
	b.notifyFn = func([]btcutil.Address) error { return nil }

	// Generation 0 registration first.
	svc.setActiveMaterial(oldMat)
	addr0, err := b.ensureUserDepositScript(userID)
	require.NoError(t, err)
	// Then generation 1 becomes active and the same user registers again.
	svc.setActiveMaterial(newMat)
	addr1, err := b.ensureUserDepositScript(userID)
	require.NoError(t, err)
	require.NotEqual(t, addr0, addr1, "a new generation derives a distinct deposit address")

	btc0, rgb0 := multiGenEntries(t, userID, oldMat.pubBytes())
	btc1, rgb1 := multiGenEntries(t, userID, newMat.pubBytes())
	for _, pk := range [][]byte{btc0, rgb0, btc1, rgb1} {
		require.True(t, b.client.deposits.watchedScript(pk), "script %x must be watched", pk)
	}
	require.Equal(t, 2, b.client.deposits.size(), "both generations' BTC scripts count")
	require.Equal(t, 4, b.client.deposits.totalSize(), "both generations' BTC + RGB seal scripts persist")

	stored, err := readDepositScriptEntries(walletDB)
	require.NoError(t, err)
	require.Len(t, stored, 4)
	gens := map[uint64]int{}
	for _, e := range stored {
		gens[e.generation]++
		require.NotEmpty(t, e.userID)
	}
	require.Equal(t, map[uint64]int{0: 2, 1: 2}, gens)

	// Restart: a fresh wallet client on the same DB reloads every generation's scripts.
	w, err := wallet.Open(walletDB, []byte("hello"), nil, &params, 0)
	require.NoError(t, err)
	reloaded := &btcWallet{
		Wallet:      w,
		db:          walletDB,
		chainParams: params,
		client: &neutrinoClient{
			tss:         svc,
			cfg:         config{},
			deposits:    newDepositScriptSet(),
			neutrinoCfg: neutrino.Config{Database: neutrinoDB},
		},
	}
	reloaded.client.bw = reloaded
	reloaded.notifyFn = func([]btcutil.Address) error { return nil }
	reloaded.client.depositImporter = func(ws [][]byte) error {
		_, err := reloaded.importDepositWitnessScripts(ws)
		return err
	}
	reloaded.client.loadDepositScripts()

	require.Equal(t, 2, reloaded.client.deposits.size())
	require.Equal(t, 4, reloaded.client.deposits.totalSize())
	for _, pk := range [][]byte{btc0, rgb0, btc1, rgb1} {
		require.True(t, reloaded.client.deposits.watchedScript(pk))
	}
	for _, pk := range [][]byte{btc0, btc1} {
		got, ok := reloaded.client.deposits.lookupUser(pk)
		require.True(t, ok)
		require.Equal(t, userID, got)
	}
	for _, pk := range [][]byte{rgb0, rgb1} {
		got, ok := reloaded.client.deposits.lookupRgbSealUser(pk)
		require.True(t, ok)
		require.Equal(t, userID, got)
	}
}

// TestRegisterDepositScript_replaysByItemGeneration: addrindex-mode registration validates the
// chain item's pkScript against the key material of its own generation (never the active one),
// keeps both generations side by side, and fails closed for an unknown generation.
func TestRegisterDepositScript_replaysByItemGeneration(t *testing.T) {
	const userID = testDepositUserA
	svc, oldMat, newMat := multiGenerationTss(t, userID)
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "multigen_register.db")
	if err != nil {
		t.Skipf("walletdb/bdb unavailable: %v", err)
	}
	defer db.Close()

	n := &neutrinoClient{
		tss:         svc,
		deposits:    newDepositScriptSet(),
		neutrinoCfg: neutrino.Config{Database: db},
	}
	btc0, rgb0 := multiGenEntries(t, userID, oldMat.pubBytes())
	btc1, rgb1 := multiGenEntries(t, userID, newMat.pubBytes())

	reg0, err := depositRegistrationFromItem(&rtypes.DepositScriptItem{
		UserID: userID, Generation: 0,
		PkScript: hex.EncodeToString(btc0), RgbPkScript: hex.EncodeToString(rgb0),
	})
	require.NoError(t, err)
	require.NoError(t, n.registerDepositScript(reg0))

	reg1, err := depositRegistrationFromItem(&rtypes.DepositScriptItem{
		UserID: userID, Generation: 1,
		PkScript: hex.EncodeToString(btc1), RgbPkScript: hex.EncodeToString(rgb1),
	})
	require.NoError(t, err)
	require.NoError(t, n.registerDepositScript(reg1))

	for _, pk := range [][]byte{btc0, rgb0, btc1, rgb1} {
		require.True(t, n.deposits.watchedScript(pk))
	}
	require.Equal(t, 2, n.deposits.size())
	require.Equal(t, 4, n.deposits.totalSize())
	stored, err := readDepositScriptEntries(db)
	require.NoError(t, err)
	require.Len(t, stored, 4)

	// A generation-1 item carrying the generation-0 script must fail: the active generation's
	// pubkey may not be substituted for the generation named by the item.
	swapped, err := depositRegistrationFromItem(&rtypes.DepositScriptItem{
		UserID: userID, Generation: 1, PkScript: hex.EncodeToString(btc0),
	})
	require.NoError(t, err)
	err = n.registerDepositScript(swapped)
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match local derivation")

	// Missing local key material for the item's generation fails closed.
	missing, err := depositRegistrationFromItem(&rtypes.DepositScriptItem{
		UserID: userID, Generation: 2, PkScript: hex.EncodeToString(btc1),
	})
	require.NoError(t, err)
	err = n.registerDepositScript(missing)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no material for tss generation 2")
	require.Equal(t, 4, n.deposits.totalSize(), "failed registrations must not change the watch set")

	// Registry replay feeds the item's generation and pkScript through unchanged.
	replay := []*rtypes.DepositScriptItem{
		{UserID: userID, Generation: 0, PkScript: hex.EncodeToString(btc0), RgbPkScript: hex.EncodeToString(rgb0)},
		{UserID: userID, Generation: 2, PkScript: hex.EncodeToString(btc1)},
	}
	var ensured []depositRegistration
	var retries []depositRegistration
	fail := false
	p := &depositRegistryProcessor{
		query: fakeDepositQuery(&replay, &fail),
		ensure: func(reg depositRegistration) error {
			ensured = append(ensured, reg)
			return n.registerDepositScript(reg)
		},
		markFailed: func(reg depositRegistration) error { retries = append(retries, reg); return nil },
	}
	p.pollOnce(10)
	require.Len(t, ensured, 2)
	require.Equal(t, uint64(0), ensured[0].generation)
	require.Equal(t, uint64(2), ensured[1].generation)
	require.Len(t, retries, 1)
	require.Equal(t, uint64(2), retries[0].generation)
}

// TestEnsureRegisteredDepositScript_watchModeUsesItemGeneration: the watch-mode registry path
// also derives with the item's generation, importing both generations' scripts into btcwallet.
func TestEnsureRegisteredDepositScript_watchModeUsesItemGeneration(t *testing.T) {
	const userID = testDepositUserA
	svc, oldMat, newMat := multiGenerationTss(t, userID)
	b, _, _ := newTestWallet(t, newMat.PublicKey, config{})
	b.client.tss = svc
	b.notifyFn = func([]btcutil.Address) error { return nil }

	btc0, rgb0 := multiGenEntries(t, userID, oldMat.pubBytes())
	btc1, rgb1 := multiGenEntries(t, userID, newMat.pubBytes())
	reg0, err := depositRegistrationFromItem(&rtypes.DepositScriptItem{
		UserID: userID, Generation: 0,
		PkScript: hex.EncodeToString(btc0), RgbPkScript: hex.EncodeToString(rgb0),
	})
	require.NoError(t, err)
	reg1, err := depositRegistrationFromItem(&rtypes.DepositScriptItem{
		UserID: userID, Generation: 1,
		PkScript: hex.EncodeToString(btc1), RgbPkScript: hex.EncodeToString(rgb1),
	})
	require.NoError(t, err)

	addr0, err := b.ensureRegisteredDepositScript(reg0)
	require.NoError(t, err)
	addr1, err := b.ensureRegisteredDepositScript(reg1)
	require.NoError(t, err)
	require.NotEqual(t, addr0, addr1)
	require.Equal(t, 2, b.client.deposits.size())
	require.Equal(t, 4, b.client.deposits.totalSize())
	_, err = b.Wallet.AddressInfo(mustWitnessAddr(t, addr0))
	require.NoError(t, err)
	_, err = b.Wallet.AddressInfo(mustWitnessAddr(t, addr1))
	require.NoError(t, err)
}

// Test_depositAddrIndexScanner_sameUserMultipleGenerations: both generations of the same user are
// scanned as distinct scripts. A transaction paying both must produce two claims (the chain
// matches a generation by its script/amount); each script gets its own watermark key.
func Test_depositAddrIndexScanner_sameUserMultipleGenerations(t *testing.T) {
	const userID = testDepositUserA
	script0 := testP2WSHDepositScript("same-user-gen0")
	script1 := testP2WSHDepositScript("same-user-gen1")
	entries := []depositScriptEntry{
		{userID: userID, generation: 0, pkScript: script0},
		{userID: userID, generation: 1, pkScript: script1},
	}
	tx := testDepositTx(1,
		wire.NewTxOut(1000, script0),
		wire.NewTxOut(2000, script1),
	)
	blockHash := testBlockHash("same-user-multigen")
	rpc := newFakeDepositAddrIndexRPC(10)
	result := testSearchResult(t, tx, blockHash.String())
	rpc.results[testP2WSHDepositAddress(t, script0)] = []*btcjson.SearchRawTransactionsResult{result}
	rpc.results[testP2WSHDepositAddress(t, script1)] = []*btcjson.SearchRawTransactionsResult{result}
	rpc.addHeader(blockHash, 5, 6)

	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, entries, watermarks, &commits)
	scanner.scanOnce(context.Background())

	require.Len(t, commits, 2, "each paid script is its own claim")
	byAmount := map[btcutil.Amount]*btcPendingTx{}
	for _, p := range commits {
		require.Equal(t, userID, p.chain33DepositAddress)
		byAmount[p.depositAmount] = p
	}
	require.Equal(t, script0, byAmount[1000].depositPkScript)
	require.Equal(t, uint64(0), byAmount[1000].depositGeneration)
	require.Equal(t, script1, byAmount[2000].depositPkScript)
	require.Equal(t, uint64(1), byAmount[2000].depositGeneration)
	require.Equal(t, int64(5), watermarks[testDepositEntryKey(entries[0])])
	require.Equal(t, int64(5), watermarks[testDepositEntryKey(entries[1])])

	// processed is evaluated per (txid, userID, amount): skipping one generation's amount must not
	// skip the other generation's claim.
	var commits2 []*btcPendingTx
	scanner2 := newTestDepositAddrIndexScanner(rpc, entries, make(map[string]int64), &commits2)
	scanner2.lastBestHash = scanner.lastBestHash
	rpc.bestHeight = 11 // force a new round
	scanner2.processed = func(h chainhash.Hash, id string, amount btcutil.Amount) bool {
		return h == tx.TxHash() && id == userID && amount == 1000
	}
	scanner2.scanOnce(context.Background())
	require.Len(t, commits2, 1)
	require.Equal(t, btcutil.Amount(2000), commits2[0].depositAmount)
}

// TestAnalyzeTransaction_sameUserMultipleGenerationsStaySeparate: one tx paying two generation
// scripts of the same user must yield one pending per script (never a summed total), and pending
// keys must keep both entries distinct.
func TestAnalyzeTransaction_sameUserMultipleGenerationsStaySeparate(t *testing.T) {
	const userID = testDepositUserA
	svc, oldMat, newMat := multiGenerationTss(t, userID)
	b := &btcWallet{
		chainParams: chaincfg.RegressionNetParams,
		client:      &neutrinoClient{deposits: newDepositScriptSet(), tss: svc},
	}
	btc0, _ := multiGenEntries(t, userID, oldMat.pubBytes())
	btc1, _ := multiGenEntries(t, userID, newMat.pubBytes())
	b.client.deposits.addEntry(depositScriptEntry{userID: userID, kind: depositScriptKindBtc,
		generation: 0, pkScript: btc0})
	b.client.deposits.addEntry(depositScriptEntry{userID: userID, kind: depositScriptKindBtc,
		generation: 1, pkScript: btc1})

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x21}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1_000, btc0))
	tx.AddTxOut(wire.NewTxOut(2_500, btc1))
	hash := tx.TxHash()
	pendings := b.analyzeTransaction(&hash, tx)
	require.Len(t, pendings, 2, "different-generation scripts must not be summed into one claim")
	byGen := map[uint64]*btcPendingTx{}
	for _, p := range pendings {
		require.Equal(t, userID, p.chain33DepositAddress)
		byGen[p.depositGeneration] = p
	}
	require.Equal(t, btcutil.Amount(1_000), byGen[0].depositAmount)
	require.Equal(t, btcutil.Amount(2_500), byGen[1].depositAmount)
	require.Equal(t, btc0, byGen[0].depositPkScript)
	require.Equal(t, btc1, byGen[1].depositPkScript)

	// Pending-map keys distinguish the two scripts (different amount and script).
	b.pendingTxs = make(map[btcPendingKey]*btcPendingTx)
	blockHash := chainhash.Hash{0xef}
	b.handleTransaction(&wallet.TransactionSummary{Hash: &hash, Tx: tx}, 100, blockHash)
	require.Len(t, b.pendingTxs, 2)
	k0, k1 := pendingKeyOf(byGen[0]), pendingKeyOf(byGen[1])
	require.NotEqual(t, k0, k1)
	require.NotNil(t, b.pendingTxs[k0])
	require.NotNil(t, b.pendingTxs[k1])

	b.handleUnminedTransaction(hash)
	for _, key := range []btcPendingKey{k0, k1} {
		require.Equal(t, int32(-1), b.pendingTxs[key].blockHeight)
	}
}

// TestCommitDepositTx_sameUserMultipleGenerationsTracksPerAmount: committing both scripts'
// claims records processed state per (txid, depositAddress, amount), submits each script's
// amount separately, removes each pending key, and replays neither.
func TestCommitDepositTx_sameUserMultipleGenerationsTracksPerAmount(t *testing.T) {
	const userID = testDepositUserA
	svc, oldMat, newMat := multiGenerationTss(t, userID)
	b := &btcWallet{
		chainParams: chaincfg.RegressionNetParams,
		client:      &neutrinoClient{deposits: newDepositScriptSet(), tss: svc},
	}
	btc0, _ := multiGenEntries(t, userID, oldMat.pubBytes())
	btc1, _ := multiGenEntries(t, userID, newMat.pubBytes())
	b.client.deposits.addEntry(depositScriptEntry{userID: userID, kind: depositScriptKindBtc,
		generation: 0, pkScript: btc0})
	b.client.deposits.addEntry(depositScriptEntry{userID: userID, kind: depositScriptKindBtc,
		generation: 1, pkScript: btc1})

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x22}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1_000, btc0))
	tx.AddTxOut(wire.NewTxOut(2_500, btc1))
	hash := tx.TxHash()
	pendings := b.analyzeTransaction(&hash, tx)
	require.Len(t, pendings, 2)

	n, submitted := newCommitDepositTestClient(t, hash.String())
	n.deposits = b.client.deposits
	factoryBw := n.bw
	b.blockVerboseFn = factoryBw.blockVerboseFn
	b.coinbaseTxFn = factoryBw.coinbaseTxFn
	b.removePendingChan = factoryBw.removePendingChan
	n.bw = b
	b.client = n
	b.pendingTxs = make(map[btcPendingKey]*btcPendingTx)
	blockHash := chainhash.Hash{0xcd}
	for _, p := range pendings {
		p.blockHash = blockHash
		p.blockHeight = 100
		p.confirmations = 1
		b.pendingTxs[pendingKeyOf(p)] = p
	}
	for _, p := range pendings {
		require.NoError(t, n.commitDepositTx(p))
		require.Equal(t, depositStatusProcessed,
			n.getDepositState(depositStateKey(p.txHash, p.chain33DepositAddress, p.depositAmount)))
	}
	require.Len(t, *submitted, 2, "each generation's amount is submitted separately")
	amounts := map[int64]bool{}
	for _, dep := range *submitted {
		require.Equal(t, userID, dep.GetDepositAddress())
		amounts[dep.GetAmount()] = true
	}
	require.Equal(t, map[int64]bool{1000: true, 2500: true}, amounts)
	require.Len(t, b.removePendingChan, 2)

	// Replay: each already-processed claim only triggers its removal, no resubmission.
	for _, p := range pendings {
		require.NoError(t, n.commitDepositTx(p))
	}
	require.Len(t, *submitted, 2)
	require.Len(t, b.removePendingChan, 4)
}

// Test_depositAddrIndexWatermarks_perScriptPersistence: watermarks for two scripts of the same
// user persist under distinct pkScript keys and reload independently.
func Test_depositAddrIndexWatermarks_perScriptPersistence(t *testing.T) {
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "addrindex_watermarks.db")
	if err != nil {
		t.Skipf("walletdb/bdb unavailable: %v", err)
	}
	defer db.Close()
	n := &neutrinoClient{}
	n.neutrinoCfg.Database = db

	script0 := testP2WSHDepositScript("watermark-gen0")
	script1 := testP2WSHDepositScript("watermark-gen1")
	k0 := hex.EncodeToString(script0)
	k1 := hex.EncodeToString(script1)
	require.NoError(t, n.saveDepositAddrIndexWatermarks(map[string]int64{k0: 11, k1: 22}))

	loaded := n.loadDepositAddrIndexWatermarks([]string{k0, k1})
	require.Equal(t, int64(11), loaded[k0])
	require.Equal(t, int64(22), loaded[k1])
}
