// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/ianglennon/tierplan/internal/store"
)

// renameFile is os.Rename for the files of a snapshot. A test gives it the answer of a mount of its own.
var renameFile = os.Rename

// flushFolder is syncFile for the data directory. A test looks at what is there when it is called.
var flushFolder = syncFile

// movingSuffix ends the name of the copy of a file of a snapshot that is on a mount of its own.
const movingSuffix = ".moving"

// PutBack moves a snapshot in backups/ back over the live database of dataDir. The replaced database's write-ahead log
// and shared memory go with it, so nothing of it is replayed into the old one, and a write-ahead log beside the
// snapshot moves with the snapshot. It only deletes and renames: it needs no free space, and the database keeps the
// owner and mode of the snapshot's file.
//
// When backups/ is a mount of its own, which a rename cannot cross, the snapshot is copied beside the database, flushed,
// given its name and only then removed. That needs room for the copy, which the removed database has left, and the copy
// has the snapshot's mode and the owner of this process.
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
	// copied are the files that were copied out of a mount of their own and are still to be removed there.
	var copied []string
	// move renames a file of the snapshot into place; one that is not there was moved before.
	move := func(from, to, step string) error {
		err := renameFile(from, to)
		if errors.Is(err, syscall.EXDEV) {
			var made bool
			if made, err = copyInto(from, to); made {
				copied = append(copied, from)
			}
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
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
			if err := flushFolder(dataDir); err != nil {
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
		for _, f := range []struct {
			path, step string
			flush      bool
		}{
			{live + "-wal", "remove the restored write-ahead log", false},
			// A write-ahead log that a power cut brings back without its database would be taken for the snapshot's.
			{live + "-shm", "remove the restored shared memory", true},
			{live, "remove the restored database", false},
		} {
			if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove %s: %w", f.path, err)
			}
			if f.flush {
				if err := flushFolder(dataDir); err != nil {
					return fmt.Errorf("flush the data directory: %w", err)
				}
			}
			if err := done(f.step); err != nil {
				return err
			}
		}
		// Flushed before anything takes their names.
		if err := flushFolder(dataDir); err != nil {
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
	if err := flushFolder(dataDir); err != nil {
		return fmt.Errorf("flush the data directory: %w", err)
	}
	// The snapshot goes first and its write-ahead log after it: while the snapshot is there, another attempt copies both
	// again, and once it is gone there is nothing left to do. A file that cannot be removed stays and does no harm, since
	// the database is in its place already.
	for _, from := range slices.Backward(copied) {
		if err := os.Remove(from); err == nil {
			if err := done("remove the copied " + filepath.Base(from)); err != nil {
				return err
			}
		}
	}
	return tell(MarkerRolledBack)
}

// copyInto writes a copy of the file from as to, whole and flushed: beside to first, then renamed. It says whether it
// made one; a from that is not there is fs.ErrNotExist.
func copyInto(from, to string) (made bool, err error) {
	src, err := os.Open(from) //nolint:gosec // a checked name in backups/
	if err != nil {
		return false, err
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil {
		return false, err
	}
	part := to + movingSuffix
	dst, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm()) //nolint:gosec // beside the database
	if err != nil {
		return false, err
	}
	defer func() {
		if !made {
			_ = os.Remove(part)
		}
	}()
	// The mode of the snapshot, whatever the umask or a file left behind says.
	err = dst.Chmod(info.Mode().Perm())
	if err == nil {
		_, err = io.Copy(dst, src)
	}
	if err == nil {
		err = dst.Sync()
	}
	if err = errors.Join(err, dst.Close()); err != nil {
		return false, err
	}
	if err := os.Rename(part, to); err != nil {
		return false, err
	}
	return true, nil
}
