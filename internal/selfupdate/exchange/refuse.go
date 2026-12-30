// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package exchange

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// ErrUnfinished is the refusal of work on a data directory that holds an update which has not ended. Its text is the one
// every caller shows.
var ErrUnfinished = errors.New("TierPlan is being updated, or an update was interrupted. Start TierPlan once and let it finish, then run this again")

// RefuseUnfinished refuses work that writes to the database of a data directory, or replaces it or its key, while an
// update is unfinished (D-25, D-65): a rollback puts the database from before the update back, and what was written
// meanwhile would be lost with it. It is asked beside backup.RollbackPending. It returns nil or an error that wraps
// ErrUnfinished, with the reason behind it when the files could not be read. The server's own start does not ask this:
// it settles the update, and asks RefuseHalfRestored only.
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

// RefuseHalfRestored refuses, for a server of version, a data directory whose database an update has begun to put back
// and not finished: there may be no database, which the server would make anew and empty, or one that the move would
// remove again with what was written to it. It only reads, so a server asks it before it touches anything. It returns
// nil or an error that wraps ErrHalfRestored and says what to do.
//
// Only a journal that says rolling_back makes it refuse, and a result of that update lifts it, but for one that says
// that the update failed: with the files half moved that is a putting back which was given up. A journal that cannot be
// read does not refuse, nor does the plan of another update, nor a plan that is not there: setting it aside is how a
// person who has put the data back by hand says so, in docs/upgrade.md. Neither does the state in which every file is
// moved and only the record of it is missing, for the version the update came from, which is what the helper starts then.
func RefuseHalfRestored(dataDir, version string) error {
	f := Open(dataDir)
	journal, there, err := f.ReadJournal()
	if err != nil || !there || journal.RestoreState != backup.MarkerRollingBack {
		return nil
	}
	if res, there, err := f.ReadResult(); err == nil && there && res.UpdateID == journal.UpdateID && res.Outcome != selfupdatewire.OutcomeFailed {
		return nil
	}
	plan, planned, err := f.ReadPlan()
	if err == nil && !planned {
		return nil
	}
	planned = planned && err == nil
	if planned && plan.UpdateID != journal.UpdateID {
		return nil
	}
	live := filepath.Join(dataDir, selfupdatewire.DatabaseFile)
	snapshot := "the newest preupdate- file in " + filepath.Join(dataDir, selfupdatewire.BackupsDir)
	stop := "stop every TierPlan on this data directory"
	if planned && plan.Snapshot != "" {
		snapshot = filepath.Join(dataDir, selfupdatewire.BackupsDir, filepath.Base(plan.Snapshot))
		// The snapshot is the last file that moves.
		if version == plan.From.Version && gone(snapshot) && !gone(live) {
			return nil
		}
	}
	if planned && plan.Server.Service != nil {
		stop += " (docker service scale " + plan.Server.Service.Name + "=0)"
	}
	return fmt.Errorf("%w. The update helper, the container %s%s, finishes it if it still runs. If it is gone, %s. "+
		"Then, if %s is there, remove %s, %s-wal and %s-shm and move it to %s; if it is not there and %s is, it is in "+
		"place already, so remove nothing. Then move the folder %s away and start TierPlan. See docs/upgrade.md, "+
		`"If a one-click update does not finish"`,
		ErrHalfRestored, updatehelper.NamePrefix, journal.UpdateID, stop,
		snapshot, live, live, live, live, live, filepath.Join(dataDir, selfupdatewire.Dir))
}

// gone says that there is nothing at path; a path that cannot be looked at is not taken for gone.
func gone(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}
