// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// jobLock is the file in a job directory that a running scan holds an exclusive
// flock on for its whole life. Sweep removes a job directory only when it can
// take that lock itself, so a live job's scratch is never swept (D-04): the agent
// starts a scan exec as soon as the container is up, without waiting for idle's
// start sweep, and anyone may run `tierplan-scanner sweep` while scans run.
const jobLock = "lock"

// claimTries is how often claimJob makes the job directory again after a sweep
// removed it between the make and the lock.
const claimTries = 3

// Sweep removes every entry under root/jobs that no running scan holds, and
// nothing else: the job scratch a scan that was killed mid-way left behind
// (D-04). An entry is held when its lock file is locked by a live process; the
// kernel drops that lock when the process dies, however it died. root/jobs
// itself, the DB and the cache are not touched. A missing jobs directory is not
// an error. Every entry is tried, and the errors are joined.
func Sweep(root string) error {
	jobs := filepath.Join(root, jobsDir)
	entries, err := os.ReadDir(jobs)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list %s: %w", jobsDir, err)
	}
	var errs []error
	for _, e := range entries {
		if err := sweepOne(filepath.Join(jobs, e.Name())); err != nil {
			errs = append(errs, fmt.Errorf("remove %s/%s: %w", jobsDir, e.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// sweepOne removes one entry of root/jobs unless a running scan holds it. The
// lock is held while the directory is removed, so a scan that is claiming the
// same directory waits and then sees it gone.
func sweepOne(path string) error {
	f, err := os.OpenFile(filepath.Join(path, jobLock), os.O_RDWR, 0) //nolint:gosec // G304: a fixed name under an entry of the volume's jobs directory
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		// No lock file: a scan killed before it made one, or a stray file. A
		// scan making its directory right now finds it gone and makes it again.
		return os.RemoveAll(path)
	case err != nil:
		return err
	}
	defer func() { _ = f.Close() }()
	if err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil // a live scan
		}
		return fmt.Errorf("lock: %w", err)
	}
	return os.RemoveAll(path)
}

// lockExclusive waits for an exclusive flock on f.
func lockExclusive(f *os.File) error { return flock(f, syscall.LOCK_EX) }

// flock calls flock(2) on f, again when a signal interrupts it.
func flock(f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how) //nolint:gosec // G115: a file descriptor fits in an int
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// claimJob makes the job directory and returns its lock file, locked with lock
// (lockExclusive outside tests). The caller holds it until the directory is
// removed. When a sweep took the lock first and removed the directory, the lock
// the caller then gets is on a file that is no longer linked: claimJob notices,
// and makes the directory again.
func claimJob(dir string, lock func(*os.File) error) (*os.File, error) {
	for range claimTries {
		if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) { //nolint:gosec // G301: the job directory is on the scanner's own volume
			return nil, err
		}
		path := filepath.Join(dir, jobLock)
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // G304: a fixed name under the validated job directory
		if errors.Is(err, fs.ErrNotExist) {
			continue // swept between the make and the open
		}
		if err != nil {
			return nil, err
		}
		if err := lock(f); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("lock: %w", err)
		}
		held, herr := f.Stat()
		linked, lerr := os.Stat(path)
		if herr == nil && lerr == nil && os.SameFile(held, linked) {
			return f, nil
		}
		_ = f.Close()
	}
	return nil, fmt.Errorf("a sweep removed it each of the %d times it was made", claimTries)
}
