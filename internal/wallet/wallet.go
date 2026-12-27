// Package wallet implements Sign-In with Ethereum (EIP-4361) for MetaMask and
// other injected wallets: the server composes the message, the wallet signs it
// with personal_sign (EIP-191), and the server recovers the signer.
//
// The message format matches the VetoProtocol dashboard's, so a person sees
// the same wording in their wallet across VetoProtocol products.
package wallet

import (
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

var addressPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// ValidAddress reports whether s is a 20-byte hex Ethereum address.
func ValidAddress(s string) bool { return addressPattern.MatchString(s) }

// Message returns the exact text the wallet is asked to sign. It is built only
// here: a message the client composed would be a message the client chose.
func Message(domain, address, nonce string, issuedAt time.Time) string {
	return strings.Join([]string{
		domain + " wants you to sign in with your Ethereum account:",
		address,
		"",
		"Sign in to VetoProtocol Sandbox. Signing proves you control this wallet; it costs nothing and sends no transaction.",
		"",
		"URI: https://" + domain,
		"Version: 1",
		"Chain ID: 1",
		"Nonce: " + nonce,
		"Issued At: " + issuedAt.UTC().Format(time.RFC3339),
	}, "\n")
}

func keccak256(data ...[]byte) []byte {
	h := sha3.NewLegacyKeccak256()
	for _, d := range data {
		h.Write(d)
	}
	return h.Sum(nil)
}

// personalHash is the EIP-191 hash that personal_sign signs.
func personalHash(message string) []byte {
	prefix := fmt.Sprintf("\x19Ethereum Signed Message:\n%d", len(message))
	return keccak256([]byte(prefix), []byte(message))
}

// AddressFromPublicKey returns the checksum-free, lowercase address of an
// uncompressed secp256k1 public key (65 bytes, 0x04 prefix).
func AddressFromPublicKey(uncompressed []byte) string {
	return "0x" + hex.EncodeToString(keccak256(uncompressed[1:])[12:])
}

// Sign produces a personal_sign signature (0x-prefixed r‖s‖v) the way a wallet
// would. Used by tests and tools; the server itself never signs.
func Sign(key *secp256k1.PrivateKey, message string) string {
	compact := ecdsa.SignCompact(key, personalHash(message), false) // [27+recid, r, s]
	eth := append(compact[1:], compact[0])                          // r, s, v
	return "0x" + hex.EncodeToString(eth)
}

// Recover returns the lowercase address that produced signature (0x-prefixed
// hex r‖s‖v, as returned by personal_sign) over message.
func Recover(message, signature string) (string, error) {
	sig, err := hex.DecodeString(strings.TrimPrefix(signature, "0x"))
	if err != nil || len(sig) != 65 {
		return "", errors.New("signature must be 65 bytes of hex")
	}
	v := sig[64]
	if v >= 27 {
		v -= 27
	}
	if v > 1 {
		return "", errors.New("invalid signature recovery id")
	}
	// decred's compact format is [27+recid, r, s].
	compact := append([]byte{27 + v}, sig[:64]...)
	pub, _, err := ecdsa.RecoverCompact(compact, personalHash(message))
	if err != nil {
		return "", fmt.Errorf("recover signer: %w", err)
	}
	return AddressFromPublicKey(pub.SerializeUncompressed()), nil
}
