// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// plus returns the embedded baseline migration plus n extra migrations, each
// creating its own table, so a test can stage "a newer binary".
func plus(t *testing.T, n int) fstest.MapFS {
	t.Helper()
	base, err := os.ReadFile("migrations/00036_baseline.sql")
	if err != nil {
		t.Fatal(err)
	}
	m := fstest.MapFS{"00036_baseline.sql": {Data: base}}
	for i := 37; i < 37+n; i++ {
		m[fmt.Sprintf("%05d_extra%d.sql", i, i)] = &fstest.MapFile{Data: []byte(
			fmt.Sprintf("-- +goose Up\nCREATE TABLE extra%d (id INTEGER PRIMARY KEY);\n", i))}
	}
	return m
}

// embeddedTarget is the highest version in the real embedded migrations, so
// tests of the real set do not hard-code how many there are.
func embeddedTarget(t *testing.T) int64 {
	t.Helper()
	files, err := filepath.Glob("migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no embedded migrations found: %v", err)
	}
	var highest int64
	for _, f := range files {
		prefix, _, _ := strings.Cut(filepath.Base(f), "_")
		v, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			t.Fatalf("migration %s has no numeric prefix", f)
		}
		highest = max(highest, v)
	}
	return highest
}

func open(t *testing.T, dir string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func snapshots(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "backups", "tierplan-*.db"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func fixedClock(start time.Time) func() time.Time {
	t := start
	return func() time.Time { t = t.Add(time.Second); return t }
}

func TestMigrateFreshDatabase(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	res, err := store.Migrate(context.Background(), s, store.MigrateOptions{AppVersion: "1.0.0", DataDir: dir})
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if want := embeddedTarget(t); res.From != 0 || res.To != want {
		t.Errorf("From, To = %d, %d; want 0, %d", res.From, res.To, want)
	}
	if res.SnapshotPath != "" || len(snapshots(t, dir)) != 0 {
		t.Errorf("a fresh database must not be snapshotted, got %q", res.SnapshotPath)
	}
	got, err := s.Q.GetMeta(context.Background(), "app_version")
	if err != nil || got != "1.0.0" {
		t.Errorf("app_version = %q, %v; want 1.0.0", got, err)
	}
}

func TestMigrateEmptyVersionIsDev(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(context.Background(), s, store.MigrateOptions{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Q.GetMeta(context.Background(), "app_version"); got != "dev" {
		t.Errorf("app_version = %q, want dev", got)
	}
}

func TestMigrateSnapshotsBeforePendingMigration(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v1", DataDir: dir, Migrations: plus(t, 0)}); err != nil {
		t.Fatal(err)
	}
	res, err := store.Migrate(ctx, s, store.MigrateOptions{
		AppVersion: "v2", DataDir: dir, Migrations: plus(t, 1),
		Now: func() time.Time { return time.Date(2026, 10, 1, 12, 30, 5, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if res.From != 36 || res.To != 37 {
		t.Errorf("From, To = %d, %d; want 36, 37", res.From, res.To)
	}
	files := snapshots(t, dir)
	if len(files) != 1 {
		t.Fatalf("got %d snapshots, want 1: %v", len(files), files)
	}
	if !regexp.MustCompile(`tierplan-v1-20261001T123005Z\.db$`).MatchString(files[0]) || files[0] != res.SnapshotPath {
		t.Errorf("snapshot %q (result %q) does not match backups/tierplan-<oldver>-<ts>.db", files[0], res.SnapshotPath)
	}
	if st, err := os.Stat(files[0]); err != nil || st.Size() == 0 || st.Mode().Perm() != 0o600 {
		t.Errorf("snapshot stat = %v, %v; want a non-empty 0600 file", st, err)
	}
	if _, err := s.Write.ExecContext(ctx, "INSERT INTO extra37 (id) VALUES (1)"); err != nil {
		t.Errorf("the pending migration was not applied: %v", err)
	}
}

func TestMigrateKeepsNewestThreeSnapshots(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	clock := fixedClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v1", DataDir: dir, Now: clock, Migrations: plus(t, 0)}); err != nil {
		t.Fatal(err)
	}
	var newest string
	for i := 1; i <= 4; i++ {
		res, err := store.Migrate(ctx, s, store.MigrateOptions{
			AppVersion: fmt.Sprintf("v%d", i+1), DataDir: dir, Migrations: plus(t, i), Now: clock,
		})
		if err != nil {
			t.Fatalf("migration %d: %v", i, err)
		}
		newest = res.SnapshotPath
	}
	files := snapshots(t, dir)
	if len(files) != 3 {
		t.Fatalf("got %d snapshots, want 3: %v", len(files), files)
	}
	found := false
	for _, f := range files {
		if f == newest {
			found = true
		}
		if strings.Contains(f, "tierplan-v1-") {
			t.Errorf("the oldest snapshot %s should have been pruned", f)
		}
	}
	if !found {
		t.Errorf("the newest snapshot %s was pruned", newest)
	}
}

func TestMigrateRefusesWhenFreeSpaceIsLow(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v1", DataDir: dir, Migrations: plus(t, 0)}); err != nil {
		t.Fatal(err)
	}
	low := func(string) (uint64, error) { return 1, nil }
	_, err := store.Migrate(ctx, s, store.MigrateOptions{
		AppVersion: "v2", DataDir: dir, Migrations: plus(t, 1), FreeBytes: low,
	})
	if err == nil || !strings.Contains(err.Error(), "TIERPLAN_SKIP_PRE_MIGRATE_BACKUP") {
		t.Fatalf("error = %v, want one naming TIERPLAN_SKIP_PRE_MIGRATE_BACKUP", err)
	}
	if len(snapshots(t, dir)) != 0 {
		t.Error("a refused migration must not leave a snapshot")
	}

	res, err := store.Migrate(ctx, s, store.MigrateOptions{
		AppVersion: "v2", DataDir: dir, Migrations: plus(t, 1), FreeBytes: low, SkipBackup: true,
	})
	if err != nil {
		t.Fatalf("SkipBackup should proceed: %v", err)
	}
	if res.To != 37 || res.SnapshotPath != "" || len(snapshots(t, dir)) != 0 {
		t.Errorf("SkipBackup result = %+v, want To 37 and no snapshot", res)
	}
}

func TestMigrateRefusesDowngrade(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v1", DataDir: dir, Migrations: plus(t, 0)}); err != nil {
		t.Fatal(err)
	}
	up, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v2", DataDir: dir, Migrations: plus(t, 1)})
	if err != nil {
		t.Fatal(err)
	}

	// An older binary (migrations up to 36) meets the schema at version 37. A compose or stack file that was not
	// corrected after an update is how that comes about, so the message says so and where the guide is (D-34).
	const sentence = "If you start TierPlan from a compose or stack file, that file probably names an older version"
	for name, tc := range map[string]struct{ source, end string }{
		"with the source address": {
			"https://example.org/tierplan",
			sentence + ". See https://example.org/tierplan/blob/main/docs/upgrade.md#when-your-file-names-an-older-version",
		},
		"without it": {"", sentence},
	} {
		_, err = store.Migrate(ctx, s, store.MigrateOptions{
			AppVersion: "v1", DataDir: dir, Migrations: plus(t, 0), SourceURL: tc.source,
		})
		if !errors.Is(err, store.ErrDowngrade) {
			t.Fatalf("%s: error = %v, want ErrDowngrade", name, err)
		}
		for _, want := range []string{"version 37", "version 36", up.SnapshotPath} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q does not contain %q", name, err, want)
			}
		}
		if end := "restore the newest backup: " + up.SnapshotPath + ". " + tc.end; !strings.HasSuffix(err.Error(), end) {
			t.Errorf("%s: error %q does not end with %q", name, err, end)
		}
	}
	if got, _ := s.Q.GetMeta(ctx, "app_version"); got != "v2" {
		t.Errorf("a refused downgrade must not rewrite app_version, got %q", got)
	}
}

func TestPragmas(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	ctx := context.Background()
	want := map[string]string{
		"journal_mode": "wal",
		"foreign_keys": "1",
		"busy_timeout": "5000",
		"synchronous":  "1", // NORMAL
	}
	for pragma, v := range want {
		var got string
		if err := s.Write.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
			t.Fatalf("write PRAGMA %s: %v", pragma, err)
		}
		if strings.ToLower(got) != v {
			t.Errorf("write pool PRAGMA %s = %q, want %q", pragma, got, v)
		}
		if err := s.Read.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
			t.Fatalf("read PRAGMA %s: %v", pragma, err)
		}
		if strings.ToLower(got) != v {
			t.Errorf("read pool PRAGMA %s = %q, want %q", pragma, got, v)
		}
	}
	if n := s.Write.Stats().MaxOpenConnections; n != 1 {
		t.Errorf("write pool MaxOpenConnections = %d, want 1", n)
	}
	if n := s.Read.Stats().MaxOpenConnections; n != 4 {
		t.Errorf("read pool MaxOpenConnections = %d, want 4", n)
	}
	if s.Path != filepath.Join(dir, "tierplan.db") {
		t.Errorf("Path = %q", s.Path)
	}
}

func TestRestartKeepsStateAndRerunsNothing(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s1, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, s1, store.MigrateOptions{AppVersion: "v1", DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	if err := s1.Q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "greeting", Value: "hello", UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	s2 := open(t, dir)
	res, err := store.Migrate(ctx, s2, store.MigrateOptions{AppVersion: "v1", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if want := embeddedTarget(t); res.From != want || res.To != want || res.SnapshotPath != "" {
		t.Errorf("restart result = %+v, want From %d To %d and no snapshot", res, want, want)
	}
	if got, err := s2.RQ.GetSetting(ctx, "greeting"); err != nil || got != "hello" {
		t.Errorf("setting after restart = %q, %v; want hello", got, err)
	}
}

func TestReadyReflectsMigrationState(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	if err := s.Ready(ctx); err == nil {
		t.Error("Ready before Migrate must fail")
	}
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v1", DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	if err := s.Ready(ctx); err != nil {
		t.Errorf("Ready after Migrate: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Ready(ctx); err == nil {
		t.Error("Ready after Close must fail")
	}
}

func TestFailedMigrationNamesSnapshotAndRollsBack(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v1", DataDir: dir, Migrations: plus(t, 0)}); err != nil {
		t.Fatal(err)
	}
	bad := plus(t, 1)
	bad["00037_extra37.sql"] = &fstest.MapFile{Data: []byte(
		"-- +goose Up\nCREATE TABLE half (id INTEGER PRIMARY KEY);\nINSERT INTO no_such_table VALUES (1);\n")}

	_, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v2", DataDir: dir, Migrations: bad})
	if err == nil {
		t.Fatal("a broken migration must fail")
	}
	files := snapshots(t, dir)
	if len(files) != 1 || !strings.Contains(err.Error(), files[0]) {
		t.Errorf("error %q must name the snapshot %v", err, files)
	}
	if _, err := s.Write.ExecContext(ctx, "INSERT INTO half (id) VALUES (1)"); err == nil {
		t.Error("the failed migration must be rolled back, but table half exists")
	}
}

// restored is a data directory that has the snapshot as its database.
func restored(t *testing.T, snapshot string) string {
	t.Helper()
	dir := t.TempDir()
	data, err := os.ReadFile(snapshot) //nolint:gosec // a file of this test
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tierplan.db"), data, 0o600); err != nil { //nolint:gosec // the test's own directory
		t.Fatal(err)
	}
	return dir
}

// brokenAt is plus(t, n) with a last migration that fails, so the ones before it are applied and stay.
func brokenAt(t *testing.T, n int) fstest.MapFS {
	t.Helper()
	fsys := plus(t, n)
	name := fmt.Sprintf("%05d_extra%d.sql", 36+n, 36+n)
	if _, ok := fsys[name]; !ok {
		t.Fatalf("no migration %s to break", name)
	}
	fsys[name] = &fstest.MapFile{Data: []byte("-- +goose Up\nINSERT INTO no_such_table VALUES (1);\n")}
	return fsys
}

// A new version whose migration fails is started again and again by the restart policy. The snapshot from before the
// upgrade is the only way back, so no later one may push it out.
func TestFailedStartsKeepTheSnapshotFromBeforeTheUpgrade(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	clock := fixedClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	migrate := func(version string, fsys fstest.MapFS, skip bool) (store.MigrateResult, error) {
		// Each start is a process of its own.
		s, err := store.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		return store.Migrate(ctx, s, store.MigrateOptions{AppVersion: version, DataDir: dir, Now: clock, Migrations: fsys, SkipBackup: skip})
	}
	if _, err := migrate("v1", plus(t, 0), false); err != nil {
		t.Fatal(err)
	}
	var first string
	for i := 1; i <= 5; i++ {
		_, err := migrate("v2", brokenAt(t, 2), false)
		if err == nil {
			t.Fatal("a broken migration must fail")
		}
		files := snapshots(t, dir)
		if i == 1 && len(files) == 1 {
			first = files[0]
		}
		if first == "" || len(files) != 1 || files[0] != first || !strings.Contains(err.Error(), first) {
			t.Fatalf("start %d: snapshots %v, error %q; want the one of the first start, %q, and its name", i, files, err, first)
		}
	}
	// The switch takes no snapshot, and the one that is there is still the way back.
	if _, err := migrate("v2", brokenAt(t, 2), true); err == nil || !strings.Contains(err.Error(), first) {
		t.Fatalf("with the skip switch: error %v, want one that names %q", err, first)
	}
	// So does the older version, which refuses the partly migrated database, whatever file is newer.
	later := filepath.Join(dir, "backups", "tierplan-v1-20270101T000000Z.db")
	if err := os.WriteFile(later, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := migrate("v1", plus(t, 0), false); !errors.Is(err, store.ErrDowngrade) || !strings.Contains(err.Error(), first) {
		t.Fatalf("the older version: error %v, want ErrDowngrade and %q", err, first)
	}
	if err := os.Remove(later); err != nil {
		t.Fatal(err)
	}

	// It is the database of before the upgrade: the version gone back to opens it.
	back := restored(t, first)
	if res, err := store.Migrate(ctx, open(t, back), store.MigrateOptions{AppVersion: "v1", DataDir: back, Migrations: plus(t, 0)}); err != nil || res.From != 36 {
		t.Errorf("the older version on the snapshot: %+v, %v; want schema 36", res, err)
	}

	// A fixed version ends the upgrade with the same snapshot, and the next upgrade takes its own.
	res, err := migrate("v3", plus(t, 2), false)
	if err != nil || res.SnapshotPath != first {
		t.Fatalf("the fixed version: snapshot %q, %v; want %q", res.SnapshotPath, err, first)
	}
	if res, err = migrate("v4", plus(t, 3), false); err != nil || res.SnapshotPath == first || !strings.Contains(res.SnapshotPath, "tierplan-v3-") {
		t.Errorf("the next upgrade: snapshot %q, %v; want one of its own", res.SnapshotPath, err)
	}
}

// The snapshot of a failed upgrade is used again only while nothing has run on the database since and the file is there.
func TestFailedUpgradeSnapshotIsNotUsedWhenItIsNoLongerTrue(t *testing.T) {
	for _, tc := range []struct {
		name    string
		between func(t *testing.T, s *store.Store, dir string, clock func() time.Time, snapshot string)
	}{
		// Nothing was applied, so the older version starts on the database and goes on writing.
		{"the older version ran", func(t *testing.T, s *store.Store, dir string, clock func() time.Time, _ string) {
			if _, err := store.Migrate(context.Background(), s, store.MigrateOptions{AppVersion: "v1", DataDir: dir, Now: clock, Migrations: plus(t, 0)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"the file is gone", func(t *testing.T, _ *store.Store, _ string, _ func() time.Time, snapshot string) {
			if err := os.Remove(snapshot); err != nil {
				t.Fatal(err)
			}
		}},
		{"the file is empty", func(t *testing.T, _ *store.Store, _ string, _ func() time.Time, snapshot string) {
			if err := os.Truncate(snapshot, 0); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx := context.Background()
			s := open(t, dir)
			clock := fixedClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
			if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v1", DataDir: dir, Now: clock, Migrations: plus(t, 0)}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v2", DataDir: dir, Now: clock, Migrations: brokenAt(t, 1)}); err == nil {
				t.Fatal("a broken migration must fail")
			}
			old := snapshots(t, dir)
			if len(old) != 1 {
				t.Fatalf("snapshots = %v, want one", old)
			}
			tc.between(t, s, dir, clock, old[0])
			res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v3", DataDir: dir, Now: clock, Migrations: plus(t, 1)})
			if err != nil || res.SnapshotPath == "" || res.SnapshotPath == old[0] {
				t.Errorf("snapshot %q, %v; want a new one, not %q", res.SnapshotPath, err, old[0])
			}
			if _, err := os.Stat(old[0]); tc.name == "the older version ran" && err != nil {
				t.Errorf("the snapshot of the upgrade that was given up: %v; want it kept", err)
			}
		})
	}
}

// upgradeStage is a database at schema 36 that v1 started, and starts of other versions on it.
type upgradeStage struct {
	t   *testing.T
	dir string
	s   *store.Store
	now func() time.Time
}

func newUpgradeStage(t *testing.T) *upgradeStage {
	t.Helper()
	dir := t.TempDir()
	st := &upgradeStage{t: t, dir: dir, s: open(t, dir), now: fixedClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))}
	if _, err := st.start("v1", plus(t, 0), false); err != nil {
		t.Fatal(err)
	}
	return st
}

func (st *upgradeStage) start(version string, fsys fstest.MapFS, skip bool) (store.MigrateResult, error) {
	return store.Migrate(context.Background(), st.s, store.MigrateOptions{
		AppVersion: version, DataDir: st.dir, Now: st.now, Migrations: fsys, SkipBackup: skip,
	})
}

func (st *upgradeStage) fails(fsys fstest.MapFS, skip bool) error {
	st.t.Helper()
	_, err := st.start("v2", fsys, skip)
	if err == nil {
		st.t.Fatal("a broken migration must fail")
	}
	return err
}

// put writes a file that has the name of a snapshot.
func (st *upgradeStage) put(name string) string {
	st.t.Helper()
	path := filepath.Join(st.dir, "backups", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		st.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		st.t.Fatal(err)
	}
	return path
}

// Once a migration was applied, a new snapshot would be of a partly migrated database under the old version's name.
func TestPartlyMigratedDatabaseIsNeverSnapshotted(t *testing.T) {
	t.Run("the first start skipped it", func(t *testing.T) {
		st := newUpgradeStage(t)
		_ = st.fails(brokenAt(t, 2), true)
		err := st.fails(brokenAt(t, 2), false)
		if files := snapshots(t, st.dir); len(files) != 0 || !strings.Contains(err.Error(), "none was taken") {
			t.Errorf("snapshots %v, error %q; want none, and an error that says so", files, err)
		}
	})
	for name, spoil := range map[string]func(string) error{
		"the file is gone":  os.Remove,
		"the file is empty": func(path string) error { return os.Truncate(path, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			st := newUpgradeStage(t)
			_ = st.fails(brokenAt(t, 2), false)
			first := snapshots(t, st.dir)[0]
			if err := spoil(first); err != nil {
				t.Fatal(err)
			}
			err := st.fails(brokenAt(t, 2), false)
			want := filepath.Base(first) + " was taken before the upgrade and is not there any more"
			if files := snapshots(t, st.dir); len(files) > 1 || !strings.Contains(err.Error(), want) {
				t.Errorf("snapshots %v, error %q; want no new one, and %q", files, err, want)
			}
		})
	}
}

// While nothing was applied an offline command can still write, so each start takes the database as it is now, and
// leaves one snapshot.
func TestFailedStartThatAppliedNothingTakesTheSnapshotAgain(t *testing.T) {
	st := newUpgradeStage(t)
	_ = st.fails(brokenAt(t, 1), false)
	if err := st.s.Q.UpsertSetting(context.Background(), sqlc.UpsertSettingParams{Key: "between", Value: "yes", UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	err := st.fails(brokenAt(t, 1), false)
	files := snapshots(t, st.dir)
	if len(files) != 1 || !strings.Contains(err.Error(), files[0]) {
		t.Fatalf("snapshots %v, error %q; want one, named", files, err)
	}
	back := restored(t, files[0])
	if got, err := open(t, back).Q.GetSetting(context.Background(), "between"); err != nil || got != "yes" {
		t.Errorf("the setting written between the starts = %q, %v; want it in the snapshot", got, err)
	}
}

// A clock behind the snapshots that are there gives the new one the oldest name, which must not get it pruned.
func TestSnapshotSurvivesAClockThatIsBehind(t *testing.T) {
	st := newUpgradeStage(t)
	for _, name := range []string{"tierplan-v0-20260901T000000Z.db", "tierplan-v0-20260902T000000Z.db", "tierplan-v0-20260903T000000Z.db"} {
		st.put(name)
	}
	// Older still, and of the same version, so that nothing but being the new one can save the new one.
	st.put("tierplan-v1-19690101T000000Z.db")
	st.now = fixedClock(time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC))
	res, err := st.start("v2", plus(t, 1), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(res.SnapshotPath); err != nil {
		t.Errorf("the snapshot of the upgrade: %v", err)
	}
	if files := snapshots(t, st.dir); len(files) != 3 {
		t.Errorf("snapshots = %v, want 3", files)
	}
}

// A clock that stands still must not have one snapshot written over another.
func TestSnapshotIsNotWrittenOverAnother(t *testing.T) {
	st := newUpgradeStage(t)
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return at }
	other := st.put("tierplan-v1-20261101T000000Z.db")
	res, err := st.start("v2", plus(t, 1), false)
	if err != nil || filepath.Base(res.SnapshotPath) != "tierplan-v1-20261101T000001Z.db" {
		t.Errorf("snapshot %q, %v; want the next free second", res.SnapshotPath, err)
	}
	if data, err := os.ReadFile(other); err != nil || string(data) != "x" { //nolint:gosec // a file of this test
		t.Errorf("the other snapshot = %q, %v; want it untouched", data, err)
	}
}

// A TierPlan up to v0.4 recorded nothing and took a snapshot at every failed start. This version finds the first of
// them, even beside one of an older attempt that was given up, and takes none of the partly migrated database.
func TestFirstSnapshotOfAnOlderFailedUpgradeIsFound(t *testing.T) {
	st := newUpgradeStage(t)
	abandoned := st.put("tierplan-v1-20260301T000000Z.db")
	if err := os.Remove(abandoned); err != nil {
		t.Fatal(err)
	}
	if _, err := st.s.Write.ExecContext(context.Background(), "VACUUM INTO ?", abandoned); err != nil {
		t.Fatal(err)
	}
	st.now = fixedClock(time.Date(2026, 10, 1, 0, 30, 0, 0, time.UTC))
	_ = st.fails(brokenAt(t, 2), false)
	first := snapshots(t, st.dir)[1]
	// One that was not written to its end comes before it, and is passed over.
	junk := st.put("tierplan-v1-20261001T001000Z.db")
	// v0.4's second start: a snapshot of the partly migrated database, and no record.
	partial := filepath.Join(st.dir, "backups", "tierplan-v1-20261001T010000Z.db")
	if _, err := st.s.Write.ExecContext(context.Background(), "VACUUM INTO ?", partial); err != nil {
		t.Fatal(err)
	}
	if _, err := st.s.Write.ExecContext(context.Background(), "DELETE FROM app_meta WHERE key = 'upgrade_snapshot'"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := st.fails(brokenAt(t, 2), false); !strings.Contains(err.Error(), first) {
			t.Errorf("error %q does not name %q", err, first)
		}
	}
	if res, err := st.start("v2", plus(t, 2), false); err != nil || res.SnapshotPath != first {
		t.Errorf("the fixed version: snapshot %q, %v; want %q", res.SnapshotPath, err, first)
	}
	if files, want := snapshots(t, st.dir), []string{abandoned, junk, first, partial}; !slices.Equal(files, want) {
		t.Errorf("snapshots = %v, want %v", files, want)
	}
}

// A source build is "dev" before and after an upgrade, which can end in the second it took its snapshot. The next
// upgrade must not take that snapshot for its own.
func TestNextUpgradeOfASourceBuildTakesItsOwnSnapshot(t *testing.T) {
	st := newUpgradeStage(t)
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	st.now = func() time.Time { now = now.Add(time.Millisecond); return now }
	if _, err := st.start("dev", plus(t, 1), false); err != nil {
		t.Fatal(err)
	}
	second, err := st.start("dev", plus(t, 2), false)
	if err != nil {
		t.Fatal(err)
	}
	third, err := st.start("dev", plus(t, 3), false)
	if err != nil || third.SnapshotPath == "" || third.SnapshotPath == second.SnapshotPath {
		t.Errorf("snapshot %q, %v; want a new one, not %q", third.SnapshotPath, err, second.SnapshotPath)
	}
}

// The snapshot a failed start left can take the space for another. The next start uses it, and is not refused.
func TestRetryWithoutSpaceUsesTheSnapshotThatIsThere(t *testing.T) {
	st := newUpgradeStage(t)
	_ = st.fails(brokenAt(t, 1), false)
	first := snapshots(t, st.dir)
	res, err := store.Migrate(context.Background(), st.s, store.MigrateOptions{
		AppVersion: "v2", DataDir: st.dir, Now: st.now, Migrations: plus(t, 1),
		FreeBytes: func(string) (uint64, error) { return 1, nil },
	})
	if err != nil || len(first) != 1 || res.SnapshotPath != first[0] {
		t.Errorf("snapshot %q, %v; want %v", res.SnapshotPath, err, first)
	}
}

// The skip switch takes no snapshot, and does not lose the one of the last start either.
func TestRetryWithTheSkipSwitchKeepsTheSnapshotThatIsThere(t *testing.T) {
	st := newUpgradeStage(t)
	_ = st.fails(brokenAt(t, 1), false)
	first := snapshots(t, st.dir)
	res, err := st.start("v2", plus(t, 1), true)
	if err != nil || len(first) != 1 || res.SnapshotPath != first[0] {
		t.Errorf("snapshot %q, %v; want %v", res.SnapshotPath, err, first)
	}
}

// A snapshot that replaces the one of the last start leaves those of earlier upgrades alone.
func TestReplacedSnapshotDoesNotPushOutAnother(t *testing.T) {
	st := newUpgradeStage(t)
	a, b := st.put("tierplan-v0.2-20260901T000000Z.db"), st.put("tierplan-v0.3-20260902T000000Z.db")
	for range 3 {
		_ = st.fails(brokenAt(t, 1), false)
	}
	if files := snapshots(t, st.dir); len(files) != 3 || files[0] != a || files[1] != b {
		t.Errorf("snapshots = %v, want %q, %q and one of this upgrade", files, a, b)
	}
}

// A snapshot that fails half way applies nothing and leaves no file, and what a process that died writing one left
// goes as well.
func TestUnfinishedSnapshotIsNotLeftBehind(t *testing.T) {
	st := newUpgradeStage(t)
	ctx := context.Background()
	st.put("tierplan-v1-20260901T000000Z.db.partial")
	// A table whose page is damaged stops VACUUM INTO after it made its file.
	var page, size int64
	for _, q := range []string{"CREATE TABLE damaged (id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO damaged VALUES (1, 'x')"} {
		if _, err := st.s.Write.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.s.Write.QueryRowContext(ctx, "SELECT rootpage FROM sqlite_schema WHERE name = 'damaged'").Scan(&page); err != nil {
		t.Fatal(err)
	}
	if err := st.s.Write.QueryRowContext(ctx, "PRAGMA page_size").Scan(&size); err != nil {
		t.Fatal(err)
	}
	if err := st.s.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(st.dir, "tierplan.db"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt(bytes.Repeat([]byte{0xff}, int(size)), (page-1)*size)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	st.s = open(t, st.dir)
	if _, err := st.start("v2", plus(t, 1), false); err == nil || !strings.Contains(err.Error(), "snapshot the database to") {
		t.Fatalf("error %v, want one of the snapshot", err)
	}
	entries, err := os.ReadDir(filepath.Join(st.dir, "backups"))
	if err != nil || len(entries) != 0 {
		t.Errorf("backups holds %v, %v; want nothing", entries, err)
	}
	if v, err := st.s.SchemaVersion(ctx); err != nil || v != 36 {
		t.Errorf("schema = %d, %v; want 36", v, err)
	}
}

func TestOpenMakesTheDatabaseFilesPrivate(t *testing.T) {
	// Not parallel: the process umask is global.
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // a broad directory is the case under test
		t.Fatal(err)
	}
	s := open(t, dir)
	if _, err := s.Write.ExecContext(context.Background(), "CREATE TABLE probe (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{store.DatabaseFile, store.DatabaseFile + "-wal", store.DatabaseFile + "-shm"} {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %o, want 600", name, perm)
		}
	}
}

func TestOpenTightensADatabaseLeftReadableByAnOlderBuild(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, store.DatabaseFile)
	if err := os.WriteFile(path, nil, 0o644); err != nil { //nolint:gosec // the legacy mode is the case under test
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // defeat the umask
		t.Fatal(err)
	}
	_ = open(t, dir)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("mode = %o, want 600", perm)
	}
}

func TestSchemaVersionIsTheHighestAppliedMigration(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(context.Background(), s, store.MigrateOptions{AppVersion: "1.0.0", DataDir: dir}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	got, err := s.SchemaVersion(context.Background())
	if err != nil || got != embeddedTarget(t) {
		t.Fatalf("SchemaVersion = %d, %v; want %d", got, err, embeddedTarget(t))
	}
}

func TestSchemaVersionOfAnUnmigratedDatabaseIsAnError(t *testing.T) {
	s := open(t, t.TempDir())
	if v, err := s.SchemaVersion(context.Background()); err == nil {
		t.Fatalf("SchemaVersion of an empty database = %d, nil; want an error", v)
	}
}

func TestFileURIMakesARelativePathAbsolute(t *testing.T) {
	wd := t.TempDir()
	t.Chdir(wd)
	wdReal, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("a relative path gets no host and an absolute path", func(t *testing.T) {
		got, err := store.FileURI(".devdata/tierplan.db", "_pragma=foreign_keys(1)")
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("parse %q: %v", got, err)
		}
		if u.Host != "" {
			t.Errorf("host = %q, want empty (%s)", u.Host, got)
		}
		if want := filepath.Join(wdReal, ".devdata", "tierplan.db"); u.Path != want {
			t.Errorf("path = %q, want %q", u.Path, want)
		}
		if u.RawQuery != "_pragma=foreign_keys(1)" {
			t.Errorf("query = %q", u.RawQuery)
		}
	})

	t.Run("?, # and % in a directory name are escaped", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "a?b#c%d", "tierplan.db")
		got, err := store.FileURI(p, "")
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("parse %q: %v", got, err)
		}
		if u.Path != p {
			t.Errorf("path = %q, want %q", u.Path, p)
		}
	})

	t.Run("SQLite opens the URI of a relative path", func(t *testing.T) {
		if err := os.Mkdir("dd", 0o700); err != nil {
			t.Fatal(err)
		}
		dsn, err := store.FileURI("./dd/x.db", "")
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if _, err := db.Exec("CREATE TABLE t (id INTEGER)"); err != nil {
			t.Fatalf("create table through %s: %v", dsn, err)
		}
		if _, err := os.Stat(filepath.Join(wdReal, "dd", "x.db")); err != nil {
			t.Errorf("the database is not at the absolute path: %v", err)
		}
	})
}

// databaseFiles writes a database file and its write-ahead log of the given
// sizes and returns a store of that database. A size below zero leaves the file
// out, and loop makes it a symlink to itself, which cannot be read by anybody.
func databaseFiles(t *testing.T, database, wal int) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), store.DatabaseFile)
	for name, size := range map[string]int{path: database, path + "-wal": wal} {
		var err error
		switch {
		case size == loop:
			err = os.Symlink(name, name)
		case size >= 0:
			err = os.WriteFile(name, make([]byte, size), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return &store.Store{Path: path}
}

const (
	absent = -1
	loop   = -2
)

func TestDiskSize(t *testing.T) {
	for _, tc := range []struct {
		name          string
		database, wal int
		want          int64
		// failure is the file the error names, "" for no error.
		failure string
	}{
		{name: "the database and its write-ahead log", database: 4096, wal: 1000, want: 5096},
		{name: "no write-ahead log", database: 4096, wal: absent, want: 4096},
		{name: "no database file", database: absent, wal: 1000, want: 1000, failure: "tierplan.db"},
		{name: "a database file that cannot be read", database: loop, wal: 1000, want: 1000, failure: "tierplan.db"},
		{name: "a write-ahead log that cannot be read", database: 4096, wal: loop, want: 4096, failure: "tierplan.db-wal"},
		{name: "neither can be read", database: loop, wal: loop, failure: "tierplan.db"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := databaseFiles(t, tc.database, tc.wal).DiskSize()
			if got != tc.want {
				t.Errorf("DiskSize() = %d, want %d", got, tc.want)
			}
			var path *fs.PathError
			switch {
			case tc.failure == "" && err != nil:
				t.Errorf("DiskSize(): %v, want no error", err)
			case tc.failure != "" && (!errors.As(err, &path) || filepath.Base(path.Path) != tc.failure):
				t.Errorf("DiskSize() error = %v, want one of %s", err, tc.failure)
			}
		})
	}
}

func TestFreeBytes(t *testing.T) {
	dir := t.TempDir()
	if free, err := store.FreeBytes(dir); err != nil || free == 0 {
		t.Errorf("FreeBytes(%s) = %d, %v; want a number above zero", dir, free, err)
	}
	if free, err := store.FreeBytes(filepath.Join(dir, "not there")); err == nil {
		t.Errorf("FreeBytes of a path that does not exist = %d, want an error", free)
	}
}

// A migration asks for twice what DiskSize measures, to the byte (D-18).
func TestMigrateAsksForTwiceTheDiskSize(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v1", DataDir: dir, Migrations: plus(t, 0)}); err != nil {
		t.Fatal(err)
	}
	size, err := s.DiskSize()
	if err != nil || size == 0 {
		t.Fatalf("DiskSize() = %d, %v", size, err)
	}
	need := uint64(size) * 2 //nolint:gosec // a file size is never negative
	migrate := func(free uint64) error {
		_, err := store.Migrate(ctx, s, store.MigrateOptions{
			AppVersion: "v2", DataDir: dir, Migrations: plus(t, 1),
			FreeBytes: func(string) (uint64, error) { return free, nil },
		})
		return err
	}
	want := fmt.Sprintf("%d bytes free, %d needed (twice the database size)", need-1, need)
	if err := migrate(need - 1); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("one byte short: error = %v, want one with %q", err, want)
	}
	if err := migrate(need); err != nil {
		t.Fatalf("twice the size free: %v", err)
	}
}

// A size that cannot be read is no reason to refuse a start: it counts as what
// could be read of it.
func TestMigrateStartsWhenTheSizeCannotBeRead(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v1", DataDir: dir, Migrations: plus(t, 0)}); err != nil {
		t.Fatal(err)
	}
	s.Path = filepath.Join(dir, "not there")
	res, err := store.Migrate(ctx, s, store.MigrateOptions{
		AppVersion: "v2", DataDir: dir, Migrations: plus(t, 1),
		FreeBytes: func(string) (uint64, error) { return 0, nil },
	})
	if err != nil || res.SnapshotPath == "" {
		t.Fatalf("result %+v, error %v; want the migration with its snapshot", res, err)
	}
}
