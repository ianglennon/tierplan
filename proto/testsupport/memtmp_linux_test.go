// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package testsupport

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// diskDir is a folder that is not in memory, beside the package's sources, and the base the tests use for the folders
// in memory. A test that finds neither as it needs it is skipped: it is about moving from the one to the other.
func diskDir(t *testing.T) (disk, shm string) {
	t.Helper()
	disk, err := os.MkdirTemp(".", "disk")
	if err != nil {
		t.Skip("the sources cannot be written:", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(disk) })
	if disk, err = filepath.Abs(disk); err != nil {
		t.Fatal(err)
	}
	if onTmpfs(disk) || !onTmpfs(memDir) {
		t.Skip("needs a disk at the sources and a tmpfs at", memDir)
	}
	// Folders of its own, so that no run of another package is looked at or removed.
	shm, err = os.MkdirTemp(memDir, "testsupport")
	if err != nil {
		t.Skip("cannot write in", memDir, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shm) })
	return disk, shm
}

// entries are the names in dir.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range list {
		out = append(out, e.Name())
	}
	return out
}

func TestRunInMemory(t *testing.T) {
	disk, shm := diskDir(t)
	t.Setenv("TMPDIR", disk)
	var during string
	code := runInMemory(shm, 1, func() int {
		during = t.TempDir()
		if dir := os.TempDir(); filepath.Dir(dir) != shm || !strings.HasPrefix(filepath.Base(dir), memPrefix+strconv.Itoa(os.Getpid())+"-") {
			t.Errorf("the temporary folder is %s", dir)
		}
		if !onTmpfs(os.TempDir()) {
			t.Error("the temporary folder is not in memory")
		}
		return 3
	})
	if code != 3 {
		t.Errorf("code %d, want that of the run", code)
	}
	if during == "" || os.Getenv("TMPDIR") != disk {
		t.Errorf("TMPDIR is %q after the run, want what it was", os.Getenv("TMPDIR"))
	}
	if left := entries(t, shm); len(left) != 0 {
		t.Errorf("left in memory: %q", left)
	}
}

func TestRunInMemoryStaysWhereItIs(t *testing.T) {
	disk, shm := diskDir(t)
	for name, c := range map[string]struct {
		tmp, base string
		need      uint64
	}{
		"no room":                 {disk, shm, 1 << 62},
		"no such folder":          {disk, filepath.Join(shm, "none"), 1},
		"the base is on a disk":   {disk, disk, 1},
		"the folder is in memory": {shm, shm, 1},
		"the folder is not there": {filepath.Join(disk, "none"), filepath.Join(shm, "none"), 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TMPDIR", c.tmp)
			ran := false
			runInMemory(c.base, c.need, func() int {
				ran = true
				if got := os.TempDir(); got != c.tmp {
					t.Errorf("the temporary folder moved to %s", got)
				}
				return 0
			})
			if !ran {
				t.Error("the tests did not run")
			}
		})
	}
}

// A run that was killed, or ended by go test's time limit, removes nothing itself. The next one does.
func TestRunInMemoryRemovesWhatADeadRunLeft(t *testing.T) {
	disk, shm := diskDir(t)
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Skip("no true to run:", err)
	}
	gone := memPrefix + strconv.Itoa(dead.Process.Pid) + "-1"
	alive := memPrefix + strconv.Itoa(os.Getppid()) + "-1"
	for _, name := range []string{gone, alive, "other-1", memPrefix + "x-1"} {
		if err := os.MkdirAll(filepath.Join(shm, name, "data"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Kill(dead.Process.Pid, 0); err == nil {
		t.Skip("the number of the ended process is taken again")
	}
	t.Setenv("TMPDIR", disk)
	runInMemory(shm, 1, func() int { return 0 })
	got := strings.Join(entries(t, shm), " ")
	for _, name := range []string{alive, "other-1", memPrefix + "x-1"} {
		if !strings.Contains(got, name) {
			t.Errorf("%s was removed", name)
		}
	}
	if strings.Contains(got, gone) {
		t.Errorf("%s of a process that has ended is still there", gone)
	}
}
