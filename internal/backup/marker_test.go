// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
)

func TestMarkerRoundTripsAndIsPrivate(t *testing.T) {
	dir := t.TempDir()
	if _, pending, err := backup.ReadMarker(dir); pending || err != nil {
		t.Fatalf("ReadMarker on a clean directory = %v, %v", pending, err)
	}
	started := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	snap := filepath.Join(dir, "backups", "prerestore-20260304T050607Z.db")
	if err := backup.WriteMarker(dir, snap, started, ""); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, backup.PendingMarker))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("marker = %v, %v; want 0600", info, err)
	}
	m, pending, err := backup.ReadMarker(dir)
	if err != nil || !pending {
		t.Fatalf("ReadMarker = %v, %v", pending, err)
	}
	if m.Snapshot != "prerestore-20260304T050607Z.db" || !m.Started.Equal(started) {
		t.Fatalf("marker = %+v", m)
	}
	if got := m.SnapshotPath(dir); got != snap {
		t.Fatalf("SnapshotPath = %q, want %q", got, snap)
	}
	if err := backup.RemoveMarker(dir); err != nil {
		t.Fatal(err)
	}
	if _, pending, _ := backup.ReadMarker(dir); pending {
		t.Fatal("the marker survived RemoveMarker")
	}
	if err := backup.RemoveMarker(dir); err != nil {
		t.Fatalf("RemoveMarker twice: %v", err)
	}
}

// A version before the restore was a job wrote these two fields and no more. It is written here as text, so that the test
// cannot pass by reading back what the code of today writes.
func TestMarkerFromAnOlderVersionReadsBack(t *testing.T) {
	dir := t.TempDir()
	old := `{"snapshot":"prerestore-20260304T050607Z.db","started":"2026-03-04T05:06:07Z"}`
	if err := os.WriteFile(filepath.Join(dir, backup.PendingMarker), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	m, pending, err := backup.ReadMarker(dir)
	if err != nil || !pending {
		t.Fatalf("ReadMarker = %v, %v; want pending", pending, err)
	}
	if m.Snapshot != "prerestore-20260304T050607Z.db" || !m.Started.Equal(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)) || m.JobID != "" {
		t.Fatalf("marker = %+v, want the snapshot, its time and no job", m)
	}
}

// The job's ID travels in the marker (D-30). A version that knows no job reads the same file and ignores the field, and a
// marker without a job has no field at all.
func TestMarkerCarriesTheJobOfTheRestore(t *testing.T) {
	dir := t.TempDir()
	started := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	raw := func() []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, backup.PendingMarker)) //nolint:gosec // a fixed name in the test's directory
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if err := backup.WriteMarker(dir, "", started, "job-1"); err != nil {
		t.Fatal(err)
	}
	if m, pending, err := backup.ReadMarker(dir); err != nil || !pending || m.JobID != "job-1" {
		t.Fatalf("ReadMarker = %+v, %v, %v; want the job", m, pending, err)
	}
	var older struct {
		Snapshot string    `json:"snapshot"`
		Started  time.Time `json:"started"`
	}
	if err := json.Unmarshal(raw(), &older); err != nil || !older.Started.Equal(started) {
		t.Fatalf("an older version reads %+v, %v", older, err)
	}
	if err := backup.WriteMarker(dir, "", started, ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw()), "jobId") {
		t.Fatalf("a marker without a job says %s", raw())
	}
}

func TestMarkerThatCannotBeReadIsStillPending(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, backup.PendingMarker), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, pending, err := backup.ReadMarker(dir); !pending || err == nil {
		t.Fatalf("ReadMarker = %v, %v; want pending with an error", pending, err)
	}
}

func TestMarkerNeverPointsOutsideTheBackupsDirectory(t *testing.T) {
	dir := t.TempDir()
	m := backup.Marker{Snapshot: "../../etc/passwd"}
	if got, want := m.SnapshotPath(dir), filepath.Join(dir, "backups", "passwd"); got != want {
		t.Fatalf("SnapshotPath = %q, want %q", got, want)
	}
}

func TestRollbackPutsTheSnapshotBackAndDropsTheRestoredJournal(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("tierplan.db", "restored")
	write("tierplan.db-wal", "journal")
	write("tierplan.db-shm", "shm")
	write("backups/prerestore-20260304T050607Z.db", "old")
	if err := backup.WriteMarker(dir, filepath.Join(dir, "backups", "prerestore-20260304T050607Z.db"), time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	m, _, _ := backup.ReadMarker(dir)

	if err := backup.RollbackRestore(dir, m); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "tierplan.db")); string(got) != "old" { //nolint:gosec // a file in the test directory
		t.Fatalf("tierplan.db = %q, want the snapshot", got)
	}
	if m, pending, err := backup.ReadMarker(dir); !pending || err != nil || m.State != backup.MarkerRolledBack {
		t.Errorf("marker = %+v, %v, %v; want it kept as rolled back until the outcome is recorded", m, pending, err)
	}
	for _, gone := range []string{"tierplan.db-wal", "tierplan.db-shm", "backups/prerestore-20260304T050607Z.db"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s still exists", gone)
		}
	}
}

func TestRollbackWithoutASnapshotOnDiskChangesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tierplan.db"), []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backup.WriteMarker(dir, filepath.Join(dir, "backups", "prerestore-20260304T050607Z.db"), time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	m, _, _ := backup.ReadMarker(dir)
	if err := backup.RollbackRestore(dir, m); err == nil {
		t.Fatal("RollbackRestore succeeded with no snapshot to go back to")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "tierplan.db")); string(got) != "restored" { //nolint:gosec // a file in the test directory
		t.Fatalf("tierplan.db = %q, want it untouched", got)
	}
	if _, pending, _ := backup.ReadMarker(dir); !pending {
		t.Fatal("the marker was removed although nothing was rolled back")
	}
}

func TestRollbackOfARestoreThatReplacedNothingRemovesTheRestoredDatabase(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tierplan.db"), []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backup.WriteMarker(dir, "", time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	m, _, _ := backup.ReadMarker(dir)
	if err := backup.RollbackRestore(dir, m); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tierplan.db")); err == nil {
		t.Fatal("the restored database was kept")
	}
}

func TestRollbackMovesTheSnapshotsWriteAheadLogBackWithIt(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"tierplan.db": "restored", "tierplan.db-wal": "restored-journal",
		"backups/prerestore-20260304T050607Z.db": "old", "backups/prerestore-20260304T050607Z.db-wal": "old-journal",
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := backup.WriteMarker(dir, filepath.Join(dir, "backups", "prerestore-20260304T050607Z.db"), time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	m, _, _ := backup.ReadMarker(dir)
	if err := backup.RollbackRestore(dir, m); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"tierplan.db": "old", "tierplan.db-wal": "old-journal"} {
		if got, _ := os.ReadFile(filepath.Join(dir, name)); string(got) != want { //nolint:gosec // a file in the test directory
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "backups", "prerestore-20260304T050607Z.db-wal")); err == nil {
		t.Fatal("the snapshot's journal was copied, not moved")
	}
}
