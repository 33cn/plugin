package chain33tx

import (
	"fmt"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/address/btc"
	"github.com/33cn/chain33/system/address/eth"
	ethcommon "github.com/ethereum/go-ethereum/common"
)

// LegacyRecipient guards bridges whose 20-byte wire type cannot carry
// an address version. Only the original, normal BTC format round trips.
func LegacyRecipient(addr string) error {
	parsed, err := address.NewBtcAddress(addr)
	if err != nil || parsed.Version != address.NormalVer {
		return fmt.Errorf("bridge requires a legacy Chain33 BTC address; pq-v2 cannot be converted to 20 bytes")
	}
	return nil
}

// NativeRecipient keeps x2ethereum's existing string representation, without
// assuming that a deployed bridge supports a new destination account type.
func NativeRecipient(addr string) error {
	id, err := address.GetAddressType(addr)
	if err != nil || (id != btc.NormalAddressID && id != btc.MultiSignAddressID && id != eth.ID) {
		return fmt.Errorf("unsupported Chain33 bridge recipient: pq-v2 settlement is not enabled")
	}
	return nil
}

func EthereumRecipient(addr string) error {
	if !ethcommon.IsHexAddress(addr) || ethcommon.HexToAddress(addr) == (ethcommon.Address{}) {
		return fmt.Errorf("bridge requires a nonzero 20-byte Ethereum address; pq-v2 is not supported")
	}
	return nil
}
