package rgb20

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
)

// Finding 1: once BuildWithdrawal returns rsp.Psbt the sidecar has reserved seals and archived
// the build. Any failure before RecordWithdrawBuild records it as sticky/PSBT must release the
// reservation (AbandonWithdrawal), and Abandon RPC failure must leave a persistent marker for
// the release worker to retry.

func Test_Withdraw_ValidationFailureAbandonsBuiltPsbt(t *testing.T) {
	req := withdrawReq("chain33-validate-fail")
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	armWithdrawBuildFor(t, mock, stickySealA, "tx-validate", req.Chain33TxHash)
	mock.ValidateResp = []*pb.ConsignmentValidation{{Valid: false, ErrorMessage: "bad consignment"}}

	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "validate withdrawal")
	require.Equal(t, [][]byte{mock.BuildResp.Psbt}, mock.AbandonRequests(),
		"unrecorded build must be abandoned with the exact PSBT returned by BuildWithdrawal")
	require.Empty(t, adapter.PendingAbandonPsbts(), "successful immediate abandon clears the marker")
	require.Empty(t, adapter.GetStickySeal(req.Chain33TxHash))
	require.Nil(t, adapter.GetWithdrawPsbt(req.Chain33TxHash))
}

func Test_Withdraw_ReplayLeaseFailureKeepsRecordedBuild(t *testing.T) {
	req := withdrawReq("chain33-replay-lease-fail")
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	oldFee := &FeeInputCandidate{Outpoint: feeCandidateA, PkScript: []byte{0x51}, Amount: 1000}
	newFee := &FeeInputCandidate{Outpoint: feeCandidateB, PkScript: []byte{0x52}, Amount: 2000}

	// First attempt: sticky/PSBT recorded, signing fails => must NOT abandon (sticky replay).
	armWithdrawBuildFor(t, mock, stickySealA, "tx-replay", req.Chain33TxHash)
	mock.BuildResp.UsedFeeInputs = []string{oldFee.Outpoint}
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{oldFee}, nil
	})
	bridge.signErr = errors.New("sign timeout")
	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sign psbt")
	require.Empty(t, mock.AbandonRequests(), "failures after RecordWithdrawBuild must not abandon")
	require.NotNil(t, adapter.GetWithdrawPsbt(req.Chain33TxHash))

	// Second attempt replays the old fee input; re-leasing fails before validation.
	bridge.signErr = nil
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{newFee}, nil
	})
	armWithdrawBuildFor(t, mock, stickySealA, "tx-replay", req.Chain33TxHash)
	mock.BuildResp.UsedFeeInputs = []string{oldFee.Outpoint}
	bridge.setLeaseFeeFn(func([]string) ([]*FeeInputCandidate, error) {
		return nil, errors.New("old fee input already spent")
	})
	_, err = adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "re-lease replayed withdrawal fee inputs")
	require.Empty(t, mock.AbandonRequests(),
		"replay builds back the sticky record and must never be abandoned on failure")
	require.Equal(t, mock.BuildResp.Psbt, adapter.GetWithdrawPsbt(req.Chain33TxHash),
		"the recorded build stays releasable via ReleaseWithdrawBuild")
	require.Empty(t, adapter.PendingAbandonPsbts())
}

func Test_Withdraw_RecordWithdrawBuildFailureOnReplayDoesNotAbandon(t *testing.T) {
	req := withdrawReq("chain33-record-fail")
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	// Pre-seed a conflicting sticky seal (replay path) so RecordWithdrawBuild rejects the
	// sidecar's mismatched build. A replay build must not be abandoned: its archive backs
	// the sticky record.
	require.NoError(t, adapter.SetStickySeal(req.Chain33TxHash, []string{stickySealB}))
	armWithdrawBuildFor(t, mock, stickySealA, "tx-record", req.Chain33TxHash)

	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	class, unrecoverable := IsUnrecoverableWithdraw(err)
	require.True(t, unrecoverable, "err=%v", err)
	require.Equal(t, unrecoverableClassStickySealMismatch, class)
	require.Empty(t, mock.AbandonRequests())
	require.Empty(t, adapter.PendingAbandonPsbts())
	require.Equal(t, stickySealB, adapter.GetStickySeal(req.Chain33TxHash))
}

// Test_Withdraw_ReplayValidationFailureDoesNotAbandon: a sticky-recorded build is replayed
// after a broadcast failure; if validation or anything else after BuildWithdrawal fails,
// the replay must NOT call AbandonWithdrawal (that would delete the sidecar's replay archive
// and make the next retry rebuild a different tx => sticky-seal-mismatch lock).
func Test_Withdraw_ReplayValidationFailureDoesNotAbandon(t *testing.T) {
	req := withdrawReq("chain33-replay-validate-fail")
	mock := NewMockSidecar()
	bridge := &fakeBridge{signErr: errors.New("sign timeout")}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	// First attempt: build + validate + sticky persist succeed, signing fails.
	armWithdrawBuildFor(t, mock, stickySealA, "tx-replay", req.Chain33TxHash)
	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sign psbt")
	recordedPsbt := mock.BuildResp.Psbt
	require.Empty(t, mock.AbandonRequests())
	require.Equal(t, recordedPsbt, adapter.GetWithdrawPsbt(req.Chain33TxHash))
	require.Empty(t, adapter.PendingAbandonPsbts())

	// Retry replays the sticky build, but validation fails.
	bridge.signErr = nil
	armWithdrawBuildFor(t, mock, stickySealA, "tx-replay", req.Chain33TxHash)
	mock.ValidateResp = []*pb.ConsignmentValidation{{Valid: false, ErrorMessage: "bad consignment"}}
	_, err = adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "validate withdrawal")
	require.Empty(t, mock.AbandonRequests(),
		"replay build must not be abandoned on validation failure")
	require.Empty(t, adapter.PendingAbandonPsbts(),
		"replay build must not leave an orphan abandon marker")
	require.Equal(t, recordedPsbt, adapter.GetWithdrawPsbt(req.Chain33TxHash))
	require.Equal(t, stickySealA, adapter.GetStickySeal(req.Chain33TxHash))
}

func Test_Withdraw_SuccessDoesNotAbandon(t *testing.T) {
	req := withdrawReq("chain33-success-no-abandon")
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	armWithdrawBuildFor(t, mock, stickySealA, "tx-success", req.Chain33TxHash)
	_, err := adapter.Withdraw(context.Background(), req)
	require.NoError(t, err)
	require.Empty(t, mock.AbandonRequests(), "successful recorded build must not be abandoned")
	require.Empty(t, adapter.PendingAbandonPsbts())
}

func Test_Withdraw_AbandonFailurePersistedAndRetried(t *testing.T) {
	req := withdrawReq("chain33-abandon-retry")
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	armWithdrawBuildFor(t, mock, stickySealA, "tx-abandon", req.Chain33TxHash)
	validateFail := []*pb.ConsignmentValidation{{Valid: false, ErrorMessage: "bad consignment"}}
	mock.ValidateResp = validateFail
	mock.AbandonErr = errors.New("sidecar unavailable")

	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	wantPsbt := mock.BuildResp.Psbt
	require.Equal(t, [][]byte{wantPsbt}, adapter.PendingAbandonPsbts(),
		"failed abandon RPC must leave the persistent orphan marker")
	require.Len(t, mock.AbandonRequests(), 1)

	// Next worker cycle retries the persisted marker and clears it on success.
	mock.AbandonErr = nil
	adapter.RetryPendingWithdrawAbandons(context.Background())
	require.Empty(t, adapter.PendingAbandonPsbts())
	require.Equal(t, [][]byte{wantPsbt, wantPsbt}, mock.AbandonRequests())
}

func Test_Withdraw_ConsecutiveFailuresEachReleaseTheirBuild(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	var want, got [][]byte
	for i, seal := range []string{stickySealA, stickySealB} {
		req := withdrawReq("chain33-consecutive-" + string(rune('a'+i)))
		armWithdrawBuildFor(t, mock, seal, "tx-consecutive", req.Chain33TxHash)
		mock.ValidateResp = []*pb.ConsignmentValidation{{Valid: false, ErrorMessage: "bad consignment"}}
		_, err := adapter.Withdraw(context.Background(), req)
		require.Error(t, err)
		want = append(want, mock.BuildResp.Psbt)
	}
	got = mock.AbandonRequests()
	require.Equal(t, want, got, "every failed build must correspond to exactly one abandon")
	require.Empty(t, adapter.PendingAbandonPsbts())
}

func Test_RetryPendingAbandons_SkipsRecordedBuildMarker(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	req := withdrawReq("chain33-recorded-marker")
	armWithdrawBuildFor(t, mock, stickySealA, "tx-recorded", req.Chain33TxHash)
	psbt := mock.BuildResp.Psbt
	// Crash window: RecordWithdrawBuild succeeded but the temporary marker was not cleared.
	require.NoError(t, adapter.persistPendingAbandon(psbt))
	require.NoError(t, adapter.RecordWithdrawBuild(req.Chain33TxHash, psbt, []string{stickySealA}))

	adapter.RetryPendingWithdrawAbandons(context.Background())
	require.Empty(t, adapter.PendingAbandonPsbts())
	require.Empty(t, mock.AbandonRequests(),
		"a marker matching a recorded sticky/PSBT build must be dropped without Abandon")
	require.Equal(t, psbt, adapter.GetWithdrawPsbt(req.Chain33TxHash))
}
