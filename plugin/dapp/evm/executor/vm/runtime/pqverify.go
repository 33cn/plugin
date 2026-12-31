package runtime

import (
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/common"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
)

const (
	// PQVerifyPrecompileAddr follows the Chain33-specific 0x200001..03 precompiles.
	PQVerifyPrecompileAddr = "0x0000000000000000000000000000000000200004"
	// PQVerifyGas is charged before verification, including for malformed inputs.
	PQVerifyGas uint64 = 100_000
)

var pqVerifyAddress = common.HexToAddress(PQVerifyPrecompileAddr)

type pqVerify struct{}

func (pqVerify) RequiredGas([]byte) uint64 { return PQVerifyGas }

func (pqVerify) Run(input []byte) ([]byte, error) {
	// ABI bool. The core checks the exact frame length and takes the digest as-is.
	out := make([]byte, 32)
	if leansphincs.VerifyPrecompile(input) {
		out[31] = 1
	}
	return out, nil
}

// IsPQVerify reserves the address only at the executing block's activation height.
// In particular, do not add it to the global Berlin or custom precompile maps.
func (evm *EVM) IsPQVerify(addr common.Address) bool {
	if addr.ToHash160() != pqVerifyAddress || evm.cfg == nil || evm.StateDB == nil {
		return false
	}
	height := evm.StateDB.GetBlockHeight()
	fork := evm.cfg.GetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMPQVerify)
	if fork < 0 || fork == types.MaxHeight || height < fork {
		return false
	}
	// Core forces all dapp forks to zero on local and legacy para chains
	// without [fork.system]. That implicit zero is not an opt-in.
	if fork == 0 {
		m := evm.cfg.GetModuleConfig()
		if m == nil || ((m.Fork == nil || m.Fork.System == nil) &&
			(evm.cfg.IsLocal() || (evm.cfg.IsPara() && !m.EnableParaFork))) {
			return false
		}
	}
	return true
}
