// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup_test

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
)

const crashSnapshot = "backups/prerestore-20260304T050607Z.db"

var errRollbackDies = errors.New("test: the process dies here")

// rollbackCases are what a swap can leave: the files of a data directory, and what they are once rolled back.
var rollbackCases = []struct {
	name        string
	files, want map[string]string
}{
	{
		name:  "a snapshot",
		files: map[string]string{"tierplan.db": "restored", "tierplan.db-wal": "restored-log", "tierplan.db-shm": "shm", crashSnapshot: "old"},
		want:  map[string]string{"tierplan.db": "old"},
	},
	{
		name: "a snapshot with its write-ahead log",
		files: map[string]string{
			"tierplan.db": "restored", "tierplan.db-wal": "restored-log", "tierplan.db-shm": "shm",
			crashSnapshot: "old", crashSnapshot + "-wal": "old-log",
		},
		want: map[string]string{"tierplan.db": "old", "tierplan.db-wal": "old-log"},
	},
	{
		name:  "no snapshot",
		files: map[string]string{"tierplan.db": "restored", "tierplan.db-wal": "restored-log", "tierplan.db-shm": "shm"},
		want:  map[string]string{},
	},
}

// layOut writes files into a new data directory with the marker a swap leaves beside them.
func layOut(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := ""
	if _, ok := files[crashSnapshot]; ok {
		snapshot = filepath.Join(dir, crashSnapshot)
	}
	if err := backup.WriteMarker(dir, snapshot, time.Now(), "job-1"); err != nil {
		t.Fatal(err)
	}
	return dir
}

// rollBack does what a start does with the marker it finds, dying after the step of that number, counted from 1; 0 never
// dies. It reports the steps it took and whether it died.
func rollBack(t *testing.T, dir string, dieAfter int) (steps []string, died bool) {
	t.Helper()
	m, pending, err := backup.ReadMarker(dir)
	if err != nil || !pending || m.JobID != "job-1" {
		t.Fatalf("ReadMarker = %+v, %v, %v; want the marker of job-1", m, pending, err)
	}
	if m.State == backup.MarkerRolledBack {
		return nil, false // nothing is left to move
	}
	err = backup.RollbackRestore(dir, m, func(step string) error {
		steps = append(steps, step)
		if len(steps) == dieAfter {
			return errRollbackDies
		}
		return nil
	})
	if err != nil && !errors.Is(err, errRollbackDies) {
		t.Fatalf("RollbackRestore: %v", err)
	}
	return steps, err != nil
}

// databaseFiles are the live database's files and the snapshot's, by name, with their content.
func databaseFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, rel := range []string{"tierplan.db", "tierplan.db-wal", "tierplan.db-shm", crashSnapshot, crashSnapshot + "-wal"} {
		raw, err := os.ReadFile(filepath.Join(dir, rel)) //nolint:gosec // a file in the test directory
		if err == nil {
			out[rel] = string(raw)
		}
	}
	return out
}

// A process that dies after any step of a rollback, and again after any step of the next attempt, leaves a directory the
// attempt after that brings to the previous files, the snapshot's write-ahead log included.
func TestRollbackCanBeRepeatedAfterACrashAtAnyStep(t *testing.T) {
	t.Parallel()
	for _, c := range rollbackCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			all, _ := rollBack(t, layOut(t, c.files), 0)
			if len(all) < 5 || all[0] != "marker "+backup.MarkerRollingBack || all[len(all)-1] != "marker "+backup.MarkerRolledBack {
				t.Fatalf("steps = %q, want the marker written first and last", all)
			}
			check := func(dir string, died ...int) {
				t.Helper()
				if got := databaseFiles(t, dir); !maps.Equal(got, c.want) {
					t.Errorf("died after steps %v of %q: files = %v, want %v", died, all, got, c.want)
				}
				if m, _, _ := backup.ReadMarker(dir); m.State != backup.MarkerRolledBack {
					t.Errorf("died after steps %v: marker = %+v, want rolled back", died, m)
				}
			}
			for first := 1; first <= len(all); first++ {
				dir := layOut(t, c.files)
				if _, died := rollBack(t, dir, first); !died {
					t.Fatalf("did not stop after step %d of %q", first, all)
				}
				rest, _ := rollBack(t, dir, 0)
				check(dir, first)
				for second := 1; second <= len(rest); second++ {
					dir := layOut(t, c.files)
					rollBack(t, dir, first)
					rollBack(t, dir, second)
					rollBack(t, dir, 0)
					check(dir, first, second)
				}
			}
		})
	}
}

func TestRollbackPendingRefusesOnlyAHalfDoneRollback(t *testing.T) {
	t.Parallel()
	dir := layOut(t, rollbackCases[0].files)
	if err := backup.RollbackPending(dir); err != nil {
		t.Errorf("a restore waiting for its start: %v", err)
	}
	steps, _ := rollBack(t, dir, 1)
	if !slices.Equal(steps, []string{"marker " + backup.MarkerRollingBack}) {
		t.Fatalf("steps = %q", steps)
	}
	if err := backup.RollbackPending(dir); err == nil {
		t.Error("a half done rollback was not refused")
	}
	rollBack(t, dir, 0)
	if err := backup.RollbackPending(dir); err != nil {
		t.Errorf("a rolled back restore: %v", err)
	}
	if err := backup.RollbackPending(t.TempDir()); err != nil {
		t.Errorf("no marker: %v", err)
	}
}
