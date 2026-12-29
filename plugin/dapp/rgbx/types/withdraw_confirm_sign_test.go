package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWithdrawConfirmSignDigest pins the exact domain-separated encoding and its binding:
// every field changes the digest, field boundaries are unambiguous, and an empty
// consignmentHash differs from a 32-byte zero hash.
func TestWithdrawConfirmSignDigest(t *testing.T) {
	burn := bytes.Repeat([]byte{0x01}, 32)
	btcTxid := bytes.Repeat([]byte{0x02}, 32)
	consignment := bytes.Repeat([]byte{0x03}, ConsignmentHashLen)

	digest := WithdrawConfirmSignDigest(burn, btcTxid, consignment)
	require.Len(t, digest, sha256.Size)

	// Exact encoding: sha256(domain || 0x00 || u32be(len)||field ...).
	h := sha256.New()
	h.Write([]byte(WithdrawConfirmSignDomain))
	h.Write([]byte{0})
	for _, field := range [][]byte{burn, btcTxid, consignment} {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(field)))
		h.Write(l[:])
		h.Write(field)
	}
	require.Equal(t, h.Sum(nil), digest)

	// Domain separation from the other cross-chain signing flows.
	require.NotEqual(t, "rgbx/deposit/v1", WithdrawConfirmSignDomain)
	require.NotEqual(t, "rgbx/unlock/v1", WithdrawConfirmSignDomain)

	// An empty consignmentHash is unambiguous vs 32 zero bytes.
	require.NotEqual(t,
		WithdrawConfirmSignDigest(burn, btcTxid, nil),
		WithdrawConfirmSignDigest(burn, btcTxid, make([]byte, ConsignmentHashLen)))

	// Field boundaries: moving a byte between fields changes the digest.
	require.NotEqual(t,
		WithdrawConfirmSignDigest([]byte{1, 2}, []byte{3}, nil),
		WithdrawConfirmSignDigest([]byte{1}, []byte{2, 3}, nil))

	for name, mutate := range map[string]func() []byte{
		"burnTxHash":      func() []byte { return WithdrawConfirmSignDigest([]byte{0x09}, btcTxid, consignment) },
		"btcTxid":         func() []byte { return WithdrawConfirmSignDigest(burn, []byte{0x09}, consignment) },
		"consignmentHash": func() []byte { return WithdrawConfirmSignDigest(burn, btcTxid, []byte{0x09}) },
	} {
		t.Run(name, func(t *testing.T) {
			require.NotEqual(t, digest, mutate())
		})
	}
}
