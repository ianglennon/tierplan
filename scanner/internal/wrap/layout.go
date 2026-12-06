// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package wrap is the scan path of the tierplan-scanner wrapper: it takes the
// exported image on stdin, enforces the size, disk, DB and time gates, runs
// Trivy offline and reports a stats trailer the agent classifies (D-01, D-14).
// It imports the standard library and proto/scanwire only.
package wrap

import (
	"fmt"
	"os"
	"path/filepath"
)

// The scanner volume's layout under Root (D-12): the vulnerability DB the agent
// installs, its staging area, Trivy's cache directory and one directory per job.
const (
	// DefaultRoot is where the scanner volume is mounted.
	DefaultRoot = "/data"
	// DefaultJavaDB is the Java DB stub baked into the image.
	DefaultJavaDB = "/usr/local/share/tierplan-scanner/java-db"

	dbDir      = "db/trivy"
	stagingDir = "db/staging"
	cacheDir   = "cache"
	jobsDir    = "jobs"
	fanalDir   = "cache/fanal"
)

// EnsureLayout creates the volume's directories and the two symlinks that give
// Trivy the cache layout it reads: cache/db -> ../db/trivy and cache/java-db ->
// javaDB, after repairing a DB swap a crash cut short (RecoverSwap). It is idempotent. A cache/db or cache/java-db that is not a symlink is
// an error, so the DB the preflight checks is always the DB Trivy reads.
func EnsureLayout(root, javaDB string) error {
	// Before db/trivy is created: an empty one would hide a swap cut short.
	if err := RecoverSwap(root); err != nil {
		return err
	}
	for _, d := range []string{dbDir, stagingDir, cacheDir, jobsDir} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil { //nolint:gosec // G301: the scanner runs as another uid than the agent and must traverse the volume
			return fmt.Errorf("create %s: %w", d, err)
		}
	}
	links := []struct{ name, target string }{
		{"db", "../db/trivy"},
		{"java-db", javaDB},
	}
	for _, l := range links {
		if err := ensureSymlink(filepath.Join(root, cacheDir, l.name), l.target); err != nil {
			return err
		}
	}
	return nil
}

// ensureSymlink makes path a symlink to target, replacing a symlink that points
// elsewhere and refusing to replace anything else.
func ensureSymlink(path, target string) error {
	fi, err := os.Lstat(path)
	switch {
	case err == nil && fi.Mode()&os.ModeSymlink == 0:
		return fmt.Errorf("%s exists and is not a symlink", path)
	case err == nil:
		if cur, rerr := os.Readlink(path); rerr == nil && cur == target {
			return nil
		}
		if rerr := os.Remove(path); rerr != nil {
			return fmt.Errorf("replace %s: %w", path, rerr)
		}
	case !os.IsNotExist(err):
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	if err := os.Symlink(target, path); err != nil {
		return fmt.Errorf("link %s: %w", path, err)
	}
	return nil
}
