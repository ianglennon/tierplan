// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup_test

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
)

// updateSnapshot is a snapshot as an update names it.
const updateSnapshot = "preupdate-v0.5.0-20270102T100000Z.db"

// writeFiles writes files, by path relative to dir, mode 0600.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// allFiles is every file under dir, by path relative to it, with its content.
func allFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p) //nolint:gosec // a file in the test directory
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		out[rel] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func stat(t *testing.T, path string) *syscall.Stat_t {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("no file status for %s", path)
	}
	return st
}

// recordStates is a mark that keeps what it was told.
func recordStates(states *[]string) func(string) error {
	return func(state string) error {
		*states = append(*states, state)
		return nil
	}
}

func TestPutBack(t *testing.T) {
	t.Parallel()
	bothStates := []string{backup.MarkerRollingBack, backup.MarkerRolledBack}
	cases := []struct {
		name, snapshot string
		files, want    map[string]string
	}{
		{
			name:     "the snapshot becomes the database",
			snapshot: updateSnapshot,
			files: map[string]string{
				"tierplan.db": "new", "tierplan.db-wal": "new-log", "tierplan.db-shm": "shm",
				"backups/" + updateSnapshot: "old", "backups/other.db": "other",
			},
			want: map[string]string{"tierplan.db": "old", "backups/other.db": "other"},
		},
		{
			name:     "a write-ahead log beside the snapshot moves with it",
			snapshot: updateSnapshot,
			files: map[string]string{
				"tierplan.db": "new", "tierplan.db-wal": "new-log", "tierplan.db-shm": "shm",
				"backups/" + updateSnapshot: "old", "backups/" + updateSnapshot + "-wal": "old-log",
			},
			want: map[string]string{"tierplan.db": "old", "tierplan.db-wal": "old-log"},
		},
		{
			name:     "only the base name is used",
			snapshot: "../../decoy.db",
			files:    map[string]string{"tierplan.db": "new", "backups/decoy.db": "old", "decoy.db": "decoy"},
			want:     map[string]string{"tierplan.db": "old", "decoy.db": "decoy"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeFiles(t, dir, c.files)
			snap := filepath.Join(dir, "backups", filepath.Base(c.snapshot))
			live := filepath.Join(dir, "tierplan.db")
			moved, before := stat(t, snap), stat(t, live)
			var states []string
			if err := backup.PutBack(dir, c.snapshot, recordStates(&states)); err != nil {
				t.Fatalf("PutBack: %v", err)
			}
			if got := allFiles(t, dir); !maps.Equal(got, c.want) {
				t.Errorf("files = %v, want %v", got, c.want)
			}
			if !slices.Equal(states, bothStates) {
				t.Errorf("states = %q, want %q", states, bothStates)
			}
			after := stat(t, live)
			if after.Ino != moved.Ino {
				t.Error("the snapshot was copied, not moved")
			}
			if after.Mode != before.Mode || after.Uid != before.Uid || after.Gid != before.Gid {
				t.Errorf("mode and owner = %o %d:%d, want %o %d:%d as before", after.Mode, after.Uid, after.Gid, before.Mode, before.Uid, before.Gid)
			}
		})
	}
	t.Run("a name that is no file in backups", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"..", ".", "/", "../..", "folder"} {
			dir := t.TempDir()
			files := map[string]string{"tierplan.db": "new", "tierplan.db-wal": "new-log", "backups/folder/x": "x"}
			writeFiles(t, dir, files)
			var states []string
			if err := backup.PutBack(dir, name, recordStates(&states)); err == nil {
				t.Errorf("PutBack(%q) succeeded", name)
			}
			if got := allFiles(t, dir); !maps.Equal(got, files) || len(states) != 0 {
				t.Errorf("PutBack(%q): files = %v, states = %q; want nothing touched", name, got, states)
			}
		}
	})
	t.Run("a mark that fails stops it before the first file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		files := map[string]string{"tierplan.db": "new", "backups/" + updateSnapshot: "old"}
		writeFiles(t, dir, files)
		broken := errors.New("test: the state cannot be kept")
		if err := backup.PutBack(dir, updateSnapshot, func(string) error { return broken }); !errors.Is(err, broken) {
			t.Errorf("err = %v, want the mark's", err)
		}
		if got := allFiles(t, dir); !maps.Equal(got, files) {
			t.Errorf("files = %v, want nothing touched", got)
		}
	})
}

// putBackUntil calls PutBack, dying after the step of that number, counted from 1; 0 never dies.
func putBackUntil(t *testing.T, dir, snapshot string, dieAfter int) (steps []string, died bool) {
	t.Helper()
	err := backup.PutBack(dir, snapshot, func(string) error { return nil }, func(step string) error {
		steps = append(steps, step)
		if len(steps) == dieAfter {
			return errRollbackDies
		}
		return nil
	})
	if err != nil && !errors.Is(err, errRollbackDies) {
		t.Fatalf("PutBack: %v", err)
	}
	return steps, err != nil
}

// PutBack is told nothing of the attempts before it: the files alone say how far they came. A process that dies after
// any step, and again after any step of the next attempt, leaves a directory the attempt after that finishes.
func TestPutBackAfterACrashAtAnyStep(t *testing.T) {
	t.Parallel()
	for _, c := range rollbackCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			snapshot := ""
			if _, ok := c.files[crashSnapshot]; ok {
				snapshot = filepath.Base(crashSnapshot)
			}
			layOut := func() string {
				dir := t.TempDir()
				writeFiles(t, dir, c.files)
				return dir
			}
			all, _ := putBackUntil(t, layOut(), snapshot, 0)
			if len(all) < 5 || all[0] != "marker "+backup.MarkerRollingBack || all[len(all)-1] != "marker "+backup.MarkerRolledBack {
				t.Fatalf("steps = %q, want the state told first and last", all)
			}
			check := func(dir string, died ...int) {
				t.Helper()
				if got := databaseFiles(t, dir); !maps.Equal(got, c.want) {
					t.Errorf("died after steps %v of %q: files = %v, want %v", died, all, got, c.want)
				}
			}
			for first := 1; first <= len(all); first++ {
				dir := layOut()
				if _, died := putBackUntil(t, dir, snapshot, first); !died {
					t.Fatalf("did not stop after step %d of %q", first, all)
				}
				rest, _ := putBackUntil(t, dir, snapshot, 0)
				check(dir, first)
				for second := 1; second <= len(rest); second++ {
					dir := layOut()
					putBackUntil(t, dir, snapshot, first)
					putBackUntil(t, dir, snapshot, second)
					putBackUntil(t, dir, snapshot, 0)
					check(dir, first, second)
				}
			}
		})
	}
}

func TestPutBackDoneIsDone(t *testing.T) {
	t.Parallel()
	t.Run("the snapshot is gone and a database is there", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		files := map[string]string{"tierplan.db": "old", "tierplan.db-wal": "written-since", "tierplan.db-shm": "shm"}
		writeFiles(t, dir, files)
		var states []string
		if err := backup.PutBack(dir, updateSnapshot, recordStates(&states)); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		if got := allFiles(t, dir); !maps.Equal(got, files) {
			t.Errorf("files = %v, want nothing touched", got)
		}
		if want := []string{backup.MarkerRolledBack}; !slices.Equal(states, want) {
			t.Errorf("states = %q, want %q", states, want)
		}
	})
	t.Run("the snapshot is gone and there is no database", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		files := map[string]string{"tierplan.db-wal": "log"}
		writeFiles(t, dir, files)
		var states []string
		if err := backup.PutBack(dir, updateSnapshot, recordStates(&states)); err == nil {
			t.Fatal("PutBack succeeded with neither a snapshot nor a database")
		}
		if got := allFiles(t, dir); !maps.Equal(got, files) || len(states) != 0 {
			t.Errorf("files = %v, states = %q; want nothing touched", got, states)
		}
	})
}

// A restore's first attempt knows that no attempt before it moved the snapshot's log, so a log without a database is
// the restored database's and goes.
func TestRollbackOfAFirstAttemptRemovesALeftoverLog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"tierplan.db-wal": "restored-log", "tierplan.db-shm": "shm", crashSnapshot: "old"})
	if err := backup.WriteMarker(dir, filepath.Join(dir, crashSnapshot), time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	m, _, _ := backup.ReadMarker(dir)
	if err := backup.RollbackRestore(dir, m); err != nil {
		t.Fatal(err)
	}
	if got, want := databaseFiles(t, dir), map[string]string{"tierplan.db": "old"}; !maps.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// fullDiskEnv marks the process that TestPutBackOnAFullDisk starts.
const fullDiskEnv = "TIERPLAN_TEST_PUTBACK_FULL_DISK"

// A move needs no free space. The test runs PutBack in a process of its own in which no file can grow by a byte (the
// file size limit is zero), and the database that is live afterwards is the very file the snapshot was.
func TestPutBackOnAFullDisk(t *testing.T) {
	if os.Getenv(fullDiskEnv) != "" {
		putBackWithoutRoom(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPutBackOnAFullDisk$", "-test.v") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), fullDiskEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestPutBackOnAFullDisk ") {
		t.Fatalf("on a full disk: %v\n%s", err, out)
	}
}

// putBackWithoutRoom is that process.
func putBackWithoutRoom(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"tierplan.db": "new", "backups/" + updateSnapshot: "old", "backups/" + updateSnapshot + "-wal": "old-log"})
	moved := stat(t, filepath.Join(dir, "backups", updateSnapshot))

	signal.Ignore(syscall.SIGXFSZ) // a write then fails with an error, as on a full disk
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	limit.Cur = 0
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "probe"), []byte("x"), 0o600); err == nil {
		t.Fatal("a byte could be written, so this proves nothing")
	}
	if err := os.Remove(filepath.Join(dir, "probe")); err != nil {
		t.Fatal(err)
	}
	if err := backup.PutBack(dir, updateSnapshot, func(string) error { return nil }); err != nil {
		t.Fatalf("PutBack: %v", err)
	}
	if got, want := allFiles(t, dir), map[string]string{"tierplan.db": "old", "tierplan.db-wal": "old-log"}; !maps.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if stat(t, filepath.Join(dir, "tierplan.db")).Ino != moved.Ino {
		t.Error("the snapshot was copied, not moved")
	}
}
