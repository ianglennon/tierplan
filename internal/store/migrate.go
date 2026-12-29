// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/ianglennon/tierplan/internal/selfupdate/faults"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

//go:embed migrations/*.sql
var migrationsEmbed embed.FS

const (
	// snapshotsKept is how many pre-migration snapshots survive (D-83).
	snapshotsKept = 3
	// FreeSpaceFactor is the multiple of the database size that must be free
	// before a migration attempts its snapshot (D-83). An update of TierPlan
	// itself asks for more, which is a figure of its own.
	FreeSpaceFactor = 2

	backupsDir     = "backups"
	snapshotPrefix = "tierplan-"
	snapshotSuffix = ".db"
	// partialSuffix ends the name of a snapshot that is still being written.
	partialSuffix = ".partial"
	// snapshotTimeLayout is the UTC timestamp in a snapshot's file name. It
	// sorts lexically in time order.
	snapshotTimeLayout = "20060102T150405Z"

	metaAppVersion = "app_version"
	// metaUpgradeSnapshot holds the upgradeRecord of an upgrade that has begun.
	metaUpgradeSnapshot = "upgrade_snapshot"
)

// ErrDowngrade is returned when the database was migrated by a newer TierPlan
// than the running binary (D-84). There are no down-migrations.
var ErrDowngrade = errors.New("the database schema is newer than this TierPlan version")

// MigrateOptions configures Migrate. The zero value of every function and FS
// field selects the production behaviour; tests inject the rest.
type MigrateOptions struct {
	// AppVersion is recorded in app_meta and names the next snapshot. Empty
	// means "dev".
	AppVersion string
	// DataDir holds tierplan.db and the backups directory.
	DataDir string
	// SkipBackup is TIERPLAN_SKIP_PRE_MIGRATE_BACKUP: no snapshot and no
	// free-space check (D-83).
	SkipBackup bool
	// Migrations overrides the embedded migrations. Files sit at the root.
	Migrations fs.FS
	// FreeBytes reports the bytes available to an unprivileged user at path.
	FreeBytes func(path string) (uint64, error)
	// Now supplies the snapshot timestamp.
	Now func() time.Time
	// SourceURL is the address of TierPlan's source (buildinfo.Info.SourceURL), where the refusal of a newer database
	// points to the guide. Empty means no link.
	SourceURL string
}

// fileHint is how an older TierPlan most often comes to meet a newer database: a compose or stack file that was not
// corrected after an update started the older version again (D-34). The heading it links to is in the upgrade guide.
func fileHint(sourceURL string) string {
	const hint = "If you start TierPlan from a compose or stack file, that file probably names an older version"
	if sourceURL == "" {
		return hint
	}
	return hint + ". See " + sourceURL + "/blob/main/docs/upgrade.md#when-your-file-names-an-older-version"
}

// MigrateResult describes what Migrate did.
type MigrateResult struct {
	// From and To are the schema versions before and after.
	From, To int64
	// SnapshotPath is the pre-migration snapshot, empty when there is none. An
	// earlier start of the same upgrade can have taken it.
	SnapshotPath string
}

// embeddedFS returns the embedded migrations rooted at the migrations folder. A test build can add one (faults).
func embeddedFS() (fs.FS, error) {
	built, err := fs.Sub(migrationsEmbed, "migrations")
	if err != nil {
		return nil, err
	}
	return faults.Migrations(built)
}

// embeddedTarget is the highest schema version this binary embeds.
func embeddedTarget() (int64, error) {
	fsys, err := embeddedFS()
	if err != nil {
		return 0, err
	}
	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return 0, err
	}
	var highest int64
	for _, name := range names {
		prefix, _, _ := strings.Cut(name, "_")
		v, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("migration %q has no numeric version prefix", name)
		}
		highest = max(highest, v)
	}
	return highest, nil
}

// TargetSchema is the highest schema version this binary embeds. A restore
// compares a backup's schema with it before doing any work (D-30).
func TargetSchema() (int64, error) { return embeddedTarget() }

// Migrate brings the database to this binary's schema version (D-82 to D-84).
//
// Before applying pending migrations to an existing database it writes a
// VACUUM INTO snapshot under <DataDir>/backups and keeps the newest three. When
// the migrations fail part way and TierPlan is started again, it keeps that
// snapshot and takes no other: a later one would hold a partly migrated
// database, and a few of them would push out the only way back.
// A database newer than the binary is refused with ErrDowngrade.
func Migrate(ctx context.Context, s *Store, o MigrateOptions) (MigrateResult, error) {
	if o.AppVersion == "" {
		o.AppVersion = "dev"
	}
	if o.Migrations == nil {
		fsys, err := embeddedFS()
		if err != nil {
			return MigrateResult{}, err
		}
		o.Migrations = fsys
	}
	if o.FreeBytes == nil {
		o.FreeBytes = FreeBytes
	}
	if o.Now == nil {
		o.Now = time.Now
	}

	p, err := goose.NewProvider(goose.DialectSQLite3, s.Write, o.Migrations)
	if err != nil {
		return MigrateResult{}, fmt.Errorf("prepare migrations: %w", err)
	}
	current, target, err := p.GetVersions(ctx)
	if err != nil {
		return MigrateResult{}, fmt.Errorf("read schema version: %w", err)
	}
	res := MigrateResult{From: current, To: current}

	if current > target {
		// After a failed upgrade the snapshot from before it is the one to
		// restore, whatever else is there.
		var newest string
		if rec, ok, err := readUpgradeRecord(ctx, s); err == nil && ok {
			newest = rec.path(o.DataDir)
		}
		if newest == "" {
			newest, _ = newestSnapshot(o.DataDir)
		}
		if newest == "" {
			newest = "none found in " + filepath.Join(o.DataDir, backupsDir)
		}
		return res, fmt.Errorf("%w: the database is at schema version %d but this binary only knows schema version %d; "+
			"run a newer TierPlan, or restore the newest backup: %s. %s",
			ErrDowngrade, current, target, newest, fileHint(o.SourceURL))
	}

	pending, err := p.HasPending(ctx)
	if err != nil {
		return res, fmt.Errorf("check pending migrations: %w", err)
	}
	described := describeSnapshot("")
	if pending && current > 0 {
		res.SnapshotPath, described, err = upgradeSnapshot(ctx, s, o, current)
		if err != nil {
			return res, err
		}
	}

	if pending && faults.SlowMigration {
		if err := faults.Delay(ctx); err != nil {
			return res, err
		}
	}
	if pending {
		if _, err := p.Up(ctx); err != nil {
			return res, fmt.Errorf("apply migrations (database snapshot: %s): %w", described, err)
		}
	}
	res.To = target

	err = s.Q.UpsertMeta(ctx, sqlc.UpsertMetaParams{
		Key: metaAppVersion, Value: o.AppVersion, UpdatedAt: o.Now().UTC().UnixNano(),
	})
	if err != nil {
		return res, fmt.Errorf("record app version: %w", err)
	}
	s.schemaVersion.Store(target)
	if faults.ExitsAfterMigration {
		return res, fmt.Errorf("test fault: this build ends once the database is at schema version %d", target)
	}
	return res, nil
}

// upgradeRecord is what app_meta holds of an upgrade that has begun and not
// ended: enough for the next start to tell the database from before it from one
// that is partly migrated.
type upgradeRecord struct {
	// started is the lastStart word of the database the upgrade began on.
	started string
	// from is the schema version it began on.
	from int64
	// file is the base name of its snapshot, empty when none was taken.
	file string
}

func (r upgradeRecord) String() string {
	return fmt.Sprintf("%s %d %s", r.started, r.from, r.file)
}

// path is the recorded snapshot, or "" when there is none or its file is not
// there any more. Only a name that listSnapshots finds is accepted.
func (r upgradeRecord) path(dataDir string) string {
	paths, err := listSnapshots(dataDir)
	if err != nil || r.file == "" {
		return ""
	}
	for _, path := range paths {
		if filepath.Base(path) != r.file {
			continue
		}
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			return path
		}
	}
	return ""
}

// readUpgradeRecord answers the record of the upgrade the database is in. It is
// false when there is none, or when a version has started since it was written:
// that upgrade is over.
func readUpgradeRecord(ctx context.Context, s *Store) (upgradeRecord, bool, error) {
	started, err := lastStart(ctx, s)
	if err != nil {
		return upgradeRecord{}, false, err
	}
	none := upgradeRecord{started: started}
	v, err := s.Q.GetMeta(ctx, metaUpgradeSnapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return none, false, nil
	}
	if err != nil {
		return none, false, fmt.Errorf("read the snapshot of the upgrade: %w", err)
	}
	parts := strings.SplitN(v, " ", 3)
	if len(parts) != 3 || parts[0] != started {
		return none, false, nil
	}
	from, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return none, false, nil //nolint:nilerr // a record that cannot be read is no record
	}
	return upgradeRecord{started: started, from: from, file: parts[2]}, true, nil
}

// lastStart is when a TierPlan last brought this database to its own schema, as
// a word to compare. Every version writes the row on every start that gets that
// far, and no server writes anything but migrations before it.
func lastStart(ctx context.Context, s *Store) (string, error) {
	at, err := s.Q.GetMetaUpdatedAt(ctx, metaAppVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return "never", nil
	}
	if err != nil {
		return "", fmt.Errorf("read when TierPlan last started: %w", err)
	}
	return strconv.FormatInt(at, 10), nil
}

// adoptSnapshot answers a record of an upgrade that a TierPlan up to v0.4 began
// and could not finish. It recorded nothing and took a snapshot at every start,
// so the first one since a version last ran is from before the upgrade. It is
// recorded only when its schema is older than the database's, which shows that
// migrations were applied since.
func adoptSnapshot(ctx context.Context, s *Store, dataDir, started string, current int64) (upgradeRecord, bool) {
	ns, err := strconv.ParseInt(started, 10, 64)
	if err != nil {
		return upgradeRecord{}, false
	}
	paths, err := listSnapshots(dataDir)
	if err != nil {
		return upgradeRecord{}, false
	}
	since := time.Unix(0, ns).UTC().Format(snapshotTimeLayout)
	prefix := snapshotPrefix + oldVersion(ctx, s) + "-"
	for _, path := range paths {
		name := filepath.Base(path)
		stem := strings.TrimSuffix(name, snapshotSuffix)
		at := len(stem) - len(snapshotTimeLayout)
		// One of the same second is that of the upgrade the last start ended:
		// a source build keeps its version, so the name does not tell them apart.
		if stem[:at] != prefix || stem[at:] <= since {
			continue
		}
		from, err := snapshotSchema(ctx, path)
		if err != nil {
			// A file that was not written to its end is not the way back.
			continue
		}
		return upgradeRecord{started: started, from: from, file: name}, from > 0 && from < current
	}
	return upgradeRecord{}, false
}

// snapshotSchema is the schema version of a snapshot, which it opens read-only
// and without a write-ahead log, so that nothing is created beside it.
func snapshotSchema(ctx context.Context, path string) (int64, error) {
	db, err := openPool(path, "mode=ro&immutable=1")
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()
	var v int64
	err = db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = 1").Scan(&v)
	return v, err
}

// upgradeSnapshot answers the snapshot from before the upgrade, and what to say
// of it when a migration fails.
//
// Once a migration was applied, only the snapshot that an earlier start took is
// from before the upgrade, so none is taken, even when that one is missing.
// Until then the database can still have changed since, by an offline command,
// so a start takes a new snapshot and removes the one it replaces.
func upgradeSnapshot(ctx context.Context, s *Store, o MigrateOptions, current int64) (path, described string, err error) {
	rec, begun, err := readUpgradeRecord(ctx, s)
	if err != nil {
		return "", "", err
	}
	if !begun {
		if old, ok := adoptSnapshot(ctx, s, o.DataDir, rec.started, current); ok {
			if err := writeUpgradeRecord(ctx, s, o, old); err != nil {
				return "", "", err
			}
			rec, begun = old, true
		}
	}
	var recorded string
	if begun {
		recorded = rec.path(o.DataDir)
	}
	if begun && (current > rec.from || o.SkipBackup) {
		if recorded == "" && rec.file != "" {
			return "", rec.file + " was taken before the upgrade and is not there any more", nil
		}
		return recorded, describeSnapshot(recorded), nil
	}

	rec.from, rec.file = current, ""
	if o.SkipBackup {
		return "", describeSnapshot(""), writeUpgradeRecord(ctx, s, o, rec)
	}
	if err := checkFreeSpace(s, o); err != nil {
		if recorded != "" {
			// The snapshot of the last start takes the space, and is still from
			// before the upgrade. Without it no later start could get past here.
			return recorded, describeSnapshot(recorded), nil
		}
		return "", "", err
	}
	if path, err = snapshot(ctx, s, o); err != nil {
		return path, "", err
	}
	rec.file = filepath.Base(path)
	if err := writeUpgradeRecord(ctx, s, o, rec); err != nil {
		return path, "", err
	}
	// The replaced one goes before the pruning counts, or it would push out the
	// snapshot of an earlier upgrade.
	if recorded != "" {
		if err := os.Remove(recorded); err != nil {
			return path, "", fmt.Errorf("remove the snapshot that %s replaces: %w", path, err)
		}
	}
	if err := pruneSnapshots(filepath.Dir(path), path); err != nil {
		return path, "", fmt.Errorf("prune old snapshots in %s: %w", filepath.Dir(path), err)
	}
	return path, describeSnapshot(path), nil
}

func writeUpgradeRecord(ctx context.Context, s *Store, o MigrateOptions, rec upgradeRecord) error {
	err := s.Q.UpsertMeta(ctx, sqlc.UpsertMetaParams{
		Key: metaUpgradeSnapshot, Value: rec.String(), UpdatedAt: o.Now().UTC().UnixNano(),
	})
	if err != nil {
		return fmt.Errorf("record the upgrade: %w", err)
	}
	return nil
}

func describeSnapshot(path string) string {
	if path == "" {
		return "none was taken"
	}
	return path
}

// checkFreeSpace refuses a snapshot when the data directory has less than
// twice the database (plus its WAL) free (D-83).
func checkFreeSpace(s *Store, o MigrateOptions) error {
	// The error is ignored on purpose: a migration must not fail over a size it
	// cannot read, so what could not be read counts as nothing.
	used, _ := s.DiskSize()
	need := uint64(used) * FreeSpaceFactor //nolint:gosec // file sizes are never negative
	free, err := o.FreeBytes(o.DataDir)
	if err != nil {
		return fmt.Errorf("check free space in %s before migrating: %w", o.DataDir, err)
	}
	if free < need {
		return fmt.Errorf("not enough free space in %s to snapshot the database before migrating: "+
			"%d bytes free, %d needed (twice the database size); free some space, or set "+
			"TIERPLAN_SKIP_PRE_MIGRATE_BACKUP=true to migrate without a snapshot", o.DataDir, free, need)
	}
	return nil
}

// snapshot writes VACUUM INTO <DataDir>/backups/tierplan-<oldver>-<ts>.db. The
// file has its name only once it is complete and on the disk.
func snapshot(ctx context.Context, s *Store, o MigrateOptions) (string, error) {
	dir := filepath.Join(o.DataDir, backupsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create backups directory %s: %w", dir, err)
	}
	if err := removePartialSnapshots(dir); err != nil {
		return "", fmt.Errorf("remove unfinished snapshots in %s: %w", dir, err)
	}
	path, err := freeSnapshotPath(dir, oldVersion(ctx, s), o.Now().UTC())
	if err != nil {
		return "", err
	}
	partial := path + partialSuffix
	if err := vacuumInto(ctx, s, partial); err != nil {
		_ = os.Remove(partial)
		return "", fmt.Errorf("snapshot the database to %s: %w", path, err)
	}
	if err := os.Rename(partial, path); err != nil {
		_ = os.Remove(partial)
		return "", fmt.Errorf("snapshot the database to %s: %w", path, err)
	}
	if err := syncPath(dir); err != nil {
		return path, fmt.Errorf("write %s to the disk: %w", dir, err)
	}
	return path, nil
}

// vacuumInto writes a private copy of the database to path and syncs it.
func vacuumInto(ctx context.Context, s *Store, path string) error {
	// VACUUM cannot run inside a transaction, so it gets a dedicated
	// connection from the write pool. The path is a bound parameter.
	conn, err := s.Write.Conn(ctx)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "VACUUM INTO ?", path)
	// The write pool has one connection: release it before anything else
	// (Up, Upsert) needs it.
	if err := errors.Join(err, conn.Close()); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	// SQLite does not sync the file that VACUUM INTO writes.
	return syncPath(path)
}

// syncPath flushes a file or a directory to the disk.
func syncPath(path string) error {
	f, err := os.Open(path) //nolint:gosec // a path inside the data directory
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// freeSnapshotPath names a snapshot after the time at, or after the first second
// from then that is not taken, so that a clock that stands still or went back
// never has one snapshot written over another.
func freeSnapshotPath(dir, version string, at time.Time) (string, error) {
	for {
		path := filepath.Join(dir, snapshotPrefix+version+"-"+at.Format(snapshotTimeLayout)+snapshotSuffix)
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", fmt.Errorf("name the snapshot: %w", err)
		}
		at = at.Add(time.Second)
	}
}

// removePartialSnapshots removes what a process that died while it wrote a
// snapshot left behind.
func removePartialSnapshots(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if name := e.Name(); strings.HasPrefix(name, snapshotPrefix) && strings.HasSuffix(name, snapshotSuffix+partialSuffix) {
			errs = append(errs, os.Remove(filepath.Join(dir, name)))
		}
	}
	return errors.Join(errs...)
}

// oldVersion is the app version recorded by the previous run, made safe for a
// file name.
func oldVersion(ctx context.Context, s *Store) string {
	v, err := s.Q.GetMeta(ctx, metaAppVersion)
	if err != nil || v == "" {
		return "unknown"
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '+', r == '-':
			return r
		}
		return '_'
	}, v)
}

// listSnapshots returns snapshot paths oldest first, ordered by the timestamp
// in the file name (the old version, which can contain "-", is ignored).
func listSnapshots(dataDir string) ([]string, error) {
	dir := filepath.Join(dataDir, backupsDir)
	return listSnapshotsIn(dir)
}

func listSnapshotsIn(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	type snap struct{ ts, name string }
	var snaps []snap
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, snapshotPrefix) || !strings.HasSuffix(name, snapshotSuffix) {
			continue
		}
		stem := strings.TrimSuffix(name, snapshotSuffix)
		if len(stem) < len(snapshotTimeLayout) {
			continue
		}
		ts := stem[len(stem)-len(snapshotTimeLayout):]
		if _, err := time.Parse(snapshotTimeLayout, ts); err != nil {
			continue
		}
		snaps = append(snaps, snap{ts, name})
	}
	sort.Slice(snaps, func(i, j int) bool {
		if snaps[i].ts != snaps[j].ts {
			return snaps[i].ts < snaps[j].ts
		}
		return snaps[i].name < snaps[j].name
	})
	paths := make([]string, len(snaps))
	for i, sn := range snaps {
		paths[i] = filepath.Join(dir, sn.name)
	}
	return paths, nil
}

func newestSnapshot(dataDir string) (string, error) {
	paths, err := listSnapshots(dataDir)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[len(paths)-1], nil
}

// pruneSnapshots removes the oldest snapshots until three are left, but never
// keep: a clock that is behind gives the newest one the oldest name.
func pruneSnapshots(dir, keep string) error {
	paths, err := listSnapshotsIn(dir)
	if err != nil {
		return err
	}
	paths = slices.DeleteFunc(paths, func(path string) bool { return path == keep })
	var errs []error
	for len(paths) > snapshotsKept-1 {
		errs = append(errs, os.Remove(paths[0]))
		paths = paths[1:]
	}
	return errors.Join(errs...)
}

// DiskSize is the size of the database file and its write-ahead log, which
// need not be there. When one of them cannot be read it answers the first such
// error and the size of what could be read.
func (s *Store) DiskSize() (int64, error) {
	var size int64
	var first error
	for _, path := range []string{s.Path, s.Path + "-wal"} {
		st, err := os.Stat(path)
		switch {
		case err == nil:
			size += st.Size()
		case path != s.Path && errors.Is(err, fs.ErrNotExist):
		case first == nil:
			first = fmt.Errorf("read the size of the database: %w", err)
		}
	}
	return size, first
}

// FreeBytes is the space available to an unprivileged process at path.
func FreeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil //nolint:gosec // block counts and sizes are never negative
}
