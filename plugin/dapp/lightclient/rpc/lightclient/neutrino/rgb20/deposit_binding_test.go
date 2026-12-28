package rgb20

import (
	"errors"
	"testing"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

var errTestGate = errors.New("btc best unavailable")

// Test_ValidateDepositConsignment_BindsSpvToRecipientSealAndDepth pins the signing-node checks
// that bind the consignment and the coordinator's payload claims to the SPV-proven BTC tx:
//   - payload block height / hash / tx index must match the proof (height 0 is not a bypass);
//   - the sidecar recipient seal outpoint must be anchored in the proven tx;
//   - the proof must satisfy the on-chain minBtcConfirmations depth gate.
func Test_ValidateDepositConsignment_BindsSpvToRecipientSealAndDepth(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	expectedSeal, err := bridge.RgbSealPkScript("addr")
	require.NoError(t, err)
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	proof := testDepositProof(t, 1)
	basePayload := func() *DepositSignPayload {
		return &DepositSignPayload{
			Deposit: &rtypes.DepositAsset{
				Amount:         1000,
				DepositAddress: "addr",
				AssetSymbol:    "RGB20_USDT",
				SealScript:     expectedSeal,
				TxProof:        proof,
			},
			Consignment:    []byte("consignment"),
			ReceiveID:      "recv-1",
			Chain33Addr:    "addr",
			BtcBlockHeight: proof.BlockHeight,
			BtcBlockHash:   proof.BlockHash,
			BtcTxIndex:     proof.TxIndex,
		}
	}
	validResp := func() *pb.ConsignmentValidation {
		return &pb.ConsignmentValidation{
			Valid: true, Amount: 1000, AssetId: mockSidecarAssetID, SyncedHeight: 200,
			RecipientSeal:       testRecipientSeal(t, 1),
			RecipientSealScript: expectedSeal,
		}
	}

	mock.ValidateResp = []*pb.ConsignmentValidation{validResp()}
	require.NoError(t, adapter.ValidateDepositConsignment(basePayload()))

	t.Run("recipient seal anchored in a different tx is rejected", func(t *testing.T) {
		resp := validResp()
		resp.RecipientSeal = testRecipientSeal(t, 2)
		mock.ValidateResp = []*pb.ConsignmentValidation{resp}
		require.ErrorContains(t, adapter.ValidateDepositConsignment(basePayload()), "not anchored")
	})
	t.Run("empty recipient seal is rejected", func(t *testing.T) {
		resp := validResp()
		resp.RecipientSeal = ""
		mock.ValidateResp = []*pb.ConsignmentValidation{resp}
		require.ErrorContains(t, adapter.ValidateDepositConsignment(basePayload()), "no recipient seal")
	})
	t.Run("malformed recipient seal is rejected", func(t *testing.T) {
		for _, bad := range []string{"not-an-outpoint", "zzzz:0", "abcd:notanumber"} {
			resp := validResp()
			resp.RecipientSeal = bad
			mock.ValidateResp = []*pb.ConsignmentValidation{resp}
			require.ErrorContains(t, adapter.ValidateDepositConsignment(basePayload()), "recipient seal outpoint",
				"outpoint %q must be rejected", bad)
		}
	})
	t.Run("payload block height mismatch is rejected", func(t *testing.T) {
		p := basePayload()
		p.BtcBlockHeight = proof.BlockHeight + 1
		require.ErrorContains(t, adapter.ValidateDepositConsignment(p), "block height mismatch")
	})
	t.Run("payload block height zero is rejected", func(t *testing.T) {
		p := basePayload()
		p.BtcBlockHeight = 0
		require.ErrorContains(t, adapter.ValidateDepositConsignment(p), "no btc block height")
	})
	t.Run("payload block hash mismatch is rejected", func(t *testing.T) {
		p := basePayload()
		p.BtcBlockHash = "deadbeef"
		require.ErrorContains(t, adapter.ValidateDepositConsignment(p), "block hash mismatch")
	})
	t.Run("payload empty block hash is rejected", func(t *testing.T) {
		p := basePayload()
		p.BtcBlockHash = ""
		require.ErrorContains(t, adapter.ValidateDepositConsignment(p), "block hash mismatch")
	})
	t.Run("payload tx index mismatch is rejected", func(t *testing.T) {
		p := basePayload()
		p.BtcTxIndex = proof.TxIndex + 1
		require.ErrorContains(t, adapter.ValidateDepositConsignment(p), "tx index mismatch")
	})
	t.Run("insufficient confirmation depth is rejected", func(t *testing.T) {
		// Header confirmations below the on-chain N must fail closed.
		bridge.setSpvConfirmations(testRgbxConfs - 1)
		require.ErrorContains(t, adapter.ValidateDepositConsignment(basePayload()), "confirmation depth")
	})
	t.Run("unavailable min confirmations query is rejected", func(t *testing.T) {
		bridge.setSpvConfirmations(defaultTestRgbxMinConfs)
		bridge.setDepthErrs(nil, errTestGate)
		require.ErrorContains(t, adapter.ValidateDepositConsignment(basePayload()), "confirmation depth")
	})
}

// Test_ValidateDepositConsignment_UsesOnChainHeaderConfirmationsNotLocalBest reproduces the
// validator-node case: validators never start neutrino / handleBlockSync, so BtcBestHeight errors
// ("local btc best block not available yet"). The signer-side depth check must use the on-chain
// canonical lightclient header confirmations returned by VerifyDepositSpvWithConfirmations, not
// the local BTC best height.
func Test_ValidateDepositConsignment_UsesOnChainHeaderConfirmationsNotLocalBest(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	expectedSeal, err := bridge.RgbSealPkScript("addr")
	require.NoError(t, err)
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	proof := testDepositProof(t, 1)
	payload := &DepositSignPayload{
		Deposit: &rtypes.DepositAsset{
			Amount:         1000,
			DepositAddress: "addr",
			AssetSymbol:    "RGB20_USDT",
			SealScript:     expectedSeal,
			TxProof:        proof,
		},
		Consignment:    []byte("consignment"),
		ReceiveID:      "recv-1",
		Chain33Addr:    "addr",
		BtcBlockHeight: proof.BlockHeight,
		BtcBlockHash:   proof.BlockHash,
		BtcTxIndex:     proof.TxIndex,
	}
	validResp := func() *pb.ConsignmentValidation {
		return &pb.ConsignmentValidation{
			Valid: true, Amount: 1000, AssetId: mockSidecarAssetID, SyncedHeight: 200,
			RecipientSeal:       testRecipientSeal(t, 1),
			RecipientSealScript: expectedSeal,
		}
	}

	// Validator-like node: local BTC best is unavailable (BtcBestHeight returns an error).
	bridge.setDepth(0, defaultTestRgbxMinConfs)
	bridge.mu.Lock()
	bridge.bestErr = errTestGate
	bridge.mu.Unlock()
	bridge.setSpvConfirmations(defaultTestRgbxMinConfs)

	mock.ValidateResp = []*pb.ConsignmentValidation{validResp()}
	require.NoError(t, adapter.ValidateDepositConsignment(payload),
		"header confirmations >= N must pass even when local BtcBestHeight is unavailable")

	// Header confirmations below N are rejected.
	bridge.setSpvConfirmations(defaultTestRgbxMinConfs - 1)
	mock.ValidateResp = []*pb.ConsignmentValidation{validResp()}
	require.ErrorContains(t, adapter.ValidateDepositConsignment(payload), "confirmation depth insufficient")

	// Unknown on-chain N is rejected (fail-closed).
	bridge.setSpvConfirmations(defaultTestRgbxMinConfs)
	bridge.setDepthErrs(nil, errTestGate)
	mock.ValidateResp = []*pb.ConsignmentValidation{validResp()}
	require.ErrorContains(t, adapter.ValidateDepositConsignment(payload), "confirmation depth")
}
