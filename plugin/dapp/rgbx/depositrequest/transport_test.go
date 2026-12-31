package depositrequest

import (
	"encoding/json"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/stretchr/testify/require"
)

func TestV1Envelope(t *testing.T) {
	var in struct {
		Scheme WireScheme `json:"scheme,omitempty"`
	}
	require.NoError(t, json.Unmarshal([]byte(`{}`), &in))
	require.NoError(t, json.Unmarshal([]byte(`{"scheme":"secp256k1-der-v1"}`), &in))
	for _, s := range []string{`null`, `""`, `"pq"`, `17`} {
		require.ErrorIs(t, json.Unmarshal([]byte(`{"scheme":`+s+`}`), &in), ErrUnsupportedScheme)
	}
	require.ErrorIs(t, CheckV1Recipient(address.PubKeyToAddr(pq.AddressID, make([]byte, 32))), ErrUnsupportedAddr)
}
