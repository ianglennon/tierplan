// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// TestSweepLeavesAJobThatHoldsItsLock: a directory whose lock a live process
// holds stays; one with no lock file, one whose lock nobody holds and a stray
// file go.
func TestSweepLeavesAJobThatHoldsItsLock(t *testing.T) {
	root := t.TempDir()
	jobs := filepath.Join(root, "jobs")
	if err := os.MkdirAll(jobs, 0o755); err != nil { //nolint:gosec // G301: a test volume
		t.Fatal(err)
	}
	live, err := claimJob(filepath.Join(jobs, "live"), lockExclusive)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = live.Close() }()
	writeFile(t, filepath.Join(jobs, "live", "in.tar"))

	writeFile(t, filepath.Join(jobs, "killed", "in.tar"))
	dead, err := claimJob(filepath.Join(jobs, "dead"), lockExclusive)
	if err != nil {
		t.Fatal(err)
	}
	if err := dead.Close(); err != nil { // the process that held it is gone
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(jobs, "loose.tmp"))

	if err := Sweep(root); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if !exists(filepath.Join(jobs, "live", "in.tar")) {
		t.Fatal("Sweep removed a job whose lock is held")
	}
	for _, gone := range []string{"killed", "dead", "loose.tmp"} {
		if exists(filepath.Join(jobs, gone)) {
			t.Errorf("Sweep left %s, which no live job holds", gone)
		}
	}
}

// TestClaimJobMakesTheDirectoryAgainAfterASweep: a sweep that took the lock
// first removes the directory before the claim gets the lock, so the lock the
// claim holds is on a file that is no longer linked. The claim must notice and
// end up holding the lock of a directory that exists.
func TestClaimJobMakesTheDirectoryAgainAfterASweep(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "jobs", "j")
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil { //nolint:gosec // G301: a test volume
		t.Fatal(err)
	}
	calls := 0
	lock := func(f *os.File) error {
		calls++
		if calls == 1 {
			// The sweep won the lock and removed the directory.
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		}
		return lockExclusive(f)
	}
	f, err := claimJob(dir, lock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if calls != 2 {
		t.Fatalf("lock called %d times, want 2: the claim did not make the directory again", calls)
	}
	held, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	linked, err := os.Stat(filepath.Join(dir, jobLock))
	if err != nil {
		t.Fatalf("the job directory is gone: %v", err)
	}
	if !os.SameFile(held, linked) {
		t.Fatal("the claim holds the lock of a removed file")
	}
	// And a sweep now leaves it.
	if err := Sweep(root); err != nil {
		t.Fatal(err)
	}
	if !exists(dir) {
		t.Fatal("Sweep removed the claimed directory")
	}
}

// TestSweepDuringAScanKeepsItsDirectory is the race SC-03 describes: idle's
// start sweep, or a sweep run by hand, while a scan's Trivy runs.
func TestSweepDuringAScanKeepsItsDirectory(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	h := startHung(t, te, defaultOptions())

	if err := Sweep(te.Root); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	for _, p := range []string{"in.tar", "tmp"} {
		if !exists(filepath.Join(te.Root, "jobs", "job-1", p)) {
			t.Fatalf("Sweep removed the running job's %s", p)
		}
	}

	te.clock.Advance(time.Minute)
	h.fire(t)
	if r := h.wait(t); r.trailer.Error != scanwire.ErrTimeout {
		t.Fatalf("trailer %+v, want the budget to end the hung scan", r.trailer)
	}
	noJobs(t, te)
}
