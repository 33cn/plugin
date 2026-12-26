// Code generated - DO NOT EDIT.
// This file is a generated binding and any manual changes will be lost.

package rgbx

import (
	"errors"
	"math/big"
	"strings"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
)

// Reference imports to suppress errors if they are not otherwise used.
var (
	_ = errors.New
	_ = big.NewInt
	_ = strings.NewReader
	_ = ethereum.NotFound
	_ = bind.Bind
	_ = common.Big1
	_ = types.BloomLookup
	_ = event.NewSubscription
	_ = abi.ConvertType
)

// PreRgbxTokenMetaData contains all meta data concerning the PreRgbxToken contract.
var PreRgbxTokenMetaData = &bind.MetaData{
	ABI: "[{\"inputs\":[{\"internalType\":\"string\",\"name\":\"symbol\",\"type\":\"string\"}],\"name\":\"register\",\"outputs\":[{\"internalType\":\"bool\",\"name\":\"\",\"type\":\"bool\"}],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"account\",\"type\":\"address\"}],\"name\":\"balanceOf\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"decimals\",\"outputs\":[{\"internalType\":\"uint8\",\"name\":\"\",\"type\":\"uint8\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"totalSupply\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"sender\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"recipient\",\"type\":\"address\"},{\"internalType\":\"uint256\",\"name\":\"amount\",\"type\":\"uint256\"}],\"name\":\"transfer\",\"outputs\":[{\"internalType\":\"bool\",\"name\":\"\",\"type\":\"bool\"}],\"stateMutability\":\"nonpayable\",\"type\":\"function\"}]",
}

// PreRgbxTokenABI is the input ABI used to generate the binding from.
// Deprecated: Use PreRgbxTokenMetaData.ABI instead.
var PreRgbxTokenABI = PreRgbxTokenMetaData.ABI

// PreRgbxToken is an auto generated Go binding around an Ethereum contract.
type PreRgbxToken struct {
	PreRgbxTokenCaller     // Read-only binding to the contract
	PreRgbxTokenTransactor // Write-only binding to the contract
	PreRgbxTokenFilterer   // Log filterer for contract events
}

// PreRgbxTokenCaller is an auto generated read-only Go binding around an Ethereum contract.
type PreRgbxTokenCaller struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// PreRgbxTokenTransactor is an auto generated write-only Go binding around an Ethereum contract.
type PreRgbxTokenTransactor struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// PreRgbxTokenFilterer is an auto generated log filtering Go binding around an Ethereum contract events.
type PreRgbxTokenFilterer struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// PreRgbxTokenSession is an auto generated Go binding around an Ethereum contract,
// with pre-set call and transact options.
type PreRgbxTokenSession struct {
	Contract     *PreRgbxToken     // Generic contract binding to set the session for
	CallOpts     bind.CallOpts     // Call options to use throughout this session
	TransactOpts bind.TransactOpts // Transaction auth options to use throughout this session
}

// PreRgbxTokenCallerSession is an auto generated read-only Go binding around an Ethereum contract,
// with pre-set call options.
type PreRgbxTokenCallerSession struct {
	Contract *PreRgbxTokenCaller // Generic contract caller binding to set the session for
	CallOpts bind.CallOpts       // Call options to use throughout this session
}

// PreRgbxTokenTransactorSession is an auto generated write-only Go binding around an Ethereum contract,
// with pre-set transact options.
type PreRgbxTokenTransactorSession struct {
	Contract     *PreRgbxTokenTransactor // Generic contract transactor binding to set the session for
	TransactOpts bind.TransactOpts       // Transaction auth options to use throughout this session
}

// PreRgbxTokenRaw is an auto generated low-level Go binding around an Ethereum contract.
type PreRgbxTokenRaw struct {
	Contract *PreRgbxToken // Generic contract binding to access the raw methods on
}

// PreRgbxTokenCallerRaw is an auto generated low-level read-only Go binding around an Ethereum contract.
type PreRgbxTokenCallerRaw struct {
	Contract *PreRgbxTokenCaller // Generic read-only contract binding to access the raw methods on
}

// PreRgbxTokenTransactorRaw is an auto generated low-level write-only Go binding around an Ethereum contract.
type PreRgbxTokenTransactorRaw struct {
	Contract *PreRgbxTokenTransactor // Generic write-only contract binding to access the raw methods on
}

// NewPreRgbxToken creates a new instance of PreRgbxToken, bound to a specific deployed contract.
func NewPreRgbxToken(address common.Address, backend bind.ContractBackend) (*PreRgbxToken, error) {
	contract, err := bindPreRgbxToken(address, backend, backend, backend)
	if err != nil {
		return nil, err
	}
	return &PreRgbxToken{PreRgbxTokenCaller: PreRgbxTokenCaller{contract: contract}, PreRgbxTokenTransactor: PreRgbxTokenTransactor{contract: contract}, PreRgbxTokenFilterer: PreRgbxTokenFilterer{contract: contract}}, nil
}

// NewPreRgbxTokenCaller creates a new read-only instance of PreRgbxToken, bound to a specific deployed contract.
func NewPreRgbxTokenCaller(address common.Address, caller bind.ContractCaller) (*PreRgbxTokenCaller, error) {
	contract, err := bindPreRgbxToken(address, caller, nil, nil)
	if err != nil {
		return nil, err
	}
	return &PreRgbxTokenCaller{contract: contract}, nil
}

// NewPreRgbxTokenTransactor creates a new write-only instance of PreRgbxToken, bound to a specific deployed contract.
func NewPreRgbxTokenTransactor(address common.Address, transactor bind.ContractTransactor) (*PreRgbxTokenTransactor, error) {
	contract, err := bindPreRgbxToken(address, nil, transactor, nil)
	if err != nil {
		return nil, err
	}
	return &PreRgbxTokenTransactor{contract: contract}, nil
}

// NewPreRgbxTokenFilterer creates a new log filterer instance of PreRgbxToken, bound to a specific deployed contract.
func NewPreRgbxTokenFilterer(address common.Address, filterer bind.ContractFilterer) (*PreRgbxTokenFilterer, error) {
	contract, err := bindPreRgbxToken(address, nil, nil, filterer)
	if err != nil {
		return nil, err
	}
	return &PreRgbxTokenFilterer{contract: contract}, nil
}

// bindPreRgbxToken binds a generic wrapper to an already deployed contract.
func bindPreRgbxToken(address common.Address, caller bind.ContractCaller, transactor bind.ContractTransactor, filterer bind.ContractFilterer) (*bind.BoundContract, error) {
	parsed, err := PreRgbxTokenMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	return bind.NewBoundContract(address, *parsed, caller, transactor, filterer), nil
}

// Call invokes the (constant) contract method with params as input values and
// sets the output to result. The result type might be a single field for simple
// returns, a slice of interfaces for anonymous returns and a struct for named
// returns.
func (_PreRgbxToken *PreRgbxTokenRaw) Call(opts *bind.CallOpts, result *[]interface{}, method string, params ...interface{}) error {
	return _PreRgbxToken.Contract.PreRgbxTokenCaller.contract.Call(opts, result, method, params...)
}

// Transfer initiates a plain transaction to move funds to the contract, calling
// its default method if one is available.
func (_PreRgbxToken *PreRgbxTokenRaw) Transfer(opts *bind.TransactOpts) (*types.Transaction, error) {
	return _PreRgbxToken.Contract.PreRgbxTokenTransactor.contract.Transfer(opts)
}

// Transact invokes the (paid) contract method with params as input values.
func (_PreRgbxToken *PreRgbxTokenRaw) Transact(opts *bind.TransactOpts, method string, params ...interface{}) (*types.Transaction, error) {
	return _PreRgbxToken.Contract.PreRgbxTokenTransactor.contract.Transact(opts, method, params...)
}

// Call invokes the (constant) contract method with params as input values and
// sets the output to result. The result type might be a single field for simple
// returns, a slice of interfaces for anonymous returns and a struct for named
// returns.
func (_PreRgbxToken *PreRgbxTokenCallerRaw) Call(opts *bind.CallOpts, result *[]interface{}, method string, params ...interface{}) error {
	return _PreRgbxToken.Contract.contract.Call(opts, result, method, params...)
}

// Transfer initiates a plain transaction to move funds to the contract, calling
// its default method if one is available.
func (_PreRgbxToken *PreRgbxTokenTransactorRaw) Transfer(opts *bind.TransactOpts) (*types.Transaction, error) {
	return _PreRgbxToken.Contract.contract.Transfer(opts)
}

// Transact invokes the (paid) contract method with params as input values.
func (_PreRgbxToken *PreRgbxTokenTransactorRaw) Transact(opts *bind.TransactOpts, method string, params ...interface{}) (*types.Transaction, error) {
	return _PreRgbxToken.Contract.contract.Transact(opts, method, params...)
}

// BalanceOf is a free data retrieval call binding the contract method 0x70a08231.
//
// Solidity: function balanceOf(address account) view returns(uint256)
func (_PreRgbxToken *PreRgbxTokenCaller) BalanceOf(opts *bind.CallOpts, account common.Address) (*big.Int, error) {
	var out []interface{}
	err := _PreRgbxToken.contract.Call(opts, &out, "balanceOf", account)

	if err != nil {
		return *new(*big.Int), err
	}

	out0 := *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)

	return out0, err

}

// BalanceOf is a free data retrieval call binding the contract method 0x70a08231.
//
// Solidity: function balanceOf(address account) view returns(uint256)
func (_PreRgbxToken *PreRgbxTokenSession) BalanceOf(account common.Address) (*big.Int, error) {
	return _PreRgbxToken.Contract.BalanceOf(&_PreRgbxToken.CallOpts, account)
}

// BalanceOf is a free data retrieval call binding the contract method 0x70a08231.
//
// Solidity: function balanceOf(address account) view returns(uint256)
func (_PreRgbxToken *PreRgbxTokenCallerSession) BalanceOf(account common.Address) (*big.Int, error) {
	return _PreRgbxToken.Contract.BalanceOf(&_PreRgbxToken.CallOpts, account)
}

// Decimals is a free data retrieval call binding the contract method 0x313ce567.
//
// Solidity: function decimals() view returns(uint8)
func (_PreRgbxToken *PreRgbxTokenCaller) Decimals(opts *bind.CallOpts) (uint8, error) {
	var out []interface{}
	err := _PreRgbxToken.contract.Call(opts, &out, "decimals")

	if err != nil {
		return *new(uint8), err
	}

	out0 := *abi.ConvertType(out[0], new(uint8)).(*uint8)

	return out0, err

}

// Decimals is a free data retrieval call binding the contract method 0x313ce567.
//
// Solidity: function decimals() view returns(uint8)
func (_PreRgbxToken *PreRgbxTokenSession) Decimals() (uint8, error) {
	return _PreRgbxToken.Contract.Decimals(&_PreRgbxToken.CallOpts)
}

// Decimals is a free data retrieval call binding the contract method 0x313ce567.
//
// Solidity: function decimals() view returns(uint8)
func (_PreRgbxToken *PreRgbxTokenCallerSession) Decimals() (uint8, error) {
	return _PreRgbxToken.Contract.Decimals(&_PreRgbxToken.CallOpts)
}

// TotalSupply is a free data retrieval call binding the contract method 0x18160ddd.
//
// Solidity: function totalSupply() view returns(uint256)
func (_PreRgbxToken *PreRgbxTokenCaller) TotalSupply(opts *bind.CallOpts) (*big.Int, error) {
	var out []interface{}
	err := _PreRgbxToken.contract.Call(opts, &out, "totalSupply")

	if err != nil {
		return *new(*big.Int), err
	}

	out0 := *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)

	return out0, err

}

// TotalSupply is a free data retrieval call binding the contract method 0x18160ddd.
//
// Solidity: function totalSupply() view returns(uint256)
func (_PreRgbxToken *PreRgbxTokenSession) TotalSupply() (*big.Int, error) {
	return _PreRgbxToken.Contract.TotalSupply(&_PreRgbxToken.CallOpts)
}

// TotalSupply is a free data retrieval call binding the contract method 0x18160ddd.
//
// Solidity: function totalSupply() view returns(uint256)
func (_PreRgbxToken *PreRgbxTokenCallerSession) TotalSupply() (*big.Int, error) {
	return _PreRgbxToken.Contract.TotalSupply(&_PreRgbxToken.CallOpts)
}

// Register is a paid mutator transaction binding the contract method 0xf2c298be.
//
// Solidity: function register(string symbol) returns(bool)
func (_PreRgbxToken *PreRgbxTokenTransactor) Register(opts *bind.TransactOpts, symbol string) (*types.Transaction, error) {
	return _PreRgbxToken.contract.Transact(opts, "register", symbol)
}

// Register is a paid mutator transaction binding the contract method 0xf2c298be.
//
// Solidity: function register(string symbol) returns(bool)
func (_PreRgbxToken *PreRgbxTokenSession) Register(symbol string) (*types.Transaction, error) {
	return _PreRgbxToken.Contract.Register(&_PreRgbxToken.TransactOpts, symbol)
}

// Register is a paid mutator transaction binding the contract method 0xf2c298be.
//
// Solidity: function register(string symbol) returns(bool)
func (_PreRgbxToken *PreRgbxTokenTransactorSession) Register(symbol string) (*types.Transaction, error) {
	return _PreRgbxToken.Contract.Register(&_PreRgbxToken.TransactOpts, symbol)
}

// Transfer is a paid mutator transaction binding the contract method 0xbeabacc8.
//
// Solidity: function transfer(address sender, address recipient, uint256 amount) returns(bool)
func (_PreRgbxToken *PreRgbxTokenTransactor) Transfer(opts *bind.TransactOpts, sender common.Address, recipient common.Address, amount *big.Int) (*types.Transaction, error) {
	return _PreRgbxToken.contract.Transact(opts, "transfer", sender, recipient, amount)
}

// Transfer is a paid mutator transaction binding the contract method 0xbeabacc8.
//
// Solidity: function transfer(address sender, address recipient, uint256 amount) returns(bool)
func (_PreRgbxToken *PreRgbxTokenSession) Transfer(sender common.Address, recipient common.Address, amount *big.Int) (*types.Transaction, error) {
	return _PreRgbxToken.Contract.Transfer(&_PreRgbxToken.TransactOpts, sender, recipient, amount)
}

// Transfer is a paid mutator transaction binding the contract method 0xbeabacc8.
//
// Solidity: function transfer(address sender, address recipient, uint256 amount) returns(bool)
func (_PreRgbxToken *PreRgbxTokenTransactorSession) Transfer(sender common.Address, recipient common.Address, amount *big.Int) (*types.Transaction, error) {
	return _PreRgbxToken.Contract.Transfer(&_PreRgbxToken.TransactOpts, sender, recipient, amount)
}

// RgbxTokenMetaData contains all meta data concerning the RgbxToken contract.
var RgbxTokenMetaData = &bind.MetaData{
	ABI: "[{\"inputs\":[{\"internalType\":\"string\",\"name\":\"name_\",\"type\":\"string\"},{\"internalType\":\"string\",\"name\":\"symbol_\",\"type\":\"string\"}],\"stateMutability\":\"nonpayable\",\"type\":\"constructor\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"address\",\"name\":\"owner\",\"type\":\"address\"},{\"indexed\":true,\"internalType\":\"address\",\"name\":\"spender\",\"type\":\"address\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"value\",\"type\":\"uint256\"}],\"name\":\"Approval\",\"type\":\"event\"},{\"anonymous\":false,\"inputs\":[{\"indexed\":true,\"internalType\":\"address\",\"name\":\"from\",\"type\":\"address\"},{\"indexed\":true,\"internalType\":\"address\",\"name\":\"to\",\"type\":\"address\"},{\"indexed\":false,\"internalType\":\"uint256\",\"name\":\"value\",\"type\":\"uint256\"}],\"name\":\"Transfer\",\"type\":\"event\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"owner\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"spender\",\"type\":\"address\"}],\"name\":\"allowance\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"spender\",\"type\":\"address\"},{\"internalType\":\"uint256\",\"name\":\"amount\",\"type\":\"uint256\"}],\"name\":\"approve\",\"outputs\":[{\"internalType\":\"bool\",\"name\":\"\",\"type\":\"bool\"}],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"account\",\"type\":\"address\"}],\"name\":\"balanceOf\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"decimals\",\"outputs\":[{\"internalType\":\"uint8\",\"name\":\"\",\"type\":\"uint8\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"spender\",\"type\":\"address\"},{\"internalType\":\"uint256\",\"name\":\"subtractedValue\",\"type\":\"uint256\"}],\"name\":\"decreaseAllowance\",\"outputs\":[{\"internalType\":\"bool\",\"name\":\"\",\"type\":\"bool\"}],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"spender\",\"type\":\"address\"},{\"internalType\":\"uint256\",\"name\":\"addedValue\",\"type\":\"uint256\"}],\"name\":\"increaseAllowance\",\"outputs\":[{\"internalType\":\"bool\",\"name\":\"\",\"type\":\"bool\"}],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"name\",\"outputs\":[{\"internalType\":\"string\",\"name\":\"\",\"type\":\"string\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"symbol\",\"outputs\":[{\"internalType\":\"string\",\"name\":\"\",\"type\":\"string\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[],\"name\":\"totalSupply\",\"outputs\":[{\"internalType\":\"uint256\",\"name\":\"\",\"type\":\"uint256\"}],\"stateMutability\":\"view\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"to\",\"type\":\"address\"},{\"internalType\":\"uint256\",\"name\":\"amount\",\"type\":\"uint256\"}],\"name\":\"transfer\",\"outputs\":[{\"internalType\":\"bool\",\"name\":\"\",\"type\":\"bool\"}],\"stateMutability\":\"nonpayable\",\"type\":\"function\"},{\"inputs\":[{\"internalType\":\"address\",\"name\":\"from\",\"type\":\"address\"},{\"internalType\":\"address\",\"name\":\"to\",\"type\":\"address\"},{\"internalType\":\"uint256\",\"name\":\"amount\",\"type\":\"uint256\"}],\"name\":\"transferFrom\",\"outputs\":[{\"internalType\":\"bool\",\"name\":\"\",\"type\":\"bool\"}],\"stateMutability\":\"nonpayable\",\"type\":\"function\"}]",
	Bin: "0x60806040523480156200001157600080fd5b50604051620013523803806200135283398101604081905262000034916200041f565b60008251116200008b5760405162461bcd60e51b815260206004820152601560248201527f52676278546f6b656e3a20656d707479206e616d65000000000000000000000060448201526064015b60405180910390fd5b6000815111620000de5760405162461bcd60e51b815260206004820152601760248201527f52676278546f6b656e3a20656d7074792073796d626f6c000000000000000000604482015260640162000082565b8151620000f39060019060208501906200029f565b508051620001099060029060208401906200029f565b5062000120816200012860201b620005a31760201c565b505062000544565b600080622000036001600160a01b0316836040516024016200014b919062000489565b60408051601f198184030181529181526020820180516001600160e01b03166379614c5f60e11b17905251620001829190620004be565b6000604051808303816000865af19150503d8060008114620001c1576040519150601f19603f3d011682016040523d82523d6000602084013e620001c6565b606091505b509150915081620001d957805160208201fd5b8051602014620002365760405162461bcd60e51b815260206004820152602160248201527f52676278546f6b656e3a20707265636f6d70696c6520756e617661696c61626c6044820152606560f81b606482015260840162000082565b808060200190518101906200024c9190620004dc565b6200029a5760405162461bcd60e51b815260206004820181905260248201527f52676278546f6b656e3a20726567697374726174696f6e2072656a6563746564604482015260640162000082565b505050565b828054620002ad9062000507565b90600052602060002090601f016020900481019282620002d157600085556200031c565b82601f10620002ec57805160ff19168380011785556200031c565b828001600101855582156200031c579182015b828111156200031c578251825591602001919060010190620002ff565b506200032a9291506200032e565b5090565b5b808211156200032a57600081556001016200032f565b634e487b7160e01b600052604160045260246000fd5b60005b83811015620003785781810151838201526020016200035e565b8381111562000388576000848401525b50505050565b600082601f830112620003a057600080fd5b81516001600160401b0380821115620003bd57620003bd62000345565b604051601f8301601f19908116603f01168101908282118183101715620003e857620003e862000345565b816040528381528660208588010111156200040257600080fd5b620004158460208301602089016200035b565b9695505050505050565b600080604083850312156200043357600080fd5b82516001600160401b03808211156200044b57600080fd5b62000459868387016200038e565b935060208501519150808211156200047057600080fd5b506200047f858286016200038e565b9150509250929050565b6020815260008251806020840152620004aa8160408501602087016200035b565b601f01601f19169190910160400192915050565b60008251620004d28184602087016200035b565b9190910192915050565b600060208284031215620004ef57600080fd5b815180151581146200050057600080fd5b9392505050565b600181811c908216806200051c57607f821691505b602082108114156200053e57634e487b7160e01b600052602260045260246000fd5b50919050565b610dfe80620005546000396000f3fe608060405234801561001057600080fd5b50600436106100a95760003560e01c80633950935111610071578063395093511461013257806370a082311461014557806395d89b4114610158578063a457c2d714610160578063a9059cbb14610173578063dd62ed3e1461018657600080fd5b806306fdde03146100ae578063095ea7b3146100cc57806318160ddd146100ef57806323b872dd14610105578063313ce56714610118575b600080fd5b6100b66101bd565b6040516100c39190610ba1565b60405180910390f35b6100df6100da366004610bf0565b61024f565b60405190151581526020016100c3565b6100f76102e2565b6040519081526020016100c3565b6100df610113366004610c1a565b6102f1565b6101206103a9565b60405160ff90911681526020016100c3565b6100df610140366004610bf0565b6103b3565b6100f7610153366004610c56565b61046a565b6100b661047b565b6100df61016e366004610bf0565b61048a565b6100df610181366004610bf0565b61058d565b6100f7610194366004610c78565b6001600160a01b0391821660009081526020818152604080832093909416825291909152205490565b6060600180546101cc90610cab565b80601f01602080910402602001604051908101604052809291908181526020018280546101f890610cab565b80156102455780601f1061021a57610100808354040283529160200191610245565b820191906000526020600020905b81548152906001019060200180831161022857829003601f168201915b5050505050905090565b60006001600160a01b0383166102805760405162461bcd60e51b815260040161027790610ce6565b60405180910390fd5b336000818152602081815260408083206001600160a01b03881680855290835292819020869055518581529192917f8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925910160405180910390a350600192915050565b60006102ec61070d565b905090565b6001600160a01b0383166000908152602081815260408083203384529091528120546000198114610393578281101561036c5760405162461bcd60e51b815260206004820152601d60248201527f45524332303a20696e73756666696369656e7420616c6c6f77616e63650000006044820152606401610277565b6001600160a01b038516600090815260208181526040808320338452909152902083820390555b61039e8585856107ba565b506001949350505050565b60006102ec6108dd565b60006001600160a01b0383166103db5760405162461bcd60e51b815260040161027790610ce6565b336000908152602081815260408083206001600160a01b03871684529091529020546104078382610d28565b336000818152602081815260408083206001600160a01b038a16808552908352928190208590555193845290927f8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b92591015b60405180910390a35060019392505050565b600061047582610983565b92915050565b6060600280546101cc90610cab565b60006001600160a01b0383166104b25760405162461bcd60e51b815260040161027790610ce6565b336000908152602081815260408083206001600160a01b0387168452909152902054828110156105325760405162461bcd60e51b815260206004820152602560248201527f45524332303a2064656372656173656420616c6c6f77616e63652062656c6f77604482015264207a65726f60d81b6064820152608401610277565b336000818152602081815260408083206001600160a01b038916808552908352928190208786039081905590519081529192917f8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b9259101610458565b600061059a3384846107ba565b50600192915050565b600080622000036001600160a01b0316836040516024016105c49190610ba1565b60408051601f198184030181529181526020820180516001600160e01b03166379614c5f60e11b179052516105f99190610d4e565b6000604051808303816000865af19150503d8060008114610636576040519150601f19603f3d011682016040523d82523d6000602084013e61063b565b606091505b50915091508161064d57805160208201fd5b80516020146106a85760405162461bcd60e51b815260206004820152602160248201527f52676278546f6b656e3a20707265636f6d70696c6520756e617661696c61626c6044820152606560f81b6064820152608401610277565b808060200190518101906106bc9190610d6a565b6107085760405162461bcd60e51b815260206004820181905260248201527f52676278546f6b656e3a20726567697374726174696f6e2072656a65637465646044820152606401610277565b505050565b60408051600481526024810182526020810180516001600160e01b03166318160ddd60e01b179052905160009182918291622000039161074d9190610d4e565b600060405180830381855afa9150503d8060008114610788576040519150601f19603f3d011682016040523d82523d6000602084013e61078d565b606091505b50915091508161079f57805160208201fd5b808060200190518101906107b39190610d8c565b9250505090565b6001600160a01b03831661081e5760405162461bcd60e51b815260206004820152602560248201527f45524332303a207472616e736665722066726f6d20746865207a65726f206164604482015264647265737360d81b6064820152608401610277565b6001600160a01b0382166108805760405162461bcd60e51b815260206004820152602360248201527f45524332303a207472616e7366657220746f20746865207a65726f206164647260448201526265737360e81b6064820152608401610277565b61088b838383610a47565b816001600160a01b0316836001600160a01b03167fddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef836040516108d091815260200190565b60405180910390a3505050565b60408051600481526024810182526020810180516001600160e01b031663313ce56760e01b179052905160009182918291622000039161091d9190610d4e565b600060405180830381855afa9150503d8060008114610958576040519150601f19603f3d011682016040523d82523d6000602084013e61095d565b606091505b50915091508161096f57805160208201fd5b808060200190518101906107b39190610da5565b6040516001600160a01b038216602482015260009081908190622000039060440160408051601f198184030181529181526020820180516001600160e01b03166370a0823160e01b179052516109d99190610d4e565b600060405180830381855afa9150503d8060008114610a14576040519150601f19603f3d011682016040523d82523d6000602084013e610a19565b606091505b509150915081610a2b57805160208201fd5b80806020019051810190610a3f9190610d8c565b949350505050565b6040516001600160a01b03848116602483015283166044820152606481018290526000908190622000039060840160408051601f198184030181529181526020820180516001600160e01b03166317d5759960e31b17905251610aaa9190610d4e565b6000604051808303816000865af19150503d8060008114610ae7576040519150601f19603f3d011682016040523d82523d6000602084013e610aec565b606091505b509150915081610afe57805160208201fd5b80516020148015610b1e575080806020019051810190610b1e9190610d6a565b610b6a5760405162461bcd60e51b815260206004820152601c60248201527f52676278546f6b656e3a207472616e736665722072656a6563746564000000006044820152606401610277565b5050505050565b60005b83811015610b8c578181015183820152602001610b74565b83811115610b9b576000848401525b50505050565b6020815260008251806020840152610bc0816040850160208701610b71565b601f01601f19169190910160400192915050565b80356001600160a01b0381168114610beb57600080fd5b919050565b60008060408385031215610c0357600080fd5b610c0c83610bd4565b946020939093013593505050565b600080600060608486031215610c2f57600080fd5b610c3884610bd4565b9250610c4660208501610bd4565b9150604084013590509250925092565b600060208284031215610c6857600080fd5b610c7182610bd4565b9392505050565b60008060408385031215610c8b57600080fd5b610c9483610bd4565b9150610ca260208401610bd4565b90509250929050565b600181811c90821680610cbf57607f821691505b60208210811415610ce057634e487b7160e01b600052602260045260246000fd5b50919050565b60208082526022908201527f45524332303a20617070726f766520746f20746865207a65726f206164647265604082015261737360f01b606082015260800190565b60008219821115610d4957634e487b7160e01b600052601160045260246000fd5b500190565b60008251610d60818460208701610b71565b9190910192915050565b600060208284031215610d7c57600080fd5b81518015158114610c7157600080fd5b600060208284031215610d9e57600080fd5b5051919050565b600060208284031215610db757600080fd5b815160ff81168114610c7157600080fdfea2646970667358221220339437e56df3be2da190476a83551c909ac24bfd8756698fee854e946d5011e164736f6c634300080a0033",
}

// RgbxTokenABI is the input ABI used to generate the binding from.
// Deprecated: Use RgbxTokenMetaData.ABI instead.
var RgbxTokenABI = RgbxTokenMetaData.ABI

// RgbxTokenBin is the compiled bytecode used for deploying new contracts.
// Deprecated: Use RgbxTokenMetaData.Bin instead.
var RgbxTokenBin = RgbxTokenMetaData.Bin

// DeployRgbxToken deploys a new Ethereum contract, binding an instance of RgbxToken to it.
func DeployRgbxToken(auth *bind.TransactOpts, backend bind.ContractBackend, name_ string, symbol_ string) (common.Address, *types.Transaction, *RgbxToken, error) {
	parsed, err := RgbxTokenMetaData.GetAbi()
	if err != nil {
		return common.Address{}, nil, nil, err
	}
	if parsed == nil {
		return common.Address{}, nil, nil, errors.New("GetABI returned nil")
	}

	address, tx, contract, err := bind.DeployContract(auth, *parsed, common.FromHex(RgbxTokenBin), backend, name_, symbol_)
	if err != nil {
		return common.Address{}, nil, nil, err
	}
	return address, tx, &RgbxToken{RgbxTokenCaller: RgbxTokenCaller{contract: contract}, RgbxTokenTransactor: RgbxTokenTransactor{contract: contract}, RgbxTokenFilterer: RgbxTokenFilterer{contract: contract}}, nil
}

// RgbxToken is an auto generated Go binding around an Ethereum contract.
type RgbxToken struct {
	RgbxTokenCaller     // Read-only binding to the contract
	RgbxTokenTransactor // Write-only binding to the contract
	RgbxTokenFilterer   // Log filterer for contract events
}

// RgbxTokenCaller is an auto generated read-only Go binding around an Ethereum contract.
type RgbxTokenCaller struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// RgbxTokenTransactor is an auto generated write-only Go binding around an Ethereum contract.
type RgbxTokenTransactor struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// RgbxTokenFilterer is an auto generated log filtering Go binding around an Ethereum contract events.
type RgbxTokenFilterer struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// RgbxTokenSession is an auto generated Go binding around an Ethereum contract,
// with pre-set call and transact options.
type RgbxTokenSession struct {
	Contract     *RgbxToken        // Generic contract binding to set the session for
	CallOpts     bind.CallOpts     // Call options to use throughout this session
	TransactOpts bind.TransactOpts // Transaction auth options to use throughout this session
}

// RgbxTokenCallerSession is an auto generated read-only Go binding around an Ethereum contract,
// with pre-set call options.
type RgbxTokenCallerSession struct {
	Contract *RgbxTokenCaller // Generic contract caller binding to set the session for
	CallOpts bind.CallOpts    // Call options to use throughout this session
}

// RgbxTokenTransactorSession is an auto generated write-only Go binding around an Ethereum contract,
// with pre-set transact options.
type RgbxTokenTransactorSession struct {
	Contract     *RgbxTokenTransactor // Generic contract transactor binding to set the session for
	TransactOpts bind.TransactOpts    // Transaction auth options to use throughout this session
}

// RgbxTokenRaw is an auto generated low-level Go binding around an Ethereum contract.
type RgbxTokenRaw struct {
	Contract *RgbxToken // Generic contract binding to access the raw methods on
}

// RgbxTokenCallerRaw is an auto generated low-level read-only Go binding around an Ethereum contract.
type RgbxTokenCallerRaw struct {
	Contract *RgbxTokenCaller // Generic read-only contract binding to access the raw methods on
}

// RgbxTokenTransactorRaw is an auto generated low-level write-only Go binding around an Ethereum contract.
type RgbxTokenTransactorRaw struct {
	Contract *RgbxTokenTransactor // Generic write-only contract binding to access the raw methods on
}

// NewRgbxToken creates a new instance of RgbxToken, bound to a specific deployed contract.
func NewRgbxToken(address common.Address, backend bind.ContractBackend) (*RgbxToken, error) {
	contract, err := bindRgbxToken(address, backend, backend, backend)
	if err != nil {
		return nil, err
	}
	return &RgbxToken{RgbxTokenCaller: RgbxTokenCaller{contract: contract}, RgbxTokenTransactor: RgbxTokenTransactor{contract: contract}, RgbxTokenFilterer: RgbxTokenFilterer{contract: contract}}, nil
}

// NewRgbxTokenCaller creates a new read-only instance of RgbxToken, bound to a specific deployed contract.
func NewRgbxTokenCaller(address common.Address, caller bind.ContractCaller) (*RgbxTokenCaller, error) {
	contract, err := bindRgbxToken(address, caller, nil, nil)
	if err != nil {
		return nil, err
	}
	return &RgbxTokenCaller{contract: contract}, nil
}

// NewRgbxTokenTransactor creates a new write-only instance of RgbxToken, bound to a specific deployed contract.
func NewRgbxTokenTransactor(address common.Address, transactor bind.ContractTransactor) (*RgbxTokenTransactor, error) {
	contract, err := bindRgbxToken(address, nil, transactor, nil)
	if err != nil {
		return nil, err
	}
	return &RgbxTokenTransactor{contract: contract}, nil
}

// NewRgbxTokenFilterer creates a new log filterer instance of RgbxToken, bound to a specific deployed contract.
func NewRgbxTokenFilterer(address common.Address, filterer bind.ContractFilterer) (*RgbxTokenFilterer, error) {
	contract, err := bindRgbxToken(address, nil, nil, filterer)
	if err != nil {
		return nil, err
	}
	return &RgbxTokenFilterer{contract: contract}, nil
}

// bindRgbxToken binds a generic wrapper to an already deployed contract.
func bindRgbxToken(address common.Address, caller bind.ContractCaller, transactor bind.ContractTransactor, filterer bind.ContractFilterer) (*bind.BoundContract, error) {
	parsed, err := RgbxTokenMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	return bind.NewBoundContract(address, *parsed, caller, transactor, filterer), nil
}

// Call invokes the (constant) contract method with params as input values and
// sets the output to result. The result type might be a single field for simple
// returns, a slice of interfaces for anonymous returns and a struct for named
// returns.
func (_RgbxToken *RgbxTokenRaw) Call(opts *bind.CallOpts, result *[]interface{}, method string, params ...interface{}) error {
	return _RgbxToken.Contract.RgbxTokenCaller.contract.Call(opts, result, method, params...)
}

// Transfer initiates a plain transaction to move funds to the contract, calling
// its default method if one is available.
func (_RgbxToken *RgbxTokenRaw) Transfer(opts *bind.TransactOpts) (*types.Transaction, error) {
	return _RgbxToken.Contract.RgbxTokenTransactor.contract.Transfer(opts)
}

// Transact invokes the (paid) contract method with params as input values.
func (_RgbxToken *RgbxTokenRaw) Transact(opts *bind.TransactOpts, method string, params ...interface{}) (*types.Transaction, error) {
	return _RgbxToken.Contract.RgbxTokenTransactor.contract.Transact(opts, method, params...)
}

// Call invokes the (constant) contract method with params as input values and
// sets the output to result. The result type might be a single field for simple
// returns, a slice of interfaces for anonymous returns and a struct for named
// returns.
func (_RgbxToken *RgbxTokenCallerRaw) Call(opts *bind.CallOpts, result *[]interface{}, method string, params ...interface{}) error {
	return _RgbxToken.Contract.contract.Call(opts, result, method, params...)
}

// Transfer initiates a plain transaction to move funds to the contract, calling
// its default method if one is available.
func (_RgbxToken *RgbxTokenTransactorRaw) Transfer(opts *bind.TransactOpts) (*types.Transaction, error) {
	return _RgbxToken.Contract.contract.Transfer(opts)
}

// Transact invokes the (paid) contract method with params as input values.
func (_RgbxToken *RgbxTokenTransactorRaw) Transact(opts *bind.TransactOpts, method string, params ...interface{}) (*types.Transaction, error) {
	return _RgbxToken.Contract.contract.Transact(opts, method, params...)
}

// Allowance is a free data retrieval call binding the contract method 0xdd62ed3e.
//
// Solidity: function allowance(address owner, address spender) view returns(uint256)
func (_RgbxToken *RgbxTokenCaller) Allowance(opts *bind.CallOpts, owner common.Address, spender common.Address) (*big.Int, error) {
	var out []interface{}
	err := _RgbxToken.contract.Call(opts, &out, "allowance", owner, spender)

	if err != nil {
		return *new(*big.Int), err
	}

	out0 := *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)

	return out0, err

}

// Allowance is a free data retrieval call binding the contract method 0xdd62ed3e.
//
// Solidity: function allowance(address owner, address spender) view returns(uint256)
func (_RgbxToken *RgbxTokenSession) Allowance(owner common.Address, spender common.Address) (*big.Int, error) {
	return _RgbxToken.Contract.Allowance(&_RgbxToken.CallOpts, owner, spender)
}

// Allowance is a free data retrieval call binding the contract method 0xdd62ed3e.
//
// Solidity: function allowance(address owner, address spender) view returns(uint256)
func (_RgbxToken *RgbxTokenCallerSession) Allowance(owner common.Address, spender common.Address) (*big.Int, error) {
	return _RgbxToken.Contract.Allowance(&_RgbxToken.CallOpts, owner, spender)
}

// BalanceOf is a free data retrieval call binding the contract method 0x70a08231.
//
// Solidity: function balanceOf(address account) view returns(uint256)
func (_RgbxToken *RgbxTokenCaller) BalanceOf(opts *bind.CallOpts, account common.Address) (*big.Int, error) {
	var out []interface{}
	err := _RgbxToken.contract.Call(opts, &out, "balanceOf", account)

	if err != nil {
		return *new(*big.Int), err
	}

	out0 := *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)

	return out0, err

}

// BalanceOf is a free data retrieval call binding the contract method 0x70a08231.
//
// Solidity: function balanceOf(address account) view returns(uint256)
func (_RgbxToken *RgbxTokenSession) BalanceOf(account common.Address) (*big.Int, error) {
	return _RgbxToken.Contract.BalanceOf(&_RgbxToken.CallOpts, account)
}

// BalanceOf is a free data retrieval call binding the contract method 0x70a08231.
//
// Solidity: function balanceOf(address account) view returns(uint256)
func (_RgbxToken *RgbxTokenCallerSession) BalanceOf(account common.Address) (*big.Int, error) {
	return _RgbxToken.Contract.BalanceOf(&_RgbxToken.CallOpts, account)
}

// Decimals is a free data retrieval call binding the contract method 0x313ce567.
//
// Solidity: function decimals() view returns(uint8)
func (_RgbxToken *RgbxTokenCaller) Decimals(opts *bind.CallOpts) (uint8, error) {
	var out []interface{}
	err := _RgbxToken.contract.Call(opts, &out, "decimals")

	if err != nil {
		return *new(uint8), err
	}

	out0 := *abi.ConvertType(out[0], new(uint8)).(*uint8)

	return out0, err

}

// Decimals is a free data retrieval call binding the contract method 0x313ce567.
//
// Solidity: function decimals() view returns(uint8)
func (_RgbxToken *RgbxTokenSession) Decimals() (uint8, error) {
	return _RgbxToken.Contract.Decimals(&_RgbxToken.CallOpts)
}

// Decimals is a free data retrieval call binding the contract method 0x313ce567.
//
// Solidity: function decimals() view returns(uint8)
func (_RgbxToken *RgbxTokenCallerSession) Decimals() (uint8, error) {
	return _RgbxToken.Contract.Decimals(&_RgbxToken.CallOpts)
}

// Name is a free data retrieval call binding the contract method 0x06fdde03.
//
// Solidity: function name() view returns(string)
func (_RgbxToken *RgbxTokenCaller) Name(opts *bind.CallOpts) (string, error) {
	var out []interface{}
	err := _RgbxToken.contract.Call(opts, &out, "name")

	if err != nil {
		return *new(string), err
	}

	out0 := *abi.ConvertType(out[0], new(string)).(*string)

	return out0, err

}

// Name is a free data retrieval call binding the contract method 0x06fdde03.
//
// Solidity: function name() view returns(string)
func (_RgbxToken *RgbxTokenSession) Name() (string, error) {
	return _RgbxToken.Contract.Name(&_RgbxToken.CallOpts)
}

// Name is a free data retrieval call binding the contract method 0x06fdde03.
//
// Solidity: function name() view returns(string)
func (_RgbxToken *RgbxTokenCallerSession) Name() (string, error) {
	return _RgbxToken.Contract.Name(&_RgbxToken.CallOpts)
}

// Symbol is a free data retrieval call binding the contract method 0x95d89b41.
//
// Solidity: function symbol() view returns(string)
func (_RgbxToken *RgbxTokenCaller) Symbol(opts *bind.CallOpts) (string, error) {
	var out []interface{}
	err := _RgbxToken.contract.Call(opts, &out, "symbol")

	if err != nil {
		return *new(string), err
	}

	out0 := *abi.ConvertType(out[0], new(string)).(*string)

	return out0, err

}

// Symbol is a free data retrieval call binding the contract method 0x95d89b41.
//
// Solidity: function symbol() view returns(string)
func (_RgbxToken *RgbxTokenSession) Symbol() (string, error) {
	return _RgbxToken.Contract.Symbol(&_RgbxToken.CallOpts)
}

// Symbol is a free data retrieval call binding the contract method 0x95d89b41.
//
// Solidity: function symbol() view returns(string)
func (_RgbxToken *RgbxTokenCallerSession) Symbol() (string, error) {
	return _RgbxToken.Contract.Symbol(&_RgbxToken.CallOpts)
}

// TotalSupply is a free data retrieval call binding the contract method 0x18160ddd.
//
// Solidity: function totalSupply() view returns(uint256)
func (_RgbxToken *RgbxTokenCaller) TotalSupply(opts *bind.CallOpts) (*big.Int, error) {
	var out []interface{}
	err := _RgbxToken.contract.Call(opts, &out, "totalSupply")

	if err != nil {
		return *new(*big.Int), err
	}

	out0 := *abi.ConvertType(out[0], new(*big.Int)).(**big.Int)

	return out0, err

}

// TotalSupply is a free data retrieval call binding the contract method 0x18160ddd.
//
// Solidity: function totalSupply() view returns(uint256)
func (_RgbxToken *RgbxTokenSession) TotalSupply() (*big.Int, error) {
	return _RgbxToken.Contract.TotalSupply(&_RgbxToken.CallOpts)
}

// TotalSupply is a free data retrieval call binding the contract method 0x18160ddd.
//
// Solidity: function totalSupply() view returns(uint256)
func (_RgbxToken *RgbxTokenCallerSession) TotalSupply() (*big.Int, error) {
	return _RgbxToken.Contract.TotalSupply(&_RgbxToken.CallOpts)
}

// Approve is a paid mutator transaction binding the contract method 0x095ea7b3.
//
// Solidity: function approve(address spender, uint256 amount) returns(bool)
func (_RgbxToken *RgbxTokenTransactor) Approve(opts *bind.TransactOpts, spender common.Address, amount *big.Int) (*types.Transaction, error) {
	return _RgbxToken.contract.Transact(opts, "approve", spender, amount)
}

// Approve is a paid mutator transaction binding the contract method 0x095ea7b3.
//
// Solidity: function approve(address spender, uint256 amount) returns(bool)
func (_RgbxToken *RgbxTokenSession) Approve(spender common.Address, amount *big.Int) (*types.Transaction, error) {
	return _RgbxToken.Contract.Approve(&_RgbxToken.TransactOpts, spender, amount)
}

// Approve is a paid mutator transaction binding the contract method 0x095ea7b3.
//
// Solidity: function approve(address spender, uint256 amount) returns(bool)
func (_RgbxToken *RgbxTokenTransactorSession) Approve(spender common.Address, amount *big.Int) (*types.Transaction, error) {
	return _RgbxToken.Contract.Approve(&_RgbxToken.TransactOpts, spender, amount)
}

// DecreaseAllowance is a paid mutator transaction binding the contract method 0xa457c2d7.
//
// Solidity: function decreaseAllowance(address spender, uint256 subtractedValue) returns(bool)
func (_RgbxToken *RgbxTokenTransactor) DecreaseAllowance(opts *bind.TransactOpts, spender common.Address, subtractedValue *big.Int) (*types.Transaction, error) {
	return _RgbxToken.contract.Transact(opts, "decreaseAllowance", spender, subtractedValue)
}

// DecreaseAllowance is a paid mutator transaction binding the contract method 0xa457c2d7.
//
// Solidity: function decreaseAllowance(address spender, uint256 subtractedValue) returns(bool)
func (_RgbxToken *RgbxTokenSession) DecreaseAllowance(spender common.Address, subtractedValue *big.Int) (*types.Transaction, error) {
	return _RgbxToken.Contract.DecreaseAllowance(&_RgbxToken.TransactOpts, spender, subtractedValue)
}

// DecreaseAllowance is a paid mutator transaction binding the contract method 0xa457c2d7.
//
// Solidity: function decreaseAllowance(address spender, uint256 subtractedValue) returns(bool)
func (_RgbxToken *RgbxTokenTransactorSession) DecreaseAllowance(spender common.Address, subtractedValue *big.Int) (*types.Transaction, error) {
	return _RgbxToken.Contract.DecreaseAllowance(&_RgbxToken.TransactOpts, spender, subtractedValue)
}

// IncreaseAllowance is a paid mutator transaction binding the contract method 0x39509351.
//
// Solidity: function increaseAllowance(address spender, uint256 addedValue) returns(bool)
func (_RgbxToken *RgbxTokenTransactor) IncreaseAllowance(opts *bind.TransactOpts, spender common.Address, addedValue *big.Int) (*types.Transaction, error) {
	return _RgbxToken.contract.Transact(opts, "increaseAllowance", spender, addedValue)
}

// IncreaseAllowance is a paid mutator transaction binding the contract method 0x39509351.
//
// Solidity: function increaseAllowance(address spender, uint256 addedValue) returns(bool)
func (_RgbxToken *RgbxTokenSession) IncreaseAllowance(spender common.Address, addedValue *big.Int) (*types.Transaction, error) {
	return _RgbxToken.Contract.IncreaseAllowance(&_RgbxToken.TransactOpts, spender, addedValue)
}

// IncreaseAllowance is a paid mutator transaction binding the contract method 0x39509351.
//
// Solidity: function increaseAllowance(address spender, uint256 addedValue) returns(bool)
func (_RgbxToken *RgbxTokenTransactorSession) IncreaseAllowance(spender common.Address, addedValue *big.Int) (*types.Transaction, error) {
	return _RgbxToken.Contract.IncreaseAllowance(&_RgbxToken.TransactOpts, spender, addedValue)
}

// Transfer is a paid mutator transaction binding the contract method 0xa9059cbb.
//
// Solidity: function transfer(address to, uint256 amount) returns(bool)
func (_RgbxToken *RgbxTokenTransactor) Transfer(opts *bind.TransactOpts, to common.Address, amount *big.Int) (*types.Transaction, error) {
	return _RgbxToken.contract.Transact(opts, "transfer", to, amount)
}

// Transfer is a paid mutator transaction binding the contract method 0xa9059cbb.
//
// Solidity: function transfer(address to, uint256 amount) returns(bool)
func (_RgbxToken *RgbxTokenSession) Transfer(to common.Address, amount *big.Int) (*types.Transaction, error) {
	return _RgbxToken.Contract.Transfer(&_RgbxToken.TransactOpts, to, amount)
}

// Transfer is a paid mutator transaction binding the contract method 0xa9059cbb.
//
// Solidity: function transfer(address to, uint256 amount) returns(bool)
func (_RgbxToken *RgbxTokenTransactorSession) Transfer(to common.Address, amount *big.Int) (*types.Transaction, error) {
	return _RgbxToken.Contract.Transfer(&_RgbxToken.TransactOpts, to, amount)
}

// TransferFrom is a paid mutator transaction binding the contract method 0x23b872dd.
//
// Solidity: function transferFrom(address from, address to, uint256 amount) returns(bool)
func (_RgbxToken *RgbxTokenTransactor) TransferFrom(opts *bind.TransactOpts, from common.Address, to common.Address, amount *big.Int) (*types.Transaction, error) {
	return _RgbxToken.contract.Transact(opts, "transferFrom", from, to, amount)
}

// TransferFrom is a paid mutator transaction binding the contract method 0x23b872dd.
//
// Solidity: function transferFrom(address from, address to, uint256 amount) returns(bool)
func (_RgbxToken *RgbxTokenSession) TransferFrom(from common.Address, to common.Address, amount *big.Int) (*types.Transaction, error) {
	return _RgbxToken.Contract.TransferFrom(&_RgbxToken.TransactOpts, from, to, amount)
}

// TransferFrom is a paid mutator transaction binding the contract method 0x23b872dd.
//
// Solidity: function transferFrom(address from, address to, uint256 amount) returns(bool)
func (_RgbxToken *RgbxTokenTransactorSession) TransferFrom(from common.Address, to common.Address, amount *big.Int) (*types.Transaction, error) {
	return _RgbxToken.Contract.TransferFrom(&_RgbxToken.TransactOpts, from, to, amount)
}

// RgbxTokenApprovalIterator is returned from FilterApproval and is used to iterate over the raw logs and unpacked data for Approval events raised by the RgbxToken contract.
type RgbxTokenApprovalIterator struct {
	Event *RgbxTokenApproval // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *RgbxTokenApprovalIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(RgbxTokenApproval)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(RgbxTokenApproval)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *RgbxTokenApprovalIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *RgbxTokenApprovalIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// RgbxTokenApproval represents a Approval event raised by the RgbxToken contract.
type RgbxTokenApproval struct {
	Owner   common.Address
	Spender common.Address
	Value   *big.Int
	Raw     types.Log // Blockchain specific contextual infos
}

// FilterApproval is a free log retrieval operation binding the contract event 0x8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925.
//
// Solidity: event Approval(address indexed owner, address indexed spender, uint256 value)
func (_RgbxToken *RgbxTokenFilterer) FilterApproval(opts *bind.FilterOpts, owner []common.Address, spender []common.Address) (*RgbxTokenApprovalIterator, error) {

	var ownerRule []interface{}
	for _, ownerItem := range owner {
		ownerRule = append(ownerRule, ownerItem)
	}
	var spenderRule []interface{}
	for _, spenderItem := range spender {
		spenderRule = append(spenderRule, spenderItem)
	}

	logs, sub, err := _RgbxToken.contract.FilterLogs(opts, "Approval", ownerRule, spenderRule)
	if err != nil {
		return nil, err
	}
	return &RgbxTokenApprovalIterator{contract: _RgbxToken.contract, event: "Approval", logs: logs, sub: sub}, nil
}

// WatchApproval is a free log subscription operation binding the contract event 0x8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925.
//
// Solidity: event Approval(address indexed owner, address indexed spender, uint256 value)
func (_RgbxToken *RgbxTokenFilterer) WatchApproval(opts *bind.WatchOpts, sink chan<- *RgbxTokenApproval, owner []common.Address, spender []common.Address) (event.Subscription, error) {

	var ownerRule []interface{}
	for _, ownerItem := range owner {
		ownerRule = append(ownerRule, ownerItem)
	}
	var spenderRule []interface{}
	for _, spenderItem := range spender {
		spenderRule = append(spenderRule, spenderItem)
	}

	logs, sub, err := _RgbxToken.contract.WatchLogs(opts, "Approval", ownerRule, spenderRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(RgbxTokenApproval)
				if err := _RgbxToken.contract.UnpackLog(event, "Approval", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseApproval is a log parse operation binding the contract event 0x8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925.
//
// Solidity: event Approval(address indexed owner, address indexed spender, uint256 value)
func (_RgbxToken *RgbxTokenFilterer) ParseApproval(log types.Log) (*RgbxTokenApproval, error) {
	event := new(RgbxTokenApproval)
	if err := _RgbxToken.contract.UnpackLog(event, "Approval", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}

// RgbxTokenTransferIterator is returned from FilterTransfer and is used to iterate over the raw logs and unpacked data for Transfer events raised by the RgbxToken contract.
type RgbxTokenTransferIterator struct {
	Event *RgbxTokenTransfer // Event containing the contract specifics and raw log

	contract *bind.BoundContract // Generic contract to use for unpacking event data
	event    string              // Event name to use for unpacking event data

	logs chan types.Log        // Log channel receiving the found contract events
	sub  ethereum.Subscription // Subscription for errors, completion and termination
	done bool                  // Whether the subscription completed delivering logs
	fail error                 // Occurred error to stop iteration
}

// Next advances the iterator to the subsequent event, returning whether there
// are any more events found. In case of a retrieval or parsing error, false is
// returned and Error() can be queried for the exact failure.
func (it *RgbxTokenTransferIterator) Next() bool {
	// If the iterator failed, stop iterating
	if it.fail != nil {
		return false
	}
	// If the iterator completed, deliver directly whatever's available
	if it.done {
		select {
		case log := <-it.logs:
			it.Event = new(RgbxTokenTransfer)
			if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
				it.fail = err
				return false
			}
			it.Event.Raw = log
			return true

		default:
			return false
		}
	}
	// Iterator still in progress, wait for either a data or an error event
	select {
	case log := <-it.logs:
		it.Event = new(RgbxTokenTransfer)
		if err := it.contract.UnpackLog(it.Event, it.event, log); err != nil {
			it.fail = err
			return false
		}
		it.Event.Raw = log
		return true

	case err := <-it.sub.Err():
		it.done = true
		it.fail = err
		return it.Next()
	}
}

// Error returns any retrieval or parsing error occurred during filtering.
func (it *RgbxTokenTransferIterator) Error() error {
	return it.fail
}

// Close terminates the iteration process, releasing any pending underlying
// resources.
func (it *RgbxTokenTransferIterator) Close() error {
	it.sub.Unsubscribe()
	return nil
}

// RgbxTokenTransfer represents a Transfer event raised by the RgbxToken contract.
type RgbxTokenTransfer struct {
	From  common.Address
	To    common.Address
	Value *big.Int
	Raw   types.Log // Blockchain specific contextual infos
}

// FilterTransfer is a free log retrieval operation binding the contract event 0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef.
//
// Solidity: event Transfer(address indexed from, address indexed to, uint256 value)
func (_RgbxToken *RgbxTokenFilterer) FilterTransfer(opts *bind.FilterOpts, from []common.Address, to []common.Address) (*RgbxTokenTransferIterator, error) {

	var fromRule []interface{}
	for _, fromItem := range from {
		fromRule = append(fromRule, fromItem)
	}
	var toRule []interface{}
	for _, toItem := range to {
		toRule = append(toRule, toItem)
	}

	logs, sub, err := _RgbxToken.contract.FilterLogs(opts, "Transfer", fromRule, toRule)
	if err != nil {
		return nil, err
	}
	return &RgbxTokenTransferIterator{contract: _RgbxToken.contract, event: "Transfer", logs: logs, sub: sub}, nil
}

// WatchTransfer is a free log subscription operation binding the contract event 0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef.
//
// Solidity: event Transfer(address indexed from, address indexed to, uint256 value)
func (_RgbxToken *RgbxTokenFilterer) WatchTransfer(opts *bind.WatchOpts, sink chan<- *RgbxTokenTransfer, from []common.Address, to []common.Address) (event.Subscription, error) {

	var fromRule []interface{}
	for _, fromItem := range from {
		fromRule = append(fromRule, fromItem)
	}
	var toRule []interface{}
	for _, toItem := range to {
		toRule = append(toRule, toItem)
	}

	logs, sub, err := _RgbxToken.contract.WatchLogs(opts, "Transfer", fromRule, toRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(RgbxTokenTransfer)
				if err := _RgbxToken.contract.UnpackLog(event, "Transfer", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// ParseTransfer is a log parse operation binding the contract event 0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef.
//
// Solidity: event Transfer(address indexed from, address indexed to, uint256 value)
func (_RgbxToken *RgbxTokenFilterer) ParseTransfer(log types.Log) (*RgbxTokenTransfer, error) {
	event := new(RgbxTokenTransfer)
	if err := _RgbxToken.contract.UnpackLog(event, "Transfer", log); err != nil {
		return nil, err
	}
	event.Raw = log
	return event, nil
}
