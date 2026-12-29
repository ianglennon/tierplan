// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/redact"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The new server of a service is not a container the helper made: it is a task that swarm makes, and may make again,
// put elsewhere or never start. Which one it is, and whether the tasks alone say that it failed, is read from the task
// list; whether it is good is decided by the watch over its container, as for any new server (D-16 to D-18). Swarm's own
// opinion of the update, the service's UpdateStatus, is written into the log and decides nothing (D-20).

// maxTaskError is how much of swarm's error about a task the result keeps, in bytes.
const maxTaskError = 1024

// tasksBeforeFile says what the service had before the helper's first write of it, at most maxTasksBefore bytes. It is a
// file of the helper's own, no part of the frozen format.
const (
	tasksBeforeFile = "service-tasks-before"
	maxTasksBefore  = 1 << 20
)

// tasksBefore is the content of tasksBeforeFile: the tasks of the service, and the version it was at.
type tasksBefore struct {
	UpdateID string   `json:"updateId"`
	Version  uint64   `json:"version"`
	Tasks    []string `json:"tasks"`

	// ids are Tasks, to look one up.
	ids map[string]bool
}

// errUnrecorded is that the tasks of the service could not be written down, without which nothing is switched.
var errUnrecorded = errors.New("cannot write down the tasks the service has before the update")

// errRecordUnread is that what was written down is there and cannot be read. It is never taken for nothing written down
// (A2-IN-01).
var errRecordUnread = errors.New("cannot read which tasks the service had before the update")

// serviceNow is a service as one read of the engine shows it.
type serviceNow struct {
	version uint64
	spec    json.RawMessage
	// previous is the image of the spec before the last write, which a rollback by hand would start, and
	// previousReplicas its replica count.
	previous         string
	previousReplicas uint64
}

// readService reads the plan's service, asking with ask. ErrServiceNotFound is that there is none. It keeps what of the
// spec must not be written anywhere, and logs what swarm thinks of its update whenever that changes.
func (r *run) readService(ctx context.Context, ask func(context.Context, func(context.Context) error) error) (serviceNow, error) {
	var now serviceNow
	var raw []byte
	var gone error
	err := ask(ctx, func(ctx context.Context) (err error) {
		_, raw, err = r.Engine.ServiceInspect(ctx, r.plan.Server.Service.ID)
		// That there is no such service is an answer.
		if errors.Is(err, dockerx.ErrServiceNotFound) {
			gone, err = err, nil
		}
		return err
	})
	if err = errors.Join(err, gone); err != nil {
		return now, fmt.Errorf("read the service: %w", err)
	}
	var doc struct {
		Version      struct{ Index uint64 }
		Spec         json.RawMessage
		UpdateStatus *struct{ State string }
		PreviousSpec *struct {
			TaskTemplate struct{ ContainerSpec struct{ Image string } }
			Mode         struct {
				Replicated *struct{ Replicas *uint64 }
			}
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return now, fmt.Errorf("read the service: %w", err)
	}
	// Read as the typed spec for its values alone: nothing is written from it.
	var spec swarm.ServiceSpec
	if err := json.Unmarshal(doc.Spec, &spec); err == nil {
		r.serviceSpec = spec
	}
	if u := doc.UpdateStatus; u != nil && u.State != r.swarmUpdate {
		r.swarmUpdate = u.State
		r.Log.Info("swarm's state of the service's update, which decides nothing", "swarm_update", u.State)
	}
	now = serviceNow{version: doc.Version.Index, spec: doc.Spec}
	if p := doc.PreviousSpec; p != nil {
		now.previous, now.previousReplicas = p.TaskTemplate.ContainerSpec.Image, 1
		if m := p.Mode.Replicated; m != nil && m.Replicas != nil {
			now.previousReplicas = *m.Replicas
		}
	}
	return now, nil
}

// once asks the engine one time, with the helper's sign repeated.
func (r *run) once(ctx context.Context, read func(context.Context) error) error {
	return r.wait(ctx, callTimeout, read)
}

// recorded is what was written down before the helper's first write of the service in this update, and nil when nothing
// is. It is read once in a run. One that is there and cannot be read is tried changeTries times in all, after a pause
// that grows, and is then errRecordUnread; the other error is the end of ctx.
func (r *run) recorded(ctx context.Context) (*tasksBefore, error) {
	for tries, pause := 1, r.Timing.Poll; !r.beforeRead; tries, pause = tries+1, 2*pause {
		kept, err := r.readRecord()
		switch {
		case err == nil:
			r.before, r.beforeRead = kept, true
			continue
		case tries >= changeTries:
			return nil, fmt.Errorf("%w: %w", errRecordUnread, err)
		}
		r.Log.Warn("cannot read which tasks the service had before the update; trying again", "error", err)
		if r.sinceBeat() >= r.Timing.BeatEvery {
			r.sign()
		}
		if err := r.sleep(ctx, pause); err != nil {
			return nil, err
		}
	}
	return r.before, nil
}

// needRecord is recorded for a part of the run that cannot go on without knowing: errTryLater, so that the run ends
// with no result and the helper that is started again reads again.
func (r *run) needRecord(ctx context.Context) error {
	_, err := r.recorded(ctx)
	if errors.Is(err, errRecordUnread) {
		return fmt.Errorf("%w: %w", errTryLater, err)
	}
	return err
}

// readRecord is one read of the record, nil when there is none of this update.
func (r *run) readRecord() (*tasksBefore, error) {
	raw, there, err := r.Folder.ReadOwn(tasksBeforeFile, maxTasksBefore)
	var kept tasksBefore
	if err == nil && there {
		err = json.Unmarshal(raw, &kept)
	}
	switch {
	case err != nil:
		return nil, err
	case !there || kept.UpdateID != r.plan.UpdateID:
		return nil, nil
	}
	kept.index()
	return &kept, nil
}

func (k *tasksBefore) index() {
	k.ids = make(map[string]bool, len(k.Tasks))
	for _, id := range k.Tasks {
		k.ids[id] = true
	}
}

// recordTasks writes down the tasks the service has, at version, right before the helper's first write of it, so that a
// task that an earlier deploy of the same image left behind is never taken for the new server's, nor one of the old
// image for the server the way back starts. It is written once for an update: a helper that is taken up again keeps
// what is there, since its own write may have made tasks since. No clock is compared: a task is told by its ID.
func (r *run) recordTasks(ctx context.Context, version uint64) error {
	switch kept, err := r.recorded(ctx); {
	case err != nil:
		return fmt.Errorf("%w: %w", errUnrecorded, err)
	case kept != nil:
		return nil
	}
	var rows []dockerx.TaskRow
	err := r.asked(ctx, func(ctx context.Context) (err error) {
		rows, err = r.Engine.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{r.plan.Server.Service.ID}})
		return err
	})
	if err != nil {
		return fmt.Errorf("%w: read the tasks of the service: %w", errUnrecorded, err)
	}
	kept := &tasksBefore{UpdateID: r.plan.UpdateID, Version: version, Tasks: make([]string, 0, len(rows))}
	for _, t := range rows {
		kept.Tasks = append(kept.Tasks, t.ID)
	}
	raw, err := json.Marshal(kept)
	if err == nil && len(raw) > maxTasksBefore {
		err = fmt.Errorf("swarm lists %d tasks, too many to keep", len(rows))
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errUnrecorded, err)
	}
	// Nothing is written into the folder of an update that is not the helper's any more.
	if err := r.look(ctx); err != nil {
		return err
	}
	if err := r.Folder.WriteOwn(tasksBeforeFile, raw); err != nil {
		return fmt.Errorf("%w: %w", errUnrecorded, err)
	}
	kept.index()
	r.before = kept
	r.point("tasks recorded")
	return nil
}

// takenBack says that the service, as it was read now and as it was before the update, has had the new image written and
// taken from it again. Without a record the helper has written nothing: a write follows the record. A service at the
// version of the record has had no write since, so what swarm keeps of the spec before is from an earlier deploy. The
// record has been read before the switch is thought of (updateService).
func (r *run) takenBack(now serviceNow) bool {
	kept := r.before
	return kept != nil && now.version != kept.Version && now.previous == r.plan.To.Image
}

// madeByUpdate are the rows of tasks that were not there before the update's first write. Where nothing is written down,
// which only a lost file does, all of them are. A record that cannot be read is an error, never "all of them".
func (r *run) madeByUpdate(ctx context.Context, rows []dockerx.TaskRow) ([]dockerx.TaskRow, error) {
	kept, err := r.recorded(ctx)
	if err != nil || kept == nil {
		return rows, err
	}
	return slices.DeleteFunc(rows, func(t dockerx.TaskRow) bool { return kept.ids[t.ID] }), nil
}

// tasks are the service's tasks of this update, the newest first: those of the new image that swarm made since the
// helper's first write and since its last task of another image.
func (r *run) tasks(ctx context.Context) ([]dockerx.TaskRow, error) {
	rows, err := r.serviceTasks(ctx)
	if err != nil {
		return nil, err
	}
	if rows, err = r.madeByUpdate(ctx, rows); err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(rows, func(t dockerx.TaskRow) bool { return t.Image != r.plan.To.Image }); i >= 0 {
		rows = rows[:i]
	}
	r.keepTaskError(rows)
	return rows, nil
}

// keepTaskError keeps what swarm last said of a task that it had something to say of, without what is secret.
func (r *run) keepTaskError(rows []dockerx.TaskRow) {
	for _, t := range rows {
		if t.Err == "" {
			continue
		}
		var env []string
		if c := r.serviceSpec.TaskTemplate.ContainerSpec; c != nil {
			env = c.Env
		}
		// Controls first: one written inside a value would hide it from the scrubber.
		text, _ := redact.MaskLogLine(redact.ScrubServiceText(redact.StripControls(t.Err), r.serviceSpec), redact.SecretEnvValues(env))
		if len(text) > maxTaskError {
			text = strings.ToValidUTF8(text[:maxTaskError], "")
		}
		r.taskError = text
		return
	}
}

// unsaid is err with the values of the service's spec blotted out of its text, and still of the same kind: the engine
// quotes parts of a spec in some of its refusals (D-06).
func (r *run) unsaid(err error) error {
	return &scrubbed{text: redact.ScrubServiceText(err.Error(), r.serviceSpec), err: err}
}

type scrubbed struct {
	text string
	err  error
}

func (s *scrubbed) Error() string { return s.text }
func (s *scrubbed) Unwrap() error { return s.err }

// elsewhere is the verdict on a task that swarm put on another node, where the data is not (D-18).
func (r *run) elsewhere(rows []dockerx.TaskRow) *Verdict {
	node := r.plan.Server.Service.NodeID
	if slices.ContainsFunc(rows, func(t dockerx.TaskRow) bool { return t.NodeID != "" && t.NodeID != node }) {
		return &Verdict{Reason: selfupdatewire.ReasonConfigDiffers, Cause: errors.New("swarm put the new task on another node")}
	}
	return nil
}

// newTask waits until the service has a task on this node that runs the new image and whose container was started, and
// returns that container; or a Verdict, when the tasks say that there will be no new server. It waits as long as the new
// server may take to be ready. While the engine or the swarm does not answer nothing is decided, and that time is added
// to the limit; after answerLimit of it the run ends undecided: errEngineAway.
func (r *run) newTask(ctx context.Context) (string, *Verdict, error) {
	start := r.now()
	deadline, seen, away := start.Add(time.Duration(r.plan.ReadyLimitSeconds)*time.Second), start, false
	for {
		if ended, err := r.Folder.EndedByOther(r.plan.UpdateID); err == nil && ended {
			return "", nil, errEnded
		}
		id, verdict, err := r.lookForTask(ctx)
		now := r.now()
		switch {
		case ctx.Err() != nil:
			return "", nil, ctx.Err()
		case errors.Is(err, errEnded), errors.Is(err, errForeign):
			return "", nil, err
		case err != nil:
			if !away {
				away = true
				r.Log.Warn("the swarm does not answer; nothing is decided until it does", "error", err)
			}
			if now.Sub(seen) >= answerLimit {
				return "", nil, engineAway(err)
			}
		default:
			if away {
				away, deadline = false, deadline.Add(now.Sub(seen))
			}
			seen = now
			if id != "" || verdict != nil {
				return id, verdict, nil
			}
			if !now.Before(deadline) {
				return "", &Verdict{Reason: selfupdatewire.ReasonStartFailed,
					Cause: errors.New("swarm started no task with the new image on this node in time")}, nil
			}
		}
		if r.sinceBeat() >= r.Timing.BeatEvery {
			r.beat()
		}
		if err := r.pause(ctx); err != nil {
			return "", nil, err
		}
	}
}

// lookForTask is one look for the new server's container. All results empty is that there is none yet.
func (r *run) lookForTask(ctx context.Context) (string, *Verdict, error) {
	rows, err := r.tasks(ctx)
	if err != nil {
		return "", nil, err
	}
	// A deploy between the write and the task ends the wait (D-07).
	at, err := r.recognise(r.readService(ctx, r.once))
	switch {
	case err != nil:
		return "", nil, err
	case !at.is(atSwitched):
		return "", nil, errForeign
	}
	if v := r.elsewhere(rows); v != nil {
		return "", v, nil
	}
	// The containers of the tasks, the oldest first.
	var made []dockerx.TaskRow
	for _, t := range slices.Backward(rows) {
		if t.State == "rejected" {
			return "", &Verdict{Reason: selfupdatewire.ReasonStartFailed, Cause: errors.New("swarm rejected the new task")}, nil
		}
		if t.ContainerID != "" {
			made = append(made, t)
		}
	}
	// The one that the journal names is the one that is watched, also when swarm has made others since.
	watched := r.journal.NewContainerID
	named := func(t dockerx.TaskRow) bool { return t.ContainerID == watched }
	// only says that the host has started again, the journal names no container, and there is just one: it may be the
	// task the host took down, which the helper had not seen yet.
	only := false
	switch {
	case r.heldBoot != "":
		// The host has started again: only a task made since then starts the watch again (D-48).
		made = slices.DeleteFunc(made, named)
		only = watched == "" && len(made) == 1
		made = made[max(len(made)-1, 0):]
	case watched != "":
		if i := slices.IndexFunc(made, named); i >= 0 {
			made = made[i:]
		} else {
			made = append([]dockerx.TaskRow{{ContainerID: watched}}, made...)
		}
	}
	for i, t := range made {
		var in container.InspectResponse
		err := r.once(ctx, func(ctx context.Context) (err error) {
			in, err = r.Engine.ContainerInspectFull(ctx, t.ContainerID)
			return err
		})
		switch {
		case dockerx.IsNotFound(err):
			if i == len(made)-1 {
				return "", nil, nil
			}
			// Gone, and swarm has made another since: the watch sees a restart.
			return t.ContainerID, nil, nil
		case err != nil:
			return "", nil, fmt.Errorf("read the new task's container: %w", err)
		case in.State == nil || in.State.Status == container.StateCreated:
			// A task has a container before the engine has started it, which is no fault of the new server.
			switch {
			case t.State == "failed":
				return "", &Verdict{Reason: selfupdatewire.ReasonStartFailed, Cause: errors.New("the new task's container did not start")}, nil
			case t.DesiredState == "shutdown" || t.DesiredState == "remove":
				continue
			}
			return "", nil, nil
		case only && !running(in):
			// Swarm still has to make a task of this boot (D-48). Once it has, there are two, and one that does not run is
			// then a new server that failed.
			continue
		case !r.onItsData(in):
			return "", &Verdict{Reason: selfupdatewire.ReasonConfigDiffers, Cause: errors.New("the new task has another data directory")}, nil
		}
		return t.ContainerID, nil, nil
	}
	return "", nil, nil
}

// onItsData says whether the container has the plan's data directory from the same volume or folder (D-18).
func (r *run) onItsData(in container.InspectResponse) bool {
	m, ok := selfupdate.DocumentDataMount(in, r.plan.Server.DataDir)
	return ok && cmp.Or(m.Name, m.Source) == r.plan.Server.Service.DataSource
}

// sightTask is what the tasks say at one look of the watch over the container watched: whether swarm has made another
// task since, and a Verdict of their own.
func (r *run) sightTask(ctx context.Context, watched string) (newer bool, v *Verdict, err error) {
	rows, err := r.tasks(ctx)
	if err != nil {
		return false, nil, err
	}
	if v := r.elsewhere(rows); v != nil {
		return false, v, nil
	}
	for _, t := range rows {
		if t.ContainerID == watched {
			break
		}
		newer = newer || t.ContainerID != ""
	}
	return newer, nil, nil
}
