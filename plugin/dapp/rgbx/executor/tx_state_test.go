package executor

import (
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

func newEmptyPayloadStateExecutor(t *testing.T, txHash []byte) (*rgbx, db.DB) {
	t.Helper()
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	r := newRgbx().(*rgbx)
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	r.SetAPI(api)
	r.SetStateDB(state)
	setTxStateRawForTest(t, state, txHash, nil, &rtypes.PendingTx{TxHash: txHash})
	return r, state
}

// Test_readTxPayload_emptyPayloadFailurePaths covers the empty-payload record (pending fields
// present, payload nil) across unlock / abandon / bump / confirmWithdrawSettlement.
func Test_readTxPayload_emptyPayloadFailurePaths(t *testing.T) {
	burnHash := []byte("empty-payload-burn")

	t.Run("unlock check", func(t *testing.T) {
		r, _ := newEmptyPayloadStateExecutor(t, burnHash)
		err := r.checkUnlock("txH", &rtypes.UnlockAsset{
			BurnTxHash: burnHash, AssetSymbol: "BTC", Amount: 1, Owner: "owner",
		})
		require.Equal(t, ErrWithdrawNotExist, err)
	})

	t.Run("unlock exec", func(t *testing.T) {
		r, _ := newEmptyPayloadStateExecutor(t, burnHash)
		_, err := r.Exec_Unlock(&rtypes.UnlockAsset{
			BurnTxHash: burnHash, AssetSymbol: "BTC", Amount: 1, Owner: "owner",
		}, signedTestTx("unlock-empty-payload"), 0)
		require.Equal(t, ErrWithdrawNotExist, err)
	})

	t.Run("abandon check", func(t *testing.T) {
		r, _ := newEmptyPayloadStateExecutor(t, burnHash)
		err := r.checkAbandon("txH", &rtypes.AbandonWithdraw{BurnTxHash: burnHash, Owner: "owner"})
		require.Equal(t, ErrWithdrawNotExist, err)
	})

	t.Run("abandon exec", func(t *testing.T) {
		r, _ := newEmptyPayloadStateExecutor(t, burnHash)
		_, err := r.Exec_Abandon(&rtypes.AbandonWithdraw{BurnTxHash: burnHash, Owner: "owner"},
			signedTestTx("abandon-empty-payload"), 0)
		require.Equal(t, ErrWithdrawNotExist, err)
	})

	t.Run("bump withdraw fee", func(t *testing.T) {
		r, _ := newEmptyPayloadStateExecutor(t, burnHash)
		err := r.checkBumpWithdrawFee("owner", "txH", &rtypes.BumpWithdrawFee{
			WithdrawalTxHash: burnHash, FeeRate: 20,
		})
		require.Equal(t, ErrWithdrawNotExist, err)
	})

	t.Run("confirm withdraw settlement", func(t *testing.T) {
		r, _ := newEmptyPayloadStateExecutor(t, burnHash)
		_, err := r.confirmWithdrawSettlement(&rtypes.ConfirmTx{TxHash: burnHash}, "txH", "cH")
		require.ErrorIs(t, err, ErrTxStatePayloadEmpty)
	})

	t.Run("readTxPayload direct", func(t *testing.T) {
		r, _ := newEmptyPayloadStateExecutor(t, burnHash)
		out := &rtypes.WithdrawAsset{}
		err := readTxPayload(r.GetStateDB(), burnHash, out)
		require.ErrorIs(t, err, ErrTxStatePayloadEmpty)
		require.Equal(t, types.ErrNotFound, readTxPayload(r.GetStateDB(), []byte("missing"), out))
	})
}
