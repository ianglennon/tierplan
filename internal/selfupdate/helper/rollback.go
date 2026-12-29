// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The way back (D-35). Whatever fails between the stop of the old server and the result updated, the old server runs
// again on the database from just before the update. It is one path with no choice in it, tried once: the log of the new
// server is kept, its container stopped for good and removed, the snapshot put back, the result written, and the old container
// given its name and restart policy back, started and watched. Each step is written down first, and each change goes
// through the guard, so that nothing is taken back once a server has ended the update (D-74).

const (
	// lockLimit is how long the helper waits for the data directory's lock, once no server container runs.
	lockLimit = time.Minute
	// oldLimit is how long the old server may take to answer once it is started again. It migrates nothing.
	oldLimit = 3 * time.Minute
	// reserveBytes is the room held on the disk for the way back, so that the journal can be written on a full one.
	reserveBytes = 1 << 20
	// rolledBackKept is how many rolled back versions the list keeps.
	rolledBackKept = 20
	// guide is where a person reads what to do when the helper could not finish.
	guide = `docs/upgrade.md, "If a one-click update does not finish"`
)

// errOldGone is that somebody removed the old server's container, so that there is nothing to go back to (D-68).
var errOldGone = errors.New("the old server's container has been removed")

// failure is what ended the update, as the result of the way back says it.
type failure struct {
	step     selfupdatewire.Step
	reason   selfupdatewire.Reason
	exitCode *int
	cause    error
	// stopSent says that an earlier run has asked for the stop of the new server, so that the exit code its container
	// shows now may be of that stop.
	stopSent bool
}

func (f failure) error() error {
	return fmt.Errorf("the update failed at %s (%s): %w", f.step, f.reason, f.cause)
}

// errTryLater is that a step of the way back of a service did not work for a reason that may pass: the run ends with no
// result, and the helper that is started again goes on.
var errTryLater = errors.New("the way back cannot go on yet")

// passes says that cause is no failure of the update: a server has ended it, the helper is told to stop, the engine is
// away, or a step of the way back is to be tried again later.
func passes(ctx context.Context, cause error) bool {
	return errors.Is(cause, errEnded) || errors.Is(cause, errEngineAway) || errors.Is(cause, errTryLater) ||
		(ctx.Err() != nil && errors.Is(cause, ctx.Err()))
}

// rollback puts the old server back after the failure f.
func (r *run) rollback(ctx context.Context, f failure) error {
	if passes(ctx, f.cause) {
		return f.cause
	}
	r.Log.Error("the update failed; putting the old server back", "step", f.step, "reason", f.reason, "error", f.cause)
	r.dropReserve()

	made, there, err := r.madeContainer(ctx)
	if err != nil {
		return r.restoreFailed(ctx, f, fmt.Errorf("look for the new container: %w", err))
	}
	// What it ended with, while that can be read. One that never ran has no exit code.
	if s := made.State; there && f.exitCode == nil && !f.stopSent && s != nil && s.Status != container.StateCreated && (!s.Running || s.Restarting) {
		f.exitCode = &s.ExitCode
	}
	if err := r.note(ctx, selfupdatewire.StepLogsSaved, func(j *selfupdatewire.Journal) { j.Reason, j.ExitCode = f.reason, f.exitCode }); err != nil {
		return err
	}
	if there {
		if err := r.saveFailedLog(ctx, made.ID, made); err != nil {
			return err
		}
	}
	// Without the old container there is nothing to go back to, and the new one is kept (D-68).
	switch _, err := r.read(ctx, r.plan.Server.ContainerID); {
	case dockerx.IsNotFound(err):
		return r.oldGone(ctx, f, made.ID)
	case err != nil:
		return r.restoreFailed(ctx, f, fmt.Errorf("look for the old container: %w", err))
	}

	if err := r.note(ctx, selfupdatewire.StepNewRemoved, nil); err != nil {
		return err
	}
	if there {
		// It may be left behind, and its policy would have the engine start it again beside the old server.
		if err := r.takePolicy(ctx, made.ID); err != nil {
			return err
		}
		if err := r.stop(ctx, made.ID); err != nil {
			return r.restoreFailed(ctx, f, fmt.Errorf("stop the new container: %w", err))
		}
		// Without its volumes (D-30), and only once it is stopped.
		err := r.tries(ctx, func(ctx context.Context) error {
			return r.change(ctx, callTimeout, func(ctx context.Context) error {
				err := r.Engine.ContainerRemove(ctx, made.ID, dockerx.RemoveOptions{})
				if dockerx.IsNotFound(err) {
					return nil
				}
				return err
			})
		})
		switch {
		case passes(ctx, err):
			return err
		case err != nil:
			// It does not run, so the data can be put back all the same; the old server may not get its name.
			r.Log.Warn("cannot remove the new container; it is stopped", "container", made.ID, "error", err)
		}
	}
	return r.putBack(ctx, f, made.ID)
}

// putBack puts the snapshot back over the database and goes on to the old server's container.
func (r *run) putBack(ctx context.Context, f failure, newID string) error {
	release, res, written, err := r.putFilesBack(ctx, f, func(ctx context.Context) error { return r.neitherRuns(ctx, newID) })
	switch {
	case errors.Is(err, errOldGone):
		return r.oldGone(ctx, f, newID)
	case err != nil:
		return r.restoreFailed(ctx, f, err)
	}
	// Released again below, before the old server starts; release may be called twice.
	defer func() { _ = release() }()
	r.dataBack(release)
	return r.bringBack(ctx, f, res, written)
}

// putFilesBack is the file part of the way back, which both shapes run through (D-57). The database is touched only
// while stopped says that no server can run and while the helper holds the data directory's lock (D-18, D-50). stopped
// is asked before the lock is taken and once more with the lock held, right before the first file is moved.
//
// On success the lock is still held, and release lets it go; res is the result rolled_back, and written says that it is
// in the folder. On an error the lock is free and no result was written. No file has been moved then, unless the putting
// back itself failed, or a server ended the update just as it was done.
func (r *run) putFilesBack(ctx context.Context, f failure, stopped func(context.Context) error) (
	release func() error, res selfupdatewire.Result, written bool, err error,
) {
	// The journal has to say where the helper stands before a file is moved. The container that was removed has left
	// room for it.
	if err := r.tries(ctx, func(ctx context.Context) error { return r.step(ctx, selfupdatewire.StepDBRestored) }); err != nil {
		return nil, res, false, err
	}
	if err := stopped(ctx); err != nil {
		return nil, res, false, err
	}
	unlock, err := r.lock(ctx)
	if err != nil {
		return nil, res, false, err
	}
	defer func() {
		if release == nil {
			_ = unlock()
		}
	}()
	// Nothing can take the lock from here on. Whatever was started while the helper waited for it shows now.
	if err := stopped(ctx); err != nil {
		return nil, res, false, err
	}

	name, err := r.snapshotName()
	if err != nil {
		return nil, res, false, err
	}
	// Right before the first file, the guard looks once more for a result that is not the helper's: no server runs
	// and the lock is held, so none can be written from here on.
	dir := r.dataDir()
	err = r.tries(ctx, func(ctx context.Context) error {
		return r.change(ctx, createTimeout, func(context.Context) error {
			return backup.PutBack(dir, name, r.mark, func(step string) error {
				r.point("files " + step)
				return nil
			})
		})
	})
	if err != nil {
		return nil, res, false, err
	}

	// The old server reads the result when it starts, so it is written first, in the same step as the files.
	res = r.result(selfupdatewire.OutcomeRolledBack, f.step, f.reason)
	res.ExitCode, res.DataRestored, res.TaskError = f.exitCode, true, r.taskError
	switch werr := r.writeRolledBack(ctx, res, f.reason); {
	case passes(ctx, werr):
		return nil, res, false, werr
	case werr != nil:
		r.Log.Error("cannot write the result of the update; the old server is started all the same", "error", werr)
	default:
		written = true
	}
	return unlock, res, written, nil
}

// dataBack lets the lock go once the data is put back, and says so.
func (r *run) dataBack(release func() error) {
	if err := release(); err != nil {
		r.Log.Warn("cannot release the lock of the data directory", "error", err)
	}
	r.Log.Info("the data is put back: it is as it was before the update, and is the live database", "version", r.plan.From.Version)
}

// neitherRuns asks the engine that no server container runs. An old one that somebody has started is stopped.
func (r *run) neitherRuns(ctx context.Context, newID string) error {
	if newID != "" {
		switch in, err := r.read(ctx, newID); {
		case dockerx.IsNotFound(err):
		case err != nil:
			return fmt.Errorf("look for the new container: %w", err)
		case running(in):
			return errors.New("the new server still runs")
		}
	}
	old, err := r.read(ctx, r.plan.Server.ContainerID)
	switch {
	case dockerx.IsNotFound(err):
		return errOldGone
	case err != nil:
		return fmt.Errorf("look for the old container: %w", err)
	case running(old):
		if err := r.stop(ctx, old.ID); err != nil {
			return fmt.Errorf("stop the old server: %w", err)
		}
	}
	return nil
}

func running(in container.InspectResponse) bool {
	return in.State == nil || in.State.Running || in.State.Restarting
}

// lock takes the data directory's lock, waiting at most lockLimit for another holder to let it go.
func (r *run) lock(ctx context.Context) (release func() error, err error) {
	for deadline := r.now().Add(lockLimit); ; {
		release, err = datadir.Lock(r.dataDir())
		if err == nil || !r.now().Before(deadline) {
			return release, err
		}
		if err := r.look(ctx); err != nil {
			return nil, err
		}
		if err := r.pause(ctx); err != nil {
			return nil, err
		}
	}
}

// snapshotName is the name of the snapshot to put back. On the first attempt it has to be there: PutBack takes a snapshot
// that is gone for one that an earlier attempt moved. An empty name would have it remove the database.
func (r *run) snapshotName() (string, error) {
	if r.plan.Snapshot == "" {
		return "", errors.New("the plan names no snapshot")
	}
	name := filepath.Base(r.plan.Snapshot)
	if r.restoreState() != "" {
		return name, nil
	}
	info, err := os.Stat(filepath.Join(r.dataDir(), selfupdatewire.BackupsDir, name))
	switch {
	case err != nil:
		return "", fmt.Errorf("the snapshot cannot be found: %w", err)
	case !info.Mode().IsRegular():
		return "", errors.New("the snapshot is not a file")
	}
	return name, nil
}

func (r *run) restoreState() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.journal.RestoreState
}

// mark writes into the journal how far the putting back is. No file is moved when it cannot say that it begins; that it
// is done is told by the files themselves.
func (r *run) mark(state string) error {
	before := r.restoreState()
	err := r.record(func(j *selfupdatewire.Journal) { j.RestoreState = state })
	switch {
	case err == nil:
		return nil
	case state == backup.MarkerRolledBack:
		r.Log.Warn("cannot write into the journal that the data is put back", "error", err)
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.journal.RestoreState = before
	return fmt.Errorf("write into the journal that the data is put back: %w", err)
}

// writeRolledBack writes the result res, unless there is one, and puts the version on the list of those that were
// rolled back. A result of a server stands, and is errEnded.
func (r *run) writeRolledBack(ctx context.Context, res selfupdatewire.Result, reason selfupdatewire.Reason) error {
	err := r.tries(ctx, func(context.Context) error {
		if _, err := r.Folder.WriteFirstResult(res); err != nil {
			return err
		}
		r.point("result written")
		stands, _, err := r.Folder.ReadResult()
		if err == nil && stands.By == selfupdatewire.PartyServer {
			return errEnded
		}
		return err
	})
	if err != nil {
		return err
	}
	r.recordRolledBack(reason)
	return nil
}

// recordRolledBack puts the version that was rolled back on the list that survives the next update (D-42), once for an
// attempt. A list that cannot be read is begun again.
func (r *run) recordRolledBack(reason selfupdatewire.Reason) {
	list, _, err := r.Folder.ReadRolledBack()
	if err != nil {
		r.Log.Warn("cannot read which versions were rolled back before; the list is begun again", "error", err)
		list = selfupdatewire.RolledBack{}
	}
	if list.UpdateID == r.plan.UpdateID {
		return
	}
	list.UpdateID = r.plan.UpdateID
	list.Versions = append(list.Versions, selfupdatewire.RolledBackVersion{
		Version: r.plan.To.Version, Digest: r.plan.To.Digest, At: r.now(), Reason: reason,
	})
	list.Versions = list.Versions[max(len(list.Versions)-rolledBackKept, 0):]
	if err := r.Folder.WriteRolledBack(list); err != nil {
		r.Log.Warn("cannot write which version was rolled back", "error", err)
	}
}

// bringBack gives the old container its name and restart policy back, starts it and watches it. written says that the
// result rolled_back, res, is in the folder. When the old server cannot be put back as it was, the result becomes
// failed, and nothing more is tried (D-36).
func (r *run) bringBack(ctx context.Context, f failure, res selfupdatewire.Result, written bool) error {
	id := r.plan.Server.ContainerID
	if err := r.note(ctx, selfupdatewire.StepOldRenamed, nil); err != nil {
		return err
	}
	_, named := r.read(ctx, id)
	if named == nil {
		named = r.rename(ctx, id, r.plan.Server.Name)
	}
	if passes(ctx, named) {
		return named
	}
	if named != nil {
		r.Log.Error("cannot give the old server's container its name back", "container", id, "name", r.plan.Server.Name, "error", named)
	}

	if err := r.note(ctx, selfupdatewire.StepOldPolicy, nil); err != nil {
		return err
	}
	if old, err := r.read(ctx, id); passes(ctx, err) {
		return err
	} else if err != nil || !r.hasItsPolicy(old) {
		if err := r.givePolicyBack(ctx); err != nil {
			return err
		}
	}

	if err := r.note(ctx, selfupdatewire.StepOldStarted, nil); err != nil {
		return err
	}
	started := r.startOld(ctx)
	if passes(ctx, started) {
		return started
	}

	good := false
	if err := r.note(ctx, selfupdatewire.StepOldWatched, nil); err != nil {
		return err
	}
	if started == nil {
		var err error
		old := func(context.Context) (string, error) { return id, nil }
		if good, err = r.watchOld(ctx, old); err != nil {
			return err
		}
	} else {
		r.Log.Error("cannot start the old server", "container", id, "error", started)
	}

	// A result that could not be written before may be written now.
	if !written {
		if err := r.writeRolledBack(ctx, res, f.reason); err != nil {
			return fmt.Errorf("write the result of the rolled back update: %w", err)
		}
	}
	var second selfupdatewire.Reason
	switch {
	case !good:
		second = selfupdatewire.ReasonOldUnhealthy
		r.Log.Error("the old server does not answer either; it is left as it is and nothing more is tried. "+
			"The data from before the update is the live database", "version", r.plan.From.Version, "guide", guide)
	case named != nil:
		second = selfupdatewire.ReasonStateChanged
	default:
		r.Log.Info("the update was rolled back: TierPlan "+r.plan.From.Version+" runs again, and the data is as it was before the update",
			"version", r.plan.From.Version)
	}
	if second != "" {
		if err := r.secondResult(ctx, second); err != nil {
			return err
		}
	}
	return errors.Join(f.error(), r.removeSelf(ctx))
}

// givePolicyBack sets the restart policy the old container had before the helper took it. When the engine refuses, the
// log has the command that does it. The error is one that passes.
func (r *run) givePolicyBack(ctx context.Context) error {
	p := r.plan.Server.RestartPolicy
	id := r.plan.Server.ContainerID
	if p.Name == "" {
		p.Name = string(container.RestartPolicyDisabled)
	}
	err := r.tries(ctx, func(ctx context.Context) error {
		return r.change(ctx, callTimeout, func(ctx context.Context) error {
			return r.Engine.ContainerRestartPolicy(ctx, id, container.RestartPolicy{
				Name: container.RestartPolicyMode(p.Name), MaximumRetryCount: p.MaximumRetryCount,
			})
		})
	})
	if passes(ctx, err) {
		return err
	}
	if err != nil {
		policy := p.Name
		if p.MaximumRetryCount > 0 {
			policy += ":" + strconv.Itoa(p.MaximumRetryCount)
		}
		r.Log.Error("the restart policy of the server's container could not be set back; set it by hand",
			"command", "docker update --restart="+policy+" "+id, "error", err)
	}
	return nil
}

// takePolicy sets the new container's restart policy to no, so that no restart of the engine starts it. A policy that
// cannot be taken is logged and nothing more. The error is one that passes.
func (r *run) takePolicy(ctx context.Context, newID string) error {
	err := r.tries(ctx, func(ctx context.Context) error {
		return r.change(ctx, callTimeout, func(ctx context.Context) error {
			err := r.Engine.ContainerRestartPolicy(ctx, newID, container.RestartPolicy{Name: container.RestartPolicyDisabled})
			if dockerx.IsNotFound(err) {
				return nil
			}
			return err
		})
	})
	if passes(ctx, err) {
		return err
	}
	if err != nil {
		r.Log.Warn("cannot take the restart policy of the new container", "container", newID, "error", err)
	}
	return nil
}

// startOld starts the old server's container, unless it runs. What a server wrote before this start says nothing of
// this one, so it goes first.
func (r *run) startOld(ctx context.Context) error {
	id := r.plan.Server.ContainerID
	return r.insist(ctx, r.runs(id), func(ctx context.Context) error {
		return r.change(ctx, createTimeout, func(ctx context.Context) error {
			if err := os.Remove(r.Folder.Path(selfupdatewire.ReadyFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				r.Log.Warn("cannot remove what an earlier server wrote", "error", err)
			}
			return r.Engine.ContainerAction(ctx, id, dockerx.VerbStart, dockerx.ActionOptions{})
		})
	})
}

// watchOld says whether the old server answers within oldLimit. The health command or ready.json, either is enough
// (D-37). container is asked at every look which one the old server is in, empty while there is none. The time the
// engine is away is added to the limit. The error is one that passes.
func (r *run) watchOld(ctx context.Context, container func(context.Context) (string, error)) (bool, error) {
	next := r.now()
	var gone time.Time
	for deadline := next.Add(oldLimit); ; {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		// A new update that the old server starts meanwhile ends this watch too.
		if ended, err := r.Folder.EndedByOther(r.plan.UpdateID); err == nil && ended {
			return false, errEnded
		}
		if r.sinceBeat() >= r.Timing.BeatEvery {
			r.beat()
		}
		id, unfound := container(ctx)
		if id != "" {
			if _, said := r.ready(id, r.plan.From.Version); said {
				return true, nil
			}
		}
		if began := r.now(); !began.Before(next) {
			var res dockerx.ExecResult
			err := unfound
			if err == nil && id != "" {
				res, err = r.healthCheck(ctx, id)
			}
			switch {
			case passes(ctx, err):
				return false, err
			case err == nil && id != "" && res.ExitCode == 0:
				return true, nil
			}
			since := gone
			away, lost := r.waitOut(ctx, &gone, began, err)
			if lost != nil {
				return false, lost
			}
			if !away && !since.IsZero() {
				deadline = deadline.Add(r.now().Sub(since))
			}
			next = r.now().Add(r.Timing.CheckEvery)
		}
		if gone.IsZero() && !r.now().Before(deadline) {
			return false, nil
		}
		if err := r.pause(ctx); err != nil {
			return false, err
		}
	}
}

// secondResult turns the helper's own rolled_back into failed. It is written before the helper removes itself, since a
// server follows the result while the helper is there, and without deliveredAt, since nobody has told it.
func (r *run) secondResult(ctx context.Context, reason selfupdatewire.Reason) error {
	write := func(ctx context.Context) error {
		if err := r.look(ctx); err != nil {
			return err
		}
		res, there, err := r.Folder.ReadResult()
		if err != nil || !there || res.UpdateID != r.plan.UpdateID || res.Outcome != selfupdatewire.OutcomeRolledBack {
			return err
		}
		res.Outcome, res.Step, res.Reason = selfupdatewire.OutcomeFailed, selfupdatewire.StepOldWatched, reason
		res.FinishedAt, res.DeliveredAt = r.now(), time.Time{}
		if err := r.Folder.WriteResult(res); err != nil {
			return err
		}
		r.point("result replaced")
		return nil
	}
	if err := r.tries(ctx, write); err != nil {
		return err
	}
	// A server that marks the first result as told reads the file and writes it again, which can cross this write.
	if err := r.pause(ctx); err != nil {
		return err
	}
	return r.tries(ctx, write)
}

// keepOld ends an update in which the old server could not be stopped, or its restart policy not taken. Nothing else
// was changed: it gets its policy back, and is started should the stop have happened all the same.
func (r *run) keepOld(ctx context.Context, step selfupdatewire.Step, cause error) error {
	if passes(ctx, cause) {
		return cause
	}
	r.Log.Error("cannot stop the old server; it stays in its place", "step", step, "error", cause)
	r.dropReserve()
	id := r.plan.Server.ContainerID
	// An engine that cannot be read is asked for both all the same: neither does harm where it is not needed.
	old, err := r.read(ctx, id)
	if passes(ctx, err) {
		return err
	}
	if err != nil || !r.hasItsPolicy(old) {
		if err := r.givePolicyBack(ctx); err != nil {
			return err
		}
	}
	if err != nil || !running(old) {
		if err := r.startOld(ctx); passes(ctx, err) {
			return err
		} else if err != nil {
			r.Log.Error("cannot start the old server", "container", id, "error", err)
		}
	}
	// What is said to be unchanged is what the engine shows now.
	old, err = r.read(ctx, id)
	if passes(ctx, err) {
		return err
	}
	unchanged := err == nil && old.State != nil && old.State.Running && r.hasItsPolicy(old)
	return r.fail(ctx, step, selfupdatewire.ReasonStopFailed, nil, unchanged, cause)
}

func (r *run) hasItsPolicy(old container.InspectResponse) bool {
	if old.HostConfig == nil {
		return false
	}
	none := func(name string) string {
		if name == "" {
			return string(container.RestartPolicyDisabled)
		}
		return name
	}
	p := r.plan.Server.RestartPolicy
	return none(string(old.HostConfig.RestartPolicy.Name)) == none(p.Name) &&
		old.HostConfig.RestartPolicy.MaximumRetryCount == p.MaximumRetryCount
}

// oldGone ends an update whose old container somebody removed (D-68). It cannot be made again, since its settings are
// gone with it: the new container is kept, stopped, and nothing is put back.
func (r *run) oldGone(ctx context.Context, f failure, newID string) error {
	if newID != "" {
		if err := r.stop(ctx, newID); passes(ctx, err) {
			return err
		} else if err != nil {
			r.Log.Error("cannot stop the new container", "container", newID, "error", err)
		}
		if err := r.takePolicy(ctx, newID); err != nil {
			return err
		}
	}
	r.Log.Error("the old server's container was removed by someone else, so it cannot be put back: the new server is not run again "+
		"and no data is changed. The data from before the update is in backups/ of the data directory",
		"new_container", newID, "guide", guide)
	return r.fail(ctx, f.step, selfupdatewire.ReasonStateChanged, f.exitCode, false, errOldGone)
}

// restoreFailed ends an update whose data could not be put back. The old server is not started, since it would make a
// new, empty database or work on a part of one; its restart policy stays off, and nothing more is tried (D-36).
func (r *run) restoreFailed(ctx context.Context, f failure, cause error) error {
	if passes(ctx, cause) {
		return cause
	}
	said := "the data from before the update could not be put back: the old server is not started, and is not started again by itself. " +
		"The snapshot is in backups/ of the data directory"
	var about []any
	if svc := r.plan.Server.Service; svc != nil {
		// Swarm starts a server for every replica, whatever the data holds then.
		said = "the data from before the update could not be put back: the old server is not started. Leave the service without " +
			"a replica until the data is back. The snapshot is in backups/ of the data directory"
		about = []any{"command", "docker service scale " + svc.Name + "=0"}
	}
	// The snapshot may have moved already, when only what came after the move failed.
	if _, err := os.Stat(filepath.Join(r.dataDir(), selfupdatewire.BackupsDir, filepath.Base(r.plan.Snapshot))); errors.Is(err, fs.ErrNotExist) &&
		r.restoreState() != "" {
		said = "the putting back of the data did not finish: the old server is not started, and is not started again by itself. " +
			"The snapshot has been moved from backups/ into the database's place"
	}
	r.Log.Error(said, append(about, "folder", selfupdatewire.BackupsDir+"/", "guide", guide)...)
	return r.fail(ctx, selfupdatewire.StepDBRestored, selfupdatewire.ReasonRestoreFailed, f.exitCode, false, errors.Join(cause, f.error()))
}

// madeContainer is the container the helper made, and false when there is none: the one the journal names, or, should
// the answer to its creation have been lost, the one that has the server's name and was made from the new image.
func (r *run) madeContainer(ctx context.Context) (container.InspectResponse, bool, error) {
	r.mu.Lock()
	ref, byName := r.journal.NewContainerID, false
	r.mu.Unlock()
	if ref == "" {
		ref, byName = r.plan.Server.Name, true
	}
	in, err := r.read(ctx, ref)
	switch {
	case dockerx.IsNotFound(err):
		return container.InspectResponse{}, false, nil
	case err != nil:
		return container.InspectResponse{}, false, err
	case in.ID == r.plan.Server.ContainerID || byName && in.Image != r.plan.To.ImageID:
		return container.InspectResponse{}, false, nil
	}
	return in, true, nil
}

// read inspects a container, asking until the engine answers, for at most answerLimit.
func (r *run) read(ctx context.Context, ref string) (in container.InspectResponse, err error) {
	err = r.asked(ctx, func(ctx context.Context) (err error) {
		in, err = r.Engine.ContainerInspectFull(ctx, ref)
		return err
	})
	return in, err
}

// stop stops a server's container and looks that it is stopped. One that is not there is stopped.
func (r *run) stop(ctx context.Context, id string) error {
	return r.tries(ctx, func(ctx context.Context) error {
		err := r.stopServer(ctx, id, max(leastStopTimeout, r.plan.Server.StopTimeoutSeconds))
		if dockerx.IsNotFound(err) {
			return nil
		}
		return err
	})
}

// note writes down a step of the way back. One that cannot be written is logged and the way goes on: the removal of the
// new container may be what leaves room for it, and after the data is back the server matters more than the journal.
// The error is the end of ctx.
func (r *run) note(ctx context.Context, s selfupdatewire.Step, set func(*selfupdatewire.Journal)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := r.record(func(j *selfupdatewire.Journal) {
		j.Step = s
		if set != nil {
			set(j)
		}
	})
	if err != nil {
		r.Log.Warn("cannot write the step into the journal", "step", s, "error", err)
	}
	r.Log.Info("update step", "step", s)
	return nil
}

// dataDir is the data directory, as the helper sees it: the exchange folder lies in it.
func (r *run) dataDir() string {
	return filepath.Dir(filepath.Dir(r.Folder.Path(selfupdatewire.PlanFile)))
}

// holdRoom writes the reserve. An update goes on without it.
func (r *run) holdRoom() {
	if err := r.Folder.WriteReserve(reserveBytes); err != nil {
		r.Log.Warn("cannot hold room on the disk for a way back", "error", err)
	}
}

// dropReserve removes the reserve, when the folder is still this update's.
func (r *run) dropReserve() {
	plan, there, err := r.Folder.ReadPlan()
	if err != nil || !there || plan.UpdateID != r.plan.UpdateID {
		return
	}
	if err := r.Folder.RemoveReserve(); err != nil {
		r.Log.Warn("cannot remove the reserve", "error", err)
	}
}
