// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// separateBackups gives renameFile the answer of the kernel when backups/ is a mount of its own: a file cannot be
// renamed out of it.
func separateBackups(t *testing.T) {
	t.Helper()
	before := renameFile
	t.Cleanup(func() { renameFile = before })
	renameFile = func(from, to string) error {
		if filepath.Base(filepath.Dir(from)) == backupsDir && filepath.Base(filepath.Dir(to)) != backupsDir {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EXDEV}
		}
		return os.Rename(from, to)
	}
}

func laid(t *testing.T, files map[string]string) string {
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
	return dir
}

// there is every file of dir by its path in it.
func there(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, sub := range []string{".", backupsDir} {
		entries, err := os.ReadDir(filepath.Join(dir, sub))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			rel := filepath.Join(sub, e.Name())
			raw, err := os.ReadFile(filepath.Join(dir, rel)) //nolint:gosec // a file in the test directory
			if err != nil {
				t.Fatal(err)
			}
			out[rel] = string(raw)
		}
	}
	return out
}

// With backups/ on a mount of its own the snapshot is copied into the data directory and then removed. A process that
// dies after any step, and again after any step of the next attempt, still ends with the snapshot's database.
func TestPutBackAcrossMounts(t *testing.T) {
	separateBackups(t)
	const name = "preupdate-v0.5.0-20270102T100000Z.db"
	snap := filepath.Join(backupsDir, name)
	for title, files := range map[string]map[string]string{
		"a snapshot":                          {"tierplan.db": "new", "tierplan.db-wal": "new log", "tierplan.db-shm": "new shm", snap: "old"},
		"a snapshot with its write-ahead log": {"tierplan.db": "new", "tierplan.db-wal": "new log", snap: "old", snap + walSuffix: "old log"},
	} {
		t.Run(title, func(t *testing.T) {
			want := map[string]string{"tierplan.db": "old"}
			if log, ok := files[snap+walSuffix]; ok {
				want["tierplan.db-wal"] = log
			}
			dies := errors.New("died")
			// put runs PutBack and dies after the step of that number, 0 never.
			put := func(dir string, dieAfter int) (steps []string) {
				t.Helper()
				err := PutBack(dir, name, func(string) error { return nil }, func(step string) error {
					steps = append(steps, step)
					if len(steps) == dieAfter {
						return dies
					}
					return nil
				})
				if err != nil && !errors.Is(err, dies) {
					t.Fatalf("PutBack: %v", err)
				}
				return steps
			}
			all := put(laid(t, files), 0)
			for first := 1; first <= len(all); first++ {
				for second := 0; second <= len(all); second++ {
					dir := laid(t, files)
					put(dir, first)
					put(dir, second)
					put(dir, 0)
					got := there(t, dir)
					// A death right after the copied snapshot was removed leaves its log in backups/, where it does no
					// harm: the database is whole and in its place.
					if got["tierplan.db-wal"] == files[snap+walSuffix] {
						delete(got, snap+walSuffix)
					}
					if !maps.Equal(got, want) {
						t.Errorf("died after steps %d and %d of %q: %v, want %v", first, second, all, got, want)
					}
				}
			}
		})
	}
}

// A copy that cannot be written leaves the snapshot where it is, so that the next attempt has it.
func TestPutBackAcrossMountsFails(t *testing.T) {
	separateBackups(t)
	const name = "preupdate-v0.5.0-20270102T100000Z.db"
	dir := laid(t, map[string]string{"tierplan.db": "new", filepath.Join(backupsDir, name): "old"})
	// A directory where the copy is written.
	blocked := filepath.Join(dir, "tierplan.db"+movingSuffix)
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	mark := func(string) error { return nil }
	if err := PutBack(dir, name, mark); err == nil {
		t.Fatal("it says that the snapshot was put back")
	}
	raw, err := os.ReadFile(filepath.Join(dir, backupsDir, name)) //nolint:gosec // a file in the test directory
	if err != nil || string(raw) != "old" {
		t.Fatalf("the snapshot: %q, %v", raw, err)
	}
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	if err := PutBack(dir, name, mark); err != nil {
		t.Fatal(err)
	}
	if got := there(t, dir); !maps.Equal(got, map[string]string{"tierplan.db": "old"}) {
		t.Errorf("files %v", got)
	}
}

// A power cut can bring back a file whose removal is not on disk yet. A write-ahead log of the new version that came back
// without its database would be taken for the snapshot's and stay beside the old one.
func TestPutBackFlushesBeforeTheDatabaseGoes(t *testing.T) {
	before := flushFolder
	t.Cleanup(func() { flushFolder = before })
	dir := t.TempDir()
	const snapshot = "preupdate-v0.5.0-20270102T100000Z.db"
	writeAll(t, dir, "tierplan.db", "tierplan.db-wal", "tierplan.db-shm")
	writeAll(t, filepath.Join(dir, backupsDir), snapshot)
	var atFlush [][]string
	flushFolder = func(path string) error {
		atFlush = append(atFlush, listNames(t, path))
		return before(path)
	}
	if err := PutBack(dir, snapshot, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"backups", "tierplan.db"}, {"backups"}, {"backups", "tierplan.db"}}
	if !slices.EqualFunc(atFlush, want, slices.Equal) {
		t.Errorf("at the flushes the directory held %q, want %q", atFlush, want)
	}
}
