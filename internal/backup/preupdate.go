// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
)

// KeepPreUpdate is how many snapshots from before an update survive (D-17).
const KeepPreUpdate = 3

const (
	// preUpdatePrefix names the snapshot from before an update, with preRestoreSuffix and the time of
	// preRestoreTimeLayout. It is a prefix of its own, so that neither of the other two pruners touches these files.
	preUpdatePrefix = "preupdate-"
	// partialSuffix ends the name of a snapshot that is still being written.
	partialSuffix = ".partial"
	// maxTagLength is the most characters an image tag has.
	maxTagLength = 128
)

// isTagRune reports whether an image tag may hold r.
func isTagRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-'
}

// PreUpdateName names the snapshot from before an update of version, taken at the time at:
// preupdate-<version>-<UTC time>.db. Of the version only the characters of an image tag are kept.
func PreUpdateName(version string, at time.Time) string {
	version = strings.Map(func(r rune) rune {
		if isTagRune(r) {
			return r
		}
		return -1
	}, version)
	if version == "" {
		version = "unknown"
	}
	version = version[:min(len(version), maxTagLength)]
	return preUpdatePrefix + version + "-" + at.UTC().Format(preRestoreTimeLayout) + preRestoreSuffix
}

// preUpdateTime is the time in the name of a snapshot from before an update; false for every other name.
func preUpdateTime(name string) (time.Time, bool) {
	stem, prefixed := strings.CutPrefix(name, preUpdatePrefix)
	stem, suffixed := strings.CutSuffix(stem, preRestoreSuffix)
	at := len(stem) - len(preRestoreTimeLayout)
	// A version of one character at least, and the dash before the time.
	if !prefixed || !suffixed || at < 2 || stem[at-1] != '-' || strings.ContainsFunc(stem[:at-1], func(r rune) bool { return !isTagRune(r) }) {
		return time.Time{}, false
	}
	t, err := time.Parse(preRestoreTimeLayout, stem[at:])
	return t, err == nil
}

// PreUpdateSnapshot saves the database of dataDir as backups/<name>, mode 0600, before an update (SELF-04). name is
// what PreUpdateName gave. The file is a VACUUM INTO copy that has passed PRAGMA quick_check, and it has its name only
// once it is whole and on the disk. A finished snapshot is never written over: the error is then fs.ErrExist.
//
// It is called with the server's database closed and the data directory's lock held, so that nothing is written after
// the copy and no one else writes in backups/.
//
// There is no other way to a snapshot: when this one fails there is no update, and no plain copy of the files takes its
// place (D-61). TIERPLAN_SKIP_PRE_MIGRATE_BACKUP does not switch it off (D-16).
func PreUpdateSnapshot(ctx context.Context, dataDir, name string) (err error) {
	if _, ok := preUpdateTime(name); !ok {
		return fmt.Errorf("%q is not the name of a snapshot from before an update", name)
	}
	// Opening the store makes a database where there is none, and an empty one is nothing to go back to.
	live := filepath.Join(dataDir, store.DatabaseFile)
	if _, err := os.Stat(live); err != nil {
		return fmt.Errorf("look for the database to save: %w", err)
	}
	dir := filepath.Join(dataDir, backupsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create backups directory %s: %w", dir, err)
	}
	path := filepath.Join(dir, name)
	switch _, err := os.Lstat(path); {
	case err == nil:
		return fmt.Errorf("write the snapshot %s: %w", path, fs.ErrExist)
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("write the snapshot %s: %w", path, err)
	}
	if err := removePartialPreUpdates(dir); err != nil {
		return fmt.Errorf("remove unfinished snapshots in %s: %w", dir, err)
	}
	partial := path + partialSuffix
	// Made empty here, which VACUUM INTO accepts, so that nobody else can read it while it is written.
	f, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a checked name in backups/
	if err != nil {
		return fmt.Errorf("write the snapshot %s: %w", path, err)
	}
	defer func() { _ = os.Remove(partial) }() // after success a second name of the snapshot
	if err := f.Close(); err != nil {
		return fmt.Errorf("write the snapshot %s: %w", path, err)
	}

	st, err := store.Open(ctx, dataDir)
	if err != nil {
		return fmt.Errorf("open the database to save it: %w", err)
	}
	if err := errors.Join(vacuumInto(ctx, st, partial), st.Close()); err != nil {
		return fmt.Errorf("write the snapshot %s: %w", path, err)
	}
	if err := quickCheck(ctx, partial); err != nil {
		return fmt.Errorf("check the snapshot %s: %w", path, err)
	}
	// vacuumInto set the mode. VACUUM INTO does not promise a durable file.
	if err := errors.Join(syncFile(partial), syncFile(dir)); err != nil {
		return fmt.Errorf("flush the snapshot %s: %w", path, err)
	}
	// A link, unlike a rename, never replaces a file that is there.
	if err := os.Link(partial, path); err != nil {
		return fmt.Errorf("name the snapshot %s: %w", path, err)
	}
	if err := errors.Join(os.Remove(partial), syncFile(dir)); err != nil {
		_ = os.Remove(path) // an error leaves no snapshot
		return fmt.Errorf("flush the snapshot %s: %w", path, err)
	}
	return nil
}

// quickCheck runs PRAGMA quick_check on the database file at path, which it opens read-only and without a write-ahead
// log, so that nothing is created beside it.
func quickCheck(ctx context.Context, path string) (err error) {
	dsn, err := store.FileURI(path, "mode=ro&immutable=1")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	rows, err := db.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return fmt.Errorf("quick_check: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var found []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return fmt.Errorf("quick_check: %w", err)
		}
		found = append(found, line)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("quick_check: %w", err)
	}
	if !slices.Equal(found, []string{"ok"}) {
		return fmt.Errorf("quick_check found: %s", strings.Join(found, "; "))
	}
	return nil
}

// removePartialPreUpdates removes what a process that died while it wrote a snapshot left behind.
func removePartialPreUpdates(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		name, partial := strings.CutSuffix(e.Name(), partialSuffix)
		if _, ok := preUpdateTime(name); partial && ok && !e.IsDir() {
			errs = append(errs, os.Remove(filepath.Join(dir, e.Name())))
		}
	}
	return errors.Join(errs...)
}

// PrunePreUpdate keeps the newest keep snapshots from before an update, by the time in their names, and removes the
// rest (D-17). It matches only preupdate-<version>-<time>.db, so it never removes another snapshot, a backup or any
// other file. The snapshot own, of the update that has just ended, stays whatever its time says: the clock may have been
// put back since the others were made. A missing directory is not an error. It is called only after an update that ended
// well.
func PrunePreUpdate(dataDir string, keep int, own string) error {
	dir := filepath.Join(dataDir, backupsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	type snapshot struct {
		name string
		at   time.Time
	}
	var snaps []snapshot
	for _, e := range entries {
		if at, ok := preUpdateTime(e.Name()); ok && !e.IsDir() {
			snaps = append(snaps, snapshot{e.Name(), at})
		}
	}
	slices.SortStableFunc(snaps, func(a, b snapshot) int { return a.at.Compare(b.at) })
	var errs []error
	for _, s := range snaps[:max(len(snaps)-keep, 0)] {
		if s.name != own {
			errs = append(errs, os.Remove(filepath.Join(dir, s.name)))
		}
	}
	return errors.Join(errs...)
}
