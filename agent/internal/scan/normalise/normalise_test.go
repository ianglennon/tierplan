// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package normalise

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// fixtureInput is the Input a scan of the fixture image would carry.
func fixtureInput(t *testing.T) Input {
	t.Helper()
	m, err := scantest.FixtureDBMetadata()
	if err != nil {
		t.Fatalf("fixture DB metadata: %v", err)
	}
	return Input{
		Ref:            scantest.FixtureRef,
		ConfigDigest:   scantest.FixtureIdentity(),
		ManifestDigest: "sha256:" + string(bytes.Repeat([]byte("b"), 64)),
		DB:             scanwire.DBInfo{Schema: 2, UpdatedAt: m.UpdatedAt},
		Duration:       1500 * time.Millisecond,
		Stats:          scanwire.Stats{BytesReceived: 3072, OOMKillDelta: 0},
	}
}

func TestNormaliseTheFixtureReport(t *testing.T) {
	t.Parallel()
	raw, ok := scantest.ReportFor(scantest.FixtureIdentity())
	if !ok {
		t.Fatal("no canned report for the fixture")
	}
	in := fixtureInput(t)

	got, err := Trivy{}.Normalise(bytes.NewReader(raw), in)
	if err != nil {
		t.Fatalf("Normalise: %v", err)
	}

	if got.V != scanwire.ReportVersion {
		t.Errorf("V = %d, want %d", got.V, scanwire.ReportVersion)
	}
	want := scanwire.ImageInfo{
		Ref:            scantest.FixtureRef,
		ConfigDigest:   scantest.FixtureIdentity(),
		ManifestDigest: in.ManifestDigest,
		Platform:       "linux/amd64",
	}
	if got.Image != want {
		t.Errorf("Image = %+v, want %+v", got.Image, want)
	}
	if got.Scanner != (scanwire.ScannerInfo{Name: "trivy", Version: "0.76.2"}) {
		t.Errorf("Scanner = %+v", got.Scanner)
	}
	if got.DB != in.DB {
		t.Errorf("DB = %+v, want %+v", got.DB, in.DB)
	}
	if got.OS == nil || *got.OS != (scanwire.OSInfo{Family: "alpine", Name: "3.12.12", EOSL: true}) {
		t.Errorf("OS = %+v", got.OS)
	}
	if !got.Analysable {
		t.Error("Analysable = false for an image with an OS and a package")
	}
	if got.DurationMs != 1500 || got.Stats != in.Stats {
		t.Errorf("DurationMs/Stats = %d/%+v", got.DurationMs, got.Stats)
	}

	if len(got.Findings) != 1 {
		t.Fatalf("len(Findings) = %d, want 1", len(got.Findings))
	}
	f := got.Findings[0]
	if f.ID != scantest.FixtureCVE || f.Pkg != "zlib" || f.PkgType != "alpine" ||
		f.Installed != "1.2.12-r0" || f.Fixed != "1.2.12-r2" || f.Status != "fixed" ||
		f.Severity != "CRITICAL" || f.DataSource != "alpine" {
		t.Errorf("Finding = %+v", f)
	}
	if len(f.CVSS) != 3 {
		t.Errorf("CVSS sources = %d, want 3", len(f.CVSS))
	}
	if nvd := f.CVSS["nvd"]; nvd.V3Score != 9.8 || nvd.V3Vector != "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H" {
		t.Errorf("CVSS[nvd] = %+v", nvd)
	}
	if got.Counts != (scanwire.Counts{Critical: 1}) {
		t.Errorf("Counts = %+v", got.Counts)
	}

	// The report must survive the wire.
	if _, err := json.Marshal(got); err != nil {
		t.Errorf("Marshal: %v", err)
	}
}
