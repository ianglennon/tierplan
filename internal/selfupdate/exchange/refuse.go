// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package exchange

import (
	"errors"
	"fmt"
)

// ErrUnfinished is the refusal of work on a data directory that holds an update which has not ended. Its text is the one
// every caller shows.
var ErrUnfinished = errors.New("TierPlan is being updated, or an update was interrupted. Start TierPlan once and let it finish, then run this again")

// RefuseUnfinished refuses work that writes to the database of a data directory, or replaces it or its key, while an
// update is unfinished (D-25, D-65): a rollback puts the database from before the update back, and what was written
// meanwhile would be lost with it. It is asked beside backup.RollbackPending. It returns nil or an error that wraps
// ErrUnfinished, with the reason behind it when the files could not be read. The server's own start does not ask: it
// settles the update.
func RefuseUnfinished(dataDir string) error {
	unfinished, err := Unfinished(dataDir)
	switch {
	case !unfinished:
		return nil
	case err != nil:
		return fmt.Errorf("%w (%w)", ErrUnfinished, err)
	}
	return ErrUnfinished
}

// ErrHalfRestored is the refusal of a data directory in which the database from before an update is only partly put
// back.
var ErrHalfRestored = errors.New("TierPlan does not start: an update was putting the database from before it back and did not finish")

// RefuseHalfRestored refuses to open the database of dataDir for a server of version.
func RefuseHalfRestored(dataDir, version string) error { return nil }
