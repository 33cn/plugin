package main

import (
	"encoding/hex"
	"strings"
	"testing"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg"
)

// 33-byte compressed secp256k1 generator; only used to exercise the derivation.
const testTssPubHex = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"

func testRgbSeal(t *testing.T) (user string, pub []byte, pkHex, addr string) {
	t.Helper()
	user = "14KEKbYtKKQm4wMthSK9J4La4nAiidGozt"
	pub, err := hex.DecodeString(testTssPubHex)
	if err != nil {
		t.Fatalf("decode pub: %v", err)
	}
	pk, err := rtypes.DeriveRgbSealPkScript(user, pub)
	if err != nil {
		t.Fatalf("derive pkScript: %v", err)
	}
	addr, err = rtypes.DeriveRgbSealAddress(user, pub, &chaincfg.SigNetParams)
	if err != nil {
		t.Fatalf("derive address: %v", err)
	}
	return user, pub, hex.EncodeToString(pk), addr
}

func TestVerifyPerUserRgbSealAcceptsRegisteredValues(t *testing.T) {
	user, pub, pk, addr := testRgbSeal(t)
	gotPk, gotAddr, err := verifyPerUserRgbSeal(user, pub, pk, addr, &chaincfg.SigNetParams)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !strings.EqualFold(gotPk, pk) || gotAddr != addr {
		t.Fatalf("derived values differ: got %s / %s, want %s / %s", gotPk, gotAddr, pk, addr)
	}
}

func TestVerifyPerUserRgbSealFailsClosed(t *testing.T) {
	user, pub, pk, addr := testRgbSeal(t)

	if _, _, err := verifyPerUserRgbSeal(user, pub, "", addr, &chaincfg.SigNetParams); err == nil {
		t.Fatal("missing pkScript accepted")
	}
	if _, _, err := verifyPerUserRgbSeal(user, pub, pk, "", &chaincfg.SigNetParams); err == nil {
		t.Fatal("missing address accepted")
	}
	if _, _, err := verifyPerUserRgbSeal(user, pub, strings.Repeat("00", 34), addr, &chaincfg.SigNetParams); err == nil {
		t.Fatal("wrong pkScript accepted")
	}
	if _, _, err := verifyPerUserRgbSeal(user, pub, pk, "tb1qwrong", &chaincfg.SigNetParams); err == nil {
		t.Fatal("wrong address accepted")
	}
	otherUser := "1JRNjdEqp4LJ5fqycUBm9ayCKSeeskgMKR"
	if _, _, err := verifyPerUserRgbSeal(otherUser, pub, pk, addr, &chaincfg.SigNetParams); err == nil {
		t.Fatal("seal for another user accepted")
	}
}
