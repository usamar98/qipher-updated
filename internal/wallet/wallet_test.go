package wallet

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

func keyFromHex(t *testing.T, h string) *secp256k1.PrivateKey {
	t.Helper()
	b, err := hex.DecodeString(h)
	if err != nil {
		t.Fatal(err)
	}
	return secp256k1.PrivKeyFromBytes(b)
}

func TestKnownVectors(t *testing.T) {
	// Private key 1 has a well-known Ethereum address.
	key := keyFromHex(t, strings.Repeat("0", 63)+"1")
	if got := AddressFromPublicKey(key.PubKey().SerializeUncompressed()); got != "0x7e5f4552091a69125d5dfcb7b8c2659029395bdf" {
		t.Errorf("address of key 1 = %s", got)
	}
	// EIP-191 hash of "hello world" (ethers.hashMessage).
	if got := hex.EncodeToString(personalHash("hello world")); got != "d9eba16ed0ecae432b71fe008c98cc872bb4cc214d3220a36f365326cf807d68" {
		t.Errorf("personal hash = %s", got)
	}
}

func TestSignRecover(t *testing.T) {
	key := keyFromHex(t, "4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318")
	addr := AddressFromPublicKey(key.PubKey().SerializeUncompressed())
	msg := Message("sandbox.example.com", addr, "abc123", time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC))

	sig := Sign(key, msg)
	got, err := Recover(msg, sig)
	if err != nil || got != addr {
		t.Fatalf("recover = %s, %v; want %s", got, err, addr)
	}

	// Wallets may return v as 0/1 instead of 27/28.
	raw, _ := hex.DecodeString(sig[2:])
	raw[64] -= 27
	if got, _ := Recover(msg, "0x"+hex.EncodeToString(raw)); got != addr {
		t.Errorf("v=0/1 form recovered %s", got)
	}

	if got, _ := Recover(msg+" ", sig); got == addr {
		t.Error("tampered message still recovers the signer")
	}
	for _, bad := range []string{"", "0x1234", "0x" + strings.Repeat("zz", 65)} {
		if _, err := Recover(msg, bad); err == nil {
			t.Errorf("Recover(%q) accepted malformed signature", bad)
		}
	}
}

func TestMessage(t *testing.T) {
	msg := Message("sandbox.example.com", "0xAbC0000000000000000000000000000000000001", "n0nce", time.Unix(0, 0))
	for _, want := range []string{
		"sandbox.example.com wants you to sign in with your Ethereum account:\n0xAbC0000000000000000000000000000000000001\n",
		"URI: https://sandbox.example.com",
		"Nonce: n0nce",
		"Issued At: 1970-01-01T00:00:00Z",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q:\n%s", want, msg)
		}
	}
	if !ValidAddress("0xAbC0000000000000000000000000000000000001") || ValidAddress("0x123") || ValidAddress("abc") {
		t.Error("ValidAddress misclassifies")
	}
}
