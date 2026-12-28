package executor

import (
	"math"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

// TestClampHeightScanRangeOverflow covers F4: EndHeight = math.MaxInt64 and StartHeight near
// math.MaxInt64 must clamp without overflowing int64, keeping the scan bounded.
func TestClampHeightScanRangeOverflow(t *testing.T) {
	start, end := clampHeightScanRange(0, math.MaxInt64, 1000, 500)
	require.Equal(t, int64(0), start)
	require.Equal(t, int64(999), end)

	start, end = clampHeightScanRange(math.MaxInt64-1, math.MaxInt64, 1000, 500)
	require.Equal(t, int64(math.MaxInt64-1), start)
	require.Equal(t, int64(math.MaxInt64), end)

	start, end = clampHeightScanRange(math.MaxInt64-1, 0, 1000, 500)
	require.Equal(t, int64(math.MaxInt64-1), start)
	require.Equal(t, int64(math.MaxInt64), end)

	start, end = clampHeightScanRange(math.MaxInt64, math.MaxInt64, 1000, 500)
	require.Equal(t, int64(math.MaxInt64), start)
	require.Equal(t, int64(math.MaxInt64), end)
}

// TestListQueriesHeightRangeOverflow makes sure both height-indexed listing queries return
// promptly (no overflow-driven infinite loop) for extreme EndHeight / StartHeight values.
func TestListQueriesHeightRangeOverflow(t *testing.T) {
	r := newOverflowQueryExecutor(t)

	cases := []*rtypes.ReqListPendingTx{
		{StartHeight: 0, EndHeight: math.MaxInt64, Count: 10},
		{StartHeight: math.MaxInt64 - 1, EndHeight: math.MaxInt64, Count: 10},
		{StartHeight: math.MaxInt64 - 1, Count: 10},
		{StartHeight: math.MaxInt64, Count: 10},
	}
	for _, req := range cases {
		abandon, err := r.Query_ListAbandonRequests(req)
		require.NoError(t, err)
		require.Empty(t, abandon.GetItems())

		bump, err := r.Query_ListBumpWithdrawFeeRequests(req)
		require.NoError(t, err)
		require.Empty(t, bump.GetItems())

		deposits, err := r.Query_ListDepositRegistrations(req)
		require.NoError(t, err)
		require.Empty(t, deposits.GetItems())
	}
}

func newOverflowQueryExecutor(t *testing.T) *rgbx {
	t.Helper()
	dir, state, local := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	r := newRgbx().(*rgbx)
	r.SetAPI(api)
	r.SetStateDB(state)
	r.SetLocalDB(local)
	r.SetEnv(500, 0, 0)
	return r
}
