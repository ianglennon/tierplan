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

// tasks are the service's tasks of this update, the newest first: those of the new image that swarm made since its last
// task of another one. An earlier attempt at this version may have left tasks behind.
func (r *run) tasks(ctx context.Context) ([]dockerx.TaskRow, error) {
	rows, err := r.serviceTasks(ctx)
	if err != nil {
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
