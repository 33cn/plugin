package depositrequest

import (
	"errors"
	"testing"

	"github.com/33cn/chain33/common/address"
	// Registers the default (btc) address driver for address derivation.
	_ "github.com/33cn/chain33/system/address/btc"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
)

const testChainTitle = "user.p.test."

func signedRequest(t *testing.T) (Request, []byte, []byte) {
	t.Helper()
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatalf("new key: %v", err)
	}
	pub := priv.PubKey().SerializeCompressed()
	req := Request{
		RequestID:   "req-1",
		Chain33Addr: address.PubKeyToAddr(-1, pub),
		AssetSymbol: "RGB20_USDT",
		Amount:      100_000,
		Timestamp:   1_700_000_000,
	}
	sig := ecdsa.Sign(priv, MessageHash(testChainTitle, req)).Serialize()
	return req, pub, sig
}

// verifyV1 is the only production path: the caller must name the scheme explicitly.
func verifyV1(chainTitle string, r Request, pub, sig []byte) error {
	return VerifyWithScheme(SchemeSecp256k1DER, chainTitle, r, pub, sig)
}

func TestVerifyAcceptsAValidRequest(t *testing.T) {
	req, pub, sig := signedRequest(t)
	if err := verifyV1(testChainTitle, req, pub, sig); err != nil {
		t.Fatalf("VerifyWithScheme: %v", err)
	}
}

func TestVerifyRejectsMissingOrUnknownScheme(t *testing.T) {
	req, pub, sig := signedRequest(t)
	for _, scheme := range []Scheme{"", "pq-leansphincs-v1", "secp256k1-der-v2"} {
		if err := VerifyWithScheme(scheme, testChainTitle, req, pub, sig); !errors.Is(err, ErrUnsupportedScheme) {
			t.Fatalf("scheme %q: err = %v, want ErrUnsupportedScheme", scheme, err)
		}
	}
}

func TestVerifyRejectsTampering(t *testing.T) {
	req, pub, sig := signedRequest(t)

	tamperedAmount := req
	tamperedAmount.Amount++
	if err := verifyV1(testChainTitle, tamperedAmount, pub, sig); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("amount tampered: err = %v, want ErrInvalidSignature", err)
	}

	tamperedAddr := req
	tamperedAddr.Chain33Addr = address.PubKeyToAddr(-1, pub) // same key: must pass; then a foreign one
	if err := verifyV1(testChainTitle, tamperedAddr, pub, sig); err != nil {
		t.Fatalf("same address: %v", err)
	}
	other, _, _ := signedRequest(t)
	tamperedAddr.Chain33Addr = other.Chain33Addr
	if err := verifyV1(testChainTitle, tamperedAddr, pub, sig); err == nil {
		t.Fatal("foreign address accepted")
	}

	if err := verifyV1("user.p.other.", req, pub, sig); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("chain title tampered: err = %v, want ErrInvalidSignature", err)
	}

	if err := verifyV1(testChainTitle, req, pub, []byte("not-a-signature")); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("bad signature encoding: err = %v", err)
	}
}

func TestVerifyRejectsAForeignKey(t *testing.T) {
	req, _, sig := signedRequest(t)
	other, otherPub, _ := signedRequest(t)
	_ = other
	if err := verifyV1(testChainTitle, req, otherPub, sig); err == nil {
		t.Fatal("signature accepted with another key")
	}
}

func TestVerifyRejectsABadShape(t *testing.T) {
	req, pub, sig := signedRequest(t)
	bad := req
	bad.Amount = 0
	if err := verifyV1(testChainTitle, bad, pub, sig); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("zero amount: err = %v", err)
	}
	bad = req
	bad.RequestID = "has space"
	if err := verifyV1(testChainTitle, bad, pub, sig); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("request id charset: err = %v", err)
	}
	if err := verifyV1(testChainTitle, req, pub[:32], sig); !errors.Is(err, ErrInvalidPubKey) {
		t.Fatalf("short pubkey: err = %v", err)
	}
	if err := verifyV1(testChainTitle, req, pub, nil); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("empty signature: err = %v", err)
	}
}

// TestVerifyRequiresExactV1Encodings pins the fail-closed shape: only a 33-byte compressed
// secp256k1 key and canonical DER signature are v1. Trailing bytes or alternate encodings must
// not be normalized into a valid-looking request.
func TestVerifyRequiresExactV1Encodings(t *testing.T) {
	req, pub, sig := signedRequest(t)

	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatalf("new key: %v", err)
	}
	uncompressed := priv.PubKey().SerializeUncompressed()
	if len(uncompressed) == CompressedPubKeyLen {
		t.Fatalf("test setup: uncompressed key length = %d", len(uncompressed))
	}
	if err := verifyV1(testChainTitle, req, uncompressed, sig); !errors.Is(err, ErrInvalidPubKey) {
		t.Fatalf("uncompressed pubkey: err = %v, want ErrInvalidPubKey", err)
	}

	trailing := append(append([]byte(nil), sig...), 0x00)
	if err := verifyV1(testChainTitle, req, pub, trailing); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("DER with trailing byte: err = %v, want ErrInvalidSignature", err)
	}

	compact := make([]byte, 64)
	if err := verifyV1(testChainTitle, req, pub, compact); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("64-byte compact signature: err = %v, want ErrInvalidSignature", err)
	}
}

func TestCanonicalMessageIsUnambiguous(t *testing.T) {
	a := Request{RequestID: "a", Chain33Addr: "b", AssetSymbol: "c", Amount: 1, Timestamp: 2}
	b := Request{RequestID: "a\nb", Chain33Addr: "c", AssetSymbol: "1", Amount: 2, Timestamp: 2}
	// b is rejected by Validate, and its raw encoding must not collide with a's.
	if string(CanonicalMessage("t", a)) == string(CanonicalMessage("t", b)) {
		t.Fatal("canonical messages collide")
	}
	if err := b.Validate(); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("newline in request id accepted: %v", err)
	}
}

// TestValidateRejectsNewlines pins the CanonicalMessage field-separator invariant: no request
// field may embed \n or \r, so field contents cannot shift into a different field boundary.
func TestValidateRejectsNewlines(t *testing.T) {
	base := Request{RequestID: "req-1", Chain33Addr: "addr", AssetSymbol: "RGB20_USDT", Amount: 1, Timestamp: 2}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid baseline rejected: %v", err)
	}
	for _, bad := range []Request{
		{RequestID: "req-1", Chain33Addr: "addr", AssetSymbol: "RGB20\nUSDT", Amount: 1, Timestamp: 2},
		{RequestID: "req-1", Chain33Addr: "addr", AssetSymbol: "RGB20\rUSDT", Amount: 1, Timestamp: 2},
		{RequestID: "req-1", Chain33Addr: "addr\nsym", AssetSymbol: "RGB20_USDT", Amount: 1, Timestamp: 2},
	} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("newline in %+v accepted: %v", bad, err)
		}
	}
}
