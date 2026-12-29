// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The way back of a server that is a task of a service (D-04, D-50). It is the helper's own: swarm is asked for no
// rollback. The log of the new server and swarm's word on its task are kept, the service is brought to no replica, and
// only while three things hold is the data touched: no container of the service runs or restarts on this node, swarm
// lists no task of it here that is not at its end, and the helper holds the data directory's lock. Then the old image
// gets one replica and the old server is watched. The plan's old container has no part in it: swarm has removed it.
//
// Somebody else may change the service at any moment. Before the files are moved that ends the way back with the
// snapshot named; after it the data is back and the service is theirs (D-07). A helper that was stopped between two
// moves finds a database that is neither the old one nor the new one, and finishes the move also where the service is
// somebody else's by now, on the same three things. While the service cannot be read or written nothing is moved, since
// swarm starts a task again once it can (D-50).

const (
	// swarmServiceLabel is the label swarm gives the containers of a service's tasks, with the service's ID.
	swarmServiceLabel = "com.docker.swarm.service.id"
	// goneLimit is how long, on top of the service's stop grace period, its server may take to be gone.
	goneLimit = time.Minute
	// swarmStopGrace is the stop grace period of a service that names none.
	swarmStopGrace = 10 * time.Second
	// taskErrorFile keeps swarm's word on the failed task for a helper that is started again, after the task is gone.
	// It is this version's own file and no part of the frozen format.
	taskErrorFile = "service-task-error"
)

// serviceBack puts the old server of a service back after the failure f. Every step of it looks first, so that it can
// be run again from any point before the data is back.
func (r *run) serviceBack(ctx context.Context, f failure) error {
	if passes(ctx, f.cause) {
		return f.cause
	}
	r.Log.Error("the update failed; putting the old server back", "step", f.step, "reason", f.reason, "error", f.cause)
	r.dropReserve()

	// The scale to 0 takes the task and its container away, so what they say is kept first (D-52). A helper that was
	// taken up after that has it already.
	if at := r.standsAt(); at == selfupdatewire.StepNewRemoved || at == selfupdatewire.StepDBRestored {
		r.readTaskError()
	} else if err := r.keepFailed(ctx, &f); err != nil {
		return err
	}

	if err := r.note(ctx, selfupdatewire.StepNewRemoved, nil); err != nil {
		return err
	}
	if err := r.writeBack(ctx, atEmptied, r.scaleAway()); err != nil {
		switch {
		case refusedForGood(err) && r.restoreState() != backup.MarkerRollingBack:
			return r.serviceStays(ctx, f, err)
		case !errors.Is(err, errForeign) || r.restoreState() != backup.MarkerRollingBack:
			return r.dataStays(ctx, f, err)
		case r.allMoved():
			// Nothing is left to move: the database is the snapshot, whoever runs on it now.
			_ = r.mark(backup.MarkerRolledBack)
			return r.dataStays(ctx, f, err)
		}
		r.Log.Warn("the service was changed by someone else while the data was half put back; the move is finished, "+
			"once no server can run on it", "error", err)
	}
	if err := r.awaitIdle(ctx); err != nil {
		return r.dataStays(ctx, f, err)
	}
	release, res, written, err := r.putFilesBack(ctx, f, r.awaitIdle)
	if err != nil {
		return r.dataStays(ctx, f, err)
	}
	// Released again below, before the old server starts; release may be called twice.
	defer func() { _ = release() }()
	r.dataBack(release)
	return r.serviceBringBack(ctx, f, res, written)
}

// serviceStays ends a way back whose first write swarm refuses for good: the service stays with the new version, and no
// file of the data is touched.
func (r *run) serviceStays(ctx context.Context, f failure, cause error) error {
	r.Log.Error("swarm refuses to change the service, so it stays with the new version, and the data from before the "+
		"update is not put back. The snapshot is in backups/ of the data directory",
		"folder", selfupdatewire.BackupsDir+"/", "guide", guide)
	return r.fail(ctx, selfupdatewire.StepNewRemoved, selfupdatewire.ReasonCreateFailed, f.exitCode, false,
		errors.Join(cause, f.error()))
}

// allMoved says that no file is left to move: the snapshot is gone and there is a database, which is how PutBack reads
// it too.
func (r *run) allMoved() bool {
	_, snap := os.Stat(filepath.Join(r.dataDir(), selfupdatewire.BackupsDir, filepath.Base(r.plan.Snapshot)))
	_, live := os.Stat(filepath.Join(r.dataDir(), store.DatabaseFile))
	return r.plan.Snapshot != "" && errors.Is(snap, fs.ErrNotExist) && live == nil
}

// dataStays ends a way back that cannot go on before the old image is written.
func (r *run) dataStays(ctx context.Context, f failure, cause error) error {
	switch {
	case passes(ctx, cause):
		return cause
	case !errors.Is(cause, errForeign):
		return r.restoreFailed(ctx, f, cause)
	case r.restoreState() == backup.MarkerRolledBack:
		// An earlier run moved the files and was cut off before it could say so.
		res := r.rolledBackResult(f)
		return r.leftToUser(ctx, res, f.reason, false, cause)
	}
	return r.fail(ctx, r.standsAt(), selfupdatewire.ReasonStateChanged, f.exitCode, false, cause)
}

// rolledBackResult is the result of a way back whose data is back.
func (r *run) rolledBackResult(f failure) selfupdatewire.Result {
	res := r.result(selfupdatewire.OutcomeRolledBack, f.step, f.reason)
	res.ExitCode, res.DataRestored, res.TaskError = f.exitCode, true, r.taskError
	return res
}

// keepFailed keeps swarm's word on the failed task and the log of its container, as far as there are any. The error is
// one that passes.
func (r *run) keepFailed(ctx context.Context, f *failure) error {
	rows, err := r.failedTasks(ctx)
	switch {
	case passes(ctx, err):
		return err
	case err != nil:
		r.Log.Warn("cannot read the tasks of the version that failed", "error", err)
	}
	if err := r.keepTaskErrorFile(ctx); err != nil {
		return err
	}

	// The container that was watched, or else, as when no task got that far, that of the newest task that has one.
	var in container.InspectResponse
	there := false
	refs := []string{r.journal.NewContainerID}
	for _, t := range rows {
		refs = append(refs, t.ContainerID)
	}
	for _, ref := range refs {
		if ref == "" || there {
			continue
		}
		found, err := r.read(ctx, ref)
		switch {
		case passes(ctx, err):
			return err
		case dockerx.IsNotFound(err):
		case err != nil:
			r.Log.Warn("cannot look at the container of the version that failed", "container", ref, "error", err)
		default:
			in, there = found, true
		}
	}
	if s := in.State; there && f.exitCode == nil && s != nil && s.Status != container.StateCreated && (!s.Running || s.Restarting) {
		f.exitCode = &s.ExitCode
	}
	if err := r.note(ctx, selfupdatewire.StepLogsSaved, func(j *selfupdatewire.Journal) {
		j.Reason, j.ExitCode = f.reason, f.exitCode
	}); err != nil {
		return err
	}
	if !there {
		return nil
	}
	return r.saveFailedLog(ctx, in.ID, in)
}

// failedTasks reads the tasks of the update, waiting out a swarm that does not answer: what they say is gone once the
// service has no replica.
func (r *run) failedTasks(ctx context.Context) ([]dockerx.TaskRow, error) {
	var gone time.Time
	for {
		began := r.now()
		rows, err := r.tasks(ctx)
		if err == nil || passes(ctx, err) {
			return rows, err
		}
		if away, lost := r.waitOut(ctx, &gone, began, err); lost != nil {
			return nil, lost
		} else if !away {
			return nil, err
		}
		if err := r.pause(ctx); err != nil {
			return nil, err
		}
	}
}

// keepTaskErrorFile writes swarm's word on the task into the folder. One that cannot be written is logged and nothing
// more. The error is one that passes.
func (r *run) keepTaskErrorFile(ctx context.Context) error {
	if r.taskError == "" {
		r.readTaskError()
		return nil
	}
	// Nothing is written into a folder that is no longer this update's.
	if err := r.look(ctx); err != nil {
		return err
	}
	if err := r.Folder.WriteOwn(taskErrorFile, []byte(r.taskError)); err != nil {
		r.Log.Warn("cannot keep what swarm said of the task that failed", "error", err)
	}
	return nil
}

// readTaskError reads what an earlier run kept of swarm's word.
func (r *run) readTaskError() {
	if r.taskError != "" {
		return
	}
	raw, _, err := r.Folder.ReadOwn(taskErrorFile, maxTaskError)
	if err != nil {
		r.Log.Warn("cannot read what swarm said of the task that failed", "error", err)
		return
	}
	r.taskError = strings.ToValidUTF8(string(raw), "")
}

// onlyAt is patch, made only of a spec that stands at from. At another place of the update it was not this run that
// brought the service there, and it is left alone.
func (r *run) onlyAt(from places, patch func(json.RawMessage) (json.RawMessage, error)) patchOf {
	return func(now serviceNow) (json.RawMessage, error) {
		if !r.placeOf(now.spec).is(from) {
			return nil, fmt.Errorf("%w: it is not where the update left it", errForeign)
		}
		return patch(now.spec)
	}
}

// scaleAway is the write that takes the new server's replica away. The one before it was the switch: a spec that had no
// replica right before has been given one again by someone else, and is not scaled away a second time.
func (r *run) scaleAway() patchOf {
	zero := r.onlyAt(atSwitched, svcspec.Zero)
	return func(now serviceNow) (json.RawMessage, error) {
		if now.previous == r.plan.To.Image && now.previousReplicas == 0 {
			return nil, fmt.Errorf("%w: it was given a replica again", errForeign)
		}
		return zero(now)
	}
}

// serviceTasks are all tasks of the service, the newest first.
func (r *run) serviceTasks(ctx context.Context) (rows []dockerx.TaskRow, err error) {
	err = r.once(ctx, func(ctx context.Context) (err error) {
		rows, err = r.Engine.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{r.plan.Server.Service.ID}})
		// A removed service has no task, and swarm refuses the list that names it (A-WR-02). The read of the service is
		// what says that it is gone.
		if dockerx.IsNotFound(err) {
			rows, err = nil, nil
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("read the tasks of the service: %w", err)
	}
	return rows, nil
}

// atItsEnd are the states of a task that swarm has no more to do with.
var atItsEnd = []string{"complete", "shutdown", "failed", "rejected", "orphaned", "remove"}

// busy says why a server of the service could still start or run on this node, and why is nil when none can (D-50). It
// reads the service, the node's containers of it and swarm's tasks of it. What cannot be read is err, never "none". A
// replica that somebody has given the service ends the way back, unless the files are half moved: then what runs, and
// the lock, decide alone.
func (r *run) busy(ctx context.Context) (why, err error) {
	svc := r.plan.Server.Service
	half := r.restoreState() == backup.MarkerRollingBack
	switch _, at, err := r.own(ctx); {
	case half && (err == nil || errors.Is(err, errForeign)):
	case err != nil:
		return nil, err
	case !at.is(atEmptied):
		return nil, fmt.Errorf("%w: it has a replica again", errForeign)
	}

	var containers []dockerx.ContainerRow
	if err := r.once(ctx, func(ctx context.Context) (err error) {
		containers, err = r.Engine.ContainersWithLabel(ctx, swarmServiceLabel, svc.ID)
		return err
	}); err != nil {
		return nil, fmt.Errorf("list the containers of the service: %w", err)
	}
	for _, c := range containers {
		// Every other state has a process, or is one this helper does not know.
		if !slices.Contains([]string{"created", "exited", "dead", "removing"}, c.State) {
			return fmt.Errorf("the container %s of the service is %s", c.Name, c.State), nil
		}
	}

	tasks, err := r.serviceTasks(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		// One that has no node yet and that swarm still wants could be given this one.
		here := t.NodeID == svc.NodeID || t.NodeID == "" && t.DesiredState == "running"
		if here && !slices.Contains(atItsEnd, t.State) {
			return fmt.Errorf("the task %s of the service is %s", t.ID, t.State), nil
		}
	}
	return nil, nil
}

// awaitIdle waits until no server of the service can start or run on this node, for the service's stop grace period and
// goneLimit. The time in which nothing can be told does not count, and after answerLimit of it the run ends undecided:
// errEngineAway. It is the condition that the data is put back on.
func (r *run) awaitIdle(ctx context.Context) error {
	limit := swarmStopGrace
	if c := r.serviceSpec.TaskTemplate.ContainerSpec; c != nil && c.StopGracePeriod != nil {
		limit = *c.StopGracePeriod
	}
	limit += goneLimit
	var waited time.Duration
	var gone time.Time
	for {
		began := r.now()
		why, err := r.busy(ctx)
		switch {
		case passes(ctx, err) || errors.Is(err, errForeign):
			return err
		case err == nil && why == nil:
			return nil
		}
		away := false
		if err != nil {
			var lost error
			if away, lost = r.waitOut(ctx, &gone, began, err); lost != nil {
				return lost
			}
		} else {
			gone = time.Time{}
		}
		if !away {
			if waited >= limit {
				// What cannot be read for a reason that may pass says nothing of the server, and ends nothing (A-WR-01).
				if err != nil && !refusedForGood(err) {
					return fmt.Errorf("%w: %w", errTryLater, err)
				}
				return fmt.Errorf("a server of the service may still run after %s: %w", limit, cmp.Or(why, err))
			}
			waited += r.Timing.Poll
		}
		if r.sinceBeat() >= r.Timing.BeatEvery {
			r.beat()
		}
		if err := r.pause(ctx); err != nil {
			return err
		}
	}
}

// serviceBringBack starts the old image with one replica and watches the old server. res is the result rolled_back, and
// written says that it is in the folder. The update settings stay those of the switch until the old server has been
// watched, so that swarm does nothing on its own meanwhile.
func (r *run) serviceBringBack(ctx context.Context, f failure, res selfupdatewire.Result, written bool) error {
	svc := r.plan.Server.Service
	if err := r.note(ctx, selfupdatewire.StepOldStarted, nil); err != nil {
		return err
	}
	// Never a bare tag, which could name another image by now (D-10).
	image, started := svcspec.RollbackImage(svc.Image, r.plan.From.ImageID)
	if started == nil {
		back := r.onlyAt(atEmptied, func(spec json.RawMessage) (json.RawMessage, error) {
			// What a server wrote before this start says nothing of this one.
			if err := os.Remove(r.Folder.Path(selfupdatewire.ReadyFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				r.Log.Warn("cannot remove what an earlier server wrote", "error", err)
			}
			return svcspec.Back(spec, image)
		})
		started = r.writeBack(ctx, atBack|atRestored, func(now serviceNow) (json.RawMessage, error) {
			// No replica, and right before that the old image with one: somebody has scaled the old server away again.
			if now.previous == image && now.previousReplicas == 1 {
				return nil, fmt.Errorf("%w: the old server was taken from it again", errForeign)
			}
			return back(now)
		})
	}
	switch {
	case passes(ctx, started):
		return started
	case errors.Is(started, errForeign):
		return r.leftToUser(ctx, res, f.reason, written, started)
	}

	good := false
	if err := r.note(ctx, selfupdatewire.StepOldWatched, nil); err != nil {
		return err
	}
	if started != nil {
		r.Log.Error("cannot start the old server: the service is left without a replica; set it by hand",
			"command", "docker service update --replicas 1 --image "+image+" "+svc.Name, "error", started)
	} else {
		var err error
		if good, err = r.watchOld(ctx, r.oldTask(image)); err != nil {
			return err
		}
	}

	// A result that could not be written before may be written now.
	if !written {
		if err := r.writeRolledBack(ctx, res, f.reason); err != nil {
			return fmt.Errorf("write the result of the rolled back update: %w", err)
		}
	}
	// Somebody may have changed the service while the old server was watched.
	if started == nil {
		switch _, at, err := r.own(ctx); {
		case passes(ctx, err):
			return err
		case errors.Is(err, errForeign):
			return r.leftToUser(ctx, res, f.reason, true, err)
		case err != nil:
			r.Log.Warn("cannot look at the service once more", "error", err)
		case !at.is(atBack | atRestored):
			return r.leftToUser(ctx, res, f.reason, true, errForeign)
		}
	}
	// The owner's update settings, now that the old server has been watched, however it did (D-08). They go before a
	// second result, so that a helper that is stopped between the two writes them all the same.
	var settled error
	if started == nil {
		settled = r.settingsBack(ctx, false)
	} else {
		settled = r.settingsLeft(ctx, started)
	}
	if settled != nil {
		return settled
	}

	switch {
	case started != nil:
		// It was never started, so nothing is said of its health: the service could not be changed.
		if err := r.secondResult(ctx, selfupdatewire.ReasonCreateFailed); err != nil {
			return err
		}
	case !good:
		r.Log.Error("the old server does not answer either; it is left as it is and nothing more is tried. "+
			"The data from before the update is the live database", "version", r.plan.From.Version, "guide", guide)
		if err := r.secondResult(ctx, selfupdatewire.ReasonOldUnhealthy); err != nil {
			return err
		}
	default:
		r.Log.Info("the update was rolled back: TierPlan "+r.plan.From.Version+" runs again, and the data is as it was before the update",
			"version", r.plan.From.Version)
	}
	return errors.Join(f.error(), r.removeSelf(ctx))
}

// leftToUser ends a way back whose data is put back, where somebody else has changed the service: it is theirs from
// here on (D-07).
func (r *run) leftToUser(ctx context.Context, res selfupdatewire.Result, reason selfupdatewire.Reason, written bool, cause error) error {
	if passes(ctx, cause) {
		return cause
	}
	r.Log.Error("the data from before the update is put back and is the live database. The service was changed by "+
		"someone else meanwhile, and is left as they made it", "error", cause, "guide", guide)
	if !written {
		if err := r.writeRolledBack(ctx, res, reason); err != nil {
			return fmt.Errorf("write the result of the rolled back update: %w", err)
		}
	}
	// The update settings are not written into a spec of somebody else's. The second result keeps the flag, which is set
	// first so that a helper that is stopped between the two has said it.
	if err := r.setFlag(ctx); err != nil {
		return err
	}
	if err := r.secondResult(ctx, selfupdatewire.ReasonStateChanged); err != nil {
		return err
	}
	return errors.Join(fmt.Errorf("the update was rolled back: %w", cause), r.removeSelf(ctx))
}

// oldTask is the container of the newest task of this node that runs the old image and that swarm wants running, empty
// while there is none.
func (r *run) oldTask(image string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		// The old server runs by now; only the judgement of it waits for a record that cannot be read.
		if err := r.needRecord(ctx); err != nil {
			return "", err
		}
		rows, err := r.serviceTasks(ctx)
		if err != nil {
			return "", err
		}
		if rows, err = r.madeByUpdate(ctx, rows); err != nil {
			return "", err
		}
		for _, t := range rows {
			if t.NodeID == r.plan.Server.Service.NodeID && t.Image == image && t.DesiredState == "running" && t.ContainerID != "" {
				return t.ContainerID, nil
			}
		}
		return "", nil
	}
}
