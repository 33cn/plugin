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
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// NewRgbxPrecompile creates the stateful precompile for cross-chain rgbx assets.
// Registration is permissionless: any deployer of the exact official RgbxToken
// creation code may register a valid mapped symbol.
func NewRgbxPrecompile() StatefulPrecompiledContract {
	p := &rgbxPrecompile{}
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
// A deployment's initcode is the compiled RgbxToken creation bytecode followed
// by ABI-encoded constructor arguments. The template prefix is identified by
// its length and SHA-256 (not by keeping the full bytecode in the consensus
// binary); the precompile hashes only the first creationCodePrefixLen bytes of
// initcode and compares.
//
// Template versions are append-only: a RgbxToken template update must be gated
// behind a new fork and keep the old entries here so already-deployed wrappers
// remain callable.
type rgbxWrapperTemplate struct {
	creationCodePrefixLen int
	// creationCodePrefixHash is SHA-256 of the compiled creation bytecode
	// (plugin/dapp/evm/contracts/rgbx/RgbxToken.bin; solc 0.8.39, optimizer
	// runs=200, evmVersion=berlin). TestRgbxTokenArtifactMatchesTemplateHash ties
	// this constant to the artifact file.
	creationCodePrefixHash common.Hash
}

var rgbxWrapperTemplates = []rgbxWrapperTemplate{
	{
		creationCodePrefixLen:  4758,
		creationCodePrefixHash: common.BytesToHash(common.FromHex("7473c2d60050f5e3187b20a76a5dac829a10c7839d3d760e087ad41b43fedb81")),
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
	abi evmAbi.ABI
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

// checkCreationTemplate verifies that the caller is a contract under
// construction whose initcode is the official RgbxToken creation code (with
// optional ABI-encoded constructor arguments appended). Registration is
// permissionless: any deployer of the exact official template may register a
// valid symbol. The official code is immutable and has no privileged functions,
// so the first registration of a valid symbol is safe (same code semantics; the
// wrapper address is discoverable via the RgbxWrapper query). Registration is
// first-come at/after ForkEVMRgbxMapping activation; it cannot happen before the
// fork (the precompile returns empty success and the wrapper constructor
// reverts) and there is no admin reservation. Frontends must resolve the
// canonical wrapper via RgbxWrapper(symbol) and use official asset metadata for
// display rather than trusting wrapper name(). During Create
// the runtime code is only stored after the constructor returns, so the creation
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
		if len(contract.Code) >= tpl.creationCodePrefixLen &&
			common.ToHash(contract.Code[:tpl.creationCodePrefixLen]) == tpl.creationCodePrefixHash {
			return nil
		}
	}
	return fmt.Errorf("rgbx precompile: caller %s creation code is not the official RgbxToken template", addr)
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
// state so replaying old blocks cannot diverge. Once ForkEVMRgbxMapping is
// active, ForkEVMCompat must also be active; otherwise every method fails closed
// with an error so the feature cannot run on the pre-compat CREATE semantics.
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
	height := evm.StateDB.GetBlockHeight()
	if cfg == nil || !cfg.IsDappFork(height, evmtypes.ExecutorName, evmtypes.ForkEVMRgbxMapping) {
		return nil, suppliedGas, nil
	}
	if !cfg.IsDappFork(height, evmtypes.ExecutorName, evmtypes.ForkEVMCompat) {
		err = fmt.Errorf("rgbx precompile: %s is not active", evmtypes.ForkEVMCompat)
		return []byte(err.Error()), suppliedGas, err
	}
	if len(input) < 4 {
		return nil, suppliedGas, errors.New("rgbx precompile: input too short")
	}
	action := input[:4]

	if bytes.Equal(action, r.methodID("register")) {
		if err = r.rejectReadOnly(evm, "register"); err != nil {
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
		if len(symbol) == 0 || len(symbol) > rtypes.MaxMappedSymbolLength {
			err = fmt.Errorf("rgbx precompile: invalid register symbol length %d", len(symbol))
			log.Error("rgbx precompile register", "caller", caller.Address().String(), "symbolLen", len(symbol), "err", err)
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

	// Every non-register path requires the caller to be a registered RgbxToken
	// wrapper: registration can only be completed through the official template
	// creation-code check.
	symbol, err := r.registeredSymbol(evm, caller)
	if err != nil {
		return []byte(err.Error()), suppliedGas, err
	}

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
		// calldata `from` is trusted only because registered wrappers are deployed from the
		// audited official template, which passes from = msg.sender for transfer and enforces
		// allowance for transferFrom. ForkEVMRgbxMapping is disabled by default; audit the
		// official template before enabling.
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
