// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/big"
	"strings"
)

// The token format is fixed for good (Phase 40, D-01): a marker prefix, 43 base62
// characters carrying 256 random bits, and 6 base62 characters of the CRC32-IEEE
// of the first 47 characters, 53 characters in all. The checksum lets a scanner
// and the server tell a mistyped or truncated token from an unknown one without a
// database read; it is not a secret and adds no strength.
const (
	// PrefixPersonal marks a personal API token, one a person owns.
	PrefixPersonal = "tpu_"
	// PrefixService marks a token whose owner is a service account. The token
	// service picks the prefix from the owner's kind; authentication does not read
	// it, because the owner's kind is immutable and decides what the row is.
	PrefixService = "tps_"
	// TokenLength is the length of every token, prefix and checksum included.
	TokenLength = 53

	tokenSecretLength   = 43
	tokenChecksumLength = 6
	tokenSecretBytes    = 32
	tokenPrefixLength   = 4
	tokenBase           = 62
)

// ErrTokenShape is returned by CheckToken for every shape failure (length,
// prefix, alphabet, checksum), so a caller cannot tell which rule a guess broke.
var ErrTokenShape = errors.New("auth: not a well-formed API token")

// NewToken mints a token with the given prefix (PrefixPersonal or PrefixService)
// from 32 bytes read from rnd. Production passes crypto/rand.Reader; a test may
// pass a deterministic reader. The raw value is returned once and never stored:
// the table keeps HashToken and TokenHint.
func NewToken(prefix string, rnd io.Reader) (string, error) {
	if prefix != PrefixPersonal && prefix != PrefixService {
		return "", fmt.Errorf("auth: unknown token prefix %q", prefix)
	}
	buf := make([]byte, tokenSecretBytes)
	if _, err := io.ReadFull(rnd, buf); err != nil {
		return "", fmt.Errorf("auth: read token randomness: %w", err)
	}
	secret := padBase62(new(big.Int).SetBytes(buf), tokenSecretLength)
	head := prefix + secret
	return head + padBase62(new(big.Int).SetUint64(uint64(crc32.ChecksumIEEE([]byte(head)))), tokenChecksumLength), nil
}

// CheckToken reports whether raw has the shape of a token: exactly TokenLength
// bytes, a known prefix, only [0-9A-Za-z] after it, and a matching checksum. It is
// byte-exact and case-sensitive, so a non-ASCII byte or a space inside the value
// fails. Every failure is ErrTokenShape.
func CheckToken(raw string) error {
	if len(raw) != TokenLength {
		return ErrTokenShape
	}
	if p := raw[:tokenPrefixLength]; p != PrefixPersonal && p != PrefixService {
		return ErrTokenShape
	}
	for i := tokenPrefixLength; i < len(raw); i++ {
		if !isBase62(raw[i]) {
			return ErrTokenShape
		}
	}
	head := raw[:TokenLength-tokenChecksumLength]
	want := padBase62(new(big.Int).SetUint64(uint64(crc32.ChecksumIEEE([]byte(head)))), tokenChecksumLength)
	if raw[TokenLength-tokenChecksumLength:] != want {
		return ErrTokenShape
	}
	return nil
}

// HashToken is the SHA-256 of the whole token, the api_tokens.hash value. Only
// this and TokenHint reach the database.
func HashToken(raw string) []byte {
	sum := sha256.Sum256([]byte(raw))
	return sum[:]
}

// TokenHint is what the UI shows to tell tokens apart: the prefix, an ellipsis and
// the last four characters. It is "" for a value too short to have one.
func TokenHint(raw string) string {
	if len(raw) < tokenPrefixLength+4 {
		return ""
	}
	return raw[:tokenPrefixLength] + "…" + raw[len(raw)-4:]
}

// HasTokenMarker reports whether v starts with a TierPlan token prefix. The prefix
// alone claims a credential for the bearer path (D-02): a value that carries it
// and fails is never retried as a session.
func HasTokenMarker(v string) bool {
	return strings.HasPrefix(v, PrefixPersonal) || strings.HasPrefix(v, PrefixService)
}

func isBase62(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// padBase62 writes n in base 62 (0-9, a-z, A-Z), left-padded with "0" to width.
func padBase62(n *big.Int, width int) string {
	s := n.Text(tokenBase)
	if len(s) >= width {
		return s
	}
	return strings.Repeat("0", width-len(s)) + s
}
