package state

import (
	"errors"
	"fmt"
	"strings"

	"github.com/33cn/chain33/account"
	"github.com/33cn/chain33/common/log/log15"
	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/evm/executor/vm/common"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

const (
	// rgbxTokenKeyPrefix maps a registered wrapper contract address to its
	// cross-chain account symbol. Keys live in the EVM executor's mavl namespace,
	// so ordinary EVM transactions are allowed to write them and the snapshot /
	// checkKV machinery treats them like any other EVM state key.
	rgbxTokenKeyPrefix = "mavl-evm-rgbx-token-"
	// rgbxSymbolKeyPrefix maps a normalized cross-chain account symbol to the one
	// wrapper contract that owns it (1:1 write-once binding; first registration
	// at/after the fork claims the symbol, later registrations fail).
	rgbxSymbolKeyPrefix = "mavl-evm-rgbx-symbol-"
)

func rgbxTokenKey(contract string) []byte {
	return []byte(rgbxTokenKeyPrefix + contract)
}

func rgbxSymbolKey(symbol string) []byte {
	return []byte(rgbxSymbolKeyPrefix + symbol)
}

// RgbxTokenSymbol returns the cross-chain account symbol bound to a registered
// wrapper contract. types.ErrNotFound means the contract is not registered.
func (mdb *MemoryStateDB) RgbxTokenSymbol(contract string) (string, error) {
	value, err := mdb.StateDB.Get(rgbxTokenKey(contract))
	if err != nil {
		return "", err
	}
	return string(value), nil
}

// RgbxWrapperOf returns the wrapper contract bound to a cross-chain account
// symbol. types.ErrNotFound means the symbol is not registered.
func (mdb *MemoryStateDB) RgbxWrapperOf(symbol string) (string, error) {
	if len(symbol) > rtypes.MaxMappedSymbolLength {
		return "", types.ErrNotFound
	}
	normalized := rtypes.FormatSymbol(strings.TrimSpace(symbol))
	if normalized == "" || len(normalized) > rtypes.MaxMappedSymbolLength || !rtypes.IsValidSymbolCharset(normalized) {
		return "", types.ErrNotFound
	}
	value, err := mdb.StateDB.Get(rgbxSymbolKey(normalized))
	if err != nil {
		return "", err
	}
	if len(value) == 0 {
		return "", types.ErrNotFound
	}
	return string(value), nil
}

// RgbxRegisterToken writes the wrapper contract -> cross-chain account symbol
// binding. The caller (the precompile) has already verified that the contract
// was created from the official RgbxToken template creation code. The binding
// is 1:1 and write-once: a
// contract cannot be rebound to another symbol and a symbol cannot be claimed by
// a second contract. Both keys are recorded as a revertible change so an EVM
// revert or failed transaction rolls them back together with the wrapper.
func (mdb *MemoryStateDB) RgbxRegisterToken(contract, symbol string) (bool, error) {
	if contract == "" {
		return false, errors.New("rgbx register: empty contract address")
	}
	// Bound the symbol before TrimSpace/ToUpper or the asset suffix scan so a
	// huge string cannot turn a fixed-gas register call into unbounded work.
	if len(symbol) == 0 || len(symbol) > rtypes.MaxMappedSymbolLength {
		return false, fmt.Errorf("rgbx register: invalid symbol length %d", len(symbol))
	}
	if !mdb.isForkActive(evmtypes.ForkEVMTransferRevert) {
		return false, fmt.Errorf("rgbx register: %s is not active", evmtypes.ForkEVMTransferRevert)
	}
	if !mdb.isForkActive(evmtypes.ForkEVMCompat) {
		return false, fmt.Errorf("rgbx register: %s is not active", evmtypes.ForkEVMCompat)
	}
	normalized := rtypes.FormatSymbol(strings.TrimSpace(symbol))
	if normalized == "" || len(normalized) > rtypes.MaxMappedSymbolLength || !rtypes.IsValidSymbolCharset(normalized) {
		return false, fmt.Errorf("rgbx register: invalid symbol %q", symbol)
	}
	// The wrapper binds symbol() to the constructor argument verbatim, so only an
	// already-canonical symbol (no lowercase/whitespace variants) may register.
	if symbol != normalized {
		return false, fmt.Errorf("rgbx register: symbol %q must be canonical %q", symbol, normalized)
	}
	if _, err := rtypes.ResolveMappedAsset(mdb.StateDB, normalized); err != nil {
		return false, err
	}

	if existing, err := mdb.StateDB.Get(rgbxTokenKey(contract)); err == nil {
		if string(existing) == normalized {
			return true, nil
		}
		return false, fmt.Errorf("rgbx register: contract %s already bound to %s", contract, existing)
	} else if !errors.Is(err, types.ErrNotFound) {
		return false, err
	}
	if owner, err := mdb.StateDB.Get(rgbxSymbolKey(normalized)); err == nil {
		return false, fmt.Errorf("rgbx register: symbol %s already bound to %s", normalized, owner)
	} else if !errors.Is(err, types.ErrNotFound) {
		return false, err
	}

	contractKey := rgbxTokenKey(contract)
	symbolKey := rgbxSymbolKey(normalized)
	// The two registry writes must be recorded as one revertible change. Without
	// an active snapshot there is nowhere to record it, so fail closed before
	// mutating state instead of leaving untracked bindings behind.
	if mdb.currentVer == nil {
		return false, errors.New("rgbx register: state change tracking is unavailable")
	}
	preState, err := mdb.capturePreState([][]byte{contractKey, symbolKey})
	if err != nil {
		return false, err
	}
	kvs := []*types.KeyValue{
		{Key: contractKey, Value: []byte(normalized)},
		{Key: symbolKey, Value: []byte(contract)},
	}
	for i, kv := range kvs {
		if err := mdb.StateDB.Set(kv.GetKey(), kv.GetValue()); err != nil {
			// Roll back the keys written before the failure so no orphaned
			// half-binding is left in state.
			var rollbackErr error
			for j := i - 1; j >= 0; j-- {
				pre := preState[j]
				var original []byte
				if pre.existed {
					original = pre.value
				}
				if rerr := mdb.revertAccountKey(pre.key, original); rerr != nil {
					log15.Error("rgbx register rollback failed", "key", string(pre.key), "err", rerr)
					if rollbackErr == nil {
						rollbackErr = rerr
					}
				}
			}
			if rollbackErr != nil {
				return false, fmt.Errorf("rgbx register write %x: %w (rollback failed: %v)", kv.GetKey(), err, rollbackErr)
			}
			return false, fmt.Errorf("rgbx register write %x: %w", kv.GetKey(), err)
		}
	}
	mdb.addChange(kvChange{preState: preState, data: kvs})
	return true, nil
}

// RgbxBalance returns the rgbx account balance of an EVM address for the
// mapped cross-chain account symbol.
func (mdb *MemoryStateDB) RgbxBalance(accountAddr common.Address, symbol string) (int64, error) {
	if _, err := rtypes.ResolveMappedAsset(mdb.StateDB, symbol); err != nil {
		return 0, err
	}
	accDB, err := mdb.rgbxAccountDB(symbol)
	if err != nil {
		return 0, err
	}
	return accDB.LoadAccount(accountAddr.String()).GetBalance(), nil
}

// RgbxDecimals returns the cross-chain asset precision from CrossChainInfo.
// PrecisionUnknown (and anything above MaxPrecision) is rejected.
func (mdb *MemoryStateDB) RgbxDecimals(symbol string) (uint32, error) {
	info, err := rtypes.ResolveMappedAsset(mdb.StateDB, symbol)
	if err != nil {
		return 0, err
	}
	return info.GetPrecision(), nil
}

// RgbxTotalSupply returns the bridge's outstanding supply for the mapped symbol:
// OperationSupply.Minted - OperationSupply.Burned.
func (mdb *MemoryStateDB) RgbxTotalSupply(symbol string) (int64, error) {
	if _, err := rtypes.ResolveMappedAsset(mdb.StateDB, symbol); err != nil {
		return 0, err
	}
	value, err := mdb.StateDB.Get(rtypes.FormatOperationSupplyKey(symbol))
	if errors.Is(err, types.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	supply := &rtypes.OperationSupply{}
	if err := types.Decode(value, supply); err != nil {
		return 0, err
	}
	if supply.GetBurned() > supply.GetMinted() {
		return 0, fmt.Errorf("rgbx supply underflow for %s: minted=%d burned=%d",
			symbol, supply.GetMinted(), supply.GetBurned())
	}
	return supply.GetMinted() - supply.GetBurned(), nil
}

// RgbxTransfer moves a mapped cross-chain asset between two EVM addresses by
// writing the rgbx account DB. It follows the token precompile state path:
// capture the raw account keys before writing, perform account.DB.Transfer and
// record the receipt KV + pre-state as a revertible transferChange.
func (mdb *MemoryStateDB) RgbxTransfer(from, to common.Address, symbol string, amount int64) (bool, error) {
	if amount < 0 {
		return false, fmt.Errorf("rgbx transfer amount must not be negative: %d", amount)
	}
	if !mdb.isForkActive(evmtypes.ForkEVMTransferRevert) {
		return false, fmt.Errorf("rgbx transfer: %s is not active", evmtypes.ForkEVMTransferRevert)
	}
	if !mdb.isForkActive(evmtypes.ForkEVMCompat) {
		return false, fmt.Errorf("rgbx transfer: %s is not active", evmtypes.ForkEVMCompat)
	}
	if mdb.isBlockedAccount(from.String(), to.String()) {
		return false, fmt.Errorf("%w: rgbx transfer %s -> %s", types.ErrBlockedAccount, from.String(), to.String())
	}
	if _, err := rtypes.ResolveMappedAsset(mdb.StateDB, symbol); err != nil {
		return false, err
	}
	// Standard ERC20 no-op semantics: zero-value transfers succeed without
	// touching balances (validations above still run).
	if amount == 0 {
		return true, nil
	}
	accDB, err := mdb.rgbxAccountDB(symbol)
	if err != nil {
		return false, err
	}
	// Self transfers are net-zero but, like ERC20, still require sufficient
	// balance; only the balance check runs, no state is written.
	if from == to {
		if accDB.LoadAccount(from.String()).GetBalance() < amount {
			return false, types.ErrNoBalance
		}
		return true, nil
	}
	preState, err := mdb.capturePreState([][]byte{
		accDB.AccountKey(from.String()),
		accDB.AccountKey(to.String()),
	})
	if err != nil {
		return false, err
	}
	receipt, err := accDB.Transfer(from.String(), to.String(), amount)
	if err != nil {
		return false, err
	}
	mdb.addChange(transferChange{
		baseChange: baseChange{},
		amount:     amount,
		data:       receipt.GetKV(),
		logs:       receipt.GetLogs(),
		preState:   preState,
	})
	return true, nil
}

func (mdb *MemoryStateDB) rgbxAccountDB(symbol string) (*account.DB, error) {
	return account.NewAccountDB(mdb.GetConfig(), rtypes.RgbxX, rtypes.FormatSymbol(symbol), mdb.StateDB)
}
