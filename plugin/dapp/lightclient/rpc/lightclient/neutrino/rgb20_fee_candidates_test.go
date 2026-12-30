package neutrino

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/stretchr/testify/require"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// 本文件覆盖 #102 的主池 UTXO 选择策略：金额降序、有界输入数、覆盖不了即 fail-closed。

func testFeeUTXO(outpointIndex byte, vout uint32, amount int64) *UTXO {
	var hash chainhash.Hash
	hash[0] = outpointIndex
	return &UTXO{
		OutPoint: wire.OutPoint{Hash: hash, Index: vout},
		Amount:   btcutil.Amount(amount),
		PkScript: []byte{0x00, 0x14, 0x01},
	}
}

func TestSelectFeeCandidateUTXOs_LargestFirstBounded(t *testing.T) {
	utxos := []*UTXO{
		testFeeUTXO(1, 0, 1_000),
		testFeeUTXO(2, 0, 5_000),
		testFeeUTXO(3, 0, 3_000),
	}
	selected, err := selectFeeCandidateUTXOs(utxos, 6_000, 2)
	require.NoError(t, err)
	require.Len(t, selected, 2, "must stop at the input bound")
	require.Equal(t, btcutil.Amount(5_000), selected[0].Amount)
	require.Equal(t, btcutil.Amount(3_000), selected[1].Amount)
}

func TestSelectFeeCandidateUTXOs_InsufficientFunds(t *testing.T) {
	utxos := []*UTXO{testFeeUTXO(1, 0, 5_000), testFeeUTXO(2, 0, 3_000)}
	selected, err := selectFeeCandidateUTXOs(utxos, 10_000, 4)
	require.Error(t, err)
	require.Nil(t, selected)
	require.Contains(t, err.Error(), "insufficient main-pool BTC")
}

func TestSelectFeeCandidateUTXOs_InputBoundCannotBeExceeded(t *testing.T) {
	// Enough total, but not within one input.
	utxos := []*UTXO{testFeeUTXO(1, 0, 50), testFeeUTXO(2, 0, 50)}
	selected, err := selectFeeCandidateUTXOs(utxos, 100, 1)
	require.Error(t, err)
	require.Nil(t, selected)
}

func TestSelectFeeCandidateUTXOs_ZeroTargetNeedsNothing(t *testing.T) {
	selected, err := selectFeeCandidateUTXOs([]*UTXO{testFeeUTXO(1, 0, 100)}, 0, 4)
	require.NoError(t, err)
	require.Empty(t, selected)
}

func TestRGB20WithdrawFeeReserveTarget_ConservativeAndBounded(t *testing.T) {
	// 零费率时仍覆盖 tapret host dust + 收款 dust + RGB 找零封印 dust + 最小非灰尘明文找零。
	outputs := rgb20WithdrawTapretHostDust + 2*rgb20WithdrawRecipientDust + rgb20WithdrawPlainChangeDust
	require.EqualValues(t, 546, rgb20WithdrawRecipientDust, "recipient/change-seal dust")
	require.EqualValues(t, 546, rgb20WithdrawTapretHostDust, "tapret host dust (matches sidecar TAPRET_HOST_DUST)")
	require.EqualValues(t, 294, rgb20WithdrawPlainChangeDust, "P2WPKH plain-change dust")
	require.EqualValues(t, 1932, outputs, "host + recipient + RGB change seal + plain change")
	require.EqualValues(t, outputs, int64(rgb20WithdrawFeeReserveTarget(0)))

	// 用侧车同样的 5 输出字节模型（10 + 41*n + 31*5 + 68*n + 57，n = 有界输入数）计算最坏情况。
	n := int64(rgb20WithdrawMaxSealInputs + rgb20WithdrawMaxFeeInputs)
	vbytes := int64(10) + 41*n + 31*5 + 68*n + rgb20WithdrawCommitmentOutputBytes
	require.EqualValues(t, outputs+vbytes*50, int64(rgb20WithdrawFeeReserveTarget(50)))
	require.Greater(t, int64(rgb20WithdrawFeeReserveTarget(50)), int64(rgb20WithdrawFeeReserveTarget(10)))
	// 负费率按 0 处理，不会算出负的预留额。
	require.EqualValues(t, outputs, int64(rgb20WithdrawFeeReserveTarget(-5)))
	// 相对旧布局（OP_RETURN host、2 dust、4 输出模型）多覆盖 host dust 546 与一个输出字节档。
	oldOutputs := 2*rgb20WithdrawRecipientDust + rgb20WithdrawPlainChangeDust
	oldVbytes := int64(10) + 41*n + 31*4 + 68*n + rgb20WithdrawCommitmentOutputBytes
	require.EqualValues(t, outputs-oldOutputs, rgb20WithdrawTapretHostDust)
	require.EqualValues(t, 31, vbytes-oldVbytes)
	require.EqualValues(t,
		(oldOutputs+oldVbytes*50)+rgb20WithdrawTapretHostDust+31*50,
		int64(rgb20WithdrawFeeReserveTarget(50)))
}

// ReserveWithdrawFeeInputs 必须按**本次提现实际使用的费率**预留，而不是治理上限：上限只约束
// 签名，按上限预留会把锁放大约 50 倍，侧车构建时又把多余 BTC 并进 RGB change seal，主池被抽干。
func TestReserveWithdrawFeeInputs_UsesChosenRateNotGovernanceCap(t *testing.T) {
	f := newFakeSelectionWallet(60_000)
	w := &btcWallet{Wallet: &wallet.Wallet{}}
	f.install(w)
	// No bridgeConfig ⇒ the cap falls back to defaultSweepMaxFeeRate (50 sat/vB).
	n := &neutrinoClient{bw: w}

	cands, err := n.ReserveWithdrawFeeInputs(rtypes.BTCSymbol, 1)
	require.NoError(t, err, "1 sat/vB target (~dust + model) fits in the single 60k UTXO")
	require.Len(t, cands, 1)
	require.EqualValues(t, 60_000, cands[0].Amount)
	require.Equal(t, 1, f.leaseCount())

	// The target is exactly the worst-case outputs + the 5-output byte model at the chosen rate
	// (not the cap's 50): tapret host dust + recipient dust + RGB change-seal dust + min plain
	// change + fee.
	nInputs := int64(rgb20WithdrawMaxSealInputs + rgb20WithdrawMaxFeeInputs)
	vbytes := int64(10) + 41*nInputs + 31*5 + 68*nInputs + rgb20WithdrawCommitmentOutputBytes
	outputs := rgb20WithdrawTapretHostDust + 2*rgb20WithdrawRecipientDust + rgb20WithdrawPlainChangeDust
	require.EqualValues(t, outputs+vbytes, int64(rgb20WithdrawFeeReserveTarget(1)))

	// The old cap-based target would not fit: this is what made the reservation ~50x too large.
	require.Greater(t, int64(rgb20WithdrawFeeReserveTarget(defaultSweepMaxFeeRate)), int64(60_000))
	require.LessOrEqual(t, int64(rgb20WithdrawFeeReserveTarget(1)), int64(60_000))

	t.Run("zero rate floors at 1 sat/vB", func(t *testing.T) {
		f0 := newFakeSelectionWallet(60_000)
		w0 := &btcWallet{Wallet: &wallet.Wallet{}}
		f0.install(w0)
		cands, err := (&neutrinoClient{bw: w0}).ReserveWithdrawFeeInputs(rtypes.BTCSymbol, 0)
		require.NoError(t, err)
		require.Len(t, cands, 1)
	})
}

// ---- 选择串行化 + lease 感知（BTC 提现 vs RGB20 费输入候选）----

// fakeSelectionWallet 是本包内的"钱包替身"：提供 UTXO 列表、有效 lease 视图，并记录 lease。
// 通过 btcWallet 的测试注入点接入，生产路径不经过这些函数。
type fakeSelectionWallet struct {
	mu      sync.Mutex
	utxos   []*UTXO
	locked  map[wire.OutPoint]wtxmgr.LockID
	renewed int
}

func newFakeSelectionWallet(amounts ...int64) *fakeSelectionWallet {
	f := &fakeSelectionWallet{locked: make(map[wire.OutPoint]wtxmgr.LockID)}
	for i, amount := range amounts {
		f.utxos = append(f.utxos, testFeeUTXO(byte(i+1), 0, amount))
	}
	return f
}

func (f *fakeSelectionWallet) install(b *btcWallet) {
	b.listUnspentFn = func() ([]*UTXO, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := make([]*UTXO, len(f.utxos))
		copy(out, f.utxos)
		return out, nil
	}
	b.leasedOutpointsFn = func() (map[wire.OutPoint]struct{}, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := make(map[wire.OutPoint]struct{}, len(f.locked))
		for op := range f.locked {
			out[op] = struct{}{}
		}
		return out, nil
	}
	b.leasedOutputIDsFn = func() (map[wire.OutPoint]wtxmgr.LockID, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := make(map[wire.OutPoint]wtxmgr.LockID, len(f.locked))
		for op, id := range f.locked {
			out[op] = id
		}
		return out, nil
	}
	b.leaseOutputFn = func(op wire.OutPoint) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if id, ok := f.locked[op]; ok {
			if id != utxoLockID {
				return wtxmgr.ErrOutputAlreadyLocked
			}
			f.renewed++
		}
		f.locked[op] = utxoLockID
		return nil
	}
	b.releaseOutputFn = func(op wire.OutPoint) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.locked, op)
		return nil
	}
}

func (f *fakeSelectionWallet) leaseCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.locked)
}

func outpointsOf(utxos []*UTXO) []wire.OutPoint {
	out := make([]wire.OutPoint, 0, len(utxos))
	for _, u := range utxos {
		out = append(out, u.OutPoint)
	}
	return out
}

// a) 已被 lease 的 outpoint 不得再进入 BTC 提现选择。
func TestSelectWithdrawInputs_ExcludesLeasedOutpoints(t *testing.T) {
	f := newFakeSelectionWallet(1_000, 2_000)
	alreadyLeased := f.utxos[0].OutPoint
	f.locked[alreadyLeased] = utxoLockID

	w := &btcWallet{}
	f.install(w)

	selected, _, err := w.selectWithdrawInputs(1_500, 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, f.utxos[1].OutPoint, selected[0].OutPoint,
		"the already-leased UTXO must be filtered out before selection")
}

// lease 视图读不出来时必须 fail-closed，不能忽略 lease 再选一遍。
func TestSelectWithdrawInputs_FailsClosedWhenLeasesUnreadable(t *testing.T) {
	w := &btcWallet{}
	w.listUnspentFn = func() ([]*UTXO, error) {
		return []*UTXO{testFeeUTXO(1, 0, 10_000)}, nil
	}
	w.leasedOutpointsFn = func() (map[wire.OutPoint]struct{}, error) {
		return nil, errors.New("walletdb unavailable")
	}
	_, _, err := w.selectWithdrawInputs(1_000, 0, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "read live utxo leases")
}

// b) BTC 提现与 RGB 预留互相排除：无论谁先，选出的 outpoint 集合都不重叠。
func TestSelection_BTCAndRgbDoNotShareOutpoints(t *testing.T) {
	for _, btcFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("btcFirst=%v", btcFirst), func(t *testing.T) {
			f := newFakeSelectionWallet(100_000, 100_000)
			w := &btcWallet{}
			f.install(w)

			var btcSel, rgbSel []*UTXO
			if btcFirst {
				var err error
				btcSel, _, err = w.selectWithdrawInputs(100_000, 0, nil, nil)
				require.NoError(t, err)
				rgbSel, err = w.reserveMainPoolUTXOs(100_000, 1)
				require.NoError(t, err)
			} else {
				var err error
				rgbSel, err = w.reserveMainPoolUTXOs(100_000, 1)
				require.NoError(t, err)
				btcSel, _, err = w.selectWithdrawInputs(100_000, 0, nil, nil)
				require.NoError(t, err)
			}

			require.Len(t, btcSel, 1)
			require.Len(t, rgbSel, 1)
			require.NotEqual(t, btcSel[0].OutPoint, rgbSel[0].OutPoint,
				"the second path must not reuse the first path's leased UTXO")
			require.Equal(t, 2, f.leaseCount())
		})
	}
}

// c) 并发选择（-race 下跑）不返回重叠集合。
func TestSelection_ConcurrentBTCAndRgbDoNotOverlap(t *testing.T) {
	f := newFakeSelectionWallet(100_000, 100_000)
	w := &btcWallet{}
	f.install(w)

	type result struct {
		kind      string
		outpoints []wire.OutPoint
		err       error
	}
	results := make(chan result, 2)
	go func() {
		sel, _, err := w.selectWithdrawInputs(100_000, 0, nil, nil)
		results <- result{kind: "btc", outpoints: outpointsOf(sel), err: err}
	}()
	go func() {
		sel, err := w.reserveMainPoolUTXOs(100_000, 1)
		results <- result{kind: "rgb", outpoints: outpointsOf(sel), err: err}
	}()

	var btcOut, rgbOut []wire.OutPoint
	for i := 0; i < 2; i++ {
		r := <-results
		require.NoError(t, r.err)
		require.Len(t, r.outpoints, 1)
		if r.kind == "btc" {
			btcOut = r.outpoints
		} else {
			rgbOut = r.outpoints
		}
	}
	require.Equal(t, 2, f.leaseCount(), "both selections must lease exactly one distinct UTXO")
	require.NotEqual(t, btcOut[0], rgbOut[0], "concurrent selection must not return the same UTXO")
}

// B5：重放返回的旧费输入不在本次候选集合里时，leaseMainPoolOutpoints 按 outpoint 精确租用，
// 期间另一条路径的选择必须看不到它；已花 / 已被租用的旧费输入必须失败。
func TestLeaseMainPoolOutpoints_LeasesExactOutpointAndBlocksOtherPath(t *testing.T) {
	f := newFakeSelectionWallet(100_000, 100_000)
	w := &btcWallet{}
	f.install(w)

	target := f.utxos[0].OutPoint
	leased, err := w.leaseMainPoolOutpoints([]string{target.String()})
	require.NoError(t, err)
	require.Len(t, leased, 1)
	require.Equal(t, target, leased[0].OutPoint)
	require.Equal(t, 1, f.leaseCount())

	// 另一条路径（BTC 提现选择）不得再选中已重租的旧费输入。
	sel, _, err := w.selectWithdrawInputs(50_000, 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, sel, 1)
	require.Equal(t, f.utxos[1].OutPoint, sel[0].OutPoint)

	// 同一个 outpoint 的 lease 属于本钱包同一 utxoLockID（例如上次签名阶段崩溃留下的
	// 残留租约）：精确重租必须接受并续租，而不是误判成"other path"。
	renewed, err := w.leaseMainPoolOutpoints([]string{target.String()})
	require.NoError(t, err)
	require.Len(t, renewed, 1)
	require.Equal(t, target, renewed[0].OutPoint)
	require.Equal(t, 2, f.leaseCount(), "own lease renewed; the other selected UTXO remains leased")
}

// 被其它 LockID 租用的旧费输入仍必须 fail-closed 拒绝。
func TestLeaseMainPoolOutpoints_RejectsLeaseFromAnotherLockID(t *testing.T) {
	f := newFakeSelectionWallet(100_000, 100_000)
	w := &btcWallet{}
	f.install(w)

	other := f.utxos[0].OutPoint
	f.locked[other] = wtxmgr.LockID{9}

	_, err := w.leaseMainPoolOutpoints([]string{other.String()})
	require.Error(t, err)
	require.Contains(t, err.Error(), "leased by another path")
	require.Equal(t, 0, f.renewed, "must not renew another path's lease")
}

func TestLeaseMainPoolOutpoints_RejectsSpentOrUnknownOutpoint(t *testing.T) {
	f := newFakeSelectionWallet(100_000)
	w := &btcWallet{}
	f.install(w)

	// 已花掉 / 不在主池未花列表里的 outpoint。
	spent := testFeeUTXO(9, 0, 1).OutPoint
	_, err := w.leaseMainPoolOutpoints([]string{spent.String()})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no longer an unspent main-pool utxo")

	// 不存在但格式合法。
	missing := testFeeUTXO(8, 1, 1).OutPoint
	_, err = w.leaseMainPoolOutpoints([]string{missing.String()})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no longer an unspent main-pool utxo")
	require.Equal(t, 0, f.leaseCount())
}

// 没有可用钱包（db/TxStore 为空）时 lease 过滤降级为"不过滤"，但不能 panic。
func TestLeasedOutpoints_NilWalletFallsBackToNoFiltering(t *testing.T) {
	w := &btcWallet{}
	leased, err := w.leasedOutpoints()
	require.NoError(t, err)
	require.Empty(t, leased)
}

// a) + b)：加价替换必须能复用**上一版自己的**输入（它们仍由本笔提现 lease 着），但其它被
// lease 的 outpoint 仍被排除。
func TestBuildWithdrawReplacementTx_ReusesOnlyPreviousLeasedInputs(t *testing.T) {
	f := newFakeSelectionWallet(60_000, 60_000, 100_000)
	prevInput := f.utxos[0].OutPoint
	stickyOutpoint := f.utxos[1].OutPoint
	otherLeased := f.utxos[2].OutPoint
	for _, op := range []wire.OutPoint{prevInput, stickyOutpoint, otherLeased} {
		f.locked[op] = utxoLockID
	}

	w := &btcWallet{tssPkScript: []byte{0x00, 0x14, 0x01}}
	f.install(w)

	prev := wire.NewMsgTx(wire.TxVersion)
	prev.AddTxIn(wire.NewTxIn(&prevInput, nil, nil))
	prev.AddTxIn(wire.NewTxIn(&stickyOutpoint, nil, nil))
	prev.AddTxOut(wire.NewTxOut(100_000, []byte{0x51}))
	prev.AddTxOut(wire.NewTxOut(19_999, []byte{0x51})) // prev fee = 1 sat

	req := &withdrawRequest{
		chain33WithdrawHash: []byte("bump-hash"),
		amount:              100_000,
		feeRate:             2,
		stickyUTXO:          &UTXO{OutPoint: stickyOutpoint, Amount: 60_000},
		bump: &withdrawBumpContext{
			requestedFeeRate: 2,
			appliedFeeRate:   1,
			prevSignedTx:     prev,
			prevInputAmounts: []int64{60_000, 60_000},
		},
	}
	outputs := []*wire.TxOut{{Value: 100_000, PkScript: []byte{0x51}}}

	_, _, selected, err := w.buildWithdrawReplacementTx(req, outputs)
	require.NoError(t, err)
	selectedOps := outpointsOf(selected)

	require.Contains(t, selectedOps, prevInput,
		"the previous version's leased input must be eligible again")
	require.Contains(t, selectedOps, stickyOutpoint, "the sticky input is always reused")
	require.NotContains(t, selectedOps, otherLeased,
		"leased outpoints not belonging to the previous version stay excluded")

	stickyCount := 0
	for _, op := range selectedOps {
		if op == stickyOutpoint {
			stickyCount++
		}
	}
	require.Equal(t, 1, stickyCount, "the sticky input must not be selected twice")
}
