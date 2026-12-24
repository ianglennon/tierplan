// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/root"

	"github.com/ianglennon/tierplan/internal/release/releasetest"
)

// frozenRoot is the fixtures' copy of the public trusted root. Every test here runs the verifier
// with the options it has in production: nothing in the package can loosen them.
func frozenRoot(t *testing.T) root.TrustedMaterial {
	t.Helper()
	trust, err := root.NewTrustedRootFromJSON(releasetest.TrustedRoot())
	if err != nil {
		t.Fatal(err)
	}
	return trust
}

// releaseDigest is the index digest of one image of v0.4.0 and the bundles found through its
// referrer index.
func releaseDigest(t *testing.T, repository string) (string, [][]byte) {
	t.Helper()
	digest := releasetest.Refs()[repository]["0.4.0"]
	bundles := releasetest.Bundles(repository, "v0.4.0")
	if digest == "" || len(bundles) == 0 {
		t.Fatalf("no fixtures of %s", repository)
	}
	return digest, bundles
}

// damaged is a copy of bundle that still parses and whose signature no longer fits its statement.
func damaged(t *testing.T, bundle []byte) []byte {
	t.Helper()
	var b map[string]any
	if err := json.Unmarshal(bundle, &b); err != nil {
		t.Fatal(err)
	}
	envelope, _ := b["dsseEnvelope"].(map[string]any)
	signatures, _ := envelope["signatures"].([]any)
	if len(signatures) == 0 {
		t.Fatal("the bundle has no DSSE signature")
	}
	signature, _ := signatures[0].(map[string]any)
	text, _ := signature["sig"].(string)
	if len(text) < 8 {
		t.Fatal("the bundle has no signature text")
	}
	sig := []byte(text)
	// A letter in the middle of the base64 text: the padding stays as it is.
	i := len(sig) / 2
	if sig[i] == 'A' {
		sig[i] = 'B'
	} else {
		sig[i] = 'A'
	}
	signature["sig"] = string(sig)
	out, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestVerifyRealRelease(t *testing.T) {
	trust := frozenRoot(t)
	v := NewSigstore()
	if len(Images) != 4 {
		t.Fatalf("Images = %d, want the four of a release", len(Images))
	}
	for _, image := range Images {
		t.Run(image.Component, func(t *testing.T) {
			digest, bundles := releaseDigest(t, image.Repository)
			if err := v.Verify(trust, "v0.4.0", digest, bundles); err != nil {
				t.Fatalf("Verify: %v", err)
			}

			reversed := slices.Clone(bundles)
			slices.Reverse(reversed)
			if err := v.Verify(trust, "v0.4.0", digest, reversed); err != nil {
				t.Errorf("Verify in another order: %v", err)
			}

			// One good bundle among the ones offered is enough (D-41), whatever stands before it.
			broken := damaged(t, bundles[0])
			if err := v.Verify(trust, "v0.4.0", digest, [][]byte{broken}); !errors.Is(err, ErrUnverified) {
				t.Fatalf("Verify of the damaged bundle alone = %v, want ErrUnverified", err)
			}
			mixed := [][]byte{broken, []byte("not a bundle"), bundles[0]}
			if err := v.Verify(trust, "v0.4.0", digest, mixed); err != nil {
				t.Errorf("Verify with damaged bundles before the good one: %v", err)
			}
		})
	}
}

// The identity is written out here letter for letter, not built from the code's constants.
func TestVerifyIdentity(t *testing.T) {
	const want = "https://github.com/ianglennon/tierplan/.github/workflows/release.yml@refs/tags/v0.4.0"
	got := NewSigstore().identity("v0.4.0")
	if got != want {
		t.Errorf("identity = %q, want %q", got, want)
	}
	if strings.Contains(got, "vv") {
		t.Errorf("identity %q has a second v", got)
	}
}

func TestVerifyRefuses(t *testing.T) {
	trust := frozenRoot(t)
	server, agent := Images[0].Repository, Images[1].Repository
	digest, bundles := releaseDigest(t, server)
	otherDigest, _ := releaseDigest(t, agent)

	// The same hex digits with the last one changed: one byte of the digest is another.
	last := "0"
	if strings.HasSuffix(digest, "0") {
		last = "1"
	}
	changed := digest[:len(digest)-1] + last

	otherWorkflow := NewSigstore()
	otherWorkflow.workflow = ".github/workflows/ci.yml"
	// An identity the real one is a longer form of: a prefix match would accept it.
	similar := NewSigstore()
	similar.workflow = ".github/workflows/release.ym"

	rows := []struct {
		name     string
		verifier Sigstore
		version  string
		digest   string
		bundles  [][]byte
	}{
		{"another version", NewSigstore(), "v0.4.1", digest, bundles},
		{"a similar tag", NewSigstore(), "v0.4", digest, bundles},
		{"the version without its v", NewSigstore(), "0.4.0", digest, bundles},
		{"another workflow of the same repository", otherWorkflow, "v0.4.0", digest, bundles},
		{"a similar workflow path", similar, "v0.4.0", digest, bundles},
		{"the digest of another image", NewSigstore(), "v0.4.0", otherDigest, bundles},
		{"one byte of the digest changed", NewSigstore(), "v0.4.0", changed, bundles},
		{"no bundle at all", NewSigstore(), "v0.4.0", digest, nil},
		{"a bundle that is no JSON", NewSigstore(), "v0.4.0", digest, [][]byte{[]byte("<html>")}},
		{"a bundle with nothing in it", NewSigstore(), "v0.4.0", digest, [][]byte{[]byte("{}")}},
		{"a digest that is none", NewSigstore(), "v0.4.0", "latest", bundles},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			err := row.verifier.Verify(trust, row.version, row.digest, row.bundles)
			if !errors.Is(err, ErrUnverified) {
				t.Errorf("Verify = %v, want ErrUnverified", err)
			}
		})
	}

	// Another predicate type. A statement is signed, so no fixture can be rewritten to carry another
	// one: instead the verifier is told to expect another type than the real bundles have, and the
	// test shows that the same call passes without that.
	t.Run("a statement of another predicate type", func(t *testing.T) {
		v := NewSigstore()
		v.predicateType = "https://slsa.dev/provenance/v1"
		if err := v.Verify(trust, "v0.4.0", digest, bundles); !errors.Is(err, ErrUnverified) {
			t.Errorf("Verify = %v, want ErrUnverified", err)
		}
		v.predicateType = "https://sigstore.dev/cosign/sign/v1"
		if err := v.Verify(trust, "v0.4.0", digest, bundles); err != nil {
			t.Errorf("Verify with the cosign signature type: %v", err)
		}
	})
}

// The padding is white space, which the JSON parser would skip, so only the size can refuse it.
func TestVerifyBundleTooLarge(t *testing.T) {
	trust := frozenRoot(t)
	v := NewSigstore()
	digest, bundles := releaseDigest(t, Images[0].Repository)
	padded := func(size int) []byte {
		return append(slices.Clone(bundles[0]), bytes.Repeat([]byte(" "), size-len(bundles[0]))...)
	}

	if err := v.Verify(trust, "v0.4.0", digest, [][]byte{padded(1 << 20)}); err != nil {
		t.Errorf("Verify of a bundle of exactly 1 MiB: %v", err)
	}
	err := v.Verify(trust, "v0.4.0", digest, [][]byte{padded(1<<20 + 1)})
	if !errors.Is(err, ErrUnverified) {
		t.Fatalf("Verify of a bundle over 1 MiB = %v, want ErrUnverified", err)
	}
	if !errors.Is(err, errBundleTooLarge) {
		t.Errorf("Verify = %v, want the size to be the cause", err)
	}
}
