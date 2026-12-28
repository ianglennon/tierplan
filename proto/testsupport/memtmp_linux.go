// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package testsupport

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	// memDir is the tmpfs every Linux host has for shared memory.
	memDir = "/dev/shm"
	// memPrefix starts the name of a run's folder; the process's number follows. It is short, because a test's UNIX
	// socket lies below it and its path has at most 107 bytes.
	memPrefix = "tptest-"
	// memRoom is the room memDir needs before it is used, several times what one package's tests hold at once. A
	// smaller one, as a container has it, is left alone.
	memRoom = 2 << 30

	tmpfsMagic = 0x01021994
	// noExec is statfs's flag ST_NOEXEC: a test that runs a script it wrote cannot do so there.
	noExec = 0x8
)

// RunInMemory runs the tests of a package with their temporary folders (TMPDIR, so t.TempDir and os.MkdirTemp) in
// memory, and returns run's result. It is for a package whose tests flush to disk many times: the product's fsync calls
// stay as they are and cost nothing on a tmpfs, instead of about 16 ms each on a disk.
//
//	func TestMain(m *testing.M) { os.Exit(testsupport.RunInMemory(m.Run)) }
//
// The folders stay where they are when TMPDIR is in memory already, or when /dev/shm is missing, cannot be written, runs
// no program or has less than 2 GiB free. The folder is removed after the run, and one that a run left behind that was
// killed or hit go test's time limit is removed by the next.
func RunInMemory(run func() int) int { return runInMemory(memDir, memRoom, run) }

func runInMemory(base string, need uint64, run func() int) int {
	if onTmpfs(os.TempDir()) || !usable(base, need) {
		return run()
	}
	removeLeftovers(base)
	dir, err := os.MkdirTemp(base, memPrefix+strconv.Itoa(os.Getpid())+"-")
	if err != nil {
		return run()
	}
	before, set := os.LookupEnv("TMPDIR")
	defer func() {
		if set {
			_ = os.Setenv("TMPDIR", before)
		} else {
			_ = os.Unsetenv("TMPDIR")
		}
		_ = os.RemoveAll(dir)
	}()
	if err := os.Setenv("TMPDIR", dir); err != nil {
		return run()
	}
	return run()
}

func onTmpfs(path string) bool {
	var st syscall.Statfs_t
	return syscall.Statfs(path, &st) == nil && int64(st.Type) == tmpfsMagic //nolint:unconvert // the type of Type differs by architecture
}

// usable says whether base is a tmpfs that runs programs and has need bytes free.
func usable(base string, need uint64) bool {
	var st syscall.Statfs_t
	if !onTmpfs(base) || syscall.Statfs(base, &st) != nil || int64(st.Flags)&noExec != 0 { //nolint:unconvert // as above
		return false
	}
	return uint64(st.Bavail)*uint64(st.Bsize) >= need //nolint:gosec,unconvert // a block size is never negative
}

// removeLeftovers removes the folders in base of runs whose process has ended.
func removeLeftovers(base string) {
	found, _ := filepath.Glob(filepath.Join(base, memPrefix+"*"))
	for _, dir := range found {
		number, _, _ := strings.Cut(strings.TrimPrefix(filepath.Base(dir), memPrefix), "-")
		if pid, err := strconv.Atoi(number); err == nil && pid > 0 && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			_ = os.RemoveAll(dir)
		}
	}
}
