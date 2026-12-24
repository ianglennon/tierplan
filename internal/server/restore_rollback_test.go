// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/store"
)

// A restore that was rolled back reads failed with restore_rolled_back also when the process died during the rollback, or
// when the outcome could not be written the first time (phase 49 review, IN-A1).

const rolledBackJob = "job-restore-1"

var errDies = errors.New("test: the process dies here")

// markJob rewrites the marker of dir as the one of a restore started from the web UI, which names its job.
func markJob(t *testing.T, dir, snapshot string) {
	t.Helper()
	if err := backup.WriteMarker(dir, snapshot, time.Now(), rolledBackJob); err != nil {
		t.Fatal(err)
	}
}

// snapshotWithALog leaves the snapshot of dir as a plain copy of a damaged database is saved: the row 'in_the_log' is in
// its write-ahead log and not yet in its main file.
func snapshotWithALog(t *testing.T, dir, snapshot string) {
	t.Helper()
	work := t.TempDir()
	read := func(path string) []byte {
		raw, err := os.ReadFile(path) //nolint:gosec // a file in a test directory
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	write := func(path string, raw []byte) {
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(work, store.DatabaseFile), read(snapshot))
	st, err := store.Open(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.Write.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('in_the_log', 'yes', 1)`); err != nil {
		t.Fatal(err)
	}
	// Copied while the database is open, so nothing has been folded into the main file.
	write(snapshot, read(filepath.Join(work, store.DatabaseFile)))
	wal := read(filepath.Join(work, store.DatabaseFile+"-wal"))
	if len(wal) == 0 {
		t.Fatal("the test made no write-ahead log")
	}
	write(snapshot+"-wal", wal)
}

// dieInRollback rolls dir back as a start would and stops after the step of that number; 0 takes none, and it reports
// false when the rollback has fewer steps.
func dieInRollback(t *testing.T, dir string, step int) bool {
	t.Helper()
	if step == 0 {
		return true
	}
	m, _, err := backup.ReadMarker(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	err = backup.RollbackRestore(dir, m, func(string) error {
		if n++; n == step {
			return errDies
		}
		return nil
	})
	if err != nil && !errors.Is(err, errDies) {
		t.Fatal(err)
	}
	return err != nil
}

func startRolledBack(t *testing.T, dir string) *Server {
	t.Helper()
	srv, err := Build(context.Background(), testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": dir}), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return srv
}

func liveCount(t *testing.T, srv *Server, query string) int {
	t.Helper()
	var n int
	if err := srv.Store().Read.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// wantRolledBack checks the end of a rollback: the job failed with restore_rolled_back, one audit row, no marker, and
// nothing of the restored database.
func wantRolledBack(t *testing.T, srv *Server, dir string) {
	t.Helper()
	var state, items string
	if err := srv.Store().Read.QueryRow(`SELECT state, items FROM jobs WHERE id = ?`, rolledBackJob).Scan(&state, &items); err != nil {
		t.Fatalf("the job of the restore: %v", err)
	}
	if state != jobs.JobFailed || !strings.Contains(items, jobstore.CodeRestoreRolledBack) {
		t.Errorf("job = %s %s, want failed with %s", state, items, jobstore.CodeRestoreRolledBack)
	}
	if n := liveCount(t, srv, `SELECT COUNT(*) FROM audit_log WHERE action = 'backup.failed'`); n != 1 {
		t.Errorf("backup.failed rows = %d, want 1", n)
	}
	if n := liveCount(t, srv, `SELECT COUNT(*) FROM settings WHERE key = 'from_the_restore'`); n != 0 {
		t.Error("the restored database is still in use")
	}
	if _, pending, _ := backup.ReadMarker(dir); pending {
		t.Error("the marker is still there")
	}
}

func TestRestoreRollbackIsFinishedAfterACrashAtAnyStep(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		withLog bool
	}{{"a snapshot", false}, {"a snapshot with its write-ahead log", true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			// Step 0 is a marker of the old form, with no state: the start rolls back itself.
			for step := 0; ; step++ {
				dir, snapshot := pendingRestore(t)
				if c.withLog {
					snapshotWithALog(t, dir, snapshot)
				}
				markJob(t, dir, snapshot)
				if !dieInRollback(t, dir, step) {
					if step < 7 {
						t.Fatalf("the rollback has only %d steps", step-1)
					}
					return
				}
				srv := startRolledBack(t, dir)
				wantRolledBack(t, srv, dir)
				if n := liveCount(t, srv, `SELECT COUNT(*) FROM users WHERE username = 'oldadmin'`); n != 1 {
					t.Errorf("died after step %d: the old admin is missing", step)
				}
				if c.withLog && liveCount(t, srv, `SELECT COUNT(*) FROM settings WHERE key = 'in_the_log'`) != 1 {
					t.Errorf("died after step %d: what the snapshot's write-ahead log held is lost", step)
				}
				if err := srv.Close(); err != nil {
					t.Fatal(err)
				}
				if t.Failed() {
					t.Fatalf("died after step %d", step)
				}
			}
		})
	}
}

// A restore that replaced no database has no snapshot: its rollback removes the restored database, and must not remove
// the one the next start makes in its place.
func TestRestoreRollbackWithoutASnapshotIsFinishedAfterACrashAtAnyStep(t *testing.T) {
	t.Parallel()
	for step := 0; ; step++ {
		dir, snapshot := pendingRestore(t)
		if err := os.Remove(snapshot); err != nil {
			t.Fatal(err)
		}
		markJob(t, dir, "")
		if !dieInRollback(t, dir, step) {
			if step < 5 {
				t.Fatalf("the rollback has only %d steps", step-1)
			}
			return
		}
		srv := startRolledBack(t, dir)
		wantRolledBack(t, srv, dir)
		if err := srv.Close(); err != nil {
			t.Fatal(err)
		}
		if t.Failed() {
			t.Fatalf("died after step %d", step)
		}
	}
}

func TestRestoreRollbackOutcomeIsWrittenAtALaterStart(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, refuse string
		snapshot     bool
	}{
		{name: "the job cannot be written", refuse: restoreRefusingJobs, snapshot: true},
		{name: "the audit row cannot be written", snapshot: true,
			refuse: `CREATE TRIGGER no_jobs BEFORE INSERT ON audit_log WHEN NEW.action = 'backup.failed' BEGIN SELECT RAISE(ABORT, 'test: no audit'); END`},
		// The database is the one the start after the rollback made, so the refusal is put into it there.
		{name: "no snapshot", refuse: restoreRefusingJobs},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir, snapshot := pendingRestore(t)
			if c.snapshot {
				onFile(t, snapshot, c.refuse)
				markJob(t, dir, snapshot)
			} else {
				if err := os.Remove(snapshot); err != nil {
					t.Fatal(err)
				}
				markJob(t, dir, "")
				dieInRollback(t, dir, 1000)
				startFresh(t, dir)
				onDatabase(t, dir, c.refuse)
			}

			srv := startRolledBack(t, dir)
			if m, pending, _ := backup.ReadMarker(dir); !pending || m.State != backup.MarkerRolledBack {
				t.Fatalf("marker = %+v (%v), want it kept as rolled back", m, pending)
			}
			// The database is in use from here on: nothing may move or delete it.
			if _, err := srv.Store().Write.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('since_the_rollback', 'yes', 1)`); err != nil {
				t.Fatal(err)
			}
			if err := srv.Close(); err != nil {
				t.Fatal(err)
			}
			onDatabase(t, dir, `DROP TRIGGER no_jobs`)

			srv = startRolledBack(t, dir)
			defer func() { _ = srv.Close() }()
			wantRolledBack(t, srv, dir)
			if n := liveCount(t, srv, `SELECT COUNT(*) FROM settings WHERE key = 'since_the_rollback'`); n != 1 {
				t.Error("the database in use was replaced")
			}
		})
	}
}

// startFresh makes the database a start after the rollback of a restore that replaced nothing would make, without
// recording anything: the marker is set aside while it runs.
func startFresh(t *testing.T, dir string) {
	t.Helper()
	marker := filepath.Join(dir, backup.PendingMarker)
	if err := os.Rename(marker, marker+".aside"); err != nil {
		t.Fatal(err)
	}
	srv := startRolledBack(t, dir)
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(marker+".aside", marker); err != nil {
		t.Fatal(err)
	}
}

// onFile runs statements on a database file that is not the live one.
func onFile(t *testing.T, path, query string) {
	t.Helper()
	work := t.TempDir()
	raw, err := os.ReadFile(path) //nolint:gosec // a file in a test directory
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, store.DatabaseFile), raw, 0o600); err != nil { //nolint:gosec // a file in a test directory
		t.Fatal(err)
	}
	onDatabase(t, work, query)
	if raw, err = os.ReadFile(filepath.Join(work, store.DatabaseFile)); err != nil { //nolint:gosec // a file in a test directory
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil { //nolint:gosec // a file in a test directory
		t.Fatal(err)
	}
}
