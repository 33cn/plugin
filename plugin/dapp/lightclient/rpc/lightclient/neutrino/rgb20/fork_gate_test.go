package rgb20

import (
	"context"
	"testing"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

// forkGatedBridge implements the optional main-chain fork activation check on top of the
// existing fake bridge.
type forkGatedBridge struct {
	*fakeBridge
	gateErr error
}

func (b *forkGatedBridge) RgbxForkActivationError() error { return b.gateErr }

func TestWithdrawFlow_waitsForMainChainForkActivation(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &forkGatedBridge{fakeBridge: &fakeBridge{}, gateErr: rtypes.ErrWaitingForMainChainForkActivation}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	_, err := adapter.WithdrawFlow(context.Background(), &WithdrawRequest{
		Chain33TxHash:    []byte("chain33-withdraw-hash"),
		Amount:           500000,
		RecipientInvoice: "rgb:invoice",
		AssetSymbol:      "RGB20_USDT",
	})
	require.ErrorIs(t, err, rtypes.ErrWaitingForMainChainForkActivation)
	require.Empty(t, mock.buildRequests(), "must not build a withdrawal before fork activation")
	require.Zero(t, bridge.signCalls, "must not sign before fork activation")
	require.Zero(t, bridge.reserveCalls, "must not reserve fee inputs before fork activation")
	require.Empty(t, mock.AbandonRequests(), "waiting must not abandon/release reservations")
}

func TestSubmitDeposit_waitsForMainChainForkActivation(t *testing.T) {
	bridge := &forkGatedBridge{fakeBridge: &fakeBridge{}, gateErr: rtypes.ErrWaitingForMainChainForkActivation}
	adapter := newDepositTestAdapter(t, bridge, nil)
	rec := seedSettledReceive(t, adapter, "recv-fork-gate", testDepositTxid, 1000)

	err := adapter.submitDeposit(rec)
	require.ErrorIs(t, err, rtypes.ErrWaitingForMainChainForkActivation)
	require.Zero(t, bridge.signCalls, "must not run a signing round before fork activation")
	require.Zero(t, bridge.submitCalls, "must not submit before fork activation")
	require.Empty(t, bridge.spvTxids, "must not build SPV proof before fork activation")
	require.True(t, isDepositRetryNote(err), "waiting must be classified as a retry note, not a rejection")
}
