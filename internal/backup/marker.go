// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
)

// PendingMarker is the file, in the data directory, that a restore writes right
// before it swaps the database (Staged.SwapWithMarker). The next start finishes
// the restore: it removes the marker once the restored database has started,
// and when the restored database cannot start it puts the pre-restore snapshot
// back (T-03-105). The marker's State carries that rollback across a process that
// dies during it, and it is removed only once the outcome is recorded.
const PendingMarker = "restore-pending"

// The states of a marker. A marker without one is a restore that is waiting for
// its one start.
const (
	// MarkerRollingBack is written before the rollback touches the first file.
	// The next start finishes the rollback.
	MarkerRollingBack = "rolling_back"
	// MarkerRolledBack is written once the previous files are back in place and
	// flushed. Nothing is left to move or delete: only the outcome is to be
	// recorded, and the database that is live may be in use again.
	MarkerRolledBack = "rolled_back"
)

// Marker is the content of the restore-pending file.
type Marker struct {
	// Snapshot is the file name, inside backups/, of the pre-restore snapshot.
	// It is empty when the restore replaced no database.
	Snapshot string `json:"snapshot"`
	// Started is when the swap happened.
	Started time.Time `json:"started"`
	// JobID is the job of the restore, whose end the next start writes (Phase 49, D-30): the restore replaces the database
	// the job is written in, so its ID travels here. A marker without one is from an older version or from the setup wizard
	// and has no job to finish.
	JobID string `json:"jobId,omitempty"`
	// State is empty, MarkerRollingBack or MarkerRolledBack.
	State string `json:"state,omitempty"`
	// Audited says that the rollback's audit row is written, so a later start that still has the job to record writes no
	// second one.
	Audited bool `json:"audited,omitempty"`
}

// SnapshotPath is where the snapshot is, or "" when there is none. Only the base
// name is used, so a marker can never point outside backups/.
func (m Marker) SnapshotPath(dataDir string) string {
	if m.Snapshot == "" {
		return ""
	}
	return filepath.Join(dataDir, backupsDir, filepath.Base(m.Snapshot))
}

// WriteMarker records a swap. snapshotPath is what PreRestoreSnapshot returned,
// empty when no database was replaced; jobID is the restore's job, empty when it
// has none. The file is 0600, written whole and flushed, with the directory,
// before WriteMarker returns.
func WriteMarker(dataDir, snapshotPath string, started time.Time, jobID string) error {
	m := Marker{Started: started.UTC(), JobID: jobID}
	if snapshotPath != "" {
		m.Snapshot = filepath.Base(snapshotPath)
	}
	return writeMarker(dataDir, m)
}

// MarkAudited records in the marker m of a rolled back restore that its audit row is written.
func MarkAudited(dataDir string, m Marker) error {
	m.State, m.Audited = MarkerRolledBack, true
	return writeMarker(dataDir, m)
}

// writeMarker replaces the marker whole.
func writeMarker(dataDir string, m Marker) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode the restore marker: %w", err)
	}
	path := filepath.Join(dataDir, PendingMarker)
	tmp, err := os.CreateTemp(dataDir, ".restore-pending-*")
	if err != nil {
		return fmt.Errorf("write the restore marker: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // a no-op after the rename
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write the restore marker: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write the restore marker: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write the restore marker: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write the restore marker: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write the restore marker: %w", err)
	}
	return syncFile(dataDir)
}

// ReadMarker reads the marker. The bool is false when there is none. A marker
// that cannot be read is reported with true and the error, so the caller knows a
// restore was pending even though it cannot tell which snapshot to go back to.
func ReadMarker(dataDir string) (Marker, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, PendingMarker)) //nolint:gosec // a fixed name in the data directory
	if errors.Is(err, fs.ErrNotExist) {
		return Marker{}, false, nil
	}
	if err != nil {
		return Marker{}, true, fmt.Errorf("read the restore marker: %w", err)
	}
	var m Marker
	if err := json.Unmarshal(raw, &m); err != nil {
		return Marker{}, true, fmt.Errorf("the restore marker is not valid: %w", err)
	}
	return m, true, nil
}

// RemoveMarker deletes the marker. A missing one is not an error.
func RemoveMarker(dataDir string) error {
	if err := os.Remove(filepath.Join(dataDir, PendingMarker)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the restore marker: %w", err)
	}
	return syncFile(dataDir)
}

// RollbackPending refuses work on the database of a data directory whose restore
// was being rolled back when the process died. Its files are half moved, and the
// next start of the server finishes the move; anything that opened, created or
// replaced the database before that could lose the previous data.
func RollbackPending(dataDir string) error {
	// A marker that cannot be read says nothing about a rollback: the server discards it too.
	if m, pending, err := ReadMarker(dataDir); err == nil && pending && m.State == MarkerRollingBack {
		return fmt.Errorf("a restore was being rolled back when TierPlan stopped: start TierPlan once so it can finish, then run this again (%s)",
			filepath.Join(dataDir, PendingMarker))
	}
	return nil
}

// RollbackRestore puts the snapshot a pending restore took back as the live
// database. The restored database's journal files go with it, so nothing of it is
// replayed into the old one. It must be called with the data-directory lock held
// and no store open. A marker with no snapshot means the restore replaced
// nothing, so the restored database is removed and the next start makes a fresh
// one.
//
// It can be called again after a process that died between any two of its steps:
// the marker says MarkerRollingBack before the first file is touched and
// MarkerRolledBack once the files are flushed. The marker stays, for the caller to
// remove once it has recorded the outcome; a marker that already says
// MarkerRolledBack must not be passed in again. after, for tests, is called after
// each step, and an error from it stops the rollback there, as a crash would.
func RollbackRestore(dataDir string, m Marker, after ...func(step string) error) error {
	done := func(step string) error {
		for _, f := range after {
			if err := f(step); err != nil {
				return err
			}
		}
		return nil
	}
	mark := func(state string) error {
		next := m
		next.State = state
		if err := writeMarker(dataDir, next); err != nil {
			return err
		}
		return done("marker " + state)
	}
	// move renames a file of the snapshot into place; one that is not there was moved before.
	move := func(from, to, step string) error {
		if err := os.Rename(from, to); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("move %s back: %w", from, err)
		}
		return done(step)
	}
	live := filepath.Join(dataDir, store.DatabaseFile)
	snap := m.SnapshotPath(dataDir)
	resumed := m.State == MarkerRollingBack
	liveExists, err := fileExists(live)
	if err != nil {
		return err
	}
	if snap != "" {
		if _, err := os.Stat(snap); err != nil {
			// The snapshot is the last file to move, so without it an interrupted rollback that left a
			// database live had moved everything.
			if resumed && liveExists && errors.Is(err, fs.ErrNotExist) {
				if err := syncFile(dataDir); err != nil {
					return fmt.Errorf("flush the data directory: %w", err)
				}
				return mark(MarkerRolledBack)
			}
			return fmt.Errorf("the pre-restore snapshot %s cannot be found: %w", snap, err)
		}
	}
	if !resumed {
		if err := mark(MarkerRollingBack); err != nil {
			return err
		}
	}
	// The restored files go first, the database last. An interrupted rollback that finds no live database beside
	// the snapshot has removed them all, so a write-ahead log that is there is the snapshot's and must stay.
	if !resumed || liveExists || snap == "" {
		for _, f := range []struct{ path, step string }{
			{live + "-wal", "remove the restored write-ahead log"},
			{live + "-shm", "remove the restored shared memory"},
			{live, "remove the restored database"},
		} {
			if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove %s: %w", f.path, err)
			}
			if err := done(f.step); err != nil {
				return err
			}
		}
		// Flushed before anything takes their names.
		if err := syncFile(dataDir); err != nil {
			return fmt.Errorf("flush the data directory: %w", err)
		}
	}
	if snap != "" {
		// A snapshot saved as a plain copy of a damaged database carries its
		// write-ahead log; the log goes back first so the database is never
		// live without it.
		if err := move(snap+walSuffix, live+walSuffix, "move the snapshot's write-ahead log"); err != nil {
			return err
		}
		if err := move(snap, live, "move the snapshot"); err != nil {
			return err
		}
	}
	if err := syncFile(dataDir); err != nil {
		return fmt.Errorf("flush the data directory: %w", err)
	}
	return mark(MarkerRolledBack)
}

// fileExists reports whether there is a file at path.
func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look for %s: %w", path, err)
	}
	return true, nil
}
