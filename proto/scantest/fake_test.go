// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scantest

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
)

// manifestConfig returns manifest.json[0].Config of a docker-archive.
func manifestConfig(t *testing.T, archive []byte) string {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(archive))
	for {
		hdr, err := tr.Next()
		if err != nil {
			t.Fatalf("no manifest.json in the archive: %v", err)
		}
		if hdr.Name != "manifest.json" {
			continue
		}
		var entries []struct{ Config string }
		if err := json.NewDecoder(tr).Decode(&entries); err != nil {
			t.Fatalf("manifest.json: %v", err)
		}
		if len(entries) != 1 {
			t.Fatalf("manifest.json has %d entries, want 1", len(entries))
		}
		return entries[0].Config
	}
}

func TestFixtureTarIsDeterministic(t *testing.T) {
	a, b := FixtureTar(), FixtureTar()
	if !bytes.Equal(a, b) {
		t.Fatal("two FixtureTar calls gave different bytes")
	}
	// The caller owns the slice: changing it must not change the next call.
	a[0] ^= 0xff
	if !bytes.Equal(b, FixtureTar()) {
		t.Fatal("FixtureTar shares its buffer with the caller")
	}

	want := FixtureIdentity()
	if got := manifestConfig(t, b); got != strings.TrimPrefix(want, "sha256:")+".json" {
		t.Fatalf("manifest.json Config = %q, want the identity %q without its prefix, plus .json", got, want)
	}
}

func TestRunAnswersTheCannedReportForTheFixture(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(bytes.NewReader(FixtureTar()), []string{"image", "--input", "-"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if !bytes.Equal(stdout.Bytes(), trivyReport) {
		t.Fatal("stdout is not the embedded canned report")
	}

	var report struct {
		SchemaVersion int
		Metadata      struct{ ImageID string }
		Results       []struct {
			Vulnerabilities []struct{ VulnerabilityID, PkgName string }
		}
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("the report is not JSON: %v", err)
	}
	if report.SchemaVersion != 2 {
		t.Errorf("SchemaVersion = %d, want 2", report.SchemaVersion)
	}
	if report.Metadata.ImageID != FixtureIdentity() {
		t.Errorf("Metadata.ImageID = %q, want the fixture identity %q", report.Metadata.ImageID, FixtureIdentity())
	}
	found := false
	for _, r := range report.Results {
		for _, v := range r.Vulnerabilities {
			if v.VulnerabilityID == FixtureCVE && v.PkgName == "zlib" {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("the report lists no %s for zlib", FixtureCVE)
	}
}

func TestRunReadsTheInputFlagFile(t *testing.T) {
	path := t.TempDir() + "/image.tar"
	if err := writeFile(path, FixtureTar()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"image", "--input", path}, {"image", "--input=" + path, "--format", "json"}} {
		var stdout, stderr bytes.Buffer
		if code := Run(bytes.NewReader(nil), args, &stdout, &stderr); code != 0 {
			t.Fatalf("%v: exit %d, stderr %q", args, code, stderr.String())
		}
		if !bytes.Equal(stdout.Bytes(), trivyReport) {
			t.Fatalf("%v: stdout is not the canned report", args)
		}
	}
}

func TestRunIsRepeatable(t *testing.T) {
	run := func() []byte {
		var stdout bytes.Buffer
		if code := Run(bytes.NewReader(FixtureTar()), nil, &stdout, io.Discard); code != 0 {
			t.Fatalf("exit %d", code)
		}
		return stdout.Bytes()
	}
	if a, b := run(), run(); !bytes.Equal(a, b) {
		t.Fatal("two runs on the same tar gave different stdout")
	}
}

func writeFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o600)
}
