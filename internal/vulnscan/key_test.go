// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"errors"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

var hex64 = strings.Repeat("ab12", 16)

func TestParseKeyAccepts(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"linux/arm64/v8", "linux/amd64", "windows/amd64"} {
		k, err := ParseKey("sha256:"+hex64, platform)
		if err != nil {
			t.Errorf("ParseKey(%q): %v", platform, err)
			continue
		}
		if k.Digest != "sha256:"+hex64 || k.Platform != platform {
			t.Errorf("ParseKey(%q) = %+v", platform, k)
		}
	}
}

func TestParseKeyRefuses(t *testing.T) {
	t.Parallel()
	good := "sha256:" + hex64
	cases := []struct{ name, digest, platform string }{
		{"uppercase hex", "sha256:" + strings.ToUpper(hex64), "linux/amd64"},
		{"short digest", "sha256:" + hex64[:63], "linux/amd64"},
		{"long digest", "sha256:" + hex64 + "0", "linux/amd64"},
		{"sha512 prefix", "sha512:" + hex64, "linux/amd64"},
		{"no prefix", hex64, "linux/amd64"},
		{"non hex digit", "sha256:" + hex64[:63] + "g", "linux/amd64"},
		{"empty digest", "", "linux/amd64"},
		{"empty platform", good, ""},
		{"os only", good, "linux"},
		{"uppercase platform", good, "Linux/amd64"},
		{"four parts", good, "linux/amd64/v8/x"},
		{"empty part", good, "linux//v8"},
		{"underscore", good, "linux/arm_64"},
		{"space", good, "linux/amd64 "},
		{"over the cap", good, "linux/" + strings.Repeat("a", scanwire.MaxPlatformLen)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseKey(c.digest, c.platform); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("ParseKey(%q, %q) error = %v, want ErrInvalidKey", c.digest, c.platform, err)
			}
			if _, err := NewKey(c.digest, c.platform); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("NewKey(%q, %q) error = %v, want ErrInvalidKey", c.digest, c.platform, err)
			}
		})
	}
}

func TestKeyValidCatchesLiterals(t *testing.T) {
	t.Parallel()
	if err := (Key{}).Valid(); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("the zero Key is valid: %v", err)
	}
}

func TestKeyTokenRoundTrip(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"linux/arm64/v8", "linux/amd64"} {
		k, err := NewKey("sha256:"+hex64, platform)
		if err != nil {
			t.Fatal(err)
		}
		tok := k.Token()
		want := hex64 + "_" + strings.ReplaceAll(platform, "/", "_")
		if tok != want {
			t.Errorf("Token() = %q, want %q", tok, want)
		}
		back, err := ParseToken(tok)
		if err != nil || back != k {
			t.Errorf("ParseToken(%q) = %+v, %v; want %+v", tok, back, err, k)
		}
	}
}

func TestParseTokenRefuses(t *testing.T) {
	t.Parallel()
	for name, tok := range map[string]string{
		"empty":          "",
		"digest only":    hex64,
		"no arch":        hex64 + "_linux",
		"five parts":     hex64 + "_linux_arm64_v8_x",
		"uppercase":      strings.ToUpper(hex64) + "_linux_amd64",
		"short digest":   hex64[:10] + "_linux_amd64",
		"with a prefix":  "sha256:" + hex64 + "_linux_amd64",
		"slash in token": hex64 + "_linux/amd64",
		"empty part":     hex64 + "__amd64",
	} {
		if _, err := ParseToken(tok); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("%s: ParseToken(%q) error = %v, want ErrInvalidKey", name, tok, err)
		}
	}
}

func TestEnvScope(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"", "shared"} {
		if _, err := EnvScope(id); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("EnvScope(%q) error = %v, want ErrInvalidKey", id, err)
		}
	}
	s, err := EnvScope("0198e5a0-0000-7000-8000-000000000001")
	if err != nil || s != Scope("0198e5a0-0000-7000-8000-000000000001") || s.IsShared() {
		t.Errorf("EnvScope(uuid) = %q, %v", s, err)
	}
	if !ScopeShared.IsShared() {
		t.Error("ScopeShared is not shared")
	}
}

func TestHintOf(t *testing.T) {
	t.Parallel()
	layers := []string{"sha256:" + hex64, "sha256:" + strings.Repeat("cd34", 16)}
	h := HintOf("linux/amd64", layers)
	if h != HintOf("linux/amd64", layers) {
		t.Error("HintOf is not stable")
	}
	if len(h) != 64 {
		t.Errorf("HintOf length = %d, want 64 hex digits", len(h))
	}
	if HintOf("linux/arm64", layers) == h {
		t.Error("HintOf ignores the platform")
	}
	if HintOf("linux/amd64", layers[:1]) == h {
		t.Error("HintOf ignores a dropped layer")
	}
	if HintOf("linux/amd64", []string{layers[1], layers[0]}) == h {
		t.Error("HintOf ignores the layer order")
	}
	// A hint is never a key: the digest grammar refuses it.
	if _, err := ParseKey(h, "linux/amd64"); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("a hint was accepted as a digest: %v", err)
	}
}

func TestTargetContent(t *testing.T) {
	t.Parallel()
	k, _ := NewKey("sha256:"+hex64, "linux/amd64")
	if got := (Target{Key: &k}).Content(); got != "k:sha256:"+hex64+"|linux/amd64" {
		t.Errorf("key content = %q", got)
	}
	if got := (Target{Hint: "abc"}).Content(); got != "h:abc" {
		t.Errorf("hint content = %q", got)
	}
	if got := (Target{Key: &k, Hint: "abc"}).Content(); got != "k:sha256:"+hex64+"|linux/amd64" {
		t.Errorf("a key must win over a hint, got %q", got)
	}
	if got := (Target{}).Content(); got != "" {
		t.Errorf("empty target content = %q", got)
	}
}

func TestPriorityOrderAndNames(t *testing.T) {
	t.Parallel()
	if PriorityRematch >= PriorityPeriodic || PriorityPeriodic >= PriorityOnDemand || PriorityOnDemand >= PriorityGate {
		t.Error("priorities are not ordered rematch < periodic < on_demand < gate")
	}
	for p, want := range map[Priority]string{PriorityRematch: "rematch", PriorityPeriodic: "periodic", PriorityOnDemand: "on_demand", PriorityGate: "gate"} {
		if p.String() != want {
			t.Errorf("%d.String() = %q, want %q", int(p), p.String(), want)
		}
	}
}
