package runtime

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/33cn/chain33/account"
	apimock "github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	ctypes "github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	rgbxgen "github.com/33cn/plugin/plugin/dapp/evm/contracts/rgbx/generated"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/abi"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/common"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/model"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/state"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

const rgbxPrecompileTestHeight = int64(700000)

type rgbxPrecompileEnv struct {
	t          *testing.T
	cfg        *ctypes.Chain33Config
	mdb        *state.MemoryStateDB
	evm        *EVM
	precompile StatefulPrecompiledContract
	abi        abi.ABI
	wrapper    common.Address
	manager    common.Address
}

func ethAddress(hexAddr string) common.Address {
	return common.BytesToAddress(gethcommon.HexToAddress(hexAddr).Bytes())
}

// rgbxOfficialCreationCode returns the compiled RgbxToken creation bytecode
// (without constructor arguments).
func rgbxOfficialCreationCode() []byte {
	return common.FromHex(rgbxgen.RgbxTokenMetaData.Bin)
}

// rgbxOfficialRuntimeCode extracts the runtime bytecode embedded in the
// compiled RgbxToken creation code.
func rgbxOfficialRuntimeCode(t *testing.T) []byte {
	t.Helper()
	creation := rgbxOfficialCreationCode()
	marker := []byte{0x60, 0x00, 0x39, 0x60, 0x00, 0xf3, 0xfe}
	idx := bytes.Index(creation, marker)
	require.Greater(t, idx, 0)
	runtime := creation[idx+len(marker):]
	require.NotEmpty(t, runtime)
	return runtime
}

func withEthAddressDriver(t *testing.T) {
	t.Helper()
	prev := common.GetEvmAddressDriver()
	driver, err := address.LoadDriver(2, -1)
	require.NoError(t, err)
	common.InitEvmAddressDriver(driver)
	t.Cleanup(func() { common.InitEvmAddressDriver(prev) })
}

func newRgbxPrecompileConfig(t *testing.T, mappingHeight, transferRevertHeight int64) *ctypes.Chain33Config {
	t.Helper()
	cfgStr := strings.Replace(ctypes.GetDefaultCfgstring(), `Title="local"`, `Title="integration-test"`, 1)
	if !strings.Contains(cfgStr, "[exec.sub.evm]") {
		cfgStr += "\n[exec.sub.evm]\nethMapFromExecutor=\"coins\"\nethMapFromSymbol=\"bty\"\n"
	}
	cfg := ctypes.NewChain33Config(cfgStr)
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMRgbxMapping, mappingHeight)
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMTransferRevert, transferRevertHeight)
	// ForkEVMCompat is a hard prerequisite for the rgbx precompile; fixtures
	// activate it at height 0 unless a test overrides it to test the gate.
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMCompat, 0)
	return cfg
}

func newRgbxPrecompileEnv(t *testing.T, mappingHeight, transferRevertHeight int64) *rgbxPrecompileEnv {
	t.Helper()
	withEthAddressDriver(t)
	cfg := newRgbxPrecompileConfig(t, mappingHeight, transferRevertHeight)

	api := new(apimock.QueueProtocolAPI)
	api.On("GetConfig").Return(cfg)

	dbDir, stateDB, localDB := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dbDir, stateDB) })

	coins, err := account.NewAccountDB(cfg, "coins", cfg.GetCoinSymbol(), stateDB)
	require.NoError(t, err)
	mdb := state.NewMemoryStateDB(stateDB, localDB, coins, rgbxPrecompileTestHeight, api)
	mdb.Prepare(common.BytesToHash([]byte("rgbx-precompile")), 0)
	// Precompile writes are recorded as revertible state changes; open an
	// initial snapshot just like an EVM call frame does in production.
	mdb.Snapshot()

	evm := NewEVM(Context{
		CanTransfer: func(db state.EVMStateDB, s common.Address, v uint64) bool { return db.CanTransfer(s.String(), v) },
		Transfer: func(db state.EVMStateDB, s, r common.Address, v uint64) bool {
			return db.Transfer(s.String(), r.String(), v)
		},
		GetHash:     func(uint64) common.Hash { return common.Hash{} },
		BlockNumber: big.NewInt(rgbxPrecompileTestHeight),
	}, mdb, Config{}, cfg)

	parsed, err := abi.JSON(strings.NewReader(rgbxgen.PreRgbxTokenMetaData.ABI))
	require.NoError(t, err)

	env := &rgbxPrecompileEnv{
		t:          t,
		cfg:        cfg,
		mdb:        mdb,
		evm:        evm,
		precompile: NewRgbxPrecompile(),
		abi:        parsed,
		wrapper:    ethAddress("0x1111111111111111111111111111111111111111"),
		manager:    ethAddress("0x9999999999999999999999999999999999999999"),
	}
	precompileAddr := common.HexToAddress(RgbxPrecompileAddr)
	savedPrecompile, hadPrecompile := CustomizePrecompiledContracts[precompileAddr]
	CustomizePrecompiledContracts[precompileAddr] = env.precompile
	t.Cleanup(func() {
		if hadPrecompile {
			CustomizePrecompiledContracts[precompileAddr] = savedPrecompile
		} else {
			delete(CustomizePrecompiledContracts, precompileAddr)
		}
	})
	env.mdb.CreateAccount(env.wrapper.String(), env.manager.String(), "evm.rgbx.wrapper", "XBTC")
	env.mdb.SetCode(env.wrapper.String(), rgbxOfficialRuntimeCode(t))
	return env
}

// addWrapper creates a wrapper account that already carries the official
// RgbxToken runtime code, matching a deployed template contract.
func (e *rgbxPrecompileEnv) addWrapper(addr, creator common.Address) {
	e.mdb.CreateAccount(addr.String(), creator.String(), "evm.rgbx.wrapper", "XBTC")
	e.mdb.SetCode(addr.String(), rgbxOfficialRuntimeCode(e.t))
}

func (e *rgbxPrecompileEnv) seedCrossChainInfo(symbol, wrapped string, kind rtypes.CrossChainAssetKind, precision uint32) {
	e.t.Helper()
	info := &rtypes.CrossChainInfo{
		AssetSymbol:   rtypes.FormatSymbol(symbol),
		WrappedSymbol: rtypes.FormatSymbol(wrapped),
		AssetKind:     uint32(kind),
		Precision:     precision,
	}
	require.NoError(e.t, e.mdb.StateDB.Set(rtypes.FormatCrossChainInfoKey(symbol), ctypes.Encode(info)))
}

func (e *rgbxPrecompileEnv) seedBalance(symbol string, addr common.Address, balance int64) {
	e.t.Helper()
	accDB, err := account.NewAccountDB(e.cfg, rtypes.RgbxX, rtypes.FormatSymbol(symbol), e.mdb.StateDB)
	require.NoError(e.t, err)
	acc := accDB.LoadAccount(addr.String())
	acc.Balance = balance
	accDB.SaveAccount(acc)
}

func (e *rgbxPrecompileEnv) balance(symbol string, addr common.Address) int64 {
	e.t.Helper()
	accDB, err := account.NewAccountDB(e.cfg, rtypes.RgbxX, rtypes.FormatSymbol(symbol), e.mdb.StateDB)
	require.NoError(e.t, err)
	return accDB.LoadAccount(addr.String()).GetBalance()
}

func (e *rgbxPrecompileEnv) seedSupply(symbol string, minted, burned int64) {
	e.t.Helper()
	supply := &rtypes.OperationSupply{
		Symbol:  rtypes.FormatSymbol(symbol),
		Network: strings.TrimPrefix(rtypes.FormatSymbol(symbol), "X"),
		Minted:  minted,
		Burned:  burned,
	}
	require.NoError(e.t, e.mdb.StateDB.Set(rtypes.FormatOperationSupplyKey(symbol), ctypes.Encode(supply)))
}

func (e *rgbxPrecompileEnv) pack(method string, args ...interface{}) []byte {
	e.t.Helper()
	converted := make([]interface{}, len(args))
	for i, arg := range args {
		if addr, ok := arg.(common.Address); ok {
			converted[i] = gethcommon.BytesToAddress(addr.Bytes())
			continue
		}
		converted[i] = arg
	}
	data, err := e.abi.Pack(method, converted...)
	require.NoError(e.t, err)
	return data
}

func (e *rgbxPrecompileEnv) callRaw(caller common.Address, input []byte) ([]byte, uint64, error) {
	return RunStateFulPrecompiledContract(e.evm, AccountRef(caller), e.precompile, input, 1_000_000)
}

func (e *rgbxPrecompileEnv) call(caller common.Address, method string, args ...interface{}) ([]byte, error) {
	e.t.Helper()
	ret, _, err := e.callRaw(caller, e.pack(method, args...))
	return ret, err
}

// register frame caller models the RgbxToken constructor: during contract
// creation the runtime code is not yet stored in state, and the active
// *Contract carries the creation code.
func (e *rgbxPrecompileEnv) registerFrameCaller(caller common.Address, creationCode []byte) *Contract {
	c := NewContract(AccountRef(caller), AccountRef(caller), big.NewInt(0), 1_000_000)
	c.SetCallCode(&caller, common.ToHash(creationCode), creationCode)
	return c
}

// callRegisterFromCode invokes register from a simulated constructor frame with
// the given creation code. Existing fixture runtime code is temporarily
// cleared so the call observes the real creation-frame state.
func (e *rgbxPrecompileEnv) callRegisterFromCode(caller common.Address, symbol string, creationCode []byte) ([]byte, error) {
	e.t.Helper()
	prevCode := e.mdb.GetCode(caller.String())
	if len(prevCode) > 0 {
		e.mdb.SetCode(caller.String(), nil)
	}
	c := e.registerFrameCaller(caller, creationCode)
	ret, _, err := RunStateFulPrecompiledContract(e.evm, c, e.precompile, e.pack("register", symbol), 1_000_000)
	if err == nil {
		// Successful registration completes Create: the runtime code is committed.
		e.mdb.SetCode(caller.String(), rgbxOfficialRuntimeCode(e.t))
	} else if len(prevCode) > 0 {
		e.mdb.SetCode(caller.String(), prevCode)
	}
	return ret, err
}

func (e *rgbxPrecompileEnv) callRegister(caller common.Address, symbol string) ([]byte, error) {
	e.t.Helper()
	return e.callRegisterFromCode(caller, symbol, rgbxOfficialCreationCode())
}

func (e *rgbxPrecompileEnv) register(caller common.Address, symbol string) error {
	e.t.Helper()
	ret, err := e.callRegister(caller, symbol)
	if err != nil {
		return err
	}
	require.Len(e.t, ret, 32)
	require.True(e.t, new(big.Int).SetBytes(ret).Cmp(big.NewInt(1)) == 0)
	return nil
}

func decodeUint256(t *testing.T, ret []byte) *big.Int {
	t.Helper()
	require.Len(t, ret, 32)
	return new(big.Int).SetBytes(ret)
}

func TestRgbxPrecompileForkGateInactive(t *testing.T) {
	env := newRgbxPrecompileEnv(t, ctypes.MaxHeight, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	env.seedBalance("XBTC", env.wrapper, 1000)

	// Before the fork every method behaves like a call to an empty address.
	for _, tc := range []struct {
		method string
		args   []interface{}
	}{
		{"balanceOf", []interface{}{env.wrapper}},
		{"decimals", nil},
		{"totalSupply", nil},
	} {
		ret, _, err := env.callRaw(env.wrapper, env.pack(tc.method, tc.args...))
		require.NoError(t, err, tc.method)
		require.Empty(t, ret, tc.method)
	}
	// Registration returns empty success too, leaving the registry empty.
	ret, _, err := env.callRaw(env.wrapper, env.pack("register", "XBTC"))
	require.NoError(t, err)
	require.Empty(t, ret)
	_, err = env.mdb.RgbxTokenSymbol(env.wrapper.String())
	require.True(t, errors.Is(err, ctypes.ErrNotFound))

	// STATICCALL to the precompile address before the fork must behave like a call to a
	// non-existent address with input: ErrAddrNotExists (not the precompile's empty success).
	_, _, err = env.evm.StaticCall(AccountRef(env.wrapper),
		common.BytesToAddress(common.FromHex(RgbxPrecompileAddr)), env.pack("register", "XBTC"), 100_000)
	require.ErrorIs(t, err, model.ErrAddrNotExists)
}

// TestRgbxPrecompileReadOnlyRejectsWrites covers E2: register/transfer write the rgbx StateDB,
// which the interpreter does not guard for precompiles. A STATICCALL context must reject the
// write and leave state untouched, while normal calls still work.
func TestRgbxPrecompileReadOnlyRejectsWrites(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	env.seedCrossChainInfo("RGB20_USDT", "XRGB20_USDT", rtypes.CrossChainAssetRgb20, 6)
	require.NoError(t, env.register(env.wrapper, "XBTC"))

	from := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	to := ethAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	env.seedBalance("XBTC", from, 1000)
	precompileAddr := common.BytesToAddress(common.FromHex(RgbxPrecompileAddr))

	// STATICCALL transfer must fail with write protection and not move balances.
	_, _, err := env.evm.StaticCall(AccountRef(env.wrapper), precompileAddr,
		env.pack("transfer", from, to, big.NewInt(100)), 1_000_000)
	require.ErrorIs(t, err, model.ErrWriteProtection)
	require.Equal(t, int64(1000), env.balance("XBTC", from))
	require.Zero(t, env.balance("XBTC", to))

	// STATICCALL register must fail with write protection and leave the registry untouched.
	second := ethAddress("0x5555555555555555555555555555555555555555")
	env.addWrapper(second, env.manager)
	_, _, err = env.evm.StaticCall(AccountRef(second), precompileAddr,
		env.pack("register", "XRGB20_USDT"), 1_000_000)
	require.ErrorIs(t, err, model.ErrWriteProtection)
	_, err = env.mdb.RgbxTokenSymbol(second.String())
	require.Error(t, err)

	// Normal (non-read-only) calls are unaffected.
	require.NoError(t, env.register(second, "XRGB20_USDT"))
	_, err = env.call(env.wrapper, "transfer", from, to, big.NewInt(100))
	require.NoError(t, err)
	require.Equal(t, int64(900), env.balance("XBTC", from))
	require.Equal(t, int64(100), env.balance("XBTC", to))
}

func TestRgbxPrecompileRegisterAuthAndValidation(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	env.seedCrossChainInfo("RGB20_USDT", "XRGB20_USDT", rtypes.CrossChainAssetRgb20, 6)

	// An EOA / plain call (not a contract creation frame) cannot register.
	eoa := ethAddress("0x4444444444444444444444444444444444444444")
	_, err := env.call(eoa, "register", "XBTC")
	require.Error(t, err)
	require.Contains(t, err.Error(), "no creation code")

	// A deployed contract (on-chain code present) cannot register via a plain call.
	rogue := ethAddress("0x2222222222222222222222222222222222222222")
	env.addWrapper(rogue, ethAddress("0x3333333333333333333333333333333333333333"))
	_, err = env.call(rogue, "register", "XBTC")
	require.Error(t, err)
	require.Contains(t, err.Error(), "not in contract creation")

	// Invalid symbol charset is rejected.
	_, err = env.callRegister(env.wrapper, "XB-TC")
	require.Error(t, err)
	// Oversized symbols are rejected at the entry check before TrimSpace/ToUpper
	// or the asset suffix scan (I6: unbounded work under fixed register gas).
	oversized := strings.Repeat("A", 64*1024)
	_, err = env.callRegister(env.wrapper, oversized)
	require.Error(t, err)
	require.Contains(t, err.Error(), "length")
	// Unknown asset is rejected.
	_, err = env.callRegister(env.wrapper, "XDOGE")
	require.Error(t, err)

	// PrecisionUnknown sentinel and out-of-range precision are rejected.
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.PrecisionUnknown)
	_, err = env.callRegister(env.wrapper, "XBTC")
	require.ErrorIs(t, err, rtypes.ErrAssetPrecisionUnusable)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.MaxPrecision+1)
	_, err = env.callRegister(env.wrapper, "XBTC")
	require.ErrorIs(t, err, rtypes.ErrAssetPrecisionUnusable)

	// Valid asset binds the wrapper; the symbol must already be canonical so the
	// wrapper's symbol() string matches the registered binding.
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	_, err = env.callRegister(env.wrapper, "xbtc")
	require.Error(t, err)
	require.Contains(t, err.Error(), "canonical")
	_, err = env.callRegister(env.wrapper, " XBTC")
	require.Error(t, err)
	require.Contains(t, err.Error(), "canonical")
	require.NoError(t, env.register(env.wrapper, "XBTC"))
	symbol, err := env.mdb.RgbxTokenSymbol(env.wrapper.String())
	require.NoError(t, err)
	require.Equal(t, "XBTC", symbol)

	// Idempotent same binding succeeds; rebinding the contract to another symbol fails.
	require.NoError(t, env.register(env.wrapper, "XBTC"))
	_, err = env.callRegister(env.wrapper, "XRGB20_USDT")
	require.Error(t, err)

	// Another official-template wrapper (from any deployer) cannot squat the same symbol,
	// but can register a distinct valid symbol (registration is permissionless).
	second := ethAddress("0x5555555555555555555555555555555555555555")
	env.addWrapper(second, ethAddress("0x3333333333333333333333333333333333333333"))
	_, err = env.callRegister(second, "XBTC")
	require.Error(t, err)
	require.Contains(t, err.Error(), "already bound")
	require.NoError(t, env.register(second, "XRGB20_USDT"))

	// Registered wrapper may query; an unregistered wrapper may not.
	_, err = env.call(second, "decimals")
	require.NoError(t, err)
	_, err = env.call(rogue, "decimals")
	require.Error(t, err)
}

func TestRgbxPrecompileReadsMatchRgbxState(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	require.NoError(t, env.register(env.wrapper, "XBTC"))

	user := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	other := ethAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	env.seedBalance("XBTC", user, 12345)
	env.seedSupply("XBTC", 100000, 2500)

	ret, err := env.call(env.wrapper, "decimals")
	require.NoError(t, err)
	require.Equal(t, byte(rtypes.BTCChainPrecision), ret[31])
	require.Len(t, ret, 32)

	ret, err = env.call(env.wrapper, "balanceOf", user)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(12345), decodeUint256(t, ret))

	ret, err = env.call(env.wrapper, "balanceOf", other)
	require.NoError(t, err)
	require.Zero(t, decodeUint256(t, ret).Sign())

	ret, err = env.call(env.wrapper, "totalSupply")
	require.NoError(t, err)
	require.Equal(t, big.NewInt(100000-2500), decodeUint256(t, ret))

	// Multi-segment asset symbol (RGB20_USDT -> XRGB20_USDT) resolves too.
	env.seedCrossChainInfo("RGB20_USDT", "XRGB20_USDT", rtypes.CrossChainAssetRgb20, 6)
	second := ethAddress("0x5555555555555555555555555555555555555555")
	env.addWrapper(second, env.manager)
	require.NoError(t, env.register(second, "XRGB20_USDT"))
	ret, err = env.call(second, "decimals")
	require.NoError(t, err)
	require.Equal(t, byte(6), ret[31])

	ret, err = env.call(second, "totalSupply")
	require.NoError(t, err)
	require.Zero(t, decodeUint256(t, ret).Sign(), "missing supply record reads as zero")

	// PrecisionUnknown in state is rejected on reads even if the registry exists.
	env.seedCrossChainInfo("RGB20_USDT", "XRGB20_USDT", rtypes.CrossChainAssetRgb20, rtypes.PrecisionUnknown)
	_, err = env.call(second, "decimals")
	require.ErrorIs(t, err, rtypes.ErrAssetPrecisionUnusable)
	_, err = env.call(second, "totalSupply")
	require.ErrorIs(t, err, rtypes.ErrAssetPrecisionUnusable)
}

func TestRgbxPrecompileTransferAndRevert(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	require.NoError(t, env.register(env.wrapper, "XBTC"))

	from := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	to := ethAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	env.seedBalance("XBTC", from, 1000)

	// Unregistered external caller cannot pass an arbitrary sender.
	stranger := ethAddress("0xcccccccccccccccccccccccccccccccccccccccc")
	_, err := env.call(stranger, "transfer", from, to, big.NewInt(100))
	require.Error(t, err)
	require.Equal(t, int64(1000), env.balance("XBTC", from))
	require.Zero(t, env.balance("XBTC", to))

	// Registered wrapper transfer moves rgbx account balances.
	ret, err := env.call(env.wrapper, "transfer", from, to, big.NewInt(300))
	require.NoError(t, err)
	require.Len(t, ret, 32)
	require.Equal(t, byte(1), ret[31])
	require.Equal(t, int64(700), env.balance("XBTC", from))
	require.Equal(t, int64(300), env.balance("XBTC", to))

	// Reverted inner transfer restores both rgbx account keys.
	outer := env.mdb.Snapshot()
	_, err = env.call(env.wrapper, "transfer", from, to, big.NewInt(50))
	require.NoError(t, err)
	require.Equal(t, int64(650), env.balance("XBTC", from))
	require.Equal(t, int64(350), env.balance("XBTC", to))
	inner := env.mdb.Snapshot()
	_, err = env.call(env.wrapper, "transfer", from, to, big.NewInt(400))
	require.NoError(t, err)
	require.Equal(t, int64(250), env.balance("XBTC", from))
	env.mdb.RevertToSnapshot(inner)
	require.Equal(t, int64(650), env.balance("XBTC", from))
	require.Equal(t, int64(350), env.balance("XBTC", to))
	kvs, _ := env.mdb.GetChangedData(outer)
	require.NotEmpty(t, kvs)

	// Zero-amount and self transfers are successful ERC20 no-ops.
	ret, err = env.call(env.wrapper, "transfer", from, to, big.NewInt(0))
	require.NoError(t, err)
	require.Equal(t, byte(1), ret[31])
	require.Equal(t, int64(650), env.balance("XBTC", from))
	require.Equal(t, int64(350), env.balance("XBTC", to))
	ret, err = env.call(env.wrapper, "transfer", from, from, big.NewInt(100))
	require.NoError(t, err)
	require.Equal(t, byte(1), ret[31])
	require.Equal(t, int64(650), env.balance("XBTC", from))
	require.Equal(t, int64(350), env.balance("XBTC", to))
	// Self transfer above balance must fail like any ERC20 transfer (S1).
	_, err = env.call(env.wrapper, "transfer", from, from, big.NewInt(651))
	require.ErrorIs(t, err, ctypes.ErrNoBalance)
	require.Equal(t, int64(650), env.balance("XBTC", from))
	ret, err = env.call(env.wrapper, "transfer", from, from, big.NewInt(650))
	require.NoError(t, err)
	require.Equal(t, byte(1), ret[31])
	require.Equal(t, int64(650), env.balance("XBTC", from))

	// uint256 -> int64 range / positive checks.
	overflow := new(big.Int).Lsh(big.NewInt(1), 64)
	_, err = env.call(env.wrapper, "transfer", from, to, overflow)
	require.Error(t, err)
	_, err = env.call(env.wrapper, "transfer", common.BytesToAddress(nil), to, big.NewInt(1))
	require.Error(t, err)
	_, err = env.call(env.wrapper, "transfer", from, common.BytesToAddress(nil), big.NewInt(1))
	require.Error(t, err)
	// Short calldata is rejected.
	short := env.pack("transfer", from, to, big.NewInt(1))
	_, _, err = env.callRaw(env.wrapper, short[:99])
	require.Error(t, err)

	// Blacklisted sender or recipient is rejected consistently with the token path,
	// including zero-amount no-op transfers.
	restore := env.cfg.SetBlockedAccountsForTest(0, []string{from.String()})
	_, err = env.call(env.wrapper, "transfer", from, to, big.NewInt(1))
	require.ErrorIs(t, err, ctypes.ErrBlockedAccount)
	_, err = env.call(env.wrapper, "transfer", from, to, big.NewInt(0))
	require.ErrorIs(t, err, ctypes.ErrBlockedAccount)
	restore()
	restore = env.cfg.SetBlockedAccountsForTest(0, []string{to.String()})
	_, err = env.call(env.wrapper, "transfer", from, to, big.NewInt(1))
	require.ErrorIs(t, err, ctypes.ErrBlockedAccount)
	restore()
	require.Equal(t, int64(650), env.balance("XBTC", from))
	require.Equal(t, int64(350), env.balance("XBTC", to))
}

func TestRgbxPrecompileRequiredGas(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	addr := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	for _, tc := range []struct {
		name   string
		input  []byte
		expect uint64
	}{
		{"balanceOf", env.pack("balanceOf", addr), 3000},
		{"decimals", env.pack("decimals"), 3000},
		{"totalSupply", env.pack("totalSupply"), 3000},
		{"register", env.pack("register", "XBTC"), 50000},
		{"transfer", env.pack("transfer", addr, addr, big.NewInt(1)), 30000},
		{"empty input", nil, 3000},
		{"short input", []byte{0x70, 0xa0, 0x82}, 3000},
		{"unknown selector", []byte{0xde, 0xad, 0xbe, 0xef}, 3000},
		{"unknown selector with args", append([]byte{0xde, 0xad, 0xbe, 0xef}, make([]byte, 64)...), 3000},
	} {
		require.Equal(t, tc.expect, env.precompile.RequiredGas(tc.input), tc.name)
	}
}

// stubStatefulPrecompile records the gas handed to Run to verify shared gas
// charging logic without depending on a concrete precompile's state.
type stubStatefulPrecompile struct {
	requiredGas uint64
	gotGas      uint64
	ret         []byte
	err         error
}

func (s *stubStatefulPrecompile) RequiredGas([]byte) uint64 { return s.requiredGas }

func (s *stubStatefulPrecompile) Run(_ *EVM, _ ContractRef, _ []byte, suppliedGas uint64) ([]byte, uint64, error) {
	s.gotGas = suppliedGas
	return s.ret, suppliedGas, s.err
}

func TestRunStateFulPrecompiledContractGas(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	require.NoError(t, env.register(env.wrapper, "XBTC"))
	user := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	env.seedBalance("XBTC", user, 12345)

	input := env.pack("balanceOf", user)
	required := env.precompile.RequiredGas(input)
	require.Equal(t, uint64(3000), required)

	// Insufficient gas fails before Run and burns all supplied gas.
	ret, remaining, err := RunStateFulPrecompiledContract(env.evm, AccountRef(env.wrapper), env.precompile, input, required-1)
	require.ErrorIs(t, err, ErrOutOfGas)
	require.Zero(t, remaining)
	require.Nil(t, ret)

	// Exact gas succeeds with zero remaining.
	ret, remaining, err = RunStateFulPrecompiledContract(env.evm, AccountRef(env.wrapper), env.precompile, input, required)
	require.NoError(t, err)
	require.Zero(t, remaining)
	require.Equal(t, big.NewInt(12345), decodeUint256(t, ret))

	// Excess gas is decremented by exactly RequiredGas.
	const supplied = uint64(100_000)
	ret, remaining, err = RunStateFulPrecompiledContract(env.evm, AccountRef(env.wrapper), env.precompile, input, supplied)
	require.NoError(t, err)
	require.Equal(t, supplied-required, remaining)
	require.Equal(t, big.NewInt(12345), decodeUint256(t, ret))

	// Zero-cost stateful precompiles (e.g. token) still receive the full supplied gas.
	token := NewTokenPrecompile(&TokenContract{})
	require.Zero(t, token.RequiredGas(append([]byte{0x70, 0xa0, 0x82, 0x31}, make([]byte, 32)...)))
	stub := &stubStatefulPrecompile{requiredGas: 0, ret: []byte{0x01}}
	ret, remaining, err = RunStateFulPrecompiledContract(env.evm, AccountRef(env.wrapper), stub, input, 12345)
	require.NoError(t, err)
	require.Equal(t, []byte{0x01}, ret)
	require.Equal(t, uint64(12345), remaining)
	require.Equal(t, uint64(12345), stub.gotGas)
}

func TestRgbxPrecompileEVMGasAccounting(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	require.NoError(t, env.register(env.wrapper, "XBTC"))
	user := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	other := ethAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	env.seedBalance("XBTC", user, 1000)
	precompileAddr := common.BytesToAddress(common.FromHex(RgbxPrecompileAddr))

	// Read through EVM Call: used gas equals RequiredGas(input).
	balanceInput := env.pack("balanceOf", user)
	balanceGas := env.precompile.RequiredGas(balanceInput)
	require.Equal(t, uint64(3000), balanceGas)
	const gasLimit = uint64(100_000)
	ret, _, leftGas, err := env.evm.Call(AccountRef(env.wrapper), precompileAddr, balanceInput, gasLimit, 0)
	require.NoError(t, err)
	require.Equal(t, gasLimit-balanceGas, leftGas)
	require.Equal(t, gasLimit-leftGas, balanceGas)
	require.Equal(t, big.NewInt(1000), decodeUint256(t, ret))

	// StaticCall uses the same accounting; exact gas leaves zero, one less is OOG.
	ret, leftGas, err = env.evm.StaticCall(AccountRef(env.wrapper), precompileAddr, balanceInput, balanceGas)
	require.NoError(t, err)
	require.Zero(t, leftGas)
	require.Equal(t, big.NewInt(1000), decodeUint256(t, ret))
	_, leftGas, err = env.evm.StaticCall(AccountRef(env.wrapper), precompileAddr, balanceInput, balanceGas-1)
	require.ErrorIs(t, err, ErrOutOfGas)
	require.Zero(t, leftGas)

	// Transfer through EVM Call charges the transfer schedule and applies state.
	transferInput := env.pack("transfer", user, other, big.NewInt(250))
	transferGas := env.precompile.RequiredGas(transferInput)
	require.Equal(t, uint64(30000), transferGas)
	ret, _, leftGas, err = env.evm.Call(AccountRef(env.wrapper), precompileAddr, transferInput, transferGas+5000, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(5000), leftGas)
	require.Equal(t, byte(1), ret[31])
	require.Equal(t, int64(750), env.balance("XBTC", user))
	require.Equal(t, int64(250), env.balance("XBTC", other))

	// Transfer with insufficient precompile gas fails with OOG and buys no gas back.
	ret, _, leftGas, err = env.evm.Call(AccountRef(env.wrapper), precompileAddr,
		env.pack("transfer", user, other, big.NewInt(100)), transferGas-1, 0)
	require.ErrorIs(t, err, ErrOutOfGas)
	require.Zero(t, leftGas)
	require.Nil(t, ret)
	require.Equal(t, int64(750), env.balance("XBTC", user))
	require.Equal(t, int64(250), env.balance("XBTC", other))
}

func TestRgbxPrecompileEVMForkInactiveGasUnchanged(t *testing.T) {
	env := newRgbxPrecompileEnv(t, ctypes.MaxHeight, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	env.seedBalance("XBTC", env.wrapper, 1000)
	precompileAddr := common.BytesToAddress(common.FromHex(RgbxPrecompileAddr))

	// Before the fork the address is an ordinary empty account: Call returns empty
	// success with the full gas budget (no precompile gas charged, no precompile run).
	const gasLimit = uint64(100_000)
	ret, _, leftGas, err := env.evm.Call(AccountRef(env.wrapper), precompileAddr, env.pack("balanceOf", env.wrapper), gasLimit, 0)
	require.NoError(t, err)
	require.Empty(t, ret)
	require.Equal(t, gasLimit, leftGas)
}

func TestRgbxPrecompileTransferRequiresTransferRevertFork(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, ctypes.MaxHeight)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	from := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	to := ethAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	env.seedBalance("XBTC", from, 1000)

	// Registration itself is a write path and must fail closed without the revert fork.
	_, err := env.callRegister(env.wrapper, "XBTC")
	require.Error(t, err)
	require.Contains(t, err.Error(), evmtypes.ForkEVMTransferRevert)

	// Seed the registry directly to isolate the transfer gate.
	require.NoError(t, env.mdb.StateDB.Set([]byte("mavl-evm-rgbx-token-"+env.wrapper.String()), []byte("XBTC")))
	_, err = env.call(env.wrapper, "transfer", from, to, big.NewInt(1))
	require.Error(t, err)
	require.Contains(t, err.Error(), evmtypes.ForkEVMTransferRevert)
	require.Equal(t, int64(1000), env.balance("XBTC", from))
	require.Zero(t, env.balance("XBTC", to))

	// Reads still work (no state write).
	ret, err := env.call(env.wrapper, "balanceOf", from)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1000), decodeUint256(t, ret))
}

func TestRgbxPrecompileRequiresEVMCompatFork(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMCompat, ctypes.MaxHeight)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	from := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	to := ethAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	env.seedBalance("XBTC", from, 1000)

	// Registration fails closed while ForkEVMCompat is inactive.
	_, err := env.callRegister(env.wrapper, "XBTC")
	require.Error(t, err)
	require.Contains(t, err.Error(), evmtypes.ForkEVMCompat)
	_, err = env.mdb.RgbxTokenSymbol(env.wrapper.String())
	require.True(t, errors.Is(err, ctypes.ErrNotFound))

	// Seed the registry directly to isolate the transfer/read gates.
	require.NoError(t, env.mdb.StateDB.Set([]byte("mavl-evm-rgbx-token-"+env.wrapper.String()), []byte("XBTC")))
	_, err = env.call(env.wrapper, "transfer", from, to, big.NewInt(1))
	require.Error(t, err)
	require.Contains(t, err.Error(), evmtypes.ForkEVMCompat)
	require.Equal(t, int64(1000), env.balance("XBTC", from))
	require.Zero(t, env.balance("XBTC", to))

	// All precompile paths are gated while Compat is inactive.
	_, err = env.call(env.wrapper, "balanceOf", from)
	require.Error(t, err)
	require.Contains(t, err.Error(), evmtypes.ForkEVMCompat)

	// Activating Compat restores registration and transfers.
	env.cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMCompat, 0)
	require.NoError(t, env.register(env.wrapper, "XBTC"))
	ret, err := env.call(env.wrapper, "transfer", from, to, big.NewInt(10))
	require.NoError(t, err)
	require.Equal(t, byte(1), ret[31])
	require.Equal(t, int64(990), env.balance("XBTC", from))
	require.Equal(t, int64(10), env.balance("XBTC", to))
}

func TestRgbxWrapperDeployBeforeForkReverts(t *testing.T) {
	env := newRgbxPrecompileEnv(t, ctypes.MaxHeight, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)

	wrapperABI, err := abi.JSON(strings.NewReader(rgbxgen.RgbxTokenMetaData.ABI))
	require.NoError(t, err)
	ctorArgs, err := wrapperABI.Pack("", "Wrapped BTC", "XBTC")
	require.NoError(t, err)
	code := append(common.FromHex(rgbxgen.RgbxTokenMetaData.Bin), ctorArgs...)
	deployAddr := ethAddress("0x2222222222222222222222222222222222222222")

	// Pre-fork register returns empty success, which the wrapper constructor
	// rejects (requires a 32-byte return), so no wrapper can be registered
	// before ForkEVMRgbxMapping activates.
	_, _, _, err = env.evm.Create(AccountRef(env.manager), deployAddr, code, 10_000_000, "evm.rgbx", "XBTC", 0)
	require.Error(t, err)
	require.Empty(t, env.mdb.GetCode(deployAddr.String()))
	_, err = env.mdb.RgbxTokenSymbol(deployAddr.String())
	require.ErrorIs(t, err, ctypes.ErrNotFound)
}
