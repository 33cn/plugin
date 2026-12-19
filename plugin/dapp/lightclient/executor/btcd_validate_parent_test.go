package executor

import (
	"sort"
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/stretchr/testify/require"
)

/*
 * Attach 上下文（每批首个头的 prevCtx）没有内存父链。btcd 的
 * CalcPastMedianTime 只沿 Parent() 回溯，不看 RelativeAncestorCtx 的 localDB 兜底，
 * 所以 Parent() 必须能从 localDB 补齐父链；否则 median-time-past 只有"前一个头"
 * 一个样本，时间戳低于父块但高于过去 11 块中位数的头会被误判 ErrBtcHeaderTimeTooOld。
 */

// storeHeaders 把 [1, n] 的单调递增时间戳头链写进 localDB，返回这些头。
func storeHeaders(t *testing.T, e *btcReorgTester, n uint64) []*ltypes.BtcHeader {
	t.Helper()
	headers := make([]*ltypes.BtcHeader, 0, n)
	var prev *ltypes.BtcHeader
	ts := time.Unix(1700000000, 0)
	for h := uint64(1); h <= n; h++ {
		ts = ts.Add(time.Minute)
		prev = mineBtcHeader(t, prev, h, btcTestBits, ts)
		require.NoError(t, e.localDB.Set(btcHeaderKey(h), types.Encode(prev)))
		headers = append(headers, prev)
	}
	return headers
}

func TestBtcHeaderContextParentFallsBackToLocalDB(t *testing.T) {
	e := newBtcReorgTester(t)
	headers := storeHeaders(t, e, 11)

	attach := newBtcHeaderContext(headers[10], nil, e.localDB)
	parent := attach.Parent()
	require.NotNil(t, parent)
	require.Equal(t, int32(10), parent.Height())
	require.Equal(t, headers[9].GetTime(), parent.Timestamp())

	// 父链完整时，median-time-past 用满 11 个样本；没有修复时这里只有 attach 自己一个。
	var samples []int64
	for ctx := blockchain.HeaderCtx(attach); ctx != nil; ctx = ctx.Parent() {
		samples = append(samples, ctx.Timestamp())
	}
	require.Len(t, samples, 11)
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	require.Equal(t, headers[5].GetTime(), samples[5])

	// 时间戳低于父块、但高于 11 块中位数：合法的头，不能被判 ErrTimeTooOld。
	median := blockchain.CalcPastMedianTime(attach)
	lowButLegal := headers[9].GetTime() - 30
	require.Less(t, median.Unix(), lowButLegal)
	require.Less(t, lowButLegal, headers[10].GetTime())
}

func TestBtcHeaderContextParentRejectsBranchMismatch(t *testing.T) {
	e := newBtcReorgTester(t)
	headers := storeHeaders(t, e, 10)

	// 高度 9 上写一个 hash 对不上的头（不同分支），Parent() 不能把它当成父块。
	other := mineBtcHeaderFrom(t, "0000000000000000000000000000000000000000000000000000000000000001", 9, btcTestBits, time.Unix(1600000000, 0))
	require.NoError(t, e.localDB.Set(btcHeaderKey(9), types.Encode(other)))

	attach := newBtcHeaderContext(headers[9], nil, e.localDB)
	require.Nil(t, attach.Parent())
}

func TestBtcHeaderContextParentWithoutLocalDB(t *testing.T) {
	e := newBtcReorgTester(t)
	headers := storeHeaders(t, e, 3)

	attach := newBtcHeaderContext(headers[2], nil, nil)
	require.Nil(t, attach.Parent())

	// 内存父链优先，不受 localDB 是否可用影响。
	withMemParent := newBtcHeaderContext(headers[2], newBtcHeaderContext(headers[1], nil, nil), nil)
	require.NotNil(t, withMemParent.Parent())
	require.Equal(t, int32(2), withMemParent.Parent().Height())
}
