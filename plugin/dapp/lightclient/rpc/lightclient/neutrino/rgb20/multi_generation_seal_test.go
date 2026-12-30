package rgb20

import (
	"strings"
	"testing"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

// testRgbSealTssPubOld / testRgbSealTssPubNew are two valid compressed secp256k1 group pubkeys
// (G and 2G) used to model a rotation transition with two active generations.
var (
	testRgbSealTssPubOld = testRgbSealTssPub
	testRgbSealTssPubNew = mustHex("02c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5")
)

func transitionBridge() *fakeBridge {
	return &fakeBridge{rgbSealTssPubKeys: [][]byte{testRgbSealTssPubOld, testRgbSealTssPubNew}}
}

func derivedRgbSeal(t *testing.T, userID string, pub []byte) []byte {
	t.Helper()
	script, err := rtypes.DeriveRgbSealPkScript(userID, pub)
	require.NoError(t, err)
	return script
}

func depPayload(t *testing.T, addr string, seal []byte) *DepositSignPayload {
	proof := testDepositProof(t, 1)
	return &DepositSignPayload{
		Deposit: &rtypes.DepositAsset{
			Amount:         1000,
			DepositAddress: addr,
			AssetSymbol:    "RGB20_USDT",
			SealScript:     seal,
			TxProof:        proof,
		},
		Consignment:    []byte("consignment"),
		ReceiveID:      "recv-1",
		Chain33Addr:    addr,
		BtcBlockHeight: proof.BlockHeight,
		BtcBlockHash:   proof.BlockHash,
		BtcTxIndex:     proof.TxIndex,
	}
}

// Test_Deposit_OldGenerationRgbSealMintsDuringTransition: inside the rotation transition window
// the chain still accepts an older generation's RGB seal; a receive whose (pre-rotation) invoice
// names the old-generation seal must resolve, sign and mint instead of being rejected against the
// current generation.
func Test_Deposit_OldGenerationRgbSealMintsDuringTransition(t *testing.T) {
	mock := NewMockSidecar()
	bridge := transitionBridge()
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	txid := strings.Repeat("2", 64)
	rec := seedSettledReceive(t, adapter, "recv-old-gen", txid, 1000)
	oldSeal := derivedRgbSeal(t, rec.Chain33Addr, testRgbSealTssPubOld)
	newSeal := derivedRgbSeal(t, rec.Chain33Addr, testRgbSealTssPubNew)
	require.NotEqual(t, oldSeal, newSeal)
	rec.RgbSealScript = oldSeal
	require.NoError(t, adapter.receives.Put(rec))

	mock.ValidateResp = []*pb.ConsignmentValidation{{
		Valid: true, Amount: rec.Amount, AssetId: mockSidecarAssetID, SyncedHeight: 1_000_000,
		RecipientSealScript: oldSeal,
	}}
	require.NoError(t, adapter.submitDeposit(rec))

	require.Equal(t, 1, bridge.signCallCount(), "the old-generation seal must be signed")
	require.Len(t, bridge.submitted, 1)
	require.Equal(t, oldSeal, bridge.submitted[0].GetSealScript())
	reqs := mock.validateRequests()
	require.Len(t, reqs, 1)
	require.Equal(t, oldSeal, reqs[0].ExpectedRecipientSeal,
		"sidecar must pin the recipient output to the old-generation seal being redeemed")
}

// Test_Deposit_CurrentGenerationRgbSealStillMintsDuringTransition: the current generation keeps
// working while an older generation is still inside its transition window.
func Test_Deposit_CurrentGenerationRgbSealStillMintsDuringTransition(t *testing.T) {
	mock := NewMockSidecar()
	bridge := transitionBridge()
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	txid := strings.Repeat("3", 64)
	rec := seedSettledReceive(t, adapter, "recv-new-gen", txid, 1000)
	newSeal := derivedRgbSeal(t, rec.Chain33Addr, testRgbSealTssPubNew)
	require.Equal(t, newSeal, rec.RgbSealScript, "invoices must keep issuing on the current generation")

	mock.ValidateResp = []*pb.ConsignmentValidation{{
		Valid: true, Amount: rec.Amount, AssetId: mockSidecarAssetID, SyncedHeight: 1_000_000,
		RecipientSealScript: newSeal,
	}}
	require.NoError(t, adapter.submitDeposit(rec))
	require.Equal(t, 1, bridge.signCallCount())
	require.Len(t, bridge.submitted, 1)
	require.Equal(t, newSeal, bridge.submitted[0].GetSealScript())
}

// Test_Deposit_RetiredOrUnknownRgbSealFailsClosed: a script that matches no generation in the
// chain's active window (retired or unknown) is rejected before signing or submitting.
func Test_Deposit_RetiredOrUnknownRgbSealFailsClosed(t *testing.T) {
	mock := NewMockSidecar()
	// Only the current generation is still active on chain: the old-generation seal has retired.
	bridge := &fakeBridge{rgbSealTssPubKeys: [][]byte{testRgbSealTssPubNew}}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	txid := strings.Repeat("4", 64)
	rec := seedSettledReceive(t, adapter, "recv-retired-gen", txid, 1000)
	oldSeal := derivedRgbSeal(t, rec.Chain33Addr, testRgbSealTssPubOld)
	newSeal := rec.RgbSealScript

	cases := []struct {
		name string
		seal []byte
	}{
		{"retired old generation", oldSeal},
		{"unknown script", append(append([]byte(nil), newSeal[:len(newSeal)-1]...), newSeal[len(newSeal)-1]^0x01)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock.ValidateResp = nil
			c := *rec
			c.RgbSealScript = tc.seal
			require.NoError(t, adapter.receives.Put(&c))
			err := adapter.submitDeposit(&c)
			require.Error(t, err)
			require.Contains(t, err.Error(), "matches no active generation")
			require.Equal(t, 0, bridge.signCallCount())
			require.Equal(t, 0, bridge.submitCallCount())
			require.Empty(t, mock.validateRequests())
		})
	}
}

// Test_ValidateDepositConsignment_MultiGenerationSeal: signing nodes accept the old-generation
// seal inside the transition window, pin the sidecar to it, and reject scripts outside the active
// window or a sidecar answer that disagrees with the signed payload.
func Test_ValidateDepositConsignment_MultiGenerationSeal(t *testing.T) {
	mock := NewMockSidecar()
	bridge := transitionBridge()
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	oldSeal := derivedRgbSeal(t, "addr", testRgbSealTssPubOld)
	newSeal := derivedRgbSeal(t, "addr", testRgbSealTssPubNew)

	mock.ValidateResp = []*pb.ConsignmentValidation{{
		Valid: true, Amount: 1000, AssetId: mockSidecarAssetID, SyncedHeight: 200,
		RecipientSeal:       testRecipientSeal(t, 1),
		RecipientSealScript: oldSeal,
	}}
	require.NoError(t, adapter.ValidateDepositConsignment(depPayload(t, "addr", oldSeal)))
	reqs := mock.validateRequests()
	require.Len(t, reqs, 1)
	require.Equal(t, oldSeal, reqs[0].ExpectedRecipientSeal)

	// New generation still validates.
	mock.ValidateResp = []*pb.ConsignmentValidation{{
		Valid: true, Amount: 1000, AssetId: mockSidecarAssetID, SyncedHeight: 200,
		RecipientSeal:       testRecipientSeal(t, 1),
		RecipientSealScript: newSeal,
	}}
	require.NoError(t, adapter.ValidateDepositConsignment(depPayload(t, "addr", newSeal)))

	// Unknown script in the payload is rejected before the sidecar is called.
	bad := append([]byte(nil), newSeal...)
	bad[2] ^= 0x01
	before := len(mock.validateRequests())
	require.Error(t, adapter.ValidateDepositConsignment(depPayload(t, "addr", bad)))
	require.Len(t, mock.validateRequests(), before, "invalid payload seal must not reach the sidecar")

	// Sidecar answering with a script outside the active window is rejected.
	mock.ValidateResp = []*pb.ConsignmentValidation{{
		Valid: true, Amount: 1000, AssetId: mockSidecarAssetID, SyncedHeight: 200,
		RecipientSeal:       testRecipientSeal(t, 1),
		RecipientSealScript: bad,
	}}
	require.Error(t, adapter.ValidateDepositConsignment(depPayload(t, "addr", oldSeal)))

	// Empty seal is rejected (fail closed).
	require.Error(t, adapter.ValidateDepositConsignment(depPayload(t, "addr", nil)))
}
