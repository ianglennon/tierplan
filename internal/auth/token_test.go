// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/auth"
)

// seqReader yields the bytes 0, 1, 2, ... 31, so a token minted from it is the
// same on every run.
func seqReader() *bytes.Reader {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(i)
	}
	return bytes.NewReader(b)
}

// flip returns s with the byte at i replaced by c.
func flip(s string, i int, c byte) string { return s[:i] + string(c) + s[i+1:] }

func TestTokenFormat(t *testing.T) {
	t.Run("a fixed reader gives a stable 53 character value", func(t *testing.T) {
		// Both literals were worked out independently of the Go code (base62 of the
		// 256-bit secret, then the CRC32-IEEE of the first 47 characters), so they
		// pin the D-01 format for good.
		zero, err := auth.NewToken(auth.PrefixPersonal, bytes.NewReader(make([]byte, 32)))
		if err != nil {
			t.Fatal(err)
		}
		if want := "tpu_00000000000000000000000000000000000000000001kc6wA"; zero != want {
			t.Fatalf("all-zero token = %q, want %q", zero, want)
		}
		seq, err := auth.NewToken(auth.PrefixService, seqReader())
		if err != nil {
			t.Fatal(err)
		}
		if want := "tps_003AuLtjc7TJLctqJ2Unu3mfAGcxg9lrkrCWgKbidLF2chUS3"; seq != want {
			t.Fatalf("sequence token = %q, want %q", seq, want)
		}
		if len(zero) != auth.TokenLength || len(seq) != auth.TokenLength {
			t.Fatalf("lengths %d and %d, want %d", len(zero), len(seq), auth.TokenLength)
		}
	})

	t.Run("1000 random tokens are distinct and well formed", func(t *testing.T) {
		seen := make(map[string]bool, 1000)
		for i := 0; i < 1000; i++ {
			tok, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(tok, auth.PrefixPersonal) {
				t.Fatalf("token does not start with %s", auth.PrefixPersonal)
			}
			if err := auth.CheckToken(tok); err != nil {
				t.Fatalf("a minted token fails CheckToken: %v", err)
			}
			if seen[tok] {
				t.Fatal("two minted tokens are equal")
			}
			seen[tok] = true
		}
	})

	t.Run("a prefix other than the two is refused", func(t *testing.T) {
		for _, p := range []string{"", "tpx_", "TPU_", "tpu", "tpu_x", "tp_"} {
			if _, err := auth.NewToken(p, rand.Reader); err == nil {
				t.Fatalf("NewToken accepted the prefix %q", p)
			}
		}
	})

	t.Run("a short reader is an error", func(t *testing.T) {
		if _, err := auth.NewToken(auth.PrefixPersonal, bytes.NewReader(make([]byte, 31))); err == nil {
			t.Fatal("NewToken accepted 31 bytes of randomness")
		}
	})

	good, err := auth.NewToken(auth.PrefixPersonal, seqReader())
	if err != nil {
		t.Fatal(err)
	}
	service, err := auth.NewToken(auth.PrefixService, seqReader())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("CheckToken accepts both prefixes", func(t *testing.T) {
		for _, tok := range []string{good, service} {
			if err := auth.CheckToken(tok); err != nil {
				t.Fatalf("CheckToken(%s...) = %v", tok[:4], err)
			}
		}
	})

	refused := map[string]string{
		"length 52":                    good[:52],
		"length 54":                    good + "0",
		"empty":                        "",
		"a bare prefix":                "tpu_",
		"a flipped checksum character": flip(good, 52, otherThan(good[52])),
		"a flipped secret character":   flip(good, 10, otherThan(good[10])),
		"a case flip in the secret":    caseFlipFirstLetter(good, 4, 47),
		"a non-ASCII byte":             good[:20] + "é" + good[22:],
		"a raw 0xff byte":              good[:20] + "\xff" + good[21:],
		"an embedded space":            flip(good, 25, ' '),
		"a trailing newline":           good[:52] + "\n",
		"an unknown prefix":            "tpx_" + good[4:],
		"an upper-case prefix":         "TPU_" + good[4:],
		"a symbol in the secret":       flip(good, 12, '-'),
	}
	for name, tok := range refused {
		t.Run("CheckToken refuses "+name, func(t *testing.T) {
			err := auth.CheckToken(tok)
			if !errors.Is(err, auth.ErrTokenShape) {
				t.Fatalf("CheckToken = %v, want ErrTokenShape", err)
			}
		})
	}

	t.Run("TokenHint is the prefix and the last four characters", func(t *testing.T) {
		if got, want := auth.TokenHint(good), "tpu_…"+good[len(good)-4:]; got != want {
			t.Fatalf("TokenHint = %q, want %q", got, want)
		}
		if got := auth.TokenHint("tpu_"); got != "" {
			t.Fatalf("TokenHint of a bare prefix = %q, want empty", got)
		}
	})

	t.Run("HashToken is the SHA-256 of the whole token", func(t *testing.T) {
		h := auth.HashToken(good)
		sum := sha256.Sum256([]byte(good))
		if len(h) != 32 || !bytes.Equal(h, sum[:]) {
			t.Fatalf("HashToken is not sha256 of the token")
		}
		if bytes.Equal(h, auth.HashToken(good[4:])) {
			t.Fatal("the hash ignores the prefix")
		}
	})

	t.Run("HasTokenMarker", func(t *testing.T) {
		yes := []string{"tpu_x", "tps_x", good, service}
		no := []string{"Tpu_", "TPS_x", "tp_", "", "eyJ", " tpu_x", "tpu"}
		for _, v := range yes {
			if !auth.HasTokenMarker(v) {
				t.Errorf("HasTokenMarker(%q) = false", v)
			}
		}
		for _, v := range no {
			if auth.HasTokenMarker(v) {
				t.Errorf("HasTokenMarker(%q) = true", v)
			}
		}
	})
}

// otherThan returns a base62 character different from c.
func otherThan(c byte) byte {
	if c == 'x' {
		return 'y'
	}
	return 'x'
}

// caseFlipFirstLetter flips the case of the first letter of s in [from, to).
func caseFlipFirstLetter(s string, from, to int) string {
	for i := from; i < to; i++ {
		switch c := s[i]; {
		case c >= 'a' && c <= 'z':
			return flip(s, i, c-'a'+'A')
		case c >= 'A' && c <= 'Z':
			return flip(s, i, c-'A'+'a')
		}
	}
	return s
}
