// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ianglennon/tierplan/internal/store"
)

// renameFile is os.Rename for the files of a snapshot. A test gives it the answer of a mount of its own.
var renameFile = os.Rename

// movingSuffix ends the name of the copy of a file of a snapshot that is on a mount of its own.
const movingSuffix = ".moving"

// PutBack moves a snapshot in backups/ back over the live database of dataDir. The replaced database's write-ahead log
// and shared memory go with it, so nothing of it is replayed into the old one, and a write-ahead log beside the
// snapshot moves with the snapshot. It only deletes and renames: it needs no free space, and the database keeps the
// owner and mode of the snapshot's file.
//
// PutBack takes no lock: the caller holds the data directory's lock and knows that no server runs (D-18).
//
// snapshot is the file name inside backups/; only its base name is used. An empty one says that no database was
// replaced: the live database is then removed, so that the next start makes a fresh one. Only a restore passes that.
//
// mark keeps how far it is: MarkerRollingBack before the first file is touched, MarkerRolledBack once the files are
// flushed. after, for tests, is called after each step, and an error from it stops there, as a crash would.
//
// It can be called again after a process that died between any two of its steps, since it reads from the files alone
// how far that one came. For that reason a snapshot that is gone, beside a database, means that it was moved: the call
// succeeds and touches no file. A caller on its first attempt has to see for itself that the snapshot is there.
func PutBack(dataDir, snapshot string, mark func(state string) error, after ...func(step string) error) error {
	done := func(step string) error {
		for _, f := range after {
			if err := f(step); err != nil {
				return err
			}
		}
		return nil
	}
	tell := func(state string) error {
		if err := mark(state); err != nil {
			return err
		}
		return done("marker " + state)
	}
	// move renames a file of the snapshot into place; one that is not there was moved before.
	move := func(from, to, step string) error {
		if err := renameFile(from, to); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("move %s back: %w", from, err)
		}
		return done(step)
	}
	live := filepath.Join(dataDir, store.DatabaseFile)
	liveExists, err := fileExists(live)
	if err != nil {
		return err
	}
	var snap string
	var snapLogExists bool
	if snapshot != "" {
		base := filepath.Base(snapshot)
		if base == "." || base == ".." || base == string(filepath.Separator) {
			return fmt.Errorf("%q is not the name of a snapshot", snapshot)
		}
		snap = filepath.Join(dataDir, backupsDir, base)
		info, err := os.Stat(snap)
		switch {
		case errors.Is(err, fs.ErrNotExist) && liveExists:
			// The snapshot is the last file to move, so without it an earlier attempt had moved everything.
			if err := syncFile(dataDir); err != nil {
				return fmt.Errorf("flush the data directory: %w", err)
			}
			return tell(MarkerRolledBack)
		case err != nil:
			return fmt.Errorf("the snapshot %s cannot be found: %w", snap, err)
		case !info.Mode().IsRegular():
			return fmt.Errorf("the snapshot %s is not a file", snap)
		}
		if snapLogExists, err = fileExists(snap + walSuffix); err != nil {
			return err
		}
	}
	if err := tell(MarkerRollingBack); err != nil {
		return err
	}
	// The replaced files go first, the database last. So an earlier attempt that left no live database beside the
	// snapshot has removed them all, and a write-ahead log that is there is then the snapshot's, moved already, and must
	// stay. It cannot be that one while the snapshot's log is still beside the snapshot.
	if liveExists || snap == "" || snapLogExists {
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
	return tell(MarkerRolledBack)
}
