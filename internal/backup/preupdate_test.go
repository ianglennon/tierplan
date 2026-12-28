// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
)

const preUpdateName = "preupdate-v0.5.0-20270102T100000Z.db"

// migratedDataDir is a data directory with a database of today's schema, closed, and no snapshot.
func migratedDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(t.Context(), st, store.MigrateOptions{AppVersion: "v0.5.0", DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// plainDB opens the database file at path with one connection, so that what it is told of a pragma holds.
func plainDB(t *testing.T, path, query string) *sql.DB {
	t.Helper()
	dsn, err := store.FileURI(path, query)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// execOn runs statements on the database of dir and closes it.
func execOn(t *testing.T, dir string, statements ...string) {
	t.Helper()
	db := plainDB(t, filepath.Join(dir, store.DatabaseFile), "_pragma=journal_mode(WAL)")
	for _, q := range statements {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// rowsIn reads column v of table t of a snapshot, without creating a file beside it.
func rowsIn(t *testing.T, path string) []string {
	t.Helper()
	db := plainDB(t, path, "mode=ro&immutable=1")
	rows, err := db.QueryContext(t.Context(), "SELECT v FROM t ORDER BY v")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // a file in the test directory
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// assertSnapshot checks that backups/ of dir holds exactly the snapshot name, private and readable.
func assertSnapshot(t *testing.T, dir, name string) string {
	t.Helper()
	folder := filepath.Join(dir, backupsDir)
	if got := listNames(t, folder); !slices.Equal(got, []string{name}) {
		t.Fatalf("backups holds %v, want %s alone", got, name)
	}
	path := filepath.Join(folder, name)
	for p, want := range map[string]fs.FileMode{folder: 0o700, path: 0o600} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("mode of %s = %o, want %o", p, got, want)
		}
	}
	db := plainDB(t, path, "mode=ro&immutable=1")
	var result string
	if err := db.QueryRowContext(t.Context(), "PRAGMA quick_check").Scan(&result); err != nil || result != "ok" {
		t.Errorf("quick_check of the snapshot = %q, %v", result, err)
	}
	return path
}

// assertNoSnapshot checks that nothing at all is left in backups/ of dir.
func assertNoSnapshot(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, backupsDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("backups holds %s, want nothing", e.Name())
	}
}

func TestPreUpdateSnapshot(t *testing.T) {
	t.Parallel()
	// A server that was killed leaves its last rows in the write-ahead log: the files are copied while a connection
	// that never folds the log into the database still holds them.
	source := migratedDataDir(t)
	db := plainDB(t, filepath.Join(source, store.DatabaseFile), "_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	for _, q := range []string{`CREATE TABLE t (v TEXT)`, `INSERT INTO t VALUES ('committed just before')`} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	for _, name := range []string{store.DatabaseFile, store.DatabaseFile + walSuffix} {
		if err := os.WriteFile(filepath.Join(dir, name), readFile(t, filepath.Join(source, name)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(filepath.Join(dir, store.DatabaseFile+walSuffix)); err != nil || info.Size() == 0 {
		t.Fatalf("no write-ahead log to test with: %v", err)
	}

	if err := PreUpdateSnapshot(t.Context(), dir, preUpdateName); err != nil {
		t.Fatalf("PreUpdateSnapshot: %v", err)
	}
	path := assertSnapshot(t, dir, preUpdateName)
	if got := rowsIn(t, path); !slices.Equal(got, []string{"committed just before"}) {
		t.Errorf("rows in the snapshot = %v", got)
	}
}

func TestPreUpdateSnapshotEmpty(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T) string{
		"a database without a row of its own": migratedDataDir,
		"a database without a table": func(t *testing.T) string {
			dir := t.TempDir()
			st, err := store.Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			return dir
		},
		"a database file of no bytes": func(t *testing.T) string {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, store.DatabaseFile), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return dir
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := prepare(t)
			if _, err := os.Stat(filepath.Join(dir, store.DatabaseFile+walSuffix)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("there is a write-ahead log: %v", err)
			}
			if err := PreUpdateSnapshot(t.Context(), dir, preUpdateName); err != nil {
				t.Fatalf("PreUpdateSnapshot: %v", err)
			}
			assertSnapshot(t, dir, preUpdateName)
		})
	}
}

func TestPreUpdateSnapshotTwice(t *testing.T) {
	t.Parallel()
	dir := migratedDataDir(t)
	execOn(t, dir, `CREATE TABLE t (v TEXT)`, `INSERT INTO t VALUES ('first')`)
	// What a process that died while writing left is no snapshot, under this name or another.
	folder := filepath.Join(dir, backupsDir)
	writeAll(t, folder, preUpdateName+".partial", "preupdate-v0.4.0-20260101T000000Z.db.partial")

	if err := PreUpdateSnapshot(t.Context(), dir, preUpdateName); err != nil {
		t.Fatalf("PreUpdateSnapshot: %v", err)
	}
	path := assertSnapshot(t, dir, preUpdateName)
	first := readFile(t, path)

	execOn(t, dir, `INSERT INTO t VALUES ('second')`)
	if err := PreUpdateSnapshot(t.Context(), dir, preUpdateName); !errors.Is(err, fs.ErrExist) {
		t.Errorf("the second call = %v, want that the file exists", err)
	}
	assertSnapshot(t, dir, preUpdateName)
	if !slices.Equal(readFile(t, path), first) {
		t.Error("the finished snapshot was changed")
	}

	// A process that died between giving the file its name and removing the other leaves two names of one file.
	if err := os.Link(path, path+".partial"); err != nil {
		t.Fatal(err)
	}
	if err := PreUpdateSnapshot(t.Context(), dir, preUpdateName); !errors.Is(err, fs.ErrExist) {
		t.Errorf("after a leftover second name = %v, want that the file exists", err)
	}
	const next = "preupdate-v0.5.0-20270102T100001Z.db"
	if err := PreUpdateSnapshot(t.Context(), dir, next); err != nil {
		t.Fatalf("the next snapshot: %v", err)
	}
	if got := listNames(t, folder); !slices.Equal(got, []string{preUpdateName, next}) {
		t.Errorf("backups holds %v", got)
	}
	if !slices.Equal(readFile(t, path), first) {
		t.Error("the finished snapshot was changed")
	}
}

func writeAll(t *testing.T, dir string, names ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// damagePage overwrites the second page of a database file with bytes that are no page.
func damagePage(t *testing.T, path string) {
	t.Helper()
	raw := readFile(t, path)
	const page = 4096
	if len(raw) < 3*page {
		t.Fatalf("%s has only %d bytes", path, len(raw))
	}
	for i := page; i < 2*page; i++ {
		raw[i] = 0xa5
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// bigDataDir is a data directory whose database has a table t of many rows.
func bigDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	execOn(t, dir, `CREATE TABLE t (v TEXT)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 2000)
		 INSERT INTO t SELECT printf('%06d-%0500d', i, 0) FROM n`)
	return dir
}

// preUpdateFullDiskEnv marks the process that the full disk case starts.
const preUpdateFullDiskEnv = "TIERPLAN_TEST_PREUPDATE_FULL_DISK"

// snapshotWithoutRoom is that process: for one call no file in it can grow past 64 KiB, room for SQLite's shared memory
// and not for a copy of a database of a megabyte.
func snapshotWithoutRoom(t *testing.T) {
	t.Helper()
	dir := bigDataDir(t)
	before := readFile(t, filepath.Join(dir, store.DatabaseFile))
	signal.Ignore(syscall.SIGXFSZ) // a write then fails with an error, as on a full disk
	var room syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &room); err != nil {
		t.Fatal(err)
	}
	limit := func(to syscall.Rlimit) {
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &to); err != nil {
			t.Fatal(err)
		}
	}
	limit(syscall.Rlimit{Cur: 64 << 10, Max: room.Max})
	err := PreUpdateSnapshot(context.Background(), dir, preUpdateName)
	limit(room)
	if err == nil || !strings.Contains(err.Error(), "copy the database") {
		t.Fatalf("PreUpdateSnapshot without room = %v, want that the copy failed", err)
	}
	assertNoSnapshot(t, dir)
	if !slices.Equal(readFile(t, filepath.Join(dir, store.DatabaseFile)), before) {
		t.Error("the database was changed")
	}
	// With room the same directory is saved.
	if err := PreUpdateSnapshot(t.Context(), dir, preUpdateName); err != nil {
		t.Fatalf("with room again: %v", err)
	}
}

func TestPreUpdateSnapshotFails(t *testing.T) {
	if os.Getenv(preUpdateFullDiskEnv) != "" {
		snapshotWithoutRoom(t)
		return
	}
	t.Parallel()

	// failed calls PreUpdateSnapshot, wants an error that says why, and nothing left in backups/.
	failed := func(t *testing.T, dir, name, why string) {
		t.Helper()
		err := PreUpdateSnapshot(t.Context(), dir, name)
		if err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("PreUpdateSnapshot = %v, want an error that says %q", err, why)
		}
		assertNoSnapshot(t, dir)
	}

	t.Run("a folder that refuses new files", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root writes into any folder")
		}
		dir := migratedDataDir(t)
		folder := filepath.Join(dir, backupsDir)
		if err := os.MkdirAll(folder, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(folder, 0o700) }) //nolint:gosec // so that the test directory can be removed
		failed(t, dir, preUpdateName, "permission denied")
	})

	t.Run("a full disk", func(t *testing.T) {
		t.Parallel()
		cmd := exec.Command(os.Args[0], "-test.run=^TestPreUpdateSnapshotFails$", "-test.v") //nolint:gosec // this test binary
		cmd.Env = append(os.Environ(), preUpdateFullDiskEnv+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestPreUpdateSnapshotFails ") {
			t.Fatalf("on a full disk: %v\n%s", err, out)
		}
	})

	t.Run("a damaged database", func(t *testing.T) {
		t.Parallel()
		dir := bigDataDir(t)
		live := filepath.Join(dir, store.DatabaseFile)
		damagePage(t, live)
		before := readFile(t, live)
		failed(t, dir, preUpdateName, "malformed")
		if !slices.Equal(readFile(t, live), before) {
			t.Error("the damaged database was changed")
		}
	})

	// VACUUM INTO copies a row that breaks its table's definition without a word, and only the check of the copy sees
	// it. The definition is changed after the row is written, the one way to get such a row.
	t.Run("a failed check", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		execOn(t, dir, `CREATE TABLE t (v TEXT)`, `INSERT INTO t VALUES (NULL)`, `PRAGMA writable_schema = ON`,
			`UPDATE sqlite_schema SET sql = 'CREATE TABLE t (v TEXT NOT NULL)' WHERE name = 't'`, `PRAGMA writable_schema = RESET`)
		failed(t, dir, preUpdateName, "quick_check found: NULL value in t.v")
	})

	t.Run("the check sees a damaged page of a copy", func(t *testing.T) {
		t.Parallel()
		dir := bigDataDir(t)
		if err := PreUpdateSnapshot(t.Context(), dir, preUpdateName); err != nil {
			t.Fatal(err)
		}
		copied := assertSnapshot(t, dir, preUpdateName)
		damagePage(t, copied)
		if err := quickCheck(t.Context(), copied); err == nil {
			t.Error("a damaged copy passed the check")
		}
	})

	t.Run("no database", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		failed(t, dir, preUpdateName, "no such file")
		if _, err := os.Stat(filepath.Join(dir, store.DatabaseFile)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a database was made: %v", err)
		}
	})

	t.Run("a name that is no snapshot's", func(t *testing.T) {
		t.Parallel()
		dir := migratedDataDir(t)
		for _, name := range []string{"", "../" + preUpdateName, "tierplan.db", "prerestore-20270102T100000Z.db", preUpdateName + ".partial"} {
			failed(t, dir, name, "is not the name of a snapshot")
		}
		if _, err := os.Stat(filepath.Join(dir, preUpdateName)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a file was written outside backups/: %v", err)
		}
	})
}

func TestPreUpdateSnapshotIgnoresTheSkipVariable(t *testing.T) {
	t.Setenv("TIERPLAN_SKIP_PRE_MIGRATE_BACKUP", "true")
	dir := migratedDataDir(t)
	if err := PreUpdateSnapshot(t.Context(), dir, preUpdateName); err != nil {
		t.Fatalf("PreUpdateSnapshot: %v", err)
	}
	assertSnapshot(t, dir, preUpdateName)
}

func TestPreUpdateName(t *testing.T) {
	t.Parallel()
	at := time.Date(2027, 1, 2, 11, 0, 0, 999, time.FixedZone("", 3600))
	for version, want := range map[string]string{
		"v0.5.0":                 preUpdateName,
		"v0.5.0+dirty/../x y":    "preupdate-v0.5.0dirty..xy-20270102T100000Z.db",
		"":                       "preupdate-unknown-20270102T100000Z.db",
		"/":                      "preupdate-unknown-20270102T100000Z.db",
		"v1.0.0-rc.1_2":          "preupdate-v1.0.0-rc.1_2-20270102T100000Z.db",
		strings.Repeat("9", 300): "preupdate-" + strings.Repeat("9", 128) + "-20270102T100000Z.db",
	} {
		got := PreUpdateName(version, at)
		if got != want {
			t.Errorf("PreUpdateName(%q) = %q, want %q", version, got, want)
		}
		if _, ok := preUpdateTime(got); !ok {
			t.Errorf("%q is not taken for a snapshot's name", got)
		}
	}
}

// A clock that was put back gives the snapshot of the latest update the earliest time.
func TestPrunePreUpdateKeepsItsOwn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	folder := filepath.Join(dir, backupsDir)
	const own = "preupdate-v0.5.0-20250101T000000Z.db"
	newest := []string{"preupdate-v0.2.0-20260102T000000Z.db", "preupdate-v0.3.0-20260103T000000Z.db", "preupdate-v0.4.0-20260104T000000Z.db"}
	writeAll(t, folder, append([]string{own, "preupdate-v0.1.0-20260101T000000Z.db"}, newest...)...)
	if err := PrunePreUpdate(dir, KeepPreUpdate, own); err != nil {
		t.Fatal(err)
	}
	want := append([]string{own}, newest...)
	slices.Sort(want)
	if got := listNames(t, folder); !slices.Equal(got, want) {
		t.Errorf("left = %v, want %v", got, want)
	}
}

func TestPrunePreUpdate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	folder := filepath.Join(dir, backupsDir)
	// By version these sort in another order than by time.
	old := []string{"preupdate-v0.9.0-20260101T000000Z.db", "preupdate-v0.8.0-20260102T000000Z.db"}
	newest := []string{
		"preupdate-v0.10.0-20260103T000000Z.db", "preupdate-v0.1.0-rc-1-20260104T000000Z.db", "preupdate-dev-20260105T000000Z.db",
	}
	others := []string{
		"prerestore-20260101T000000Z.db", "tierplan-v0.1.0-20260101T000000Z.db", "tierplan-backup-20260101-0000.tierplan",
		"preupdate-20260101T000000Z.db", "preupdate--20260101T000000Z.db", "preupdate-v1-yesterday.db", "preupdate-notes.txt",
		"preupdate-v1-20260101T000000Z.db.bak", "preupdate-v1-20260101T000000Z.db.partial", "preupdate-v1 b-20260101T000000Z.db",
		"preupdate-v1_20260101T000000Z.db", "xpreupdate-v1-20260101T000000Z.db",
	}
	writeAll(t, folder, slices.Concat(old, newest, others)...)
	if err := os.Mkdir(filepath.Join(folder, "preupdate-v0.0.1-20200101T000000Z.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	want := slices.Concat(newest, others, []string{"preupdate-v0.0.1-20200101T000000Z.db"})
	slices.Sort(want)

	if KeepPreUpdate != 3 {
		t.Errorf("KeepPreUpdate = %d", KeepPreUpdate)
	}
	for range 2 { // pruning what is pruned changes nothing
		if err := PrunePreUpdate(dir, KeepPreUpdate, newest[2]); err != nil {
			t.Fatal(err)
		}
		if got := listNames(t, folder); !slices.Equal(got, want) {
			t.Fatalf("left = %v, want %v", got, want)
		}
	}
	if err := PrunePreUpdate(t.TempDir(), KeepPreUpdate, ""); err != nil {
		t.Errorf("no backups folder: %v", err)
	}

	t.Run("the pruner of restores leaves them", func(t *testing.T) {
		if err := prunePreRestore(folder, 0); err != nil {
			t.Fatal(err)
		}
		for _, name := range newest {
			if _, err := os.Stat(filepath.Join(folder, name)); err != nil {
				t.Error(err)
			}
		}
	})

	t.Run("the pruner of migrations leaves them", func(t *testing.T) {
		data := t.TempDir()
		kept := []string{
			"preupdate-v0.1.0-20200101T000000Z.db", "preupdate-v0.2.0-20200102T000000Z.db",
			"preupdate-v0.3.0-20200103T000000Z.db", "preupdate-v0.4.0-20200104T000000Z.db",
		}
		writeAll(t, filepath.Join(data, backupsDir), kept...)
		st, err := store.Open(t.Context(), data)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		// Six upgrades, each of which takes a snapshot but the first, so the migrations' pruner has removed two.
		migrations := fstest.MapFS{"00001_meta.sql": {Data: []byte(
			"-- +goose Up\nCREATE TABLE app_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at INTEGER NOT NULL);\n")}}
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for i := 2; i <= 7; i++ {
			at = at.Add(time.Hour)
			now := at
			if _, err := store.Migrate(t.Context(), st, store.MigrateOptions{
				DataDir: data, Migrations: maps.Clone(migrations), Now: func() time.Time { return now },
			}); err != nil {
				t.Fatal(err)
			}
			migrations[fmt.Sprintf("%05d_t.sql", i)] = &fstest.MapFile{Data: fmt.Appendf(nil, "-- +goose Up\nCREATE TABLE t%d (x INTEGER);\n", i)}
		}
		var pre, migration int
		for _, name := range listNames(t, filepath.Join(data, backupsDir)) {
			switch {
			case strings.HasPrefix(name, preUpdatePrefix):
				pre++
			case strings.HasPrefix(name, "tierplan-"):
				migration++
			}
		}
		if pre != len(kept) || migration != 3 {
			t.Errorf("%d preupdate and %d migration snapshots left, want %d and 3", pre, migration, len(kept))
		}
	})
}
