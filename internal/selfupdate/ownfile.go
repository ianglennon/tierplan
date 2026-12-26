// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"os"
	"path/filepath"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/store"
)

// ownFileTries is how often the engine is asked about the database while it changes during the question.
const ownFileTries = 3

// sameOwnFile asks the engine whether the container it answered the own ID with holds the database that this process
// holds, by the size and the time of change in full of the file in the data directory (D-40). The same two are the same
// mount. Others, or no file, are another container's. It writes nothing, but the engine makes the container's mounts to
// answer it: see docs/threat-model.md.
//
// answered is false when the question cannot be answered: there is no database to compare, the engine does not answer
// (a socket proxy), or the file was written while it was asked about, every time.
func (s *Service) sameOwnFile(ctx context.Context, cli *dockerx.Client) (same, answered bool) {
	file := filepath.Join(resolvedDir(s.o.DataDir), store.DatabaseFile)
	for range ownFileTries {
		before, err := os.Lstat(file)
		if err != nil || !before.Mode().IsRegular() {
			return false, false
		}
		theirs, err := cli.SelfFileStat(ctx, s.o.SelfID, file)
		if err != nil && !dockerx.IsNotFound(err) {
			s.o.Log.Debug("the engine could not be asked for the database of the container", "error", err)
			return false, false
		}
		after, statErr := os.Lstat(file)
		if statErr != nil {
			return false, false
		}
		// The engine may have seen a file that the server did not: ask again.
		if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			continue
		}
		switch {
		case err != nil:
			return false, true
		case theirs.LinkTarget != "":
			return false, false
		}
		return theirs.Size == before.Size() && theirs.ModTime.Equal(before.ModTime()), true
	}
	return false, false
}
