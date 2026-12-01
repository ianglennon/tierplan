// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scantest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckShelfLifeWithAnInjectedClock(t *testing.T) {
	built := time.Date(2026, 11, 30, 18, 59, 40, 0, time.UTC)
	deadline := built.Add(FixtureDBMaxAge - ShelfLifeLead)
	day := 24 * time.Hour
	meta := func(version int) DBMetadata {
		return DBMetadata{Version: version, UpdatedAt: built, NextUpdate: built.Add(day)}
	}

	tests := []struct {
		name    string
		meta    DBMetadata
		now     time.Time
		wantErr bool
	}{
		{"schema 1 is refused", meta(1), built, true},
		{"schema 3 is refused", meta(3), built, true},
		{"built today is accepted", meta(TrivyDBSchemaVersion), built, false},
		{"304 days old is accepted", meta(TrivyDBSchemaVersion), built.Add(304 * day), false},
		{"exactly the deadline is accepted", meta(TrivyDBSchemaVersion), deadline, false},
		{"one second after the deadline is refused", meta(TrivyDBSchemaVersion), deadline.Add(time.Second), true},
		{"past the maximum age is refused", meta(TrivyDBSchemaVersion), built.Add(FixtureDBMaxAge + day), true},
		{"a wrong schema is refused even when young", meta(1), built.Add(day), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckShelfLife(tc.meta, tc.now)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("CheckShelfLife: unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("CheckShelfLife: want an error, got none")
			}
			if !strings.Contains(err.Error(), RegenerateCommand) {
				t.Errorf("the message does not name %s: %v", RegenerateCommand, err)
			}
			if want := built.Add(FixtureDBMaxAge).Format(time.DateOnly); !strings.Contains(err.Error(), want) {
				t.Errorf("the message does not name the age-out date %s: %v", want, err)
			}
		})
	}
}

// TestFixtureDBShelfLife is the guard: it fails 60 days before the committed fixture
// DB ages out, or at once when its schema is not the pinned Trivy's. It is the only
// test here that reads the real clock.
func TestFixtureDBShelfLife(t *testing.T) {
	meta, err := FixtureDBMetadata()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckShelfLife(meta, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestWriteScannerCacheModes(t *testing.T) {
	// t.TempDir is 0700 itself, so the root of the cache must be widened too.
	dir := t.TempDir()
	if err := WriteScannerCache(dir); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"", "db", "java-db"} {
		info, err := os.Stat(filepath.Join(dir, d))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); !info.IsDir() || got != 0o755 {
			t.Errorf("%q: dir=%v mode %o, want a directory with 0755", d, info.IsDir(), got)
		}
	}
	if len(scannerCacheFiles) != 4 {
		t.Fatalf("%d cache files, want 4", len(scannerCacheFiles))
	}
	for _, f := range scannerCacheFiles {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f.cache))) //nolint:gosec // G304: a file this test wrote under its own t.TempDir, named by the embedded cache table
		if err != nil {
			t.Fatal(err)
		}
		want, err := scannerCache.ReadFile(f.embedded)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from the embedded %s", f.cache, f.embedded)
		}
		info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f.cache)))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o644 {
			t.Errorf("%s: mode %o, want 0644", f.cache, got)
		}
	}
}
