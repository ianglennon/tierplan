// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scantest

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The scanner pin the fixture DB was generated for. TrivyVersion, TrivyImage and
// TrivyDBSchemaVersion move together: a new Trivy release is adopted by changing the
// pin, regenerating the fixture DB with RegenerateCommand and, if the release changes
// the DB schema, TrivyDBSchemaVersion.
const (
	// TrivyVersion is the Trivy release the fixture DB and the canned report were made
	// with (CONTEXT D-16b).
	TrivyVersion = "0.76.2"

	// TrivyImage is the scanner image, pinned by the index digest the SC5 spike
	// verified. Never pulled by tag.
	TrivyImage = "ghcr.io/aquasecurity/trivy@sha256:8f6bb947dbc528902e11f2f5be52f7b519f6a39d5d148f41166f2040499768fb"

	// TrivyDBSchemaVersion is the vulnerability DB schema TrivyVersion reads. Trivy
	// refuses a DB whose metadata Version differs from it.
	TrivyDBSchemaVersion = 2

	// RegenerateCommand rebuilds the fixture DB, its Java DB stub and their provenance.
	RegenerateCommand = "scripts/scan-fixture-db.sh"
)

// The shelf life of the fixture DB. Trivy itself applies no age rule offline (with
// --skip-db-update it checks only the schema Version), so the age limit is the
// project's: a fixture older than FixtureDBMaxAge no longer looks like current Trivy
// output. The guard fails ShelfLifeLead ahead of that, so there is time to regenerate.
const (
	FixtureDBMaxAge = 365 * 24 * time.Hour
	ShelfLifeLead   = 60 * 24 * time.Hour
)

//go:embed testdata/trivy-db testdata/java-db
var scannerCache embed.FS

// DBMetadata is the part of Trivy's db/metadata.json the guard reads.
type DBMetadata struct {
	Version    int       `json:"Version"`
	NextUpdate time.Time `json:"NextUpdate"`
	UpdatedAt  time.Time `json:"UpdatedAt"`
}

// FixtureDBMetadata decodes the committed fixture DB's metadata.json.
func FixtureDBMetadata() (DBMetadata, error) {
	b, err := scannerCache.ReadFile("testdata/trivy-db/metadata.json")
	if err != nil {
		return DBMetadata{}, fmt.Errorf("scantest: read the fixture DB metadata: %w", err)
	}
	var m DBMetadata
	if err := json.Unmarshal(b, &m); err != nil {
		return DBMetadata{}, fmt.Errorf("scantest: decode the fixture DB metadata: %w", err)
	}
	return m, nil
}

// CheckShelfLife returns an error when the fixture DB described by m must be
// regenerated as of now: its schema Version is not TrivyDBSchemaVersion, or now is after
// m.UpdatedAt + FixtureDBMaxAge - ShelfLifeLead. A now exactly at that deadline is
// still accepted. Each message names RegenerateCommand and the date the fixture ages
// out (UpdatedAt + FixtureDBMaxAge).
//
// It is a pure function of m and now, so a test injects the clock; only the guard
// itself passes the real one.
func CheckShelfLife(m DBMetadata, now time.Time) error {
	agesOut := m.UpdatedAt.Add(FixtureDBMaxAge)
	if m.Version != TrivyDBSchemaVersion {
		return fmt.Errorf("the fixture DB has schema version %d but Trivy %s reads version %d; run %s (the fixture ages out %s)",
			m.Version, TrivyVersion, TrivyDBSchemaVersion, RegenerateCommand, agesOut.Format(time.DateOnly))
	}
	if deadline := agesOut.Add(-ShelfLifeLead); now.After(deadline) {
		return fmt.Errorf("the fixture DB (built %s) ages out %s and the guard fails %d days ahead of that, since %s; run %s",
			m.UpdatedAt.Format(time.DateOnly), agesOut.Format(time.DateOnly), int(ShelfLifeLead/(24*time.Hour)),
			deadline.Format(time.DateOnly), RegenerateCommand)
	}
	return nil
}

// scannerCacheFiles maps each embedded file to its place in Trivy's cache layout.
var scannerCacheFiles = []struct{ embedded, cache string }{
	{"testdata/trivy-db/trivy.db", "db/trivy.db"},
	{"testdata/trivy-db/metadata.json", "db/metadata.json"},
	{"testdata/java-db/trivy-java.db", "java-db/trivy-java.db"},
	{"testdata/java-db/metadata.json", "java-db/metadata.json"},
}

// WriteScannerCache writes the fixture vulnerability DB and the empty Java DB stub into
// dir in the layout Trivy reads with --cache-dir dir: db/trivy.db, db/metadata.json,
// java-db/trivy-java.db and java-db/metadata.json. It sets dir and every directory under it to 0755 and
// every file to 0644 after creating it, so the process umask cannot narrow them and the
// non-root scanner (uid 65532) of the production profile can read them.
func WriteScannerCache(dir string) error {
	// dir itself too: t.TempDir is 0700, and the scanner must traverse it.
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // G302: the scanner runs as another uid and must traverse the directory
		return fmt.Errorf("scantest: chmod %s: %w", dir, err)
	}
	for _, f := range scannerCacheFiles {
		b, err := scannerCache.ReadFile(f.embedded)
		if err != nil {
			return fmt.Errorf("scantest: read embedded %s: %w", f.embedded, err)
		}
		target := filepath.Join(dir, filepath.FromSlash(f.cache))
		sub := filepath.Dir(target)
		if err := os.MkdirAll(sub, 0o755); err != nil { //nolint:gosec // G301: the scanner runs as another uid and must read the directory
			return fmt.Errorf("scantest: create %s: %w", sub, err)
		}
		if err := os.Chmod(sub, 0o755); err != nil { //nolint:gosec // G302: as above
			return fmt.Errorf("scantest: chmod %s: %w", sub, err)
		}
		if err := os.WriteFile(target, b, 0o644); err != nil { //nolint:gosec // G306: the scanner runs as another uid and must read the file
			return fmt.Errorf("scantest: write %s: %w", target, err)
		}
		if err := os.Chmod(target, 0o644); err != nil { //nolint:gosec // G302: as above
			return fmt.Errorf("scantest: chmod %s: %w", target, err)
		}
	}
	return nil
}
