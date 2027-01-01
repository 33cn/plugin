package common

import (
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/types"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
)

// ParseCaller handles explicit RPC callers independently of driver activation.
// Do not pass a 32-byte PQ address hash through Address.SetBytes (truncation).
func ParseCaller(s string) (*Address, error) {
	if address.MustLoadDriver(pq.AddressID).ValidateAddr(s) == nil {
		return nil, evmtypes.ErrUnsupportedPQCaller
	}
	a := StringToAddress(s)
	if a == nil {
		return nil, types.ErrInvalidAddress
	}
	return a, nil
}
