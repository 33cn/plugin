package neutrino

import (
	"bytes"
	"strings"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	"github.com/stretchr/testify/require"
)

const testCommitPrivKey = "0xcc38546e9e659d15e6b4893f0ab32a06d103931a8230b0bde71459d2b27d6944"

func testCommitKey(t *testing.T) crypto.PrivKey {
	t.Helper()
	_, key, err := getPrivKey(secp256k1.Name, testCommitPrivKey)
	require.NoError(t, err)
	return key
}

func testCommitAddr(t *testing.T, key crypto.PrivKey) string {
	t.Helper()
	return address.PubKeyToAddr(-1, key.PubKey().Bytes())
}

// TestCommitSignerV1FeeMatchesGetRealFee pins the compatibility requirement: for an unsigned
// v1 transaction the seam must quote exactly what Transaction.GetRealFee quoted.
func TestCommitSignerV1FeeMatchesGetRealFee(t *testing.T) {
	key := testCommitKey(t)
	addr := testCommitAddr(t, key)
	signer, err := newCommitSigner(addr)
	require.NoError(t, err)
	signer.setKey(key)
	require.Equal(t, commitSignatureBytesV1, signer.EstimatedSignatureBytes())

	tx := &types.Transaction{Execer: []byte("lightclient"), Payload: []byte("payload")}
	want, err := tx.GetRealFee(100_000)
	require.NoError(t, err)
	got, err := signer.EstimateFee(tx, 100_000)
	require.NoError(t, err)
	require.Equal(t, want, got)

	// A signed transaction already carries its signature in Size(tx); no extra allowance.
	require.NoError(t, signer.Sign(tx))
	want, err = tx.GetRealFee(100_000)
	require.NoError(t, err)
	got, err = signer.EstimateFee(tx, 100_000)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// TestFeeForSizeSyntheticPQSignature pins the 9-segment quote for a 7,740-byte PQ signature.
func TestFeeForSizeSyntheticPQSignature(t *testing.T) {
	got, err := feeForSize(300, 7740, 100_000)
	require.NoError(t, err)
	require.Equal(t, int64(9)*100_000, got, "300-byte tx + 7,740-byte signature = 9 segments")
}

func TestCommitSignerRejectsUnsupportedAddressDriver(t *testing.T) {
	// The utxo address driver validates "<txid>:<vout>" but is not a signing account.
	_, err := newCommitSigner(strings.Repeat("0", 64) + ":0")
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported address driver")
}

func TestCommitSignerRejectsMismatchedKey(t *testing.T) {
	key := testCommitKey(t)
	addr := testCommitAddr(t, key)

	_, other, err := getPrivKey(secp256k1.Name, "0x"+strings.Repeat("0", 63)+"1")
	require.NoError(t, err)

	signer, err := newCommitSigner(addr)
	require.NoError(t, err)
	signer.setKey(other)
	err = signer.Sign(&types.Transaction{Execer: []byte("lightclient")})
	require.Error(t, err)
	require.Contains(t, err.Error(), "not derived")
}

// TestCommitSignerV1BytesMatchLegacySigner proves the seam is byte-identical to the previous
// EncodeSignID(secp256k1.ID, addressType) + tx.Sign path.
func TestCommitSignerV1BytesMatchLegacySigner(t *testing.T) {
	key := testCommitKey(t)
	addr := testCommitAddr(t, key)
	addressType, err := address.GetAddressType(addr)
	require.NoError(t, err)

	signer, err := newCommitSigner(addr)
	require.NoError(t, err)
	signer.setKey(key)

	legacy := &types.Transaction{Execer: []byte("lightclient"), Payload: []byte("payload")}
	seamed := &types.Transaction{Execer: []byte("lightclient"), Payload: []byte("payload")}

	legacy.Sign(types.EncodeSignID(secp256k1.ID, addressType), key)
	require.NoError(t, signer.Sign(seamed))

	require.Equal(t, legacy.From(), seamed.From())
	require.True(t, bytes.Equal(types.Encode(legacy), types.Encode(seamed)),
		"v1 signer seam must produce the same transaction bytes")
}
