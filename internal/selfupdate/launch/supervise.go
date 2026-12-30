// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package launch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

const (
	// SuperviseEvery is how often a server looks after the helper it waits for. The caller owns the loop.
	SuperviseEvery = 10 * time.Second
	// BeatLimit is how long a helper that runs may give no sign before it is restarted (D-22).
	BeatLimit = 60 * time.Second
	// LostAfter is how long a helper may give no sign and not be started again before the update is ended without a
	// rollback (D-74).
	LostAfter = 10 * time.Minute
)

// guide is where a person reads what to do with what a lost helper left behind.
const guide = `docs/upgrade.md, "If a one-click update does not finish"`

// unseen is the state of a container that the engine was asked about and did not answer for.
const unseen = "nobody looked: the engine did not answer"

// Supervisor looks after the helper of one update, for a server that waits for it: Check looks once, Lost says that it
// cannot be brought back, and EndLost then ends the update. Check and EndLost belong to one loop; Lost may be asked from
// anywhere. Set the fields before the first use.
//
// Time is what the server has seen itself: each look counts the time since the look before it, and no more than a look
// can have taken. A clock that was set, or a host that slept, therefore makes no helper lost, and the helper's own
// clock is never compared with the server's (D-74).
type Supervisor struct {
	// Engine is the Docker engine of the server's own host.
	Engine *dockerx.Client
	// Folder is the exchange folder of the server's data directory.
	Folder *exchange.Folder
	Plan   selfupdatewire.Plan
	// Self is the inspect of the server that waits, which a missing helper is made from.
	Self container.InspectResponse
	// Clock is what the looks are counted by. Nil means the wall clock.
	Clock stackops.Clock
	// Log receives what the server does about the helper. Nil means slog.Default().
	Log *slog.Logger

	// unreadable is the wait beside a file that cannot be read. Only Check uses it.
	unreadable Unreadable

	// mu guards everything below.
	mu       sync.Mutex
	lastLook time.Time
	looked   bool
	ended    bool
	// beat is the helper's last sign, as the last look saw it.
	beat time.Time
	// silent is how long the server has looked without a sign, and quiet the same since the helper was last started.
	silent, quiet time.Duration
	// started says that a start has begun the time again since the last sign. A second one does not: a helper that can
	// be started and never gives a sign would else never be lost.
	started bool
	// stranger is the ID of the container of the helper's name that was last told of.
	stranger string
}

func (s *Supervisor) clock() stackops.Clock {
	if s.Clock == nil {
		return stackops.RealClock()
	}
	return s.Clock
}

func (s *Supervisor) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

func (s *Supervisor) helperName() string { return updatehelper.NamePrefix + s.Plan.UpdateID }

// Check looks once: a helper that stands is started, a missing one is made from the plan, and one that runs and has
// given no sign for BeatLimit is restarted. With a result in the folder there is nothing more to do. An error is what
// kept it from looking or from bringing the helper back; the caller logs it and looks again.
func (s *Supervisor) Check(ctx context.Context) error {
	gap := s.passTime()
	s.unreadable.Look(gap, s.Folder, s.log())
	res, there, err := s.Folder.ReadResult()
	if err == nil && there && res.UpdateID == s.Plan.UpdateID {
		s.end()
		return nil
	}
	s.seeBeat()
	if err != nil {
		return err
	}
	// A server that is taking the update back, or a plan that is gone: the helper has no part.
	if other, err := s.Folder.EndedByOther(s.Plan.UpdateID); err != nil || other {
		return err
	}
	return s.tend(ctx)
}

// Unreadable is how long a server that waits for the helper cannot read a file that the helper asks before each change.
// The helper waits beside such a file and gives its signs, so it is not lost, and neither of the two goes on (D-74).
type Unreadable struct {
	file   string
	lasted time.Duration
	told   bool
}

// Look counts gap, the time since the look before, and says once in the log which file it is when that has lasted for
// LostAfter. Nothing is done about the file: a person decides.
func (u *Unreadable) Look(gap time.Duration, f *exchange.Folder, log *slog.Logger) {
	name, err := "", error(nil)
	if _, _, err = f.ReadResult(); err != nil {
		name = selfupdatewire.ResultFile
	} else if _, _, err = f.ReadClaim(); err != nil {
		name = selfupdatewire.ClaimFile
	} else if _, _, err = f.ReadPlan(); err != nil {
		name = selfupdatewire.PlanFile
	}
	switch {
	case name == "" || name != u.file:
		*u = Unreadable{file: name}
		return
	case u.told:
		return
	}
	if u.lasted += gap; u.lasted >= LostAfter {
		u.told = true
		log.Error("a file of the update cannot be read, so the update does not go on and changes stay paused",
			"file", f.Path(name), "error", err, "guide", guide)
	}
}

// passTime counts the time since the look before this one, and returns it. A look can take as long as a call of the
// engine may.
func (s *Supervisor) passTime() time.Duration {
	now := s.clock().Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var counted time.Duration
	if !s.lastLook.IsZero() {
		gap := max(0, now.Sub(s.lastLook))
		counted = min(gap, SuperviseEvery+callTimeout)
		s.silent += counted
		s.quiet += min(gap, SuperviseEvery)
	}
	s.lastLook = now
	return counted
}

// journal is the journal of this update, the zero value when there is none. ok is false when it cannot be read.
func (s *Supervisor) journal() (j selfupdatewire.Journal, ok bool) {
	j, there, err := s.Folder.ReadJournal()
	if err != nil {
		s.log().Warn("cannot read where the update helper stands", "update", s.Plan.UpdateID, "error", err)
		return selfupdatewire.Journal{}, false
	}
	if !there || j.UpdateID != s.Plan.UpdateID {
		return selfupdatewire.Journal{}, true
	}
	return j, true
}

// seeBeat starts the time again when the helper has given a sign since the last look. The first look of a server starts
// it too: what came before it, the server did not see.
func (s *Supervisor) seeBeat() {
	j, ok := s.journal()
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !s.looked:
		s.looked, s.beat, s.silent, s.quiet = true, j.BeatAt, 0, 0
	case ok && !j.BeatAt.Equal(s.beat):
		s.beat, s.silent, s.quiet, s.started = j.BeatAt, 0, 0, false
	}
}

// tend brings the helper back when it needs it.
func (s *Supervisor) tend(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	there, err := s.Engine.ContainerInspectFull(cctx, s.helperName())
	switch {
	case dockerx.IsNotFound(err):
		// A helper removes itself after its result, which may have come since the look for one.
		if res, has, err := s.Folder.ReadResult(); err != nil || (has && res.UpdateID == s.Plan.UpdateID) {
			return err
		}
		s.log().Warn("there is no update helper; making one", "update", s.Plan.UpdateID)
		if _, err := Start(cctx, s.Engine, s.Plan, s.Self); err != nil {
			return err
		}
		s.startedAgain()
		return nil
	case err != nil:
		return fmt.Errorf("look for the update helper: %w", err)
	case !isHelper(there, s.Plan):
		s.tellStranger(there.ID)
		return nil
	}

	verb := dockerx.VerbStart
	if there.State != nil && there.State.Running {
		s.mu.Lock()
		quiet := s.quiet
		s.mu.Unlock()
		if quiet < BeatLimit {
			return nil
		}
		verb = dockerx.VerbRestart
	}
	s.log().Warn("bringing the update helper back", "update", s.Plan.UpdateID, "action", string(verb))
	if err := s.Engine.ContainerAction(cctx, there.ID, verb, dockerx.ActionOptions{}); err != nil {
		return fmt.Errorf("bring the update helper back: %w", err)
	}
	s.startedAgain()
	return nil
}

func (s *Supervisor) startedAgain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.quiet = 0
	if !s.started {
		s.started, s.silent = true, 0
	}
}

func (s *Supervisor) tellStranger(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stranger != id {
		s.stranger = id
		s.log().Warn("a container with the update helper's name is not this update's helper; it is left alone",
			"update", s.Plan.UpdateID, "container", s.helperName(), "id", id)
	}
}

func (s *Supervisor) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
}

// Lost says whether the helper has given no sign and could not be started again for LostAfter, so that the server is to
// end the update with EndLost.
func (s *Supervisor) Lost() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.looked && !s.ended && s.silent >= LostAfter
}

// EndLost ends an update whose helper is lost: nobody else can swap the containers or restore the snapshot, and
// refusing changes for good is worse (D-74). The result is failed, state_changed, with nothing said to be unchanged or
// restored. A result the helper wrote first stands. In both cases the result that stands is returned, and the caller
// tells it and accepts changes only after EndLost has returned: a helper that gave a sign at the same moment is waited
// for. The server's container gets its restart policy back. Nothing is stopped, removed or restored,
// and the log names what is left: of a container's update the containers, of a service's the service and its newest
// task.
func (s *Supervisor) EndLost(ctx context.Context) (selfupdatewire.Result, error) {
	var none selfupdatewire.Result
	j, _ := s.journal()
	step := j.Step
	if step == "" {
		step = selfupdatewire.StepClaim
	}
	if _, err := s.Folder.WriteFirstResult(selfupdatewire.Result{
		UpdateID: s.Plan.UpdateID, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyServer,
		Step: step, Reason: selfupdatewire.ReasonStateChanged, From: s.Plan.From, To: s.Plan.To,
		JobID: s.Plan.JobID, Actor: s.Plan.Actor, StartedAt: s.Plan.CreatedAt, FinishedAt: s.clock().Now().UTC(),
		Service: s.Plan.Server.Service != nil,
	}); err != nil {
		return none, fmt.Errorf("end the update without its helper: %w", err)
	}
	res, there, err := s.Folder.ReadResult()
	switch {
	case err != nil:
		return none, fmt.Errorf("end the update without its helper: %w", err)
	case !there || res.UpdateID != s.Plan.UpdateID:
		return none, errors.New("end the update without its helper: the result in the folder is of another update")
	}

	byServer := res.By == selfupdatewire.PartyServer
	if byServer {
		if err := s.awaitQuiet(ctx); err != nil {
			return none, fmt.Errorf("wait for the update helper: %w", err)
		}
	}
	if res.Outcome != selfupdatewire.OutcomeUpdated {
		s.GivePolicyBack(ctx)
	}
	if byServer {
		// The helper may have gone on while it was waited for.
		if now, ok := s.journal(); ok && now.Step != "" {
			j, step = now, now.Step
		}
		s.tellLeft(ctx, step, j.NewContainerID)
	}
	s.end()
	return res, nil
}

// awaitQuiet waits for a helper that may not have seen the result. A helper gives its sign before it looks for a result,
// so one whose sign is as the last look saw it sees the result before its next change. Else it may be making one: wait
// until it does not run any more, or until BeatLimit of looking brought no further sign.
func (s *Supervisor) awaitQuiet(ctx context.Context) error {
	s.mu.Lock()
	looked, seen := s.looked, s.beat
	s.mu.Unlock()
	j, ok := s.journal()
	if ok && looked && j.BeatAt.Equal(seen) {
		return nil
	}
	last := j.BeatAt
	for quiet := time.Duration(0); quiet < BeatLimit; {
		cctx, cancel := context.WithTimeout(ctx, callTimeout)
		there, err := s.Engine.ContainerInspectFull(cctx, s.helperName())
		cancel()
		if dockerx.IsNotFound(err) || (err == nil && (!isHelper(there, s.Plan) || there.State == nil || !there.State.Running)) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.clock().After(SuperviseEvery):
		}
		if j, ok := s.journal(); ok && !j.BeatAt.Equal(last) {
			last, quiet = j.BeatAt, 0
		} else {
			quiet += SuperviseEvery
		}
	}
	return nil
}

// GivePolicyBack gives the server's container its restart policy again when this server runs in the old one or in the
// one the helper made: the helper takes it before it stops either, and a server without one stays down after a reboot.
// When the engine refuses, the log has the command that does it. It is not for an update that ended as updated. The
// server of a service gets none: it is a task, which swarm starts, and the helper took no policy from it (D-15).
func (s *Supervisor) GivePolicyBack(ctx context.Context) {
	if s.Plan.Server.Service != nil {
		return
	}
	p := s.Plan.Server.RestartPolicy
	j, _ := s.journal()
	if s.Self.ID == "" || (s.Self.ID != s.Plan.Server.ContainerID && s.Self.ID != j.NewContainerID) || p.Name == "" || p.Name == string(container.RestartPolicyDisabled) {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := s.Engine.ContainerRestartPolicy(cctx, s.Self.ID, container.RestartPolicy{
		Name: container.RestartPolicyMode(p.Name), MaximumRetryCount: p.MaximumRetryCount,
	})
	if err == nil {
		return
	}
	policy := p.Name
	if p.MaximumRetryCount > 0 {
		policy += ":" + strconv.Itoa(p.MaximumRetryCount)
	}
	s.log().Error("the restart policy of the server's container could not be set back; set it by hand",
		"command", "docker update --restart="+policy+" "+s.Self.ID, "error", err)
}

// leftover is one container of an update as it was found.
type leftover struct{ id, name, state string }

func (l leftover) attr(key string) slog.Attr {
	return slog.Group(key, "id", l.id, "name", l.name, "state", l.state)
}

func found(in container.InspectResponse) leftover {
	state := "stopped"
	if in.State != nil && in.State.Running {
		state = "running"
	}
	return leftover{in.ID, strings.TrimPrefix(in.Name, "/"), state}
}

// find looks one container up. id and name are what is known of it without the engine.
func (s *Supervisor) find(ctx context.Context, ref, id, name string) leftover {
	in, err := s.Engine.ContainerInspectFull(ctx, ref)
	switch {
	case dockerx.IsNotFound(err):
		return leftover{id: id, state: "not there"}
	case err != nil:
		return leftover{id, name, unseen}
	}
	return found(in)
}

// namesAt are the names the old and the new container have when the helper stands at step, from the plan alone. The step
// is written before it is made, so at a rename the old container can have either name.
func (s *Supervisor) namesAt(step selfupdatewire.Step) (old, made string) {
	name := s.Plan.Server.Name
	marked := name + "-" + s.Plan.UpdateID
	switch step {
	case selfupdatewire.StepClaim, selfupdatewire.StepRestartOff, selfupdatewire.StepStopped:
		return name, ""
	case selfupdatewire.StepRenamed:
		return name + " or " + marked, ""
	case selfupdatewire.StepOldRenamed:
		return marked + " or " + name, ""
	case selfupdatewire.StepOldPolicy, selfupdatewire.StepOldStarted, selfupdatewire.StepOldWatched:
		return name, ""
	}
	return marked, name
}

// tellLeft logs what a lost helper left behind, in one entry: the server as it is found, the helper and the snapshot.
// A person can act on what is written here. No value of an environment is logged.
func (s *Supervisor) tellLeft(ctx context.Context, step selfupdatewire.Step, newID string) {
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	said := []any{"update", s.Plan.UpdateID, "step", string(step)}
	if svc := s.Plan.Server.Service; svc != nil {
		said = append(said, s.serviceLeft(cctx, svc)...)
	} else {
		said = append(said, s.containersLeft(cctx, step, newID)...)
	}
	// The helper's name is its own and is never changed.
	helper := s.find(cctx, s.helperName(), "", s.helperName())

	snapshot := ""
	if s.Plan.Snapshot != "" {
		snapshot = path.Join(selfupdatewire.BackupsDir, path.Base(s.Plan.Snapshot))
	}
	s.log().Error("the update helper is lost: the update ended and nothing was put back",
		append(said, helper.attr("helper_container"), "snapshot", snapshot, "guide", guide)...)
}

// containersLeft are the old and the new container. They are looked up by their IDs and never by their names, since the
// helper renames the old one and gives its name to the new one.
func (s *Supervisor) containersLeft(ctx context.Context, step selfupdatewire.Step, newID string) []any {
	oldName, newName := s.namesAt(step)
	old := s.find(ctx, s.Plan.Server.ContainerID, s.Plan.Server.ContainerID, oldName)

	made := leftover{state: "not there"}
	if newID != "" {
		made = s.find(ctx, newID, newID, newName)
	} else {
		// The helper may have been lost before it wrote the new container's ID down. Only a container of the new image
		// that is not the old one is it.
		in, err := s.Engine.ContainerInspectFull(ctx, s.Plan.Server.Name)
		switch {
		case err != nil && !dockerx.IsNotFound(err):
			made = leftover{name: newName, state: unseen}
		case err == nil && in.ID != s.Plan.Server.ContainerID && in.Image == s.Plan.To.ImageID:
			made = found(in)
		}
	}
	return []any{old.attr("old_container"), made.attr("new_container")}
}

// serviceLeft are the service as it is now and its newest task. A service's update renames and keeps no container, so
// there are no two to name (D-07). Of the service's spec only the image and the replica count are told, and of the task
// not swarm's text, which can hold what a server printed.
func (s *Supervisor) serviceLeft(ctx context.Context, svc *selfupdatewire.Service) []any {
	service := []any{"id", svc.ID, "name", svc.Name}
	now, _, err := s.Engine.ServiceInspect(ctx, svc.ID)
	switch {
	case errors.Is(err, dockerx.ErrServiceNotFound):
		service = append(service, "state", "not there")
	case err != nil:
		service = append(service, "state", unseen)
	default:
		service = append(service, "image", now.Image, "replicas", now.Replicas)
	}

	var task []any
	// Newest first. Swarm answers a service that is gone with "not found".
	tasks, err := s.Engine.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{svc.ID}})
	switch {
	case err != nil && !dockerx.IsNotFound(err):
		task = []any{"state", unseen}
	case len(tasks) == 0:
		task = []any{"state", "none"}
	default:
		task = []any{"id", tasks[0].ID, "state", tasks[0].State, "container", tasks[0].ContainerID}
	}
	return []any{slog.Group("service", service...), slog.Group("newest_task", task...)}
}
