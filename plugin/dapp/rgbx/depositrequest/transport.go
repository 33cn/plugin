package depositrequest

import (
	"encoding/json"
	"fmt"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/crypto/secp256k1"
)

// WireScheme is optional only for historical JSON envelopes. A present
// scheme (including null or an empty string) must explicitly select v1.
type WireScheme string

func (s *WireScheme) UnmarshalJSON(data []byte) error {
	var scheme Scheme
	if err := json.Unmarshal(data, &scheme); err != nil || scheme != SchemeSecp256k1DER {
		return fmt.Errorf("%w: expected %q", ErrUnsupportedScheme, SchemeSecp256k1DER)
	}
	*s = WireScheme(scheme)
	return nil
}

// CheckV1Recipient applies at ingress, not during historical block replay.
// Never manufacture a PQ account by hashing a compressed ECDSA key.
func CheckV1Recipient(addr string) error {
	id, err := address.GetAddressType(addr)
	if err != nil || !address.CanPubKeyToAddr(id) {
		return ErrUnsupportedAddr
	}
	if binding := address.GetCryptoID(id); binding != 0 && binding != secp256k1.ID {
		return fmt.Errorf("%w: recipient incompatible with %s", ErrUnsupportedAddr, SchemeSecp256k1DER)
	}
	return nil
}
