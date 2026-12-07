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

// otherImage is a valid docker-archive whose identity has no canned report.
func otherImage() []byte {
	manifest := []byte(`[{"Config":"` + strings.Repeat("b", 64) + `.json","RepoTags":["other:1"],"Layers":[]}]`)
	return tarOf([]entry{{"manifest.json", manifest}})
}

func TestRunCycloneDXWritesTheInventoryToOutput(t *testing.T) {
	path := t.TempDir() + "/inventory.cdx.json"
	var stdout, stderr bytes.Buffer
	args := []string{"image", "--input", "-", "--format", "cyclonedx", "--output", path, "--quiet"}
	if code := Run(bytes.NewReader(FixtureTar()), args, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("the inventory step wrote %d bytes to stdout, want none with --output", stdout.Len())
	}
	got, err := os.ReadFile(path) //nolint:gosec // G304: a path the test built
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, FixtureInventory()) {
		t.Fatal("--output does not hold the canned inventory")
	}
	var doc struct {
		BomFormat string `json:"bomFormat"`
	}
	if err := json.Unmarshal(got, &doc); err != nil || doc.BomFormat != "CycloneDX" {
		t.Fatalf("the canned inventory is not CycloneDX JSON: %v, %q", err, doc.BomFormat)
	}

	// Without --output the inventory goes to stdout.
	stdout.Reset()
	if code := Run(bytes.NewReader(FixtureTar()), []string{"image", "--input=-", "--format=cyclonedx"}, &stdout, io.Discard); code != 0 || !bytes.Equal(stdout.Bytes(), FixtureInventory()) {
		t.Fatalf("no --output: exit %d, stdout is the canned inventory %v", code, bytes.Equal(stdout.Bytes(), FixtureInventory()))
	}
}

func TestRunCycloneDXOfAnotherImageExits2(t *testing.T) {
	path := t.TempDir() + "/inventory.cdx.json"
	var stderr bytes.Buffer
	code := Run(bytes.NewReader(otherImage()), []string{"image", "--format", "cyclonedx", "--output", path}, io.Discard, &stderr)
	if code != 2 || !strings.HasPrefix(stderr.String(), "scantest:") {
		t.Fatalf("exit %d, stderr %q, want 2 and a scantest: line", code, stderr.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("an inventory was written for an image with none canned (%v)", err)
	}
}

func TestRunSBOMAnswersTheReportForTheCannedInventory(t *testing.T) {
	path := t.TempDir() + "/inventory.cdx.json"
	if err := writeFile(path, FixtureInventory()); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	args := []string{"sbom", path, "--format", "json", "--quiet"}
	if code := Run(bytes.NewReader(nil), args, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	want, ok := ReportFor(FixtureIdentity())
	if !ok || !bytes.Equal(stdout.Bytes(), want) {
		t.Fatal("sbom of the canned inventory did not write ReportFor(FixtureIdentity())")
	}
	if got, ok := ReportForInventory(FixtureInventory()); !ok || !bytes.Equal(got, want) {
		t.Fatal("ReportForInventory(FixtureInventory()) is not the canned report")
	}
}

func TestRunSBOMRefusesOtherBytes(t *testing.T) {
	dir := t.TempDir()
	other := dir + "/other.json"
	if err := writeFile(other, append(FixtureInventory(), ' ')); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"other bytes":       {"sbom", other, "--format", "json"},
		"an unreadable one": {"sbom", dir + "/absent.json"},
	} {
		var stdout, stderr bytes.Buffer
		want := 2
		if name == "an unreadable one" {
			want = 1
		}
		if code := Run(bytes.NewReader(nil), args, &stdout, &stderr); code != want || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), "scantest:") {
			t.Fatalf("%s: exit %d, stdout %d bytes, stderr %q; want %d, no report and a scantest: line", name, code, stdout.Len(), stderr.String(), want)
		}
	}
	if _, ok := ReportForInventory([]byte("{}")); ok {
		t.Fatal("ReportForInventory answered for bytes that are not the canned inventory")
	}
	var stderr bytes.Buffer
	if code := Run(bytes.NewReader(nil), []string{"sbom", "--format", "json"}, io.Discard, &stderr); code != 1 {
		t.Fatalf("sbom with no file: exit %d, want 1", code)
	}
}

func TestFixtureInventoryIsACopy(t *testing.T) {
	a, b := FixtureInventory(), FixtureInventory()
	if !bytes.Equal(a, b) || len(a) == 0 {
		t.Fatal("two FixtureInventory calls differ or are empty")
	}
	a[0] ^= 0xff
	if !bytes.Equal(b, FixtureInventory()) {
		t.Fatal("FixtureInventory shares its buffer with the caller")
	}
}

func TestRunLogsEachCallWhenAskedTo(t *testing.T) {
	log := t.TempDir() + "/calls"
	t.Setenv(logEnv, log)
	if code := Run(bytes.NewReader(FixtureTar()), []string{"image", "--input", "-"}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
	got, err := os.ReadFile(log) //nolint:gosec // G304: a path the test built
	if err != nil || string(got) != "image --input -\n" {
		t.Fatalf("log = %q, %v", got, err)
	}
}
