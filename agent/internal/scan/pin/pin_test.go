// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package pin

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

const (
	repo   = "ghcr.io/ianglennon/tierplan-scanner"
	index  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	cfgAmd = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	cfgArm = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	other  = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
)

func publishedPin() Pin {
	return Pin{
		V: 1, Repository: repo, IndexDigest: index,
		ConfigDigests: map[string]string{"amd64": cfgAmd, "arm64": cfgArm},
		TrivyVersion:  "0.76.2", DBSchema: 2,
	}
}

func unpublishedPin() Pin {
	return Pin{V: 1, Repository: repo, ConfigDigests: map[string]string{}, TrivyVersion: "0.76.2", DBSchema: 2}
}

func TestEmbeddedPinLoads(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// The committed pin is either fully published (a release-built agent scans with it) or fully unpublished (a new
	// Trivy version is on main before its Scanner release has run, and the agent then reports scanner_unpublished).
	// Anything between the two is a half-pasted pin and fails here. That a release needs the published form is
	// enforced elsewhere: scripts/scanner-pin-check.sh --published, run by release.yml before a tag is built. The
	// digests change with every scanner bump, so only their presence is checked.
	if p.Published() {
		if want := p.Repository + "@" + p.IndexDigest; p.Reference() != want {
			t.Errorf("Reference = %q, want %q", p.Reference(), want)
		}
		for _, arch := range []string{"amd64", "arm64"} {
			if p.ConfigDigests[arch] == "" {
				t.Errorf("the committed pin has an index digest but no %s config digest: paste the whole pin JSON from the Scanner release run", arch)
			}
		}
	} else {
		if len(p.ConfigDigests) != 0 {
			t.Errorf("the committed pin has config digests %v but no index digest: paste the whole pin JSON from the Scanner release run, or empty both", p.ConfigDigests)
		}
		if p.Reference() != "" {
			t.Errorf("the committed pin has no index digest but Reference = %q, want empty", p.Reference())
		}
	}
	if p.TrivyVersion != "0.77.0" || p.DBSchema != 2 {
		t.Errorf("trivy %q schema %d, want 0.77.0 and 2", p.TrivyVersion, p.DBSchema)
	}
}

func TestParseRefusesMalformedPins(t *testing.T) {
	cases := []struct{ name, json string }{
		{"bad repository", `{"v":1,"repository":"Not A Repo!","indexDigest":"","configDigests":{},"trivyVersion":"0.76.2","dbSchema":2}`},
		{"tag in repository", `{"v":1,"repository":"ghcr.io/ianglennon/tierplan-scanner:1.0","indexDigest":"","configDigests":{},"trivyVersion":"0.76.2","dbSchema":2}`},
		{"short digest", `{"v":1,"repository":"` + repo + `","indexDigest":"sha256:abc","configDigests":{"amd64":"` + cfgAmd + `","arm64":"` + cfgArm + `"},"trivyVersion":"0.76.2","dbSchema":2}`},
		{"uppercase hex", `{"v":1,"repository":"` + repo + `","indexDigest":"sha256:` + strings.Repeat("A", 64) + `","configDigests":{"amd64":"` + cfgAmd + `","arm64":"` + cfgArm + `"},"trivyVersion":"0.76.2","dbSchema":2}`},
		{"index without arm64", `{"v":1,"repository":"` + repo + `","indexDigest":"` + index + `","configDigests":{"amd64":"` + cfgAmd + `"},"trivyVersion":"0.76.2","dbSchema":2}`},
		{"config without index", `{"v":1,"repository":"` + repo + `","indexDigest":"","configDigests":{"amd64":"` + cfgAmd + `","arm64":"` + cfgArm + `"},"trivyVersion":"0.76.2","dbSchema":2}`},
		{"version 2", `{"v":2,"repository":"` + repo + `","indexDigest":"","configDigests":{},"trivyVersion":"0.76.2","dbSchema":2}`},
		{"wrapperProto 3", `{"v":1,"repository":"` + repo + `","indexDigest":"","configDigests":{},"trivyVersion":"0.76.2","dbSchema":2,"wrapperProto":3}`},
		{"wrapperProto negative", `{"v":1,"repository":"` + repo + `","indexDigest":"","configDigests":{},"trivyVersion":"0.76.2","dbSchema":2,"wrapperProto":-1}`},
		{"no trivy version", `{"v":1,"repository":"` + repo + `","indexDigest":"","configDigests":{},"trivyVersion":"","dbSchema":2}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parse([]byte(tc.json)); err == nil {
				t.Errorf("parse accepted a malformed pin: %s", tc.json)
			}
		})
	}
	good := `{"v":1,"repository":"` + repo + `","indexDigest":"` + index + `","configDigests":{"amd64":"` + cfgAmd + `","arm64":"` + cfgArm + `"},"trivyVersion":"0.76.2","dbSchema":2}`
	p, err := parse([]byte(good))
	if err != nil {
		t.Fatalf("parse refused a good published pin: %v", err)
	}
	if p.Reference() != repo+"@"+index {
		t.Errorf("Reference = %q", p.Reference())
	}
}

func TestAcceptsThePinnedImageOnEachStore(t *testing.T) {
	p := publishedPin()
	cases := []struct {
		name string
		pin  Pin
		img  ImageFacts
		arch string
		want bool
	}{
		{"containerd pull", p, ImageFacts{ID: index, RepoDigests: []string{repo + "@" + index}}, "amd64", true},
		{"classic pull", p, ImageFacts{ID: cfgAmd, RepoDigests: []string{repo + "@" + index}}, "arm64", true},
		{"classic docker load amd64", p, ImageFacts{ID: cfgAmd}, "amd64", true},
		{"classic docker load wrong arch", p, ImageFacts{ID: cfgAmd}, "arm64", false},
		{"classic docker load arm64", p, ImageFacts{ID: cfgArm}, "arm64", true},
		{"containerd load by index id", p, ImageFacts{ID: index}, "arm64", true},
		{"other repository same digest", p, ImageFacts{ID: other, RepoDigests: []string{"docker.io/evil/scanner@" + index}}, "amd64", false},
		{"same repository other digest", p, ImageFacts{ID: other, RepoDigests: []string{repo + "@" + other}}, "amd64", false},
		{"unknown id", p, ImageFacts{ID: other}, "amd64", false},
		{"unpublished pin", unpublishedPin(), ImageFacts{ID: index, RepoDigests: []string{repo + "@" + index}}, "amd64", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.pin.Accepts(tc.img, tc.arch); got != tc.want {
				t.Errorf("Accepts = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSelect(t *testing.T) {
	pub, unpub := publishedPin(), unpublishedPin()
	cases := []struct {
		name      string
		pin       Pin
		version   string
		override  string
		wantRef   string
		wantDig   string
		wantOver  bool
		wantWarn  string
		wantErr   error
		wantAnyEr string
	}{
		{name: "release published", pin: pub, version: "v0.3.0", wantRef: repo + "@" + index, wantDig: index},
		{name: "release unpublished", pin: unpub, version: "v0.3.0", wantErr: ErrUnpublished},
		{name: "release ignores override", pin: pub, version: "v0.3.0", override: "tierplan-scanner:dev",
			wantRef: repo + "@" + index, wantDig: index, wantWarn: "ignored in a release build"},
		{name: "release unpublished ignores override", pin: unpub, version: "v0.3.0", override: "tierplan-scanner:dev",
			wantErr: ErrUnpublished, wantWarn: "ignored in a release build"},
		{name: "dev tag override", pin: pub, version: "dev", override: "tierplan-scanner:dev",
			wantRef: "tierplan-scanner:dev", wantOver: true, wantWarn: "content is not checked"},
		{name: "dev unpublished override", pin: unpub, version: "dev", override: "tierplan-scanner:dev",
			wantRef: "tierplan-scanner:dev", wantOver: true, wantWarn: "content is not checked"},
		{name: "snapshot digest override", pin: pub, version: "v0.3.0-snapshot-abc1234", override: "tierplan-scanner@" + other,
			wantRef: "tierplan-scanner@" + other, wantDig: other, wantOver: true},
		{name: "dev malformed override", pin: pub, version: "dev", override: "not a ref!", wantAnyEr: "TIERPLAN_AGENT_SCANNER_IMAGE"},
		{name: "dev no override unpublished", pin: unpub, version: "dev", wantErr: ErrUnpublished},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Select(tc.pin, tc.version, tc.override)
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			case tc.wantAnyEr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantAnyEr) {
					t.Fatalf("err = %v, want it to name %s", err, tc.wantAnyEr)
				}
				return
			default:
				if err != nil {
					t.Fatalf("Select: %v", err)
				}
			}
			if c.Ref != tc.wantRef || c.Digest != tc.wantDig || c.Override != tc.wantOver {
				t.Errorf("Choice = %+v, want ref %q digest %q override %v", c, tc.wantRef, tc.wantDig, tc.wantOver)
			}
			if tc.wantWarn == "" && c.Warning != "" {
				t.Errorf("unexpected warning %q", c.Warning)
			}
			if tc.wantWarn != "" && !strings.Contains(c.Warning, tc.wantWarn) {
				t.Errorf("warning %q does not contain %q", c.Warning, tc.wantWarn)
			}
		})
	}
}

func TestAcceptsChoice(t *testing.T) {
	p := publishedPin()
	pinned, err := Select(p, "v0.3.0", "")
	if err != nil {
		t.Fatal(err)
	}
	if !AcceptsChoice(pinned, p, ImageFacts{ID: cfgAmd}, "amd64") || AcceptsChoice(pinned, p, ImageFacts{ID: other}, "amd64") {
		t.Error("a pinned choice must follow Pin.Accepts")
	}

	dig, err := Select(p, "dev", "tierplan-scanner@"+other)
	if err != nil {
		t.Fatal(err)
	}
	if !AcceptsChoice(dig, p, ImageFacts{ID: other}, "amd64") {
		t.Error("an override with a digest must accept an image whose ID equals it")
	}
	if !AcceptsChoice(dig, p, ImageFacts{ID: cfgAmd, RepoDigests: []string{"docker.io/library/tierplan-scanner@" + other}}, "amd64") {
		t.Error("an override with a digest must accept a matching RepoDigests entry")
	}
	if AcceptsChoice(dig, p, ImageFacts{ID: index}, "amd64") {
		t.Error("an override with a digest must refuse another ID, even the pinned one")
	}

	free, err := Select(p, "dev", "tierplan-scanner:dev")
	if err != nil {
		t.Fatal(err)
	}
	if !AcceptsChoice(free, p, ImageFacts{ID: other}, "amd64") {
		t.Error("an override without a digest accepts any image (dev only)")
	}
}

// The committed pin names no wrapperProto until a scanner image with the Phase 32
// wrapper is published and pinned, so an agent built from it reads as unable to
// re-match (D-08a). A pin PR for that image adds "wrapperProto":2.
func TestWrapperProtoDefaultsToNoRematch(t *testing.T) {
	embedded, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if embedded.WrapperProto >= WrapperProtoRematch {
		t.Skipf("the committed pin names wrapperProto %d: the scanner image with the rematch wrapper is pinned", embedded.WrapperProto)
	}
	c, err := Select(embedded, "v0.3.0", "")
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if c.Rematch {
		t.Error("the committed pin has no wrapperProto, but Select says it can re-match")
	}
}

func TestSelectRematch(t *testing.T) {
	withProto := func(n int) Pin { p := publishedPin(); p.WrapperProto = n; return p }
	cases := []struct {
		name     string
		pin      Pin
		version  string
		override string
		want     bool
	}{
		{"no wrapperProto reads as 1", publishedPin(), "v0.3.0", "", false},
		{"wrapperProto 1", withProto(1), "v0.3.0", "", false},
		{"wrapperProto 2", withProto(2), "v0.3.0", "", true},
		{"a development override", publishedPin(), "dev", "registry.example/scanner:dev", true},
		{"a snapshot build's override", publishedPin(), "v0.3.1-snapshot-abc", "registry.example/scanner@" + other, true},
		{"an override in a release build is ignored", publishedPin(), "v0.3.0", "registry.example/scanner:dev", false},
		{"an override in a release build with wrapperProto 2", withProto(2), "v0.3.0", "registry.example/scanner:dev", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Select(tc.pin, tc.version, tc.override)
			if err != nil {
				t.Fatalf("Select: %v", err)
			}
			if c.Rematch != tc.want {
				t.Errorf("Rematch = %v, want %v", c.Rematch, tc.want)
			}
		})
	}
	// An unpublished pin selects nothing, so it can re-match nothing.
	unpub := unpublishedPin()
	unpub.WrapperProto = 2
	if c, err := Select(unpub, "v0.3.0", ""); !errors.Is(err, ErrUnpublished) || c.Rematch {
		t.Errorf("unpublished pin: Choice %+v, err %v, want ErrUnpublished and no rematch", c, err)
	}
}

func TestParseAcceptsWrapperProtoOneAndTwo(t *testing.T) {
	for _, n := range []string{"1", "2"} {
		doc := `{"v":1,"repository":"` + repo + `","indexDigest":"","configDigests":{},"trivyVersion":"0.76.2","dbSchema":2,"wrapperProto":` + n + `}`
		p, err := parse([]byte(doc))
		if err != nil || strings.TrimSpace(n) != strconv.Itoa(p.WrapperProto) {
			t.Errorf("wrapperProto %s: %+v, %v", n, p, err)
		}
	}
}
