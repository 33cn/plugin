package neutrino

import (
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/lightninglabs/neutrino"
	"github.com/stretchr/testify/require"
)

// 本文件覆盖桥侧"链上充值登记 → watch 集"的轮询：转换、游标推进、单条失败隔离、
// 幂等，以及游标/失败集合的持久化（重启恢复）。

func testDepositRegistration(userID string, height int64, index int32) *rtypes.DepositScriptItem {
	return testDepositRegistrationGen(userID, 0, height, index)
}

func testDepositRegistrationGen(userID string, generation uint64, height int64, index int32) *rtypes.DepositScriptItem {
	return &rtypes.DepositScriptItem{
		UserID:     userID,
		Address:    "bcrt1q" + userID,
		PkScript:   hex.EncodeToString(testP2WSHDepositScript(fmt.Sprintf("%s/%d", userID, generation))),
		Spec:       rtypes.P2WSHDepositSpecV1,
		Generation: generation,
		Height:     height,
		Index:      index,
	}
}

func testRegistrationForUser(t *testing.T, userID string, generation uint64) depositRegistration {
	t.Helper()
	reg, err := depositRegistrationFromItem(testDepositRegistrationGen(userID, generation, 0, 0))
	require.NoError(t, err)
	return reg
}

func retryUsers(regs []depositRegistration) []string {
	out := make([]string, 0, len(regs))
	for _, reg := range regs {
		out = append(out, reg.userID)
	}
	return out
}

// fakeDepositQuery 按 (height,index) 游标过滤并按单页条数截断，语义与链上查询一致。
func fakeDepositQuery(items *[]*rtypes.DepositScriptItem, fail *bool) func(int64, int64, int64) (*rtypes.DepositScriptList, error) {
	return func(startHeight, startIndex, endHeight int64) (*rtypes.DepositScriptList, error) {
		if *fail {
			return nil, errors.New("chain query unavailable")
		}
		out := make([]*rtypes.DepositScriptItem, 0, depositRegistryQueryCount)
		for _, it := range *items {
			if it.GetHeight() < startHeight ||
				(it.GetHeight() == startHeight && int64(it.GetIndex()) < startIndex) ||
				it.GetHeight() > endHeight {
				continue
			}
			out = append(out, it)
			if len(out) >= depositRegistryQueryCount {
				break
			}
		}
		return &rtypes.DepositScriptList{Items: out}, nil
	}
}

// Test_EnsureRgbSealScript_idempotent 开票路径的 RGB seal 登记：同一 userID 重复调用只登记一条、
// 返回同一个派生脚本，并把登记持久化（侧车 watch 集的来源）。
func Test_EnsureRgbSealScript_idempotent(t *testing.T) {
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "ensure_rgb_seal.db")
	if err != nil {
		t.Skipf("walletdb/bdb unavailable: %v", err)
	}
	defer db.Close()

	svc := newTestTssService(t)
	n := &neutrinoClient{
		tss:         svc,
		deposits:    newDepositScriptSet(),
		neutrinoCfg: neutrino.Config{Database: db},
	}
	const userID = testDepositUserA
	expected, err := rtypes.DeriveRgbSealPkScript(userID, svc.tssPublicKey.SerializeCompressed())
	require.NoError(t, err)

	got, err := n.EnsureRgbSealScript(userID)
	require.NoError(t, err)
	require.Equal(t, expected, got)
	require.True(t, n.deposits.watchedKind(userID, depositScriptKindRgbSeal))
	require.Equal(t, 1, n.deposits.totalSize())

	// 幂等：重复调用不重复登记。
	got2, err := n.EnsureRgbSealScript(userID)
	require.NoError(t, err)
	require.Equal(t, expected, got2)
	require.Equal(t, 1, n.deposits.totalSize())

	// 持久化：库里有且只有一条 RGB seal 记录。
	entries, err := readDepositScriptEntries(db)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, depositScriptKindRgbSeal, entries[0].kind)
	require.Equal(t, expected, entries[0].pkScript)

	// 非法 userID 直接拒绝，不改 watch 集。
	_, err = n.EnsureRgbSealScript("")
	require.Error(t, err)
	require.Equal(t, 1, n.deposits.totalSize())
}

// 游标越过已扫窗口后不再重复处理，新登记从断点继续。
func Test_depositRegistryProcessor_pollsRegistrations(t *testing.T) {
	items := []*rtypes.DepositScriptItem{
		testDepositRegistration("addrA", 10, 0),
		testDepositRegistration("addrB", 10, 1),
		testDepositRegistration("addrC", 25, 0),
	}
	fail := true
	var ensured []string
	p := &depositRegistryProcessor{
		query:  fakeDepositQuery(&items, &fail),
		ensure: func(reg depositRegistration) error { ensured = append(ensured, reg.userID); return nil },
	}

	// Query failure: cursor must not move, nothing is imported.
	p.pollOnce(30)
	require.Empty(t, ensured)
	require.Equal(t, int64(0), p.nextHeight)
	require.Equal(t, int64(0), p.nextIndex)

	fail = false
	p.pollOnce(30)
	require.Equal(t, []string{"addrA", "addrB", "addrC"}, ensured)
	require.Equal(t, int64(31), p.nextHeight, "an exhausted window advances past its end")
	require.Equal(t, int64(0), p.nextIndex)

	// Same range again: cursor is past the window, so nothing is re-imported.
	p.pollOnce(30)
	require.Equal(t, []string{"addrA", "addrB", "addrC"}, ensured)

	// A later registration is picked up from the advanced cursor.
	items = append(items, testDepositRegistration("addrD", 40, 0))
	p.pollOnce(45)
	require.Equal(t, []string{"addrA", "addrB", "addrC", "addrD"}, ensured)
	require.Equal(t, int64(46), p.nextHeight)
}

// Test_depositRegistryProcessor_singleFailureDoesNotBlockOthers 单条导入失败（典型：watch 集已满）
// 既不影响同批其余登记，也不让扫描停住；失败项进重试集合，下个周期成功后被清除。
func Test_depositRegistryProcessor_singleFailureDoesNotBlockOthers(t *testing.T) {
	items := []*rtypes.DepositScriptItem{
		testDepositRegistration("addrA", 10, 0),
		testDepositRegistration("addrB", 10, 1),
		testDepositRegistration("addrC", 10, 2),
	}
	fail := false
	var ensured []string
	var failed, done []string
	failB := true
	p := &depositRegistryProcessor{
		query: fakeDepositQuery(&items, &fail),
		ensure: func(reg depositRegistration) error {
			ensured = append(ensured, reg.userID)
			if failB && reg.userID == "addrB" {
				return errors.New("deposit watch set is full (10 >= maxWatchedDepositScripts 10)")
			}
			return nil
		},
		markFailed: func(reg depositRegistration) error { failed = append(failed, reg.userID); return nil },
		markDone:   func(reg depositRegistration) error { done = append(done, reg.userID); return nil },
	}

	p.pollOnce(20)
	require.Equal(t, []string{"addrA", "addrB", "addrC"}, ensured, "a failing entry must not stop the rest")
	require.Equal(t, int64(21), p.nextHeight, "the cursor still advances past handled entries")
	require.Equal(t, []string{"addrB"}, retryUsers(p.retrying))
	require.Equal(t, []string{"addrB"}, failed, "the failure must be persisted for restart recovery")
	require.Empty(t, done)

	// Next round: the retry succeeds and leaves the set.
	failB = false
	p.retryPending()
	require.Empty(t, p.retrying)
	require.Equal(t, []string{"addrB"}, done)

	// Nothing is retried twice.
	p.retryPending()
	require.Empty(t, p.retrying)
	require.Equal(t, []string{"addrB"}, done)
}

// Test_depositRegistryProcessor_idempotentRepeatedUser 同一 userID 在链上重复出现时，
// 轮询器逐条转发（不做 processed 去重），最终只导入一次 —— 幂等由 ensure 保证。
func Test_depositRegistryProcessor_idempotentRepeatedUser(t *testing.T) {
	items := []*rtypes.DepositScriptItem{
		testDepositRegistration("addrA", 10, 0),
		testDepositRegistration("addrA", 12, 0),
	}
	fail := false
	calls, imports := 0, 0
	seen := make(map[string]bool)
	p := &depositRegistryProcessor{
		query: fakeDepositQuery(&items, &fail),
		// Mirrors ensureUserDepositScript: the first call imports, later calls are no-ops.
		ensure: func(reg depositRegistration) error {
			calls++
			if !seen[reg.userID] {
				seen[reg.userID] = true
				imports++
			}
			return nil
		},
	}
	p.pollOnce(20)
	require.Equal(t, 2, calls, "every on-chain entry is forwarded to ensure")
	require.Equal(t, 1, imports, "one user → one watch entry, thanks to ensure's idempotency")
	require.Len(t, seen, 1)
	require.Empty(t, p.retrying)
}

// Test_depositRegistryProcessor_pagesFullWindow 一个高度窗口内的登记超过单页条数时，
// 从最后一条继续，不会因 Count 截断而漏掉后面的登记。
func Test_depositRegistryProcessor_pagesFullWindow(t *testing.T) {
	var items []*rtypes.DepositScriptItem
	for i := 0; i < depositRegistryQueryCount; i++ {
		items = append(items, testDepositRegistration(fmt.Sprintf("addr-%03d", i), 5, int32(i)))
	}
	items = append(items, testDepositRegistration("addr-tail", 6, 0))

	fail := false
	var ensured []string
	p := &depositRegistryProcessor{
		query:  fakeDepositQuery(&items, &fail),
		ensure: func(reg depositRegistration) error { ensured = append(ensured, reg.userID); return nil },
	}
	p.pollOnce(10)
	require.Len(t, ensured, depositRegistryQueryCount+1)
	require.Equal(t, "addr-tail", ensured[len(ensured)-1])
	require.Equal(t, int64(11), p.nextHeight, "the scanner continues past the paged window")
}

// Test_depositRegistry_persistence 游标与失败集合落盘：重启后从断点继续，失败项继续重试；
// 修复后清除。缺失 bucket 时游标从 0 开始。
func Test_depositRegistry_persistence(t *testing.T) {
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "deposit_registry.db")
	if err != nil {
		t.Skipf("walletdb/bdb unavailable: %v", err)
	}

	n := &neutrinoClient{}
	n.neutrinoCfg.Database = db
	height, index := n.loadDepositRegistryCursor()
	require.Zero(t, height)
	require.Zero(t, index)
	require.Empty(t, n.loadDepositRegistryRetries())

	n.saveDepositRegistryCursor(123, 7)
	regA0 := testRegistrationForUser(t, "addrA", 0)
	regA1 := testRegistrationForUser(t, "addrA", 1)
	regB := testRegistrationForUser(t, "addrB", 0)
	require.NoError(t, n.markDepositRegistryRetry(regA0, true))
	require.NoError(t, n.markDepositRegistryRetry(regA1, true))
	require.NoError(t, n.markDepositRegistryRetry(regB, true))
	// Recording the same failure again is harmless.
	require.NoError(t, n.markDepositRegistryRetry(regA0, true))
	require.NoError(t, db.Close())

	// "Restart": reopen the same database and rebuild the processor state.
	_, db2, err := openWalletDB(dir, "deposit_registry.db")
	require.NoError(t, err)
	defer db2.Close()
	restarted := &neutrinoClient{}
	restarted.neutrinoCfg.Database = db2

	height, index = restarted.loadDepositRegistryCursor()
	require.Equal(t, int64(123), height)
	require.Equal(t, int64(7), index)

	retries := restarted.loadDepositRegistryRetries()
	require.Len(t, retries, 3, "same-user generations and different scripts must not collide")
	for _, want := range []depositRegistration{regA0, regA1, regB} {
		found := false
		for _, got := range retries {
			if sameDepositRegistration(want, got) {
				found = true
				break
			}
		}
		require.True(t, found, "retry %v must survive the restart", want)
	}

	// The retry set seeds the processor, and a fixed entry is removed from disk.
	var ensured []depositRegistration
	p := &depositRegistryProcessor{
		ensure: func(reg depositRegistration) error {
			ensured = append(ensured, reg)
			return nil
		},
		markDone:   func(reg depositRegistration) error { return restarted.markDepositRegistryRetry(reg, false) },
		markFailed: func(reg depositRegistration) error { return restarted.markDepositRegistryRetry(reg, true) },
	}
	p.seedRetries(retries)
	require.Len(t, p.retrying, 3)
	p.retryPending()
	require.Len(t, ensured, 3)
	for _, want := range []depositRegistration{regA0, regA1, regB} {
		found := false
		for _, got := range ensured {
			if sameDepositRegistration(want, got) {
				found = true
				break
			}
		}
		require.True(t, found, "retry %v must be replayed", want)
	}
	require.Empty(t, p.retrying)
	require.Empty(t, restarted.loadDepositRegistryRetries())
}

// Test_depositRegistryProcessor_replaysByItemGeneration 同一用户换代后链上会同时存在两代登记：
// replay 按 item 自带的 generation+pkScript 下发给 ensure，不按本地 active 代重派生，
// 且重试键覆盖 generation/pkScript，两代失败项互不覆盖。
func Test_depositRegistryProcessor_replaysByItemGeneration(t *testing.T) {
	items := []*rtypes.DepositScriptItem{
		testDepositRegistrationGen("addrA", 0, 10, 0),
		testDepositRegistrationGen("addrA", 1, 11, 0),
	}
	fail := false
	var got []depositRegistration
	failGen1 := true
	p := &depositRegistryProcessor{
		query: fakeDepositQuery(&items, &fail),
		ensure: func(reg depositRegistration) error {
			got = append(got, reg)
			if failGen1 && reg.generation == 1 {
				return errors.New("local keyring has no material for tss generation 1")
			}
			return nil
		},
	}
	p.pollOnce(20)
	require.Len(t, got, 2)
	require.Equal(t, uint64(0), got[0].generation)
	require.Equal(t, uint64(1), got[1].generation)
	require.Equal(t, items[0].GetPkScript(), hex.EncodeToString(got[0].pkScript))
	require.Equal(t, items[1].GetPkScript(), hex.EncodeToString(got[1].pkScript))
	require.Equal(t, []string{"addrA"}, retryUsers(p.retrying))
	require.Equal(t, uint64(1), p.retrying[0].generation, "retry must keep the failing item's generation")
	require.NotEqual(t, items[0].GetPkScript(), hex.EncodeToString(p.retrying[0].pkScript))

	failGen1 = false
	p.retryPending()
	require.Empty(t, p.retrying)
	require.Len(t, got, 3)
	require.Equal(t, uint64(1), got[2].generation)
}
