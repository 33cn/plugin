package types

import (
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/address/btc"
	"github.com/33cn/chain33/system/address/eth"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
)

// TicketSignID returns the supported ticket wallet/CLI signing profile, not
// a consensus restriction on other historical transaction types.
func TicketSignID(addr string) (int32, error) {
	id, err := address.GetAddressType(addr)
	if err != nil {
		return 0, err
	}
	switch id {
	case btc.NormalAddressID, eth.ID:
		return types.EncodeSignID(types.SECP256K1, id), nil
	case pq.AddressID:
		return types.EncodeSignID(leansphincs.ID, id), nil
	default:
		return 0, types.ErrNotSupport
	}
}
