package rgb20

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// failPutKVStore wraps a KVStore and fails Put for one bucket (store-failure injection).
type failPutKVStore struct {
	KVStore
	failBucket []byte
}

func (s *failPutKVStore) Put(bucket, key, value []byte) error {
	if bytes.Equal(bucket, s.failBucket) {
		return errors.New("injected store put failure")
	}
	return s.KVStore.Put(bucket, key, value)
}

func newWithdrawLeaseTestAdapter(t *testing.T, mock *MockSidecar, bridge Chain33Bridge, store KVStore) (*Adapter, func()) {
	t.Helper()
	seedMockAsset(mock, mockSidecarAssetID, 6)
	sock, cleanup := StartTestSidecar(t, mock)
	cfg := Config{
		SidecarAddr: sock,
		Contracts: []Contract{
			{Symbol: "RGB20_USDT", AssetID: mockSidecarAssetID, MinDeposit: 100, MinWithdraw: 100},
		},
		ChangeAddress:            "bcrt1qxxxx",
		HeaderRelayConfirmations: 6,
	}
	adapter, err := NewAdapter(cfg, store)
	require.NoError(t, err)
	if bridge != nil {
		adapter.SetBridge(bridge)
	}
	require.NoError(t, adapter.Connect(context.Background()))
	return adapter, cleanup
}

func Test_Withdraw_FinalizeSuccessKeepsFeeLeaseOnLaterFailure(t *testing.T) {
	cases := []struct {
		name       string
		failBucket []byte
		broadcast  error
		wantErr    string
	}{
		{
			name:      "broadcast failure keeps lease",
			broadcast: errors.New("connection reset"),
			wantErr:   "broadcast",
		},
		{
			name:       "txid map store failure keeps lease",
			failBucket: withdrawTxidBucket,
			wantErr:    "injected store put failure",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := withdrawReq("chain33-finalize-lease-" + tc.name)
			mock := NewMockSidecar()
			bridge := &fakeBridge{broadcastErr: tc.broadcast}
			store := KVStore(newMemStore())
			if tc.failBucket != nil {
				store = &failPutKVStore{KVStore: store, failBucket: tc.failBucket}
			}
			adapter, cleanup := newWithdrawLeaseTestAdapter(t, mock, bridge, store)
			defer cleanup()

			armWithdrawBuildFor(t, mock, stickySealA, "tx-i4", req.Chain33TxHash)
			candA := &FeeInputCandidate{Outpoint: feeCandidateA, PkScript: []byte{0x51}, Amount: 1000}
			candB := &FeeInputCandidate{Outpoint: feeCandidateB, PkScript: []byte{0x52}, Amount: 2000}
			mock.BuildResp.UsedFeeInputs = []string{candA.Outpoint}
			bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
				return []*FeeInputCandidate{candA, candB}, nil
			})

			_, err := adapter.Withdraw(context.Background(), req)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
			released := bridge.releasedOutpoints()
			require.NotContains(t, released, candA.Outpoint,
				"fee input used by the finalized tx must stay leased after a post-finalize failure")
			require.Contains(t, released, candB.Outpoint, "unused candidate is still released")
		})
	}
}

func Test_Withdraw_PersistPendingAbandonFailureReleasesReservedCandidates(t *testing.T) {
	req := withdrawReq("chain33-persist-abandon-fail")
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	store := &failPutKVStore{KVStore: newMemStore(), failBucket: withdrawAbandonPendingBucket}
	adapter, cleanup := newWithdrawLeaseTestAdapter(t, mock, bridge, store)
	defer cleanup()

	armWithdrawBuildFor(t, mock, stickySealA, "tx-s3", req.Chain33TxHash)
	candA := &FeeInputCandidate{Outpoint: feeCandidateA, PkScript: []byte{0x51}, Amount: 1000}
	candB := &FeeInputCandidate{Outpoint: feeCandidateB, PkScript: []byte{0x52}, Amount: 2000}
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{candA, candB}, nil
	})

	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "persist pending withdrawal abandon")
	require.ElementsMatch(t, []string{candA.Outpoint, candB.Outpoint}, bridge.releasedOutpoints(),
		"a build that never became sticky/PSBT must release all reserved fee inputs")
}

func Test_MinDepositAndMinWithdrawEnforced(t *testing.T) {
	t.Run("deposit below minimum rejected; at minimum accepted", func(t *testing.T) {
		mock := NewMockSidecar()
		adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
		defer cleanup()

		_, err := adapter.CreateReceive(context.Background(), &DepositRequest{
			RequestID:   "req-below",
			AssetSymbol: "RGB20_USDT",
			Amount:      99,
			Chain33Addr: "bcrt1quser",
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "below minimum")
		require.Zero(t, mock.receiveCounter, "rejected deposit must not reach sidecar")

		rec, err := adapter.CreateReceive(context.Background(), &DepositRequest{
			RequestID:   "req-at-min",
			AssetSymbol: "RGB20_USDT",
			Amount:      100,
			Chain33Addr: "bcrt1quser",
		})
		require.NoError(t, err)
		require.Equal(t, int64(100), rec.Amount)
	})

	t.Run("withdraw below minimum rejected; at minimum accepted", func(t *testing.T) {
		mock := NewMockSidecar()
		bridge := &fakeBridge{}
		seedMockAsset(mock, mockSidecarAssetID, 6)
		sock, cleanup := StartTestSidecar(t, mock)
		defer cleanup()
		cfg := Config{
			SidecarAddr: sock,
			Contracts: []Contract{
				{Symbol: "RGB20_USDT", AssetID: mockSidecarAssetID, MinDeposit: 100, MinWithdraw: 500000},
			},
			ChangeAddress:            "bcrt1qxxxx",
			HeaderRelayConfirmations: 6,
		}
		adapter, err := NewAdapter(cfg, newMemStore())
		require.NoError(t, err)
		adapter.SetBridge(bridge)
		require.NoError(t, adapter.Connect(context.Background()))

		req := withdrawReq("chain33-min-withdraw")
		req.Amount = 499999
		_, err = adapter.Withdraw(context.Background(), req)
		require.Error(t, err)
		require.Contains(t, err.Error(), "below minimum")
		require.Empty(t, mock.buildRequests(), "rejected withdrawal must not build")

		req = withdrawReq("chain33-min-withdraw-ok")
		armWithdrawBuildFor(t, mock, stickySealA, "tx-min", req.Chain33TxHash)
		res, err := adapter.Withdraw(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, "tx-min", res.Txid)
	})
}
