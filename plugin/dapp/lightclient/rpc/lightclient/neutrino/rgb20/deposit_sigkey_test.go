package rgb20

import (
	"errors"
	"sync"
	"testing"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

// depositErrBridge decorates fakeBridge with per-recipient submit errors (and records attempts),
// so tests can drive two receives that share one BTC txid independently.
type depositErrBridge struct {
	*fakeBridge
	mu        sync.Mutex
	errByAddr map[string]error
	attempts  []*rtypes.DepositAsset
	calls     int
}

func (b *depositErrBridge) SubmitDeposit(dep *rtypes.DepositAsset) error {
	b.mu.Lock()
	b.calls++
	b.attempts = append(b.attempts, dep)
	err := b.errByAddr[dep.DepositAddress]
	b.mu.Unlock()
	return err
}

func (b *depositErrBridge) setErr(addr string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.errByAddr == nil {
		b.errByAddr = make(map[string]error)
	}
	b.errByAddr[addr] = err
}

func (b *depositErrBridge) attemptList() []*rtypes.DepositAsset {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*rtypes.DepositAsset, len(b.attempts))
	copy(out, b.attempts)
	return out
}

func (b *depositErrBridge) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

// seedSharedTxidReceive seeds a settled receive whose payment txid may be shared with siblings.
func seedSharedTxidReceive(t *testing.T, a *Adapter, receiveID, txid string, vout uint32, addr string, amount int64) *ReceiveRecord {
	t.Helper()
	seal := FormatOutpoint(txid, vout)
	reqID := "req-" + receiveID
	pubHex, sigHex, ts := testSignedRequest(t, reqID, amount)
	rec := &ReceiveRecord{
		ReceiveID:           receiveID,
		RequestID:           reqID,
		AssetSymbol:         "RGB20_USDT",
		Chain33Addr:         addr,
		Amount:              amount,
		Status:              ReceiveStatusSettled,
		Consignment:         []byte("consignment-bytes"),
		RequestPubKeyHex:    pubHex,
		RequestSignatureHex: sigHex,
		RequestTimestamp:    ts,
		Txid:                txid,
		Vout:                vout,
		Seal:                seal,
	}
	script, err := a.bridge.RgbSealPkScript(addr)
	require.NoError(t, err)
	rec.RgbSealScript = script
	require.NoError(t, a.receives.Put(rec))
	require.NoError(t, a.seals.Add(&Seal{
		Outpoint: seal, AssetID: mockSidecarAssetID, AssetSymbol: rec.AssetSymbol,
		Amount: amount, Status: SealStatusPendingMint,
	}))
	return rec
}

const testSharedTxid = "2222222222222222222222222222222222222222222222222222222222222222"

// TestSubmitDeposit_SharedTxidReceivesIndependentArtifacts: two receives on one BTC txid each
// sign, persist, reload after restart and submit their own DepositAsset (never each other's).
func TestSubmitDeposit_SharedTxidReceivesIndependentArtifacts(t *testing.T) {
	store := NewMemStore()
	bridge := &depositErrBridge{fakeBridge: &fakeBridge{}}
	adapter := newDepositTestAdapter(t, bridge, store)
	bridge.setDepth(testRequiredBest+10, testRgbxConfs)

	recA := seedSharedTxidReceive(t, adapter, "recv-a", testSharedTxid, 0, "addr-a", 1000)
	recB := seedSharedTxidReceive(t, adapter, "recv-b", testSharedTxid, 1, "addr-b", 2500)
	bridge.setErr("addr-a", errors.New("chain33 busy"))
	bridge.setErr("addr-b", errors.New("chain33 busy"))

	require.Error(t, adapter.submitDeposit(recA))
	require.Error(t, adapter.submitDeposit(recB))
	require.Equal(t, 2, bridge.signCallCount(), "each receive must run its own signing round")
	require.Equal(t, 2, adapter.depositSigs.Len(), "two receives sharing a txid need two artifacts")

	keyA, keyB := receiveArtifactKey(recA), receiveArtifactKey(recB)
	require.NotEqual(t, keyA, keyB)
	artA, err := adapter.depositSigs.Get(keyA)
	require.NoError(t, err)
	require.NotNil(t, artA)
	require.Equal(t, "recv-a", artA.ReceiveID)
	require.Equal(t, "addr-a", artA.Deposit.GetDepositAddress())
	require.Equal(t, int64(1000), artA.Deposit.GetAmount())
	artB, err := adapter.depositSigs.Get(keyB)
	require.NoError(t, err)
	require.NotNil(t, artB)
	require.Equal(t, "recv-b", artB.ReceiveID)
	require.Equal(t, "addr-b", artB.Deposit.GetDepositAddress())
	require.Equal(t, int64(2500), artB.Deposit.GetAmount())

	// Restart: a fresh adapter on the same store must reload both artifacts.
	bridge2 := &depositErrBridge{fakeBridge: &fakeBridge{}}
	bridge2.setDepth(testRequiredBest+10, testRgbxConfs)
	adapter2 := newDepositTestAdapter(t, bridge2, store)
	require.Equal(t, 2, adapter2.depositSigs.Len(), "both artifacts must survive reload")
	loadedA, err := adapter2.depositSigs.Get(keyA)
	require.NoError(t, err)
	require.NotNil(t, loadedA)
	loadedB, err := adapter2.depositSigs.Get(keyB)
	require.NoError(t, err)
	require.NotNil(t, loadedB)
	require.Equal(t, "recv-a", loadedA.ReceiveID)
	require.Equal(t, "recv-b", loadedB.ReceiveID)

	// Retries after restart reuse each artifact without re-signing and submit their own deposit.
	require.NoError(t, adapter2.submitDeposit(recA))
	require.NoError(t, adapter2.submitDeposit(recB))
	require.Equal(t, 0, bridge2.signCallCount(), "retries must reuse persisted artifacts")
	require.Equal(t, 2, bridge2.callCount())
	attempts := bridge2.attemptList()
	require.Len(t, attempts, 2)
	require.Equal(t, "addr-a", attempts[0].GetDepositAddress())
	require.Equal(t, int64(1000), attempts[0].GetAmount())
	require.Equal(t, "req-recv-a", attempts[0].GetRequestId())
	require.Equal(t, "addr-b", attempts[1].GetDepositAddress())
	require.Equal(t, int64(2500), attempts[1].GetAmount())
	require.Equal(t, "req-recv-b", attempts[1].GetRequestId())
	require.Equal(t, ReceiveStatusMinted, mustReceiveStatus(t, adapter2, recA.ReceiveID))
	require.Equal(t, ReceiveStatusMinted, mustReceiveStatus(t, adapter2, recB.ReceiveID))
	require.Equal(t, 0, adapter2.depositSigs.Len())
}

// TestSubmitDeposit_SharedTxidDuplicateProofMintsOnlyTarget: an already-consumed duplicate proof
// for receive A marks only A minted and deletes only A's artifact; B's artifact survives and is
// submitted/minted as B's own deposit.
func TestSubmitDeposit_SharedTxidDuplicateProofMintsOnlyTarget(t *testing.T) {
	store := NewMemStore()
	bridge := &depositErrBridge{fakeBridge: &fakeBridge{}}
	adapter := newDepositTestAdapter(t, bridge, store)
	bridge.setDepth(testRequiredBest+10, testRgbxConfs)

	recA := seedSharedTxidReceive(t, adapter, "recv-a", testSharedTxid, 0, "addr-a", 1000)
	recB := seedSharedTxidReceive(t, adapter, "recv-b", testSharedTxid, 1, "addr-b", 2500)
	bridge.setErr("addr-a", errors.New("chain33 busy"))
	bridge.setErr("addr-b", errors.New("chain33 busy"))
	require.Error(t, adapter.submitDeposit(recA))
	require.Error(t, adapter.submitDeposit(recB))
	require.Equal(t, 2, adapter.depositSigs.Len())

	// A's deposit is already on chain: the chain rejects the duplicate proof.
	bridge.setErr("addr-a", rtypes.ErrDuplicateDepositProof)
	require.NoError(t, adapter.submitDeposit(recA))
	require.Equal(t, ReceiveStatusMinted, mustReceiveStatus(t, adapter, recA.ReceiveID))
	require.False(t, adapter.seals.IsPendingMint(recA.Seal))
	require.Equal(t, 1, adapter.depositSigs.Len(), "only A's artifact may be deleted")
	_, err := adapter.depositSigs.Get(receiveArtifactKey(recA))
	require.NoError(t, err)
	require.Empty(t, mustArtifact(t, adapter, recA))
	artB := mustArtifact(t, adapter, recB)
	require.NotNil(t, artB)
	require.Equal(t, "recv-b", artB.ReceiveID)

	// B is still pending and must be submitted with its own signed artifact, no re-sign.
	require.True(t, adapter.seals.IsPendingMint(recB.Seal))
	bridge.setErr("addr-b", nil)
	signsBefore := bridge.signCallCount()
	require.NoError(t, adapter.submitDeposit(recB))
	require.Equal(t, signsBefore, bridge.signCallCount(), "B must reuse its surviving artifact")
	attempts := bridge.attemptList()
	require.NotEmpty(t, attempts)
	last := attempts[len(attempts)-1]
	require.Equal(t, "addr-b", last.GetDepositAddress())
	require.Equal(t, int64(2500), last.GetAmount())
	require.Equal(t, "req-recv-b", last.GetRequestId())
	require.Equal(t, ReceiveStatusMinted, mustReceiveStatus(t, adapter, recB.ReceiveID))
	require.Equal(t, 0, adapter.depositSigs.Len())
}

func mustArtifact(t *testing.T, a *Adapter, rec *ReceiveRecord) *SignedDepositArtifact {
	t.Helper()
	art, err := a.depositSigs.Get(receiveArtifactKey(rec))
	require.NoError(t, err)
	return art
}

// TestSubmitDeposit_DiscardsArtifactWhoseSealScriptDoesNotMatch: SealScript is verified against the
// receive's recorded invoice script on lookup; a mismatched cached artifact is discarded and the
// deposit is re-signed instead of replaying the wrong object.
func TestSubmitDeposit_DiscardsArtifactWhoseSealScriptDoesNotMatch(t *testing.T) {
	store := NewMemStore()
	bridge := &depositErrBridge{fakeBridge: &fakeBridge{}}
	adapter := newDepositTestAdapter(t, bridge, store)
	bridge.setDepth(testRequiredBest+10, testRgbxConfs)

	rec := seedSharedTxidReceive(t, adapter, "recv-seal", testSharedTxid, 0, "addr-seal", 1000)
	bad := &SignedDepositArtifact{
		Txid: rec.Txid, ReceiveID: rec.ReceiveID, Height: testProofHeight,
		Deposit: &rtypes.DepositAsset{
			Amount: rec.Amount, DepositAddress: rec.Chain33Addr, AssetSymbol: rec.AssetSymbol,
			SealScript: []byte("wrong-seal-script"), RequestId: rec.RequestID,
			ThresholdSig: []byte("stale-sig"),
		},
	}
	require.NoError(t, adapter.depositSigs.Put(bad))
	require.Equal(t, 1, adapter.depositSigs.Len())

	require.NoError(t, adapter.submitDeposit(rec))
	require.Equal(t, 1, bridge.signCallCount(), "mismatched cached artifact must not be replayed")
	attempts := bridge.attemptList()
	require.Len(t, attempts, 1)
	require.Equal(t, rec.RgbSealScript, attempts[0].GetSealScript())
	require.Equal(t, ReceiveStatusMinted, mustReceiveStatus(t, adapter, rec.ReceiveID))
	require.Equal(t, 0, adapter.depositSigs.Len())
}

// TestDepositSignatureStore_MigratesLegacyTxidKey: a pre-upgrade entry stored under bare txid is
// migrated to the composite key on load (and the legacy key removed), and a legacy entry with no
// ReceiveID is quarantined without crashing.
func TestDepositSignatureStore_MigratesLegacyTxidKey(t *testing.T) {
	store := NewMemStore()
	art := &SignedDepositArtifact{
		Txid: testSharedTxid, ReceiveID: "r", Height: 100,
		Deposit: &rtypes.DepositAsset{
			Amount: 1000, DepositAddress: "addr", AssetSymbol: "RGB20_USDT",
			RequestId: "req-r", ThresholdSig: []byte("sig"),
			TxProof: &rtypes.BtcTxProof{TxData: []byte("tx"), BlockHeight: 100},
		},
	}
	require.NoError(t, store.Put(depositSigBucket, []byte(testSharedTxid), mustJSON(art)))
	noReceive := &SignedDepositArtifact{Txid: "legacy-norecv", Deposit: art.Deposit}
	require.NoError(t, store.Put(depositSigBucket, []byte("legacy-norecv"), mustJSON(noReceive)))

	s := newDepositSignatureStore(store, nil)
	require.Equal(t, 1, s.Len())
	key := artifactKey(art)
	got, err := s.Get(key)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.True(t, got.durable)
	require.Equal(t, "r", got.ReceiveID)

	_, err = store.Get(depositSigBucket, []byte(testSharedTxid))
	require.Error(t, err, "legacy key must be removed after migration")
	raw, err := store.Get(depositSigBucket, []byte(key))
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	_, err = store.Get(depositSigBucket, []byte("legacy-norecv"))
	require.Error(t, err, "unattributable legacy entry must be quarantined")
	_, err = store.Get(quarantineBucket, []byte(string(depositSigBucket)+":"+hexString([]byte("legacy-norecv"))))
	require.NoError(t, err)
}
