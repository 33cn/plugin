package runtime

import (
	"bytes"
	"math/big"
	"os"
	"strings"
	"testing"

	ctypes "github.com/33cn/chain33/types"
	rgbxgen "github.com/33cn/plugin/plugin/dapp/evm/contracts/rgbx/generated"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/abi"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/common"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestRgbxWrapperContractDeployAndCall(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	user := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	to := ethAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	env.seedBalance("XBTC", user, 1000)

	wrapperABI, err := abi.JSON(strings.NewReader(rgbxgen.RgbxTokenMetaData.ABI))
	require.NoError(t, err)
	ctorArgs, err := wrapperABI.Pack("", "Wrapped BTC", "XBTC")
	require.NoError(t, err)

	// Manager deploys the wrapper; the constructor calls precompile register().
	code := append(common.FromHex(rgbxgen.RgbxTokenMetaData.Bin), ctorArgs...)
	require.NotEmpty(t, code)
	deployAddr := ethAddress("0x2222222222222222222222222222222222222222")
	ret, _, leftGas, err := env.evm.Create(AccountRef(env.manager), deployAddr, code, 10_000_000, "evm.rgbx", "XBTC", 0)
	require.NoError(t, err)
	require.NotEmpty(t, ret)
	require.NotZero(t, leftGas)
	deployedCode := env.mdb.GetCode(deployAddr.String())
	require.NotEmpty(t, deployedCode)
	// The precompile's hardcoded allowed hash must be the chain33 code hash
	// (SHA-256) of the runtime bytecode actually produced by deploying the
	// current RgbxTokenMetaData.Bin artifact.
	require.Equal(t, rgbxWrapperTemplates[0].runtimeCodeHash, common.ToHash(deployedCode))
	call := func(caller common.Address, method string, args ...interface{}) ([]byte, error) {
		t.Helper()
		converted := make([]interface{}, len(args))
		for i, arg := range args {
			if a, ok := arg.(common.Address); ok {
				converted[i] = gethcommon.BytesToAddress(a.Bytes())
				continue
			}
			converted[i] = arg
		}
		data, packErr := wrapperABI.Pack(method, converted...)
		require.NoError(t, packErr)
		out, _, _, callErr := env.evm.Call(AccountRef(caller), deployAddr, data, 5_000_000, 0)
		return out, callErr
	}

	out, err := call(user, "balanceOf", user)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1000), decodeUint256(t, out))

	out, err = call(user, "decimals")
	require.NoError(t, err)
	require.Equal(t, byte(rtypes.BTCChainPrecision), out[31])

	out, err = call(user, "totalSupply")
	require.NoError(t, err)
	require.Zero(t, decodeUint256(t, out).Sign())

	out, err = call(user, "transfer", to, big.NewInt(300))
	require.NoError(t, err)
	require.Equal(t, byte(1), out[31])
	require.Equal(t, int64(700), env.balance("XBTC", user))
	require.Equal(t, int64(300), env.balance("XBTC", to))

	// Over-balance transfer reverts the wrapper call and leaves rgbx balances untouched.
	_, err = call(user, "transfer", to, big.NewInt(1000))
	require.Error(t, err)
	require.Equal(t, int64(700), env.balance("XBTC", user))
	require.Equal(t, int64(300), env.balance("XBTC", to))

	// ERC20 approve/allowance/transferFrom semantics remain intact through the wrapper.
	third := ethAddress("0xcccccccccccccccccccccccccccccccccccccccc")
	out, err = call(user, "approve", to, big.NewInt(500))
	require.NoError(t, err)
	require.Equal(t, byte(1), out[31])
	out, err = call(user, "allowance", user, to)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(500), decodeUint256(t, out))
	out, err = call(to, "transferFrom", user, third, big.NewInt(500))
	require.NoError(t, err)
	require.Equal(t, byte(1), out[31])
	require.Equal(t, int64(200), env.balance("XBTC", user))
	require.Equal(t, int64(500), env.balance("XBTC", third))

	// Non-superManager deployer cannot construct a wrapper (register rejects).
	rogue := ethAddress("0x3333333333333333333333333333333333333333")
	rogueAddr := ethAddress("0x4444444444444444444444444444444444444444")
	_, _, _, err = env.evm.Create(AccountRef(rogue), rogueAddr, code, 10_000_000, "evm.rgbx", "XBTC", 0)
	require.Error(t, err)
	require.Empty(t, env.mdb.GetCode(rogueAddr.String()))
}

func TestRgbxPrecompileWrapperTemplateEnforcement(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)

	// SuperManager-created contract whose creation code is not the official
	// RgbxToken template cannot register.
	malformed := ethAddress("0x2222222222222222222222222222222222222223")
	env.mdb.CreateAccount(malformed.String(), env.manager.String(), "evm.rgbx", "XBTC")
	badCreation := append([]byte(nil), rgbxOfficialCreationCode()...)
	badCreation[len(badCreation)/2] ^= 0xff
	_, err := env.callRegisterFromCode(malformed, "XBTC", badCreation)
	require.Error(t, err)
	require.Contains(t, err.Error(), "official RgbxToken template")
	_, err = env.mdb.RgbxTokenSymbol(malformed.String())
	require.Error(t, err)

	// A non-SuperManager creator with the official template creation code is
	// still rejected by the creator check.
	rogue := ethAddress("0x2222222222222222222222222222222222222224")
	env.mdb.CreateAccount(rogue.String(), ethAddress("0x3333333333333333333333333333333333333333").String(), "evm.rgbx", "XBTC")
	_, err = env.callRegisterFromCode(rogue, "XBTC", rgbxOfficialCreationCode())
	require.Error(t, err)
	require.Contains(t, err.Error(), "not authorized")

	// A deployed contract cannot spoof the creation template by starting its
	// runtime bytecode with the full official creation code.
	spoof := ethAddress("0x2222222222222222222222222222222222222225")
	env.mdb.CreateAccount(spoof.String(), env.manager.String(), "evm.rgbx", "XBTC")
	env.mdb.SetCode(spoof.String(), append(append([]byte(nil), rgbxOfficialCreationCode()...), 0x00))
	_, err = env.call(spoof, "register", "XBTC")
	require.Error(t, err)
	require.Contains(t, err.Error(), "not in contract creation")
	_, err = env.mdb.RgbxTokenSymbol(spoof.String())
	require.Error(t, err)

	// Official template registers normally.
	require.NoError(t, env.register(env.wrapper, "XBTC"))
	user := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	to := ethAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	env.seedBalance("XBTC", user, 1000)

	// Replacing the deployed runtime code with anything else fails closed for
	// reads and transfers, leaving asset balances untouched.
	originalCode := append([]byte(nil), env.mdb.GetCode(env.wrapper.String())...)
	tampered := append([]byte(nil), originalCode...)
	tampered[len(tampered)-1] ^= 0xff
	env.mdb.SetCode(env.wrapper.String(), tampered)
	_, err = env.call(env.wrapper, "balanceOf", user)
	require.Error(t, err)
	require.Contains(t, err.Error(), "official RgbxToken template")
	_, err = env.call(env.wrapper, "transfer", user, to, big.NewInt(100))
	require.Error(t, err)
	require.Equal(t, int64(1000), env.balance("XBTC", user))
	require.Zero(t, env.balance("XBTC", to))

	// Empty runtime code (a contract still inside its constructor frame) fails
	// closed: a wrapper cannot register and then transfer before SetCode runs.
	env.mdb.SetCode(env.wrapper.String(), nil)
	constructorFrame := NewContract(AccountRef(env.wrapper), AccountRef(env.wrapper), big.NewInt(0), 1_000_000)
	_, _, err = RunStateFulPrecompiledContract(env.evm, constructorFrame, env.precompile,
		env.pack("transfer", user, to, big.NewInt(100)), 1_000_000)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no runtime code")
	require.Equal(t, int64(1000), env.balance("XBTC", user))
	require.Zero(t, env.balance("XBTC", to))
	_, err = env.call(env.wrapper, "balanceOf", user)
	require.Error(t, err)
	require.Contains(t, err.Error(), "runtime code")

	// Restoring the official runtime code restores calls.
	env.mdb.SetCode(env.wrapper.String(), originalCode)
	ret, err := env.call(env.wrapper, "balanceOf", user)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1000), decodeUint256(t, ret))
}

// rgbxPrecompileCallInitcode mirrors the minimal EVM creation bytecode used by
// the Docker E2E negative fixtures: its constructor CALLs the rgbx precompile
// with selector + 32-byte words and reverts unless the call succeeds.
func rgbxPrecompileCallInitcode(selector string, words ...string) []byte {
	hexData := selector + strings.Join(words, "")
	for len(hexData) < 256 {
		hexData += "00"
	}
	code := make([]byte, 0, 195)
	for i := 0; i < 4; i++ {
		code = append(code, 0x7f)
		code = append(code, common.FromHex(hexData[i*64:(i+1)*64])...)
		code = append(code, 0x60, byte(i*32), 0x52)
	}
	code = append(code, common.FromHex("60206080606460006000730000000000000000000000000000000000200003620f4240f11560bd5760006000f35b60006000fd")...)
	return code
}

func TestRgbxPrecompileMaliciousConstructorRejected(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	require.NoError(t, env.register(env.wrapper, "XBTC"))
	account := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	to := ethAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	env.seedBalance("XBTC", account, 1000)

	// Non-official constructor calling register("XBTC"): deployment reverts.
	registerCode := rgbxPrecompileCallInitcode("f2c298be",
		"0000000000000000000000000000000000000000000000000000000000000020",
		"0000000000000000000000000000000000000000000000000000000000000004",
		"5842544300000000000000000000000000000000000000000000000000000000")
	registerAddr := ethAddress("0x2222222222222222222222222222222222222222")
	_, _, _, err := env.evm.Create(AccountRef(env.manager), registerAddr, registerCode, 10_000_000, "evm.rgbx", "evil", 0)
	require.Error(t, err)
	require.Empty(t, env.mdb.GetCode(registerAddr.String()))

	// Non-official constructor calling transfer(account, to, 1) while its runtime
	// code is not committed yet: deployment reverts and RGBx balances are untouched.
	transferCode := rgbxPrecompileCallInitcode("beabacc8",
		"000000000000000000000000"+strings.TrimPrefix(strings.ToLower(account.String()), "0x"),
		"000000000000000000000000"+strings.TrimPrefix(strings.ToLower(to.String()), "0x"),
		"0000000000000000000000000000000000000000000000000000000000000001")
	transferAddr := ethAddress("0x2222222222222222222222222222222222222223")
	_, _, _, err = env.evm.Create(AccountRef(env.manager), transferAddr, transferCode, 10_000_000, "evm.rgbx", "evil", 0)
	require.Error(t, err)
	require.Empty(t, env.mdb.GetCode(transferAddr.String()))
	require.Equal(t, int64(1000), env.balance("XBTC", account))
	require.Zero(t, env.balance("XBTC", to))
}

func TestRgbxWrapperERC20NoopSemantics(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMState, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	require.NoError(t, env.register(env.wrapper, "XBTC"))
	user := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	spender := ethAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	third := ethAddress("0xcccccccccccccccccccccccccccccccccccccccc")
	env.seedBalance("XBTC", user, 1000)

	wrapperABI, err := abi.JSON(strings.NewReader(rgbxgen.RgbxTokenMetaData.ABI))
	require.NoError(t, err)
	call := func(caller common.Address, method string, args ...interface{}) ([]byte, []*ctypes.ReceiptLog, error) {
		t.Helper()
		converted := make([]interface{}, len(args))
		for i, arg := range args {
			if a, ok := arg.(common.Address); ok {
				converted[i] = gethcommon.BytesToAddress(a.Bytes())
				continue
			}
			converted[i] = arg
		}
		data, packErr := wrapperABI.Pack(method, converted...)
		require.NoError(t, packErr)
		_, beforeLogs := env.mdb.GetChangedData(0)
		out, _, _, callErr := env.evm.Call(AccountRef(caller), env.wrapper, data, 5_000_000, 0)
		if callErr != nil {
			return out, nil, callErr
		}
		_, afterLogs := env.mdb.GetChangedData(0)
		return out, afterLogs[len(beforeLogs):], nil
	}
	requireTransferLog := func(logs []*ctypes.ReceiptLog, expect int) {
		t.Helper()
		events := make([]*ctypes.ReceiptLog, 0, len(logs))
		for _, log := range logs {
			if log.GetTy() == evmtypes.TyLogEVMEventData {
				events = append(events, log)
			}
		}
		require.Len(t, events, expect)
		for _, log := range events {
			evmLog := &ctypes.EVMLog{}
			require.NoError(t, ctypes.Decode(log.GetLog(), evmLog))
			require.Len(t, evmLog.GetTopic(), 3)
			require.Equal(t, "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef",
				common.Bytes2Hex(evmLog.GetTopic()[0]))
		}
	}

	// Self transfer: successful no-op, balance unchanged, Transfer event emitted.
	out, logs, err := call(user, "transfer", user, big.NewInt(100))
	require.NoError(t, err)
	require.Equal(t, byte(1), out[31])
	require.Equal(t, int64(1000), env.balance("XBTC", user))
	require.Zero(t, env.balance("XBTC", spender))
	requireTransferLog(logs, 1)

	// Zero-amount transfer: successful no-op, balance unchanged, Transfer event emitted.
	out, logs, err = call(user, "transfer", spender, big.NewInt(0))
	require.NoError(t, err)
	require.Equal(t, byte(1), out[31])
	require.Equal(t, int64(1000), env.balance("XBTC", user))
	require.Zero(t, env.balance("XBTC", spender))
	requireTransferLog(logs, 1)

	// transferFrom with zero amount leaves allowance and balances unchanged.
	out, _, err = call(user, "approve", spender, big.NewInt(200))
	require.NoError(t, err)
	require.Equal(t, byte(1), out[31])
	out, logs, err = call(spender, "transferFrom", user, spender, big.NewInt(0))
	require.NoError(t, err)
	require.Equal(t, byte(1), out[31])
	requireTransferLog(logs, 1)
	out, _, err = call(user, "allowance", user, spender)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(200), decodeUint256(t, out))
	require.Equal(t, int64(1000), env.balance("XBTC", user))
	require.Zero(t, env.balance("XBTC", spender))

	// transferFrom self-transfer is a balance no-op but still consumes allowance.
	out, logs, err = call(spender, "transferFrom", user, user, big.NewInt(50))
	require.NoError(t, err)
	require.Equal(t, byte(1), out[31])
	requireTransferLog(logs, 1)
	out, _, err = call(user, "allowance", user, spender)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(150), decodeUint256(t, out))
	require.Equal(t, int64(1000), env.balance("XBTC", user))

	// Normal transferFrom still moves balances and consumes allowance.
	out, logs, err = call(spender, "transferFrom", user, third, big.NewInt(100))
	require.NoError(t, err)
	require.Equal(t, byte(1), out[31])
	requireTransferLog(logs, 1)
	out, _, err = call(user, "allowance", user, spender)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(50), decodeUint256(t, out))
	require.Equal(t, int64(900), env.balance("XBTC", user))
	require.Equal(t, int64(100), env.balance("XBTC", third))
}

func TestRgbxWrapperTemplateGolden(t *testing.T) {
	const goldenRuntimeHash = "346f97ad59a86c15eeacb9e5ebec512a92f8970ced939124481747fd0632793a"
	golden := common.BytesToHash(common.FromHex(goldenRuntimeHash))
	found := false
	for _, tpl := range rgbxWrapperTemplates {
		require.NotEmpty(t, tpl.creationCodePrefix)
		if tpl.runtimeCodeHash == golden {
			found = true
			require.True(t, bytes.Equal(tpl.creationCodePrefix, common.FromHex(rgbxgen.RgbxTokenMetaData.Bin)),
				"golden runtime hash is paired with an unexpected creation code")
		}
	}
	require.True(t, found, "template allow-list must keep the golden runtime hash (append-only)")
}

func TestRgbxTokenArtifactsMatchGenerated(t *testing.T) {
	want := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(rgbxgen.RgbxTokenMetaData.Bin)), "0x")
	paths := []string{
		"../../../contracts/rgbx/RgbxToken.bin",
		"../../../../rgbx/cmd/ci/RgbxToken.bin",
	}
	for _, rel := range paths {
		data, err := os.ReadFile(rel)
		require.NoError(t, err, rel)
		got := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(string(data))), "0x")
		require.Equal(t, want, got, "compiled artifact %s must match generated RgbxTokenMetaData.Bin", rel)
	}
}

type fixedReturnPrecompile struct {
	ret []byte
}

func (f *fixedReturnPrecompile) RequiredGas([]byte) uint64 { return 0 }

func (f *fixedReturnPrecompile) Run(_ *EVM, _ ContractRef, _ []byte, suppliedGas uint64) ([]byte, uint64, error) {
	return f.ret, suppliedGas, nil
}

func TestRgbxWrapperRejectsTruncatedPrecompileReturn(t *testing.T) {
	env := newRgbxPrecompileEnv(t, 0, 0)
	env.seedCrossChainInfo("BTC", "XBTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision)
	user := ethAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	env.seedBalance("XBTC", user, 1000)

	wrapperABI, err := abi.JSON(strings.NewReader(rgbxgen.RgbxTokenMetaData.ABI))
	require.NoError(t, err)
	ctorArgs, err := wrapperABI.Pack("", "Wrapped BTC", "XBTC")
	require.NoError(t, err)
	code := append(common.FromHex(rgbxgen.RgbxTokenMetaData.Bin), ctorArgs...)
	wrapper := ethAddress("0x2222222222222222222222222222222222222222")
	_, _, _, err = env.evm.Create(AccountRef(env.manager), wrapper, code, 10_000_000, "evm.rgbx", "XBTC", 0)
	require.NoError(t, err)

	precompileKey := common.HexToAddress(RgbxPrecompileAddr)
	saved, had := CustomizePrecompiledContracts[precompileKey]
	require.True(t, had)
	t.Cleanup(func() { CustomizePrecompiledContracts[precompileKey] = saved })

	packCall := func(method string, args ...interface{}) []byte {
		t.Helper()
		converted := make([]interface{}, len(args))
		for i, arg := range args {
			if a, ok := arg.(common.Address); ok {
				converted[i] = gethcommon.BytesToAddress(a.Bytes())
				continue
			}
			converted[i] = arg
		}
		data, packErr := wrapperABI.Pack(method, converted...)
		require.NoError(t, packErr)
		return data
	}

	// Valid path: 32-byte precompile responses decode normally.
	for _, tc := range []struct {
		method string
		args   []interface{}
	}{
		{"decimals", nil},
		{"totalSupply", nil},
		{"balanceOf", []interface{}{user}},
	} {
		out, _, _, callErr := env.evm.Call(AccountRef(user), wrapper, packCall(tc.method, tc.args...), 5_000_000, 0)
		require.NoError(t, callErr, tc.method)
		require.Len(t, out, 32, tc.method)
	}

	// Truncated precompile responses (wrong word size) must revert in the
	// PreRgbxToken read helpers instead of silently decoding garbage.
	CustomizePrecompiledContracts[precompileKey] = &fixedReturnPrecompile{ret: make([]byte, 31)}
	for _, tc := range []struct {
		method string
		args   []interface{}
	}{
		{"decimals", nil},
		{"totalSupply", nil},
		{"balanceOf", []interface{}{user}},
	} {
		out, _, _, callErr := env.evm.Call(AccountRef(user), wrapper, packCall(tc.method, tc.args...), 5_000_000, 0)
		require.Error(t, callErr, tc.method)
		require.Contains(t, string(out), "RgbxToken: precompile unavailable", tc.method)
	}
	CustomizePrecompiledContracts[precompileKey] = saved
}
