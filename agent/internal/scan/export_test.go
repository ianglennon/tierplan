// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"archive/tar"
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/proto/scantest"
)

type tarFile struct {
	name string
	data string
}

// tarOf writes files as a tar.
func tarOf(t *testing.T, files ...tarFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if _, err := tw.Write([]byte(f.data)); err != nil {
			t.Fatalf("tar write: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	return buf.Bytes()
}

// teeAll copies in through manifestTee in small pieces, as the export does, and
// returns what came out and what the tee found.
func teeAll(t *testing.T, in []byte) (out []byte, config, manifest string, err error) {
	t.Helper()
	tee, result := manifestTee(bytes.NewReader(in))
	out, copyErr := io.ReadAll(tee)
	if copyErr != nil {
		t.Fatalf("the forwarded copy failed: %v", copyErr)
	}
	config, manifest, err = result()
	return out, config, manifest, err
}

const (
	hexA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hexB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestManifestTeeReadsTheConfigDigest(t *testing.T) {
	// The classic layout: manifest.json names "<hex>.json", no index.json.
	classic := scantest.FixtureTar()
	out, config, manifest, err := teeAll(t, classic)
	if err != nil || config != scantest.FixtureIdentity() || manifest != "" {
		t.Errorf("classic layout: config %q manifest %q err %v, want %q, no manifest digest and no error",
			config, manifest, err, scantest.FixtureIdentity())
	}
	if !bytes.Equal(out, classic) {
		t.Errorf("classic layout: the forwarded bytes differ from the input (%d bytes in, %d out)", len(classic), len(out))
	}

	// The containerd image store's OCI layout: "blobs/sha256/<hex>" and an index.
	oci := tarOf(t,
		tarFile{"blobs/sha256/" + hexA, `{"architecture":"amd64"}`},
		tarFile{"index.json", `{"schemaVersion":2,"manifests":[{"digest":"sha256:` + hexB + `","size":1}]}`},
		tarFile{"manifest.json", `[{"Config":"blobs/sha256/` + hexA + `","RepoTags":["x:1"],"Layers":[]}]`},
	)
	out, config, manifest, err = teeAll(t, oci)
	if err != nil || config != "sha256:"+hexA || manifest != "sha256:"+hexB {
		t.Errorf("OCI layout: config %q manifest %q err %v, want sha256:%s and sha256:%s", config, manifest, err, hexA, hexB)
	}
	if !bytes.Equal(out, oci) {
		t.Errorf("OCI layout: the forwarded bytes differ from the input")
	}
}

func TestConfigDigestOfAcceptsBothPathForms(t *testing.T) {
	for _, path := range []string{"blobs/sha256/" + hexA, hexA + ".json"} {
		if got, err := configDigestOf(path); err != nil || got != "sha256:"+hexA {
			t.Errorf("configDigestOf(%q) = %q, %v, want sha256:%s", path, got, err, hexA)
		}
	}
	for _, path := range []string{"", "blobs/sha256/short", "../" + hexA + ".json", "blobs/sha512/" + hexA, strings.ToUpper(hexA) + ".json", hexA} {
		if got, err := configDigestOf(path); err == nil {
			t.Errorf("configDigestOf(%q) = %q, want an error", path, got)
		}
	}
}

func TestManifestTeeKeepsForwardingOnAParseError(t *testing.T) {
	// 3 MiB that is not a tar at all: it must come out whole, with the error
	// reported afterwards and nothing blocked on the side reader.
	garbage := bytes.Repeat([]byte("not a tar archive, "), 160000)
	out, config, _, err := teeAll(t, garbage)
	if err == nil || config != "" {
		t.Errorf("garbage: config %q err %v, want no config and an error", config, err)
	}
	if !bytes.Equal(out, garbage) {
		t.Errorf("garbage: %d bytes out for %d in, want them forwarded whole", len(out), len(garbage))
	}

	// A tar whose manifest.json is not JSON, followed by a lot of layer data.
	broken := tarOf(t,
		tarFile{"manifest.json", `{this is not json`},
		tarFile{"layer.tar", strings.Repeat("L", 2<<20)},
	)
	out, config, _, err = teeAll(t, broken)
	if err == nil || config != "" {
		t.Errorf("bad manifest.json: config %q err %v, want no config and an error", config, err)
	}
	if !bytes.Equal(out, broken) {
		t.Errorf("bad manifest.json: the forwarded bytes differ from the input")
	}

	// A manifest.json over the 1 MiB read cap is refused, and still forwarded.
	huge := tarOf(t, tarFile{"manifest.json", `[{"Config":"` + strings.Repeat("a", 2<<20) + `"}]`})
	out, _, _, err = teeAll(t, huge)
	if err == nil || !bytes.Equal(out, huge) {
		t.Errorf("oversized manifest.json: err %v, forwarded whole %v, want an error and the bytes forwarded", err, bytes.Equal(out, huge))
	}

	// A tar with no manifest.json at all.
	none := tarOf(t, tarFile{"layer.tar", "x"})
	if _, config, _, err = teeAll(t, none); err == nil || config != "" {
		t.Errorf("no manifest.json: config %q err %v, want an error", config, err)
	}

	// An empty export.
	if _, config, _, err = teeAll(t, nil); err == nil || config != "" {
		t.Errorf("empty input: config %q err %v, want an error", config, err)
	}
}

func TestManifestTeeResultDoesNotWaitForAStreamThatWillNeverEnd(t *testing.T) {
	// A failed export stops reading half way; asking for the result must not hang.
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	tee, result := manifestTee(pr)
	go func() { _, _ = pw.Write([]byte("partial")) }()
	buf := make([]byte, 7)
	if _, err := io.ReadFull(tee, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if _, _, err := result(); err == nil {
		t.Error("result of a stream cut short = no error, want one")
	}
}

func TestSaveOptionsHonourAPI148(t *testing.T) {
	const (
		ref = "registry.example/app:1"
		id  = "sha256:" + hexA
	)
	cases := []struct {
		name     string
		api      string
		platform string
		wantRef  string
		wantPlat string // "" means no platform
	}{
		{"API 1.43 saves by ID and passes no platform", "1.43", "", id, ""},
		{"API 1.43 with a platform still saves by ID", "1.43", "linux/arm64", id, ""},
		{"API 1.47 with a platform saves by ID", "1.47", "linux/amd64", id, ""},
		{"API 1.48 passes the platform", "1.48", "linux/amd64", ref, "linux/amd64"},
		{"API 1.48 keeps the variant", "1.48", "linux/arm/v7", ref, "linux/arm/v7"},
		{"API 1.56 passes the platform", "1.56", "linux/arm64", ref, "linux/arm64"},
		{"API 1.56 with no platform asked saves by reference", "1.56", "", ref, ""},
		{"API 1.56 with a malformed platform passes none", "1.56", "arm64", ref, ""},
		{"API 2.0 counts as newer", "2.0", "linux/amd64", ref, "linux/amd64"},
		{"an unparseable API version counts as older", "banana", "linux/amd64", id, ""},
		{"no API version counts as older", "", "linux/amd64", id, ""},
	}
	for _, c := range cases {
		gotRef, gotPlat := saveOptions(c.api, c.platform, ref, id)
		plat := ""
		if gotPlat != nil {
			plat = gotPlat.OS + "/" + gotPlat.Architecture
			if gotPlat.Variant != "" {
				plat += "/" + gotPlat.Variant
			}
		}
		if gotRef != c.wantRef || plat != c.wantPlat {
			t.Errorf("%s: saveOptions(%q, %q) = (%q, %q), want (%q, %q)", c.name, c.api, c.platform, gotRef, plat, c.wantRef, c.wantPlat)
		}
	}

	// With no image ID to fall back on, an old engine saves by reference.
	if got, p := saveOptions("1.43", "linux/amd64", ref, ""); got != ref || p != nil {
		t.Errorf("no ID on API 1.43: (%q, %v), want the reference and no platform", got, p)
	}
}

// teePlatform tees in and returns the identity the tee found.
func teePlatform(t *testing.T, in []byte) teeResult {
	t.Helper()
	tee, result := identityTee(bytes.NewReader(in))
	if _, err := io.Copy(io.Discard, tee); err != nil {
		t.Fatalf("the forwarded copy failed: %v", err)
	}
	return result()
}

func TestIdentityTeeReadsThePlatformOfTheNamedConfig(t *testing.T) {
	const arm = `{"architecture":"arm64","os":"linux","variant":"v8","config":{}}`
	manifestClassic := `[{"Config":"` + hexA + `.json","Layers":[]}]`
	manifestOCI := `[{"Config":"blobs/sha256/` + hexA + `","Layers":[]}]`
	cases := map[string]struct {
		files []tarFile
		want  string
	}{
		"the fixture, config before the manifest": {files: nil, want: "linux/amd64"},
		"classic layout, config after the manifest": {
			files: []tarFile{{"manifest.json", manifestClassic}, {hexA + ".json", arm}},
			want:  "linux/arm64/v8",
		},
		"OCI layout, config before the manifest and a layer blob that is not JSON": {
			files: []tarFile{{"blobs/sha256/" + hexB, "\x1f\x8bnot json"}, {"blobs/sha256/" + hexA, arm}, {"manifest.json", manifestOCI}},
			want:  "linux/arm64/v8",
		},
		"another config in the archive is not the named one": {
			files: []tarFile{{hexB + ".json", `{"architecture":"s390x","os":"linux"}`}, {hexA + ".json", arm}, {"manifest.json", manifestClassic}},
			want:  "linux/arm64/v8",
		},
		"a config with no architecture": {
			files: []tarFile{{hexA + ".json", `{"os":"linux"}`}, {"manifest.json", manifestClassic}},
			want:  "",
		},
		"a platform that is not of the wire's syntax": {
			files: []tarFile{{hexA + ".json", `{"os":"Linux","architecture":"AMD64"}`}, {"manifest.json", manifestClassic}},
			want:  "",
		},
		"a config that is not JSON": {
			files: []tarFile{{hexA + ".json", "nope"}, {"manifest.json", manifestClassic}},
			want:  "",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := scantest.FixtureTar()
			wantConfig := scantest.FixtureIdentity()
			if tc.files != nil {
				in = tarOf(t, tc.files...)
				wantConfig = "sha256:" + hexA
			}
			res := teePlatform(t, in)
			if res.err != nil {
				t.Fatalf("err = %v, want none", res.err)
			}
			if res.config != wantConfig || res.platform != tc.want {
				t.Errorf("config %q platform %q, want %q and %q", res.config, res.platform, wantConfig, tc.want)
			}
		})
	}
}

func TestIdentityTeeLeavesAConfigOverTheCapUnread(t *testing.T) {
	big := `{"os":"linux","architecture":"amd64","pad":"` + strings.Repeat("a", maxConfigEntry) + `"}`
	in := tarOf(t, tarFile{hexA + ".json", big}, tarFile{"manifest.json", `[{"Config":"` + hexA + `.json"}]`})
	res := teePlatform(t, in)
	if res.err != nil || res.config != "sha256:"+hexA || res.platform != "" {
		t.Errorf("result = %+v, want the digest and no platform for a config over %d bytes", res, maxConfigEntry)
	}
}
