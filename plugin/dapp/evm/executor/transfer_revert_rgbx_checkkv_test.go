package executor

// RgbxTransfer goes through the same transferChange revert path as Token transfers:
// a legitimate transfer after a reverted one must pass chain33's checkKV, and a
// reverted credit must not be spendable. Both checks run against the production
// StateDB shape (no Delete, ForkExecRollback open, receipt KV as the commit set).

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/33cn/chain33/account"
	apimock "github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/db"
	cexecutor "github.com/33cn/chain33/executor"
	"github.com/33cn/chain33/system/address/eth"
	ctypes "github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/common"
	evmstate "github.com/33cn/plugin/plugin/dapp/evm/executor/vm/state"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type rgbxRevertFixture struct {
	st      *cexecutor.StateDB
	mdb     *evmstate.MemoryStateDB
	rgbxDB  *account.DB
	from    common.Address
	middle  common.Address
	sink    common.Address
	wrapper string
}

func newRgbxRevertFixture(t *testing.T) *rgbxRevertFixture {
	t.Helper()
	cfg, st, localDB := productionStateDBFixture(t)
	prevDriver := common.GetEvmAddressDriver()
	ethDriver, err := address.LoadDriver(eth.ID, -1)
	require.NoError(t, err)
	common.InitEvmAddressDriver(ethDriver)
	t.Cleanup(func() { common.InitEvmAddressDriver(prevDriver) })

	cfg.SetDappFork("evm", "ForkEVMRgbxMapping", 0)
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMCompat, 0)
	require.NoError(t, st.Set(rtypes.FormatCrossChainInfoKey("BTC"), ctypes.Encode(&rtypes.CrossChainInfo{
		AssetSymbol:   "BTC",
		WrappedSymbol: "XBTC",
		AssetKind:     uint32(rtypes.CrossChainAssetBtc),
		Precision:     rtypes.BTCChainPrecision,
	})))
	require.NoError(t, st.Set(rtypes.FormatCrossChainInfoKey("RGB20_USDT"), ctypes.Encode(&rtypes.CrossChainInfo{
		AssetSymbol:   "RGB20_USDT",
		WrappedSymbol: "XRGB20_USDT",
		AssetKind:     uint32(rtypes.CrossChainAssetRgb20),
		Precision:     6,
	})))

	api := new(apimock.QueueProtocolAPI)
	api.On("GetConfig").Return(cfg)
	mdb := evmstate.NewMemoryStateDB(st, localDB, nil, 0, api)

	rgbxDB, err := account.NewAccountDB(cfg, rtypes.RgbxX, "XBTC", st)
	require.NoError(t, err)
	addr := func(hexAddr string) common.Address {
		return common.BytesToAddress(gethcommon.HexToAddress(hexAddr).Bytes())
	}
	from := addr("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	middle := addr("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	sink := addr("0xcccccccccccccccccccccccccccccccccccccccc")
	acc := rgbxDB.LoadAccount(from.String())
	acc.Balance = 1000
	rgbxDB.SaveAccount(acc)

	return &rgbxRevertFixture{
		st: st, mdb: mdb, rgbxDB: rgbxDB,
		from: from, middle: middle, sink: sink,
		wrapper: addr("0xdddddddddddddddddddddddddddddddddddddddd").String(),
	}
}

func (f *rgbxRevertFixture) balance(t *testing.T, addr common.Address) int64 {
	t.Helper()
	return f.rgbxDB.LoadAccount(addr.String()).Balance
}

func (f *rgbxRevertFixture) applyKV(t *testing.T, kvs []*ctypes.KeyValue) {
	t.Helper()
	for _, kv := range kvs {
		require.NoError(t, f.st.Set(kv.GetKey(), kv.GetValue()))
	}
}

func TestRgbxTransferRevertCheckKVPair(t *testing.T) {
	t.Run("positive: rgbx transfer after a revert passes checkKV", func(t *testing.T) {
		f := newRgbxRevertFixture(t)
		f.st.Begin()
		outer := f.mdb.Snapshot()

		ok, err := f.mdb.RgbxTransfer(f.from, f.sink, "XBTC", 100)
		require.NoError(t, err)
		require.True(t, ok)

		inner := f.mdb.Snapshot()
		ok, err = f.mdb.RgbxTransfer(f.from, f.middle, "XBTC", 400)
		require.NoError(t, err)
		require.True(t, ok)
		f.mdb.RevertToSnapshot(inner)

		ok, err = f.mdb.RgbxTransfer(f.from, f.sink, "XBTC", 50)
		require.NoError(t, err)
		require.True(t, ok)

		kvs, _ := f.mdb.GetChangedData(outer)
		require.NoError(t, checkReceiptCoversSetKeys(f.st.GetSetKeys(), kvs),
			"the reverted rgbx transfer must not leave keys the receipt lacks")
		f.applyKV(t, kvs)

		require.Equal(t, int64(850), f.balance(t, f.from))
		require.Zero(t, f.balance(t, f.middle), "the reverted transfer must not credit the middle account")
		require.Equal(t, int64(150), f.balance(t, f.sink))
	})

	t.Run("negative: the reverted rgbx credit cannot be spent", func(t *testing.T) {
		f := newRgbxRevertFixture(t)
		f.st.Begin()
		outer := f.mdb.Snapshot()

		ok, err := f.mdb.RgbxTransfer(f.from, f.sink, "XBTC", 100)
		require.NoError(t, err)
		require.True(t, ok)

		inner := f.mdb.Snapshot()
		ok, err = f.mdb.RgbxTransfer(f.from, f.middle, "XBTC", 400)
		require.NoError(t, err)
		require.True(t, ok)
		f.mdb.RevertToSnapshot(inner)

		ok, err = f.mdb.RgbxTransfer(f.middle, f.sink, "XBTC", 400)
		require.False(t, ok, "the phantom credit must not be spendable")
		require.ErrorIs(t, err, ctypes.ErrNoBalance)

		kvs, _ := f.mdb.GetChangedData(outer)
		require.NoError(t, checkReceiptCoversSetKeys(f.st.GetSetKeys(), kvs))
		f.applyKV(t, kvs)

		require.Equal(t, int64(900), f.balance(t, f.from))
		require.Zero(t, f.balance(t, f.middle))
		require.Equal(t, int64(100), f.balance(t, f.sink))
	})
}

func TestRgbxRegisterTokenRevertCheckKV(t *testing.T) {
	f := newRgbxRevertFixture(t)
	f.st.Begin()
	outer := f.mdb.Snapshot()

	// A successful registration inside a reverted frame must remove both registry keys.
	inner := f.mdb.Snapshot()
	ok, err := f.mdb.RgbxRegisterToken(f.wrapper, "XBTC")
	require.NoError(t, err)
	require.True(t, ok)
	f.mdb.RevertToSnapshot(inner)
	_, err = f.mdb.RgbxTokenSymbol(f.wrapper)
	require.ErrorIs(t, err, ctypes.ErrNotFound)
	_, err = f.st.Get([]byte("mavl-evm-rgbx-symbol-XBTC"))
	require.ErrorIs(t, err, ctypes.ErrNotFound)

	ok, err = f.mdb.RgbxRegisterToken(f.wrapper, "XBTC")
	require.NoError(t, err)
	require.True(t, ok)
	_, err = f.mdb.RgbxRegisterToken(f.wrapper, "XRGB20_USDT")
	require.Error(t, err, "contract binding is write-once")

	symbol, err := f.mdb.RgbxTokenSymbol(f.wrapper)
	require.NoError(t, err)
	require.Equal(t, "XBTC", symbol)
	wrapper, err := f.mdb.RgbxWrapperOf("XBTC")
	require.NoError(t, err)
	require.Equal(t, f.wrapper, wrapper)
	_, err = f.mdb.RgbxWrapperOf("XDOGE")
	require.ErrorIs(t, err, ctypes.ErrNotFound)

	kvs, _ := f.mdb.GetChangedData(outer)
	require.NoError(t, checkReceiptCoversSetKeys(f.st.GetSetKeys(), kvs))
	f.applyKV(t, kvs)

	got, err := f.st.Get([]byte("mavl-evm-rgbx-token-" + f.wrapper))
	require.NoError(t, err)
	require.Equal(t, "XBTC", string(got))
}

// failSetKV fails Set for one key, standing in for a store write error.
type failSetKV struct {
	db.KV
	failKey []byte
	err     error
}

func (f failSetKV) Set(key, value []byte) error {
	if bytes.Equal(key, f.failKey) {
		return f.err
	}
	return f.KV.Set(key, value)
}

func (f failSetKV) RevertSet(key, originalValue []byte) error {
	if r, ok := f.KV.(interface {
		RevertSet(key []byte, originalValue []byte) error
	}); ok {
		return r.RevertSet(key, originalValue)
	}
	if originalValue == nil {
		return f.KV.Set(key, nil)
	}
	return f.KV.Set(key, originalValue)
}

// failGetAfterKV fails Get for one key after skip successful calls.
type failGetAfterKV struct {
	db.KV
	key   []byte
	skip  int
	calls int
	err   error
}

func (f *failGetAfterKV) Get(key []byte) ([]byte, error) {
	if bytes.Equal(key, f.key) {
		f.calls++
		if f.calls > f.skip {
			return nil, f.err
		}
	}
	return f.KV.Get(key)
}

func TestRgbxRegisterTokenFailureIsAtomic(t *testing.T) {
	contractKey := func(wrapper string) []byte {
		return []byte("mavl-evm-rgbx-token-" + wrapper)
	}
	symbolKey := []byte("mavl-evm-rgbx-symbol-XBTC")

	t.Run("second registry write failure rolls back the first", func(t *testing.T) {
		f := newRgbxRevertFixture(t)
		f.st.Begin()
		f.mdb.Snapshot()
		setErr := errors.New("injected registry set failure")
		f.mdb.StateDB = failSetKV{KV: f.st, failKey: symbolKey, err: setErr}

		ok, err := f.mdb.RgbxRegisterToken(f.wrapper, "XBTC")
		require.False(t, ok)
		require.ErrorIs(t, err, setErr)

		_, err = f.mdb.StateDB.Get(contractKey(f.wrapper))
		require.ErrorIs(t, err, ctypes.ErrNotFound, "the first key must be rolled back")
		_, err = f.mdb.StateDB.Get(symbolKey)
		require.ErrorIs(t, err, ctypes.ErrNotFound)
	})

	t.Run("capturePreState read failure fails closed without writes", func(t *testing.T) {
		f := newRgbxRevertFixture(t)
		f.mdb.Snapshot()
		readErr := errors.New("injected registry read failure")
		// First symbol-key Get is the pre-check (returns ErrNotFound); the
		// second is capturePreState and must fail the registration.
		f.mdb.StateDB = &failGetAfterKV{KV: f.st, key: symbolKey, skip: 1, err: readErr}

		ok, err := f.mdb.RgbxRegisterToken(f.wrapper, "XBTC")
		require.False(t, ok)
		require.ErrorIs(t, err, readErr)

		_, err = f.st.Get(contractKey(f.wrapper))
		require.ErrorIs(t, err, ctypes.ErrNotFound)
		_, err = f.st.Get(symbolKey)
		require.ErrorIs(t, err, ctypes.ErrNotFound)
	})

	t.Run("missing change tracking fails closed without writes", func(t *testing.T) {
		f := newRgbxRevertFixture(t)
		f.mdb.ResetDatas()

		ok, err := f.mdb.RgbxRegisterToken(f.wrapper, "XBTC")
		require.False(t, ok)
		require.ErrorContains(t, err, "change tracking")

		_, err = f.st.Get(contractKey(f.wrapper))
		require.ErrorIs(t, err, ctypes.ErrNotFound)
		_, err = f.st.Get(symbolKey)
		require.ErrorIs(t, err, ctypes.ErrNotFound)
	})
}

func TestRgbxTransferNoopSemantics(t *testing.T) {
	f := newRgbxRevertFixture(t)
	f.st.Begin()
	outer := f.mdb.Snapshot()

	// Zero amount and self transfer succeed without recording account changes.
	for _, tc := range []struct {
		name   string
		from   common.Address
		to     common.Address
		amount int64
	}{
		{"zero amount", f.from, f.sink, 0},
		{"self transfer", f.from, f.from, 100},
	} {
		ok, err := f.mdb.RgbxTransfer(tc.from, tc.to, "XBTC", tc.amount)
		require.NoError(t, err, tc.name)
		require.True(t, ok, tc.name)
	}
	require.Equal(t, int64(1000), f.balance(t, f.from))
	require.Zero(t, f.balance(t, f.sink))
	kvs, _ := f.mdb.GetChangedData(outer)
	require.Empty(t, kvs, "no-op transfers must not write rgbx account state")

	// Self transfer above balance fails (S1); equal-to-balance succeeds as a no-op.
	ok, err := f.mdb.RgbxTransfer(f.from, f.from, "XBTC", 1001)
	require.False(t, ok)
	require.ErrorIs(t, err, ctypes.ErrNoBalance)
	ok, err = f.mdb.RgbxTransfer(f.from, f.from, "XBTC", 1000)
	require.NoError(t, err)
	require.True(t, ok)
	kvs, _ = f.mdb.GetChangedData(outer)
	require.Empty(t, kvs)
	require.Equal(t, int64(1000), f.balance(t, f.from))

	// Oversized symbols are rejected at state entry before any asset scan (I6).
	ok, err = f.mdb.RgbxRegisterToken("0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", strings.Repeat("A", 64*1024))
	require.False(t, ok)
	require.ErrorContains(t, err, "length")

	// Negative amounts remain rejected.
	ok, err = f.mdb.RgbxTransfer(f.from, f.sink, "XBTC", -1)
	require.False(t, ok)
	require.ErrorContains(t, err, "negative")
}
