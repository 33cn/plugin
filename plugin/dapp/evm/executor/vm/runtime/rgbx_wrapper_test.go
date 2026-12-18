package runtime

import (
	"math/big"
	"strings"
	"testing"

	rgbxgen "github.com/33cn/plugin/plugin/dapp/evm/contracts/rgbx/generated"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/abi"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/common"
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
	require.NotEmpty(t, env.mdb.GetCode(deployAddr.String()))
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

	// Non-superManager deployer cannot construct a wrapper (register rejects).
	rogue := ethAddress("0x3333333333333333333333333333333333333333")
	rogueAddr := ethAddress("0x4444444444444444444444444444444444444444")
	_, _, _, err = env.evm.Create(AccountRef(rogue), rogueAddr, code, 10_000_000, "evm.rgbx", "XBTC", 0)
	require.Error(t, err)
	require.Empty(t, env.mdb.GetCode(rogueAddr.String()))
}
