package executor

import (
	"bytes"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/address/btc"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1eth"
	ctypes "github.com/33cn/chain33/types"
	vcomm "github.com/33cn/plugin/plugin/dapp/evm/executor/vm/common"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/runtime"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	"github.com/stretchr/testify/require"
)

func TestPQCallerIsolated(t *testing.T) {
	restoreBtcAddressDriver(t)
	cfg := newTestConfig(t)
	cfg.SetFork(ctypes.ForkQuantumV1, 100)
	priv, err := (leansphincs.Driver{}).PrivKeyFromBytes(bytes.Repeat([]byte{42}, leansphincs.SeedSize))
	require.NoError(t, err)
	signID := ctypes.EncodeSignID(ctypes.PQCryptoID, ctypes.PQAddressID)
	execAddr := address.ExecAddress(cfg.ExecName(evmtypes.ExecutorName))
	to := testAddrs[roleLegitUser]
	for name, tx := range map[string]*ctypes.Transaction{
		"deploy":   makeDeployCodeTx(cfg, roleDeployer, wrapInit([]byte{0})),
		"call":     makeCallTx(cfg, roleDeployer, to, []byte{1}, 0),
		"transfer": makeCallTx(cfg, roleDeployer, execAddr, vcomm.StringToAddress(to).Bytes(), 10),
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, tx.SignTx(signID, priv))
			require.True(t, tx.CheckSign(-1)) // no global address/crypto enable-height changes
			from := tx.From()
			require.NoError(t, address.MustLoadDriver(ctypes.PQAddressID).ValidateAddr(from))
			for _, h := range []int64{99, 100, 101} {
				exec := newTestExecutor(t, cfg, h)
				require.ErrorIs(t, exec.CheckTx(tx, -1), evmtypes.ErrUnsupportedPQCaller)
				require.ErrorIs(t, exec.CheckTx(tx, 0), evmtypes.ErrUnsupportedPQCaller)
				receipt, err := exec.Exec(tx, 0)
				require.ErrorIs(t, err, evmtypes.ErrUnsupportedPQCaller)
				require.Nil(t, receipt)
				local, err := exec.ExecLocal(tx, &ctypes.ReceiptData{Ty: ctypes.ExecPack}, 0)
				require.NoError(t, err)
				require.Empty(t, local.GetKV())
			}
			exec := newTestExecutor(t, cfg, 100)
			_, err := exec.Query_Query(&evmtypes.EvmQueryReq{Caller: from, Address: to})
			require.ErrorIs(t, err, evmtypes.ErrUnsupportedPQCaller)
			_, err = exec.Query_GetNonce(&evmtypes.EvmGetNonceReq{Address: from})
			require.ErrorIs(t, err, evmtypes.ErrUnsupportedPQCaller)
			unsigned := tx.Clone()
			unsigned.Signature = nil
			for _, binary := range []bool{false, true} {
				local := ctypes.NewChain33Config(ctypes.GetDefaultCfgstring())
				local.S("config.exec.sub.evm.disableQuickGas", binary)
				require.Equal(t, binary, ctypes.ConfSub(local, evmtypes.ExecutorName).IsEnable("disableQuickGas"))
				exec := newTestExecutor(t, local, 100)
				for _, req := range []*evmtypes.EstimateEVMGasReq{
					{Tx: hex.EncodeToString(ctypes.Encode(tx))},
					{Tx: hex.EncodeToString(ctypes.Encode(tx)), From: to},
					{Tx: hex.EncodeToString(ctypes.Encode(unsigned)), From: from},
				} {
					_, err = exec.Query_EstimateGas(req)
					require.ErrorIs(t, err, evmtypes.ErrUnsupportedPQCaller)
				}
			}
		})
	}
	cfg.SetTitleOnlyForTest("user.p.test.")
	require.True(t, cfg.IsPara())
	exec := newTestExecutor(t, cfg, 99)
	tx := makeCallTx(cfg, roleDeployer, to, nil, 0)
	require.NoError(t, tx.SignTx(signID, priv))
	require.True(t, tx.CheckSign(-1))
	require.ErrorIs(t, exec.CheckTx(tx, 0), evmtypes.ErrUnsupportedPQCaller)
	_, err = exec.Exec(tx, 0)
	require.ErrorIs(t, err, evmtypes.ErrUnsupportedPQCaller)
}

func TestPQCallerInvalidAddress(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.SetFork(ctypes.ForkQuantumV1, 100)
	tx := makeCallTx(cfg, roleDeployer, testAddrs[roleLegitUser], nil, 0)
	// A multisig address cannot be decoded by the legacy default BTC driver.
	tx.Signature.Ty = ctypes.EncodeSignID(ctypes.SECP256K1, btc.MultiSignAddressID)
	for _, h := range []int64{99, 100, 101} {
		exec := newTestExecutor(t, cfg, h)
		_, err := exec.Query_Query(&evmtypes.EvmQueryReq{Address: tx.To, Caller: "not-an-address"})
		require.ErrorIs(t, err, ctypes.ErrInvalidAddress)
		_, err = exec.Query_EstimateGas(&evmtypes.EstimateEVMGasReq{Tx: hex.EncodeToString(ctypes.Encode(tx)), From: "not-an-address"})
		require.ErrorIs(t, err, ctypes.ErrInvalidAddress)
		require.ErrorIs(t, exec.CheckTx(tx, -1), ctypes.ErrInvalidAddress)
		_, err = exec.Exec(tx, 0)
		if h < 100 {
			require.NoError(t, exec.CheckTx(tx, 0))
			require.ErrorIs(t, err, ctypes.ErrExecPanic) // historical non-PQ receipt only
		} else {
			require.ErrorIs(t, exec.CheckTx(tx, 0), ctypes.ErrInvalidAddress)
			require.ErrorIs(t, err, ctypes.ErrInvalidAddress)
		}
	}
}

func TestPQCallerHistoricalContract(t *testing.T) {
	restoreBtcAddressDriver(t)
	cfg := newTestConfig(t)
	cfg.SetFork(ctypes.ForkQuantumV1, 100)
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMPQVerify, 100)
	exec := newTestExecutor(t, cfg, 98)
	resetEvmExecAddress(cfg)
	contract := deployCode(t, cfg, exec, vcomm.FromHex("3360005260206000f3")) // return CALLER
	for _, id := range []int32{ctypes.SECP256K1, ctypes.EncodeSignID(ctypes.SECP256K1ETH, ctypes.EthAddressID)} {
		tx := makeCallTx(cfg, roleLegitUser, contract, nil, 0)
		key := privKey(roleLegitUser)
		if ctypes.IsEthSignID(id) {
			ethKey, err := (secp256k1eth.Driver{}).PrivKeyFromBytes(key.Bytes())
			require.NoError(t, err)
			key = ethKey
		}
		require.NoError(t, tx.SignTx(id, key))
		require.True(t, tx.CheckSign(-1))
		want := vcomm.LeftPadBytes(vcomm.StringToAddress(tx.From()).Bytes(), 32)
		var before []byte
		for _, h := range []int64{99, 100, 101} {
			exec.SetEnv(h, 0, 0)
			require.NoError(t, exec.CheckTx(tx, -1))
			require.NoError(t, exec.CheckTx(tx, 0))
			receipt, err := exec.Exec(tx, 0)
			require.NoError(t, err)
			require.Equal(t, int32(ctypes.ExecOk), receipt.GetTy())
			require.Equal(t, want, getCallReceipt(receipt.GetLogs()).GetRet())
			if before == nil {
				before = ctypes.Encode(receipt)
			}
			require.Equal(t, before, ctypes.Encode(receipt))
		}
	}
}

func TestPQVerifyExecutorGas(t *testing.T) {
	restoreBtcAddressDriver(t)
	cfg := newTestConfig(t)
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMPQVerify, 100)
	exec := newTestExecutor(t, cfg, 99)
	raw, err := os.ReadFile("vm/runtime/testdata/pqverify.hex")
	require.NoError(t, err)
	input := vcomm.FromHex(strings.TrimSpace(string(raw)))
	tx := makeCallTx(cfg, roleDeployer, runtime.PQVerifyPrecompileAddr, input, 0)
	msg, err := exec.GetMessage(tx, 0, nil)
	require.NoError(t, err)
	base, err := intrinsicGas(msg, false, true)
	require.NoError(t, err)
	want := base + runtime.PQVerifyGas
	tx.Fee = int64(want)
	require.NoError(t, tx.SignTx(ctypes.SECP256K1, privKey(roleDeployer)))
	for _, h := range []int64{99, 100, 101} {
		exec.SetEnv(h, 0, 0)
		r, err := exec.Exec(tx, 0)
		require.NoError(t, err)
		if h == 99 {
			require.Nil(t, r)
			continue
		}
		log := getCallReceipt(r.GetLogs())
		require.Equal(t, want, log.GetUsedGas())
		require.Equal(t, vcomm.LeftPadBytes([]byte{1}, 32), log.GetRet())
		query, err := exec.Query_Query(&evmtypes.EvmQueryReq{Caller: tx.From(), Address: runtime.PQVerifyPrecompileAddr, Input: hex.EncodeToString(input)})
		require.NoError(t, err)
		require.Equal(t, "0x"+hex.EncodeToString(log.GetRet()), query.(*evmtypes.EvmQueryResp).RawData)
		estimate, err := exec.Query_EstimateGas(&evmtypes.EstimateEVMGasReq{Tx: hex.EncodeToString(ctypes.Encode(tx))})
		require.NoError(t, err)
		require.Equal(t, quickEstimateGasValue(want, nil), estimate.(*evmtypes.EstimateEVMGasResp).Gas)
	}
	t.Logf("intrinsic=%d total=%d", base, want)
	tx.Fee--
	require.NoError(t, tx.SignTx(ctypes.SECP256K1, privKey(roleDeployer)))
	_, err = exec.Exec(tx, 0)
	require.ErrorContains(t, err, "out of gas")
}

// An input with value normally takes the transfer-with-note shortcut when
// the destination has no code. From H, PQVERIFY must actually run instead.
func TestPQVerifyWithValue(t *testing.T) {
	restoreBtcAddressDriver(t)
	cfg := newTestConfig(t)
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMPQVerify, 100)
	tx := makeCallTx(cfg, roleLegitUser, runtime.PQVerifyPrecompileAddr, []byte{1}, 1)
	require.NoError(t, tx.SignTx(ctypes.SECP256K1, privKey(roleLegitUser)))
	for _, h := range []int64{99, 100, 101} {
		exec := newTestExecutor(t, cfg, h)
		fundAddr(t, exec, tx.From(), 1000)
		r, err := exec.Exec(tx, 0)
		require.NoError(t, err)
		require.Equal(t, int32(ctypes.ExecOk), r.GetTy())
		call := getCallReceipt(r.GetLogs())
		if h < 100 {
			require.Nil(t, call)
		} else {
			require.Equal(t, make([]byte, 32), call.GetRet())
			require.Equal(t, uint64(21016)+runtime.PQVerifyGas, call.GetUsedGas())
		}
	}
}
