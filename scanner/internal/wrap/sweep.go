// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Sweep removes every entry under root/jobs and nothing else: the job scratch a
// scan that was killed mid-way left behind (D-04). root/jobs itself, the DB and
// the cache are not touched. A missing jobs directory is not an error. Every
// entry is tried, and the errors are joined.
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
		if err := os.RemoveAll(filepath.Join(jobs, e.Name())); err != nil {
			errs = append(errs, fmt.Errorf("remove %s/%s: %w", jobsDir, e.Name(), err))
		}
	}
	return errors.Join(errs...)
}
