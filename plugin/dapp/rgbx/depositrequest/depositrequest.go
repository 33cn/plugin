// Package depositrequest defines the user-signed deposit request.
//
// The request travels off chain (user -> gateway -> bridge) and is carried on chain later, inside
// the mint transaction. Keeping the canonical encoding and the verification here means the
// gateway, the bridge and the executor all agree on exactly what was signed.
//
// What the signature binds:
//   - the chain title, so a request signed for one chain cannot be replayed on another;
//   - the request id, so the mint can reject a replay of the same request;
//   - the chain33 address that will receive the minted asset;
//   - the asset symbol and amount, so neither the bridge nor the gateway can redirect or resize
//     the mint;
//   - a timestamp, which is recorded for audit (it is not an expiry).
//
// The key management (who holds the private key) is outside this package: callers only produce
// and verify the signature.
//
// The signature scheme is explicit at the verification boundary. VerifyWithScheme rejects an
// empty or unknown scheme before parsing any key or signature, so a future post-quantum scheme
// can never be silently verified as secp256k1. Only SchemeSecp256k1DER is implemented today;
// a future scheme must add its own Scheme value and include the scheme in the signed
// payload/domain (the v1 canonical message does not carry a scheme field).
package depositrequest

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/33cn/chain33/common/address"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
)

const (
	// Domain separates this message from every other use of the same key (notably transaction
	// signatures). Changing it invalidates every previously signed request.
	Domain = "rgbx-deposit-request:v1"
	// CompressedPubKeyLen is the only accepted public key form (33 bytes).
	CompressedPubKeyLen = 33
	// MaxRequestIDLen bounds the request id carried in the mint payload.
	MaxRequestIDLen = 64
	// MaxSymbolLen mirrors the asset-symbol bound used by the executor.
	MaxSymbolLen = 32
)

// Scheme names a signature scheme explicitly. The zero value ("") is not a valid scheme: a
// caller that forgets to name one must fail closed rather than fall through to secp256k1.
type Scheme string

const (
	// SchemeSecp256k1DER is the frozen v1 scheme: a 33-byte compressed secp256k1 public key and
	// a canonical DER-encoded ECDSA signature over sha256(CanonicalMessage).
	SchemeSecp256k1DER Scheme = "secp256k1-der-v1"
)

var (
	ErrInvalidRequest    = errors.New("invalid deposit request")
	ErrInvalidPubKey     = errors.New("invalid deposit request public key")
	ErrInvalidSignature  = errors.New("invalid deposit request signature")
	ErrAddressMismatch   = errors.New("deposit request signature does not match the address")
	ErrUnsupportedAddr   = errors.New("deposit request address is not decodable")
	ErrUnsupportedScheme = errors.New("unsupported deposit request signature scheme")
)

// Request is the canonical content of a deposit request. The signature covers every field.
type Request struct {
	RequestID   string
	Chain33Addr string
	AssetSymbol string
	Amount      int64
	Timestamp   int64
}

// Validate checks the shape of the fields. It does not check the signature.
func (r Request) Validate() error {
	if r.RequestID == "" || len(r.RequestID) > MaxRequestIDLen || !isRequestIDCharset(r.RequestID) {
		return fmt.Errorf("%w: request id %q", ErrInvalidRequest, r.RequestID)
	}
	if r.Chain33Addr == "" {
		return fmt.Errorf("%w: empty address", ErrInvalidRequest)
	}
	if strings.ContainsAny(r.Chain33Addr, "\r\n") {
		return fmt.Errorf("%w: address %q", ErrInvalidRequest, r.Chain33Addr)
	}
	if r.AssetSymbol == "" || len(r.AssetSymbol) > MaxSymbolLen || strings.ContainsAny(r.AssetSymbol, "\r\n") {
		return fmt.Errorf("%w: asset symbol %q", ErrInvalidRequest, r.AssetSymbol)
	}
	if r.Amount <= 0 {
		return fmt.Errorf("%w: amount %d", ErrInvalidRequest, r.Amount)
	}
	// Timestamp is audit data; 0 is not a valid unix time.
	if r.Timestamp <= 0 {
		return fmt.Errorf("%w: timestamp %d", ErrInvalidRequest, r.Timestamp)
	}
	return nil
}

// CanonicalMessage returns the exact bytes the user signs.
//
// Every field is newline terminated and validated to contain no newline, so no combination of
// field contents can produce the same message as a different request.
func CanonicalMessage(chainTitle string, r Request) []byte {
	return []byte(strings.Join([]string{
		Domain,
		chainTitle,
		r.RequestID,
		r.Chain33Addr,
		r.AssetSymbol,
		strconv.FormatInt(r.Amount, 10),
		strconv.FormatInt(r.Timestamp, 10),
	}, "\n"))
}

// VerifyWithScheme checks that signature over the canonical message was produced by the key
// behind r.Chain33Addr under the named scheme. The scheme check happens before any key or
// signature parsing: an empty or unknown scheme is rejected, never tried as secp256k1.
func VerifyWithScheme(scheme Scheme, chainTitle string, r Request, pubKey, signature []byte) error {
	switch scheme {
	case SchemeSecp256k1DER:
		return verifySecp256k1DER(chainTitle, r, pubKey, signature)
	default:
		return fmt.Errorf("%w: %q", ErrUnsupportedScheme, scheme)
	}
}

// verifySecp256k1DER is the frozen v1 verifier. It accepts exactly the v1 shape:
// a 33-byte compressed secp256k1 key and a canonical DER ECDSA signature. Both inputs are
// re-serialized and compared with the original bytes so trailing bytes or alternative
// encodings are rejected instead of being normalized into a valid-looking v1 request.
func verifySecp256k1DER(chainTitle string, r Request, pubKey, signature []byte) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if len(pubKey) != CompressedPubKeyLen {
		return fmt.Errorf("%w: length %d", ErrInvalidPubKey, len(pubKey))
	}
	pub, err := btcec.ParsePubKey(pubKey)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPubKey, err)
	}
	if !bytes.Equal(pub.SerializeCompressed(), pubKey) {
		return fmt.Errorf("%w: not a compressed secp256k1 key", ErrInvalidPubKey)
	}
	sig, err := ecdsa.ParseDERSignature(signature)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}
	if !bytes.Equal(sig.Serialize(), signature) {
		return fmt.Errorf("%w: not a canonical DER signature", ErrInvalidSignature)
	}
	if !sig.Verify(MessageHash(chainTitle, r), pub) {
		return ErrInvalidSignature
	}
	addrType, err := address.GetAddressType(r.Chain33Addr)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnsupportedAddr, err)
	}
	if derived := address.PubKeyToAddr(addrType, pubKey); derived != r.Chain33Addr {
		return fmt.Errorf("%w: signed key belongs to %s", ErrAddressMismatch, derived)
	}
	return nil
}

// MessageHash returns sha256(CanonicalMessage). The chain33 secp256k1 signer signs this hash, and
// the executor verifies over the same value.
func MessageHash(chainTitle string, r Request) []byte {
	sum := sha256.Sum256(CanonicalMessage(chainTitle, r))
	return sum[:]
}

func isRequestIDCharset(s string) bool {
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}
