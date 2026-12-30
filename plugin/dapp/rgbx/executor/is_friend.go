package executor

import (
	"bytes"

	"github.com/33cn/chain33/types"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// IsFriend permits EVM transactions to write rgbx cross-chain asset account
// keys (mavl-rgbx-<SYMBOL>-<address>) when the rgbx EVM mapping fork is active.
//
// The write is restricted to:
//   - the EVM executor (including user.evm.* contracts), never arbitrary execers;
//   - the rgbx account key shape of a registered mapped asset (CrossChainInfo
//     with usable precision); internal bookkeeping prefixes such as opsupply-,
//     crosschain-info- and exec- accounts are rejected.
//
// Gates: ForkEVMRgbxMapping is the opt-in fork; ForkEVMTransferRevert must be
// active so value transfers and snapshots roll back correctly, and
// ForkEVMCompat must be active (hard prerequisite for the rgbx EVM mapping);
// all three are required.
// The precompile itself only performs transfers for registered wrapper contracts,
// and each write is captured by the EVM state change/revert path.
//
// Invariant: the only writer of these rgbx account keys is the RGBX precompile
// (vm/runtime/rgbx.go) through RgbxTransfer. IsFriend cannot inspect the EVM
// call stack, so it deliberately checks only the tx execer namespace and the
// key shape; any new EVM-side write path to rgbx state must go through that
// precompile or be rejected here (regression matrix: is_friend_test.go).
func (r *rgbx) IsFriend(myexec, writekey []byte, othertx *types.Transaction) bool {
	if othertx == nil {
		return false
	}
	cfg := r.GetAPI().GetConfig()
	if cfg == nil {
		return false
	}
	if !cfg.IsDappFork(r.GetHeight(), evmtypes.ExecutorName, evmtypes.ForkEVMRgbxMapping) ||
		!cfg.IsDappFork(r.GetHeight(), evmtypes.ExecutorName, evmtypes.ForkEVMTransferRevert) ||
		!cfg.IsDappFork(r.GetHeight(), evmtypes.ExecutorName, evmtypes.ForkEVMCompat) {
		return false
	}
	exec := cfg.GetParaExec(othertx.Execer)
	if !bytes.Equal(exec, []byte(cfg.ExecName(evmtypes.ExecutorName))) &&
		!bytes.Equal(exec, evmtypes.ExecerEvm) &&
		!bytes.HasPrefix(exec, evmtypes.UserPrefix) {
		return false
	}
	symbol, ok := rtypes.RgbxAccountSymbolFromKey(writekey)
	if !ok {
		return false
	}
	if _, err := rtypes.ResolveMappedAsset(r.GetStateDB(), symbol); err != nil {
		return false
	}
	return true
}
