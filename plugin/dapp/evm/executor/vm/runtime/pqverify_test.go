package runtime

import (
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	evmabi "github.com/33cn/plugin/plugin/dapp/evm/executor/abi"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/common"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/model"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/stretchr/testify/require"
)

// EthLib aa99d5f (CC0-1.0): lean_known_answer.{public_key,message,signature}
// from chain33/system/crypto/leansphincs/leansphincs/testdata/ethlib_vectors.json.
func pqFrame(t testing.TB) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/pqverify.hex")
	require.NoError(t, err)
	frame, err := hex.DecodeString(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	require.Len(t, frame, leansphincs.PrecompileInputSize)
	require.True(t, leansphincs.VerifyPrecompile(frame))
	return frame
}

func newPQEnv(t *testing.T, fork int64) *gapEnv {
	t.Helper()
	cfg := types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), `Title="local"`, `Title="pq-test"`, 1))
	require.Equal(t, int64(types.MaxHeight), cfg.GetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMPQVerify))
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMPQVerify, fork)
	return newGapEnvWithCfg(t, cfg, "pqverify")
}

func pqCall(e *EVM, static bool, input []byte, gas uint64) ([]byte, uint64, error) {
	caller, to := AccountRef(addr(0x55)), pqVerifyAddress.ToAddress()
	if static {
		return e.StaticCall(caller, to, input, gas)
	}
	out, _, left, err := e.Call(caller, to, input, gas, 0)
	return out, left, err
}

func TestPQVerifyGasAndResult(t *testing.T) {
	frame := pqFrame(t)
	badDigest, badSig := append([]byte(nil), frame...), append([]byte(nil), frame...)
	badDigest[32] ^= 1
	badSig[64] ^= 1
	require.Equal(t, uint64(100_000), PQVerifyGas)
	for _, op := range []string{"CALL", "STATICCALL"} {
		t.Run(op, func(t *testing.T) {
			e := newPQEnv(t, gapTestHeight).evm
			for _, tc := range []struct {
				name   string
				input  []byte
				result byte
			}{
				{"valid", frame, 1}, {"digest", badDigest, 0}, {"signature", badSig, 0},
				{"short", frame[:len(frame)-1], 0}, {"long", append(frame, 0), 0}, {"empty", nil, 0},
			} {
				t.Run(tc.name, func(t *testing.T) {
					for _, gas := range []uint64{PQVerifyGas - 1, PQVerifyGas, PQVerifyGas + 7} {
						out, left, err := pqCall(e, op == "STATICCALL", tc.input, gas)
						if gas < PQVerifyGas {
							require.ErrorIs(t, err, ErrOutOfGas)
							require.Nil(t, out)
							require.Zero(t, left)
							continue
						}
						require.NoError(t, err)
						require.Equal(t, common.LeftPadBytes([]byte{tc.result}, 32), out)
						require.Equal(t, gas-PQVerifyGas, left)
					}
				})
			}
		})
	}
}

func TestPQVerifyHistoricalAddress(t *testing.T) {
	frame := pqFrame(t)
	to := pqVerifyAddress.ToAddress()
	require.False(t, (&EVM{}).CheckPrecompile(to))
	for _, title := range []string{"local", "user.p.test."} {
		cfg := types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), `Title="local"`, `Title="`+title+`"`, 1))
		require.False(t, newGapEnvWithCfg(t, cfg, "pq-off").evm.CheckPrecompile(to))
	}
	for _, fork := range []int64{-1, types.MaxHeight, gapTestHeight + 1, gapTestHeight, gapTestHeight - 1, 0} {
		env := newPQEnv(t, fork)
		active := fork >= 0 && fork <= gapTestHeight
		require.Equal(t, active, env.evm.CheckPrecompile(to))
		for _, deployed := range []bool{false, true} {
			if deployed {
				env.deploy(to, addr(0x55), common.FromHex("602a60005260206000f3")) // return 42
			}
			for _, static := range []bool{false, true} {
				out, left, err := pqCall(env.evm, static, frame, PQVerifyGas)
				switch {
				case active:
					require.NoError(t, err)
					require.Equal(t, common.LeftPadBytes([]byte{1}, 32), out)
					require.Zero(t, left)
				case deployed:
					require.NoError(t, err)
					require.Equal(t, common.LeftPadBytes([]byte{42}, 32), out)
					require.Equal(t, PQVerifyGas-18, left)
				default:
					if static {
						require.ErrorIs(t, err, model.ErrAddrNotExists)
					} else {
						require.NoError(t, err)
					}
					require.Nil(t, out)
					require.Equal(t, PQVerifyGas, left)
				}
			}
		}
	}
}

func TestPQVerifyERC1271(t *testing.T) {
	const artifact = "../../../contracts/pqverify/PQSignatureValidator"
	frame := pqFrame(t)
	abiJSON, err := os.ReadFile(artifact + ".abi")
	require.NoError(t, err)
	contract, err := abi.JSON(strings.NewReader(string(abiJSON)))
	require.NoError(t, err)
	bin, err := os.ReadFile(artifact + ".bin")
	require.NoError(t, err)
	init, err := hex.DecodeString(strings.TrimSpace(string(bin)))
	require.NoError(t, err)
	key, err := evmabi.PackContructorPara(fmt.Sprintf("constructor(0x%x)", frame[:32]), string(abiJSON))
	require.NoError(t, err)
	require.Equal(t, frame[:32], key)
	code := append(init, key...)
	caller, validator := AccountRef(addr(0x55)), addr(0x56)
	var digest [32]byte
	copy(digest[:], frame[32:64])
	wrong := append([]byte(nil), frame[64:]...)
	wrong[0] ^= 1
	for _, tc := range []struct {
		name string
		fork int64
		sig  []byte
		want string
	}{
		{"disabled", types.MaxHeight, frame[64:], "ffffffff"},
		{"valid", gapTestHeight, frame[64:], "1626ba7e"},
		{"invalid", gapTestHeight, wrong, "ffffffff"},
		{"short", gapTestHeight, frame[65:], "ffffffff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPQEnv(t, tc.fork).evm
			const gas = 2_000_000
			deployed, _, left, err := e.Create(caller, validator, code, gas, "evm.pqvalidator", "", 0)
			require.NoError(t, err)
			require.NotEmpty(t, deployed)
			data, err := contract.Pack("isValidSignature", digest, tc.sig)
			require.NoError(t, err)
			_, packed, err := evmabi.Pack(fmt.Sprintf("isValidSignature(0x%x,0x%x)", digest, tc.sig), string(abiJSON), true)
			require.NoError(t, err)
			require.Equal(t, data, packed)
			out, remaining, err := e.StaticCall(caller, validator, packed, gas)
			require.NoError(t, err)
			require.Equal(t, common.RightPadBytes(common.FromHex(tc.want), 32), out)
			t.Logf("deployment gas=%d, ERC-1271 runtime gas=%d", gas-left, gas-remaining)
		})
	}
}

func BenchmarkPQVerify(b *testing.B) {
	frame := pqFrame(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, _, err := RunPrecompiledContract(pqVerify{}, frame, PQVerifyGas)
		if err != nil || out[31] != 1 {
			b.Fatal("verification failed")
		}
	}
}
