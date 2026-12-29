package runtime

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"strings"

	log "github.com/33cn/chain33/common/log/log15"
	rgbx "github.com/33cn/plugin/plugin/dapp/evm/contracts/rgbx/generated"
	evmAbi "github.com/33cn/plugin/plugin/dapp/evm/executor/abi"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/common"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/model"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
)

// RgbxPrecompileConfig configures the rgbx mapping precompile. It mirrors the
// token precompile's superManager trust anchor: only wrapper contracts whose
// creator is listed here may register themselves.
type RgbxPrecompileConfig struct {
	SuperManager []string `json:"superManager,omitempty"`
}

// NewRgbxPrecompile creates the stateful precompile for cross-chain rgbx assets.
func NewRgbxPrecompile(cfg *RgbxPrecompileConfig) StatefulPrecompiledContract {
	p := &rgbxPrecompile{}
	if cfg != nil {
		p.manage = cfg.SuperManager
	}
	abi, err := evmAbi.JSON(strings.NewReader(rgbx.PreRgbxTokenMetaData.ABI))
	if err != nil {
		panic(err)
	}
	p.abi = abi
	return p
}

// rgbxWrapperTemplate describes one official RgbxToken wrapper build that the
// precompile trusts.
//
// creationCodePrefix is the compiled creation bytecode (RgbxTokenMetaData.Bin);
// a deployment's initcode is this exact prefix followed by ABI-encoded
// constructor arguments. runtimeCodeHash is the chain33 code hash of the
// deployed runtime bytecode, i.e. SHA-256 (common.ToHash / ContractAccount.SetCode),
// NOT the Ethereum keccak256 code hash.
//
// Template versions are append-only: a RgbxToken template update must be gated
// behind a new fork and keep the old entries here (especially the old runtime
// hashes) so already-deployed wrappers remain callable. A new template's
// runtime hash is derived from the runtime bytecode embedded in the compiled
// artifact, never from the creation code.
type rgbxWrapperTemplate struct {
	creationCodePrefix []byte
	runtimeCodeHash    common.Hash
}

var rgbxWrapperTemplates = []rgbxWrapperTemplate{
	{
		creationCodePrefix: common.FromHex(rgbx.RgbxTokenMetaData.Bin),
		// SHA-256 of the 3362-byte runtime bytecode in RgbxTokenMetaData.Bin
		// (solc 0.8.39, optimizer enabled, runs=200, evmVersion=berlin; verified by TestRgbxWrapperContractDeployAndCall
		// which deploys RgbxTokenMetaData.Bin and compares the on-chain code hash).
		runtimeCodeHash: common.BytesToHash(common.FromHex("346f97ad59a86c15eeacb9e5ebec512a92f8970ced939124481747fd0632793a")),
	},
}

// Fixed gas schedule for the rgbx mapping precompile. Gas depends only on the
// 4-byte method selector; it is never computed from balances or transfer amounts.
const (
	rgbxGasRead     uint64 = 3000
	rgbxGasRegister uint64 = 50000
	rgbxGasTransfer uint64 = 30000
	rgbxGasFallback uint64 = 3000
)

type rgbxPrecompile struct {
	abi    evmAbi.ABI
	manage []string
}

func (r *rgbxPrecompile) RequiredGas(input []byte) uint64 {
	if len(input) < 4 {
		return rgbxGasFallback
	}
	action := input[:4]
	switch {
	case bytes.Equal(action, r.methodID("balanceOf")),
		bytes.Equal(action, r.methodID("decimals")),
		bytes.Equal(action, r.methodID("totalSupply")):
		return rgbxGasRead
	case bytes.Equal(action, r.methodID("register")):
		return rgbxGasRegister
	case bytes.Equal(action, r.methodID("transfer")):
		return rgbxGasTransfer
	}
	return rgbxGasFallback
}

func (r *rgbxPrecompile) methodID(name string) []byte {
	return r.abi.Methods[name].ID
}

func (r *rgbxPrecompile) encode(name string, v interface{}) ([]byte, error) {
	return r.abi.Methods[name].Outputs.Pack(v)
}

// checkCreator is the same contract-creator trust check used by the token
// precompile: the wrapper contract must have been deployed by a configured
// superManager address.
func (r *rgbxPrecompile) creatorOf(evm *EVM, caller ContractRef) string {
	if evm == nil || evm.StateDB == nil || caller == nil {
		return ""
	}
	account := evm.StateDB.GetAccount(caller.Address().String())
	if account == nil {
		return ""
	}
	return account.GetCreator()
}

func (r *rgbxPrecompile) checkCreator(evm *EVM, caller ContractRef) bool {
	creator := r.creatorOf(evm, caller)
	if creator == "" {
		return false
	}
	for _, manager := range r.manage {
		if manager != "" && strings.EqualFold(creator, manager) {
			return true
		}
	}
	return false
}

// checkCreationTemplate verifies that the caller is a contract under
// construction whose initcode is the official RgbxToken creation code (with
// optional ABI-encoded constructor arguments appended). During Create the
// runtime code is only stored after the constructor returns, so the creation
// code must be read from the active *Contract frame and the on-chain code must
// still be empty: a deployed contract cannot bypass this by prefixing its
// runtime bytecode with the template.
func (r *rgbxPrecompile) checkCreationTemplate(evm *EVM, caller ContractRef) error {
	if caller == nil {
		return errors.New("rgbx precompile: missing caller")
	}
	addr := caller.Address().String()
	if len(evm.StateDB.GetCode(addr)) != 0 {
		return fmt.Errorf("rgbx precompile: caller %s is not in contract creation", addr)
	}
	contract, ok := caller.(*Contract)
	if !ok || len(contract.Code) == 0 {
		return fmt.Errorf("rgbx precompile: caller %s has no creation code", addr)
	}
	for _, tpl := range rgbxWrapperTemplates {
		if bytes.HasPrefix(contract.Code, tpl.creationCodePrefix) {
			return nil
		}
	}
	return fmt.Errorf("rgbx precompile: caller %s creation code is not the official RgbxToken template", addr)
}

// checkRuntimeCode verifies the caller's deployed runtime bytecode against the
// allowed official RgbxToken template hashes. Empty code (including a contract
// still inside its constructor) fails closed, so a wrapper cannot register and
// then transfer before its runtime code is committed.
func (r *rgbxPrecompile) checkRuntimeCode(evm *EVM, caller ContractRef) error {
	if caller == nil {
		return errors.New("rgbx precompile: missing caller")
	}
	addr := caller.Address().String()
	code := evm.StateDB.GetCode(addr)
	if len(code) == 0 {
		return fmt.Errorf("rgbx precompile: caller %s has no runtime code", addr)
	}
	hash := common.ToHash(code)
	for _, tpl := range rgbxWrapperTemplates {
		if hash == tpl.runtimeCodeHash {
			return nil
		}
	}
	return fmt.Errorf("rgbx precompile: caller %s runtime code is not the official RgbxToken template", addr)
}

func (r *rgbxPrecompile) registeredSymbol(evm *EVM, caller ContractRef) (string, error) {
	symbol, err := evm.StateDB.RgbxTokenSymbol(caller.Address().String())
	if err != nil {
		return "", fmt.Errorf("rgbx precompile: caller %s is not a registered wrapper: %w", caller.Address().String(), err)
	}
	if symbol == "" {
		return "", fmt.Errorf("rgbx precompile: caller %s is not a registered wrapper", caller.Address().String())
	}
	return symbol, nil
}

// Run implements the rgbx mapping precompile.
//
// Fork gate: before ForkEVMRgbxMapping the contract behaves like a call to an
// empty address (empty success, all gas returned), matching the historical
// state so replaying old blocks cannot diverge.
// rejectReadOnly refuses state writes while the surrounding EVM execution is in a
// read-only / STATICCALL context (opcodes are guarded by the interpreter, but a precompile
// bypasses the opcode write check and must enforce it itself).
func (r *rgbxPrecompile) rejectReadOnly(evm *EVM, method string) error {
	if evm != nil && evm.Interpreter != nil && evm.Interpreter.readOnly {
		return fmt.Errorf("rgbx precompile: %s is not allowed in a read-only call: %w", method, model.ErrWriteProtection)
	}
	return nil
}

func (r *rgbxPrecompile) Run(evm *EVM, caller ContractRef, input []byte, suppliedGas uint64) (ret []byte, remainingGas uint64, err error) {
	if evm == nil || evm.StateDB == nil {
		return nil, suppliedGas, errors.New("rgbx precompile: missing state")
	}
	cfg := evm.StateDB.GetConfig()
	if cfg == nil || !cfg.IsDappFork(evm.StateDB.GetBlockHeight(), evmtypes.ExecutorName, evmtypes.ForkEVMRgbxMapping) {
		return nil, suppliedGas, nil
	}
	if len(input) < 4 {
		return nil, suppliedGas, errors.New("rgbx precompile: input too short")
	}
	action := input[:4]

	if bytes.Equal(action, r.methodID("register")) {
		if err = r.rejectReadOnly(evm, "register"); err != nil {
			return []byte(err.Error()), suppliedGas, err
		}
		if !r.checkCreator(evm, caller) {
			err = fmt.Errorf("rgbx precompile: contract creator %s not authorized", r.creatorOf(evm, caller))
			log.Error("rgbx precompile register", "caller", caller.Address().String(), "err", err)
			return []byte(err.Error()), suppliedGas, err
		}
		if err = r.checkCreationTemplate(evm, caller); err != nil {
			log.Error("rgbx precompile register", "caller", caller.Address().String(), "err", err)
			return []byte(err.Error()), suppliedGas, err
		}
		values, unpackErr := r.abi.Methods["register"].Inputs.UnpackValues(input[4:])
		if unpackErr != nil || len(values) != 1 {
			err = fmt.Errorf("rgbx precompile: invalid register args: %v", unpackErr)
			log.Error("rgbx precompile register", "caller", caller.Address().String(), "err", err)
			return []byte(err.Error()), suppliedGas, err
		}
		symbol, ok := values[0].(string)
		if !ok {
			err = errors.New("rgbx precompile: invalid register symbol")
			return []byte(err.Error()), suppliedGas, err
		}
		ok, err = evm.StateDB.RgbxRegisterToken(caller.Address().String(), symbol)
		if err != nil {
			log.Error("rgbx precompile register", "caller", caller.Address().String(), "symbol", symbol, "err", err)
			return []byte(err.Error()), suppliedGas, err
		}
		ret, err = r.encode("register", ok)
		return ret, suppliedGas, err
	}

	// Every non-register path requires the caller to be an official deployed
	// RgbxToken wrapper; fail closed on missing or mismatched runtime code.
	if err = r.checkRuntimeCode(evm, caller); err != nil {
		log.Error("rgbx precompile call", "caller", caller.Address().String(), "err", err)
		return []byte(err.Error()), suppliedGas, err
	}
	symbol, err := r.registeredSymbol(evm, caller)
	if err != nil {
		return []byte(err.Error()), suppliedGas, err
	}
	height := evm.StateDB.GetBlockHeight()

	switch {
	case bytes.Equal(action, r.methodID("balanceOf")):
		if len(input) < 36 {
			err = errors.New("rgbx precompile: balanceOf input too short")
			return []byte(err.Error()), suppliedGas, err
		}
		account := common.BytesToAddress(input[4:36])
		balance, balanceErr := evm.StateDB.RgbxBalance(account, symbol)
		if balanceErr != nil {
			err = balanceErr
			return []byte(err.Error()), suppliedGas, err
		}
		ret, err = r.encode("balanceOf", big.NewInt(balance))
		return ret, suppliedGas, err

	case bytes.Equal(action, r.methodID("decimals")):
		precision, decErr := evm.StateDB.RgbxDecimals(symbol)
		if decErr != nil {
			err = decErr
			return []byte(err.Error()), suppliedGas, err
		}
		ret, err = r.encode("decimals", uint8(precision))
		return ret, suppliedGas, err

	case bytes.Equal(action, r.methodID("totalSupply")):
		total, supplyErr := evm.StateDB.RgbxTotalSupply(symbol)
		if supplyErr != nil {
			err = supplyErr
			return []byte(err.Error()), suppliedGas, err
		}
		ret, err = r.encode("totalSupply", big.NewInt(total))
		return ret, suppliedGas, err

	case bytes.Equal(action, r.methodID("transfer")):
		if len(input) < 100 {
			err = errors.New("rgbx precompile: transfer input too short")
			return []byte(err.Error()), suppliedGas, err
		}
		if !cfg.IsDappFork(height, evmtypes.ExecutorName, evmtypes.ForkEVMTransferRevert) {
			err = fmt.Errorf("rgbx precompile: %s is not active", evmtypes.ForkEVMTransferRevert)
			return []byte(err.Error()), suppliedGas, err
		}
		// Trust boundary: the precompile only sees this call's immediate caller (the registered
		// wrapper contract); the wrapper's own EVM caller (msg.sender) is not observable here.
		// calldata `from` is trusted only because registered wrappers are superManager-deployed
		// and audited to pass from = msg.sender for transfer and to enforce allowance for
		// transferFrom. ForkEVMRgbxMapping is disabled by default; audit wrappers before enabling.
		from := common.BytesToAddress(input[4:36])
		to := common.BytesToAddress(input[36:68])
		if from.Big().Sign() == 0 || to.Big().Sign() == 0 {
			err = errors.New("rgbx precompile: transfer address must not be zero")
			return []byte(err.Error()), suppliedGas, err
		}
		amountBig := new(big.Int).SetBytes(input[68:100])
		if !amountBig.IsInt64() {
			err = fmt.Errorf("rgbx precompile: transfer amount exceeds int64 range: %s", amountBig.String())
			return []byte(err.Error()), suppliedGas, err
		}
		amount := amountBig.Int64()
		if amount < 0 {
			err = fmt.Errorf("rgbx precompile: transfer amount must not be negative: %d", amount)
			return []byte(err.Error()), suppliedGas, err
		}
		if err = r.rejectReadOnly(evm, "transfer"); err != nil {
			return []byte(err.Error()), suppliedGas, err
		}
		ok, transferErr := evm.StateDB.RgbxTransfer(from, to, symbol, amount)
		if transferErr != nil {
			err = transferErr
			return []byte(err.Error()), suppliedGas, err
		}
		ret, err = r.encode("transfer", ok)
		return ret, suppliedGas, err
	}

	err = fmt.Errorf("rgbx precompile: unsupported method %x", action)
	return []byte(err.Error()), suppliedGas, err
}
