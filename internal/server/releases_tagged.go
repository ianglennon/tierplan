// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build selfupdatetest

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"

	"github.com/ianglennon/tierplan/internal/release"
)

// testReleasesFile is where a test build looks for releases of its own. The path is fixed here, so that no setting and
// no variable names it, and scripts/release-tags-check.sh looks for it in the binaries of a release (D-56).
const testReleasesFile = "/selfupdatetest/releases.json"

// testReleases gives s the releases of testReleasesFile, when a test has put that file there.
func testReleases(s *release.Service, log *slog.Logger) { useTestReleases(s, testReleasesFile, log) }

// useTestReleases gives s the releases of the file path: a JSON object with, for each repository, the digest of each
// tag. Without a file at path at the start, s stays as it is. The file is read again at each use.
func useTestReleases(s *release.Service, path string, log *slog.Logger) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return
	}
	log.Warn("test build: releases are taken from a file, not from the registry", "file", path)
	s.UseTestReleases(func() (map[string]map[string]string, error) {
		raw, err := os.ReadFile(path) //nolint:gosec // G304: a fixed path, or that of a test
		if err != nil {
			return nil, fmt.Errorf("read the test releases: %w", err)
		}
		var list map[string]map[string]string
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("read the test releases: %w", err)
		}
		return list, nil
	})
}
