// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// A helper may be cut off anywhere: by a kill, or by a restart of its engine or host, which brings it back (D-21). Its
// journal says at most what it was about to do, and can be behind what the engine did. So every run begins here, a first
// one being the case of an empty journal, and asks in this order: has a server ended the update, is there a result
// already, which way does the journal say the update goes, and then what do the engine and the files show. A step is
// done only when they show it (D-22).

const (
	// changeTries is how often a change that the engine refuses is tried.
	changeTries = 5
	// maxResumes is how often a helper that was started again takes up the watch over the new server. The next time, the
	// server counts as restarted (D-29).
	maxResumes = 3
)

var (
	// forwardSteps are the steps of an update in their order.
	forwardSteps = []selfupdatewire.Step{
		selfupdatewire.StepClaim, selfupdatewire.StepRestartOff, selfupdatewire.StepStopped, selfupdatewire.StepRenamed,
		selfupdatewire.StepCreated, selfupdatewire.StepConnected, selfupdatewire.StepCompared, selfupdatewire.StepStarted,
		selfupdatewire.StepObserving, selfupdatewire.StepUpdated,
	}
	// wayBackSteps are the steps of the way back.
	wayBackSteps = []selfupdatewire.Step{
		selfupdatewire.StepLogsSaved, selfupdatewire.StepNewRemoved, selfupdatewire.StepDBRestored, selfupdatewire.StepOldRenamed,
		selfupdatewire.StepOldPolicy, selfupdatewire.StepOldStarted, selfupdatewire.StepOldWatched,
	}
)

// reaches says that the step a is b or comes after it on the way forward. No step comes before all of them.
func reaches(a, b selfupdatewire.Step) bool {
	return slices.Index(forwardSteps, a) >= slices.Index(forwardSteps, b)
}

// standing is where an update stands for a helper that starts.
type standing struct {
	// next is the step to go on with, empty when nothing is left but the helper's removal.
	next selfupdatewire.Step
	// res is the result of this update, nil when there is none.
	res *selfupdatewire.Result
	// claimed says that an earlier run of the helper has claimed the update.
	claimed bool
	// old is the old server's container, and made the new one, nil when there is none.
	old  container.InspectResponse
	made *container.InspectResponse
	// changed is what the engine shows against the journal, nil when it shows nothing of the kind (D-68).
	changed error
	// unread is why the engine could not be asked.
	unread error
}

// ranBefore says that the new server was started by an earlier run of the helper.
func (s standing) ranBefore() bool {
	return s.claimed && s.made != nil && !neverStarted(*s.made)
}

func neverStarted(in container.InspectResponse) bool {
	return in.State != nil && in.State.Status == container.StateCreated
}

// resume says where the update stands. It changes nothing. errEnded is that a server has ended the update, and
// errNotThePlans that an update that nobody has claimed is refused.
func (r *run) resume(ctx context.Context) (standing, error) {
	var at standing
	// The journal is loaded before anything is written, so that the helper's signs do not empty it.
	journal, there, journalErr := r.Folder.ReadJournal()
	if journalErr == nil && there && journal.UpdateID == r.plan.UpdateID {
		r.journal = journal
		r.unheard.Store(journal.Step != "")
		if journal.BootID != "" && journal.BootID != r.BootID {
			r.Log.Info("the host has started again since the helper was last at work")
			if r.plan.Server.Service != nil {
				r.heldBoot = journal.BootID
			}
		}
	}
	ended, err := r.Folder.EndedByOther(r.plan.UpdateID)
	switch {
	case err != nil:
		return at, err
	case ended:
		return at, errEnded
	case journalErr != nil:
		return at, journalErr
	}

	res, there, err := r.Folder.ReadResult()
	switch {
	case err != nil:
		return at, err
	case there && res.UpdateID != r.plan.UpdateID:
		r.Log.Warn("the result in the folder is of another update; the helper removes itself and changes nothing")
		return at, nil
	case there:
		at.res = &res
		r.Log.Info("the update has ended already", "outcome", res.Outcome)
		switch {
		case res.Outcome == selfupdatewire.OutcomeUpdated:
			at.next = selfupdatewire.StepUpdated
		case res.Outcome == selfupdatewire.OutcomeRolledBack && res.By == selfupdatewire.PartyHelper:
			// A service has no old container: swarm makes a task of the old image again.
			if r.plan.Server.Service != nil {
				r.serviceStanding(ctx, &at)
				return at, nil
			}
			// The old server still has to get its name and policy back, run and be watched.
			at.next = selfupdatewire.StepOldRenamed
			switch _, err := r.read(ctx, r.plan.Server.ContainerID); {
			case dockerx.IsNotFound(err):
				at.changed = errOldGone
			case passes(ctx, err):
				return at, err
			}
		}
		return at, nil
	}

	claim, claimed, err := r.Folder.ReadClaim()
	switch {
	case err != nil:
		return at, err
	case claimed && claim.By != selfupdatewire.PartyHelper:
		return at, errEnded
	case !claimed:
		at.next = selfupdatewire.StepClaim
		// A service has no container of the server's own to look at: the service is read before it is written.
		if r.plan.Server.Service == nil {
			at.old, err = r.oldContainer(ctx)
		}
		return at, err
	}
	at.claimed = true
	if r.plan.Server.Service != nil {
		r.serviceStanding(ctx, &at)
		return at, nil
	}
	r.facts(ctx, &at)
	return at, nil
}

// facts fills in at what the engine shows of an update that the helper has claimed and that has no result.
func (r *run) facts(ctx context.Context, at *standing) {
	step := r.journal.Step
	at.next = step
	if slices.Contains(wayBackSteps, step) {
		// The way back looks for itself at each of its steps.
		return
	}
	if step == "" {
		at.next = selfupdatewire.StepClaim
	}
	// found reads a container, and says nil for one that is not there.
	found := func(ref string) *container.InspectResponse {
		if at.unread != nil {
			return nil
		}
		in, err := r.read(ctx, ref)
		switch {
		case dockerx.IsNotFound(err):
			return nil
		case err != nil:
			at.unread = err
			return nil
		}
		return &in
	}
	old := found(r.plan.Server.ContainerID)
	named := found(r.plan.Server.Name)
	if named != nil && named.ID == r.plan.Server.ContainerID {
		named = nil
	}
	made, gone := named, false
	if id := r.journal.NewContainerID; id != "" {
		made = found(id)
		switch {
		case made != nil:
		case named != nil:
			at.changed = errors.New("another container has the server's name")
		default:
			gone = true
		}
	} else if named != nil && !reaches(step, selfupdatewire.StepCreated) {
		at.changed, made = errors.New("another container has the server's name"), nil
	}
	if at.unread != nil {
		return
	}
	switch {
	case made != nil && made.Image != r.plan.To.ImageID:
		at.changed, made = errors.New("the container with the new server's name or ID runs another image"), nil
	case made != nil && strings.TrimPrefix(made.Name, "/") != r.plan.Server.Name:
		at.changed = errors.New("the new container has another name")
	}
	at.made = made
	if step == selfupdatewire.StepUpdated {
		// The new server has passed. The old one is removed next, so only the new one matters.
		if made == nil && at.changed == nil {
			at.changed = errors.New("the new container is gone")
		}
		return
	}

	switch {
	case old == nil:
		at.changed = errOldGone
		return
	case old.Image != r.plan.From.ImageID:
		at.changed = errors.New("the old server's container runs another image")
		return
	}
	at.old = *old
	name := strings.TrimPrefix(old.Name, "/")
	if name != r.plan.Server.Name && name != r.markedName() {
		at.changed = errors.New("the old server's container has another name")
	}
	switch {
	case at.changed != nil:
	case gone:
		// The new container was made and is gone again, as the watch sees one that somebody removed: the way back.
		at.next = selfupdatewire.StepLogsSaved
	case !hasNoPolicy(*old):
		at.next = selfupdatewire.StepRestartOff
	case running(*old):
		at.next = selfupdatewire.StepStopped
	case name == r.plan.Server.Name:
		at.next = selfupdatewire.StepRenamed
	case made == nil:
		at.next = selfupdatewire.StepCreated
	case neverStarted(*made) && missesNetworks(*old, *made):
		at.next = selfupdatewire.StepConnected
	case neverStarted(*made):
		at.next = selfupdatewire.StepCompared
	default:
		at.next = selfupdatewire.StepObserving
	}
}

// MarkedName is the name the old server's container has while the new one has the server's. The upgrade guide names
// it, and a test holds the two together.
func MarkedName(server, updateID string) string { return server + "-" + updateID }

func (r *run) markedName() string { return MarkedName(r.plan.Server.Name, r.plan.UpdateID) }

// hasNoPolicy says that the engine does not start the container again by itself.
func hasNoPolicy(in container.InspectResponse) bool {
	if in.HostConfig == nil {
		return false
	}
	name := in.HostConfig.RestartPolicy.Name
	return name == "" || name == container.RestartPolicyDisabled
}

// missesNetworks says that made is not on a network that old is on.
func missesNetworks(old, made container.InspectResponse) bool {
	if old.NetworkSettings == nil {
		return false
	}
	for name := range old.NetworkSettings.Networks {
		if made.NetworkSettings == nil || made.NetworkSettings.Networks[name] == nil {
			return true
		}
	}
	return false
}

// carryOut goes on with the update from where it stands.
func (r *run) carryOut(ctx context.Context) error {
	at, err := r.resume(ctx)
	if errors.Is(err, errNotThePlans) {
		// Nothing was claimed, so the server takes the update back.
		r.Log.Error("refusing the update", "error", err)
		return errors.Join(err, r.removeSelf(ctx))
	}
	if err != nil {
		return err
	}
	step, reason := r.journal.Step, r.journal.Reason
	switch {
	case r.plan.Server.Service != nil && at.unread != nil:
		// The engine or the swarm is away: nothing is decided, and the helper is started again.
		return at.unread
	case at.res != nil:
		return r.conclude(ctx, at)
	case at.next == "":
		return r.removeSelf(ctx)
	case reason == selfupdatewire.ReasonRestoreFailed:
		// That was decided, and is not tried again (D-36).
		if r.plan.Server.Service != nil {
			r.readTaskError()
		}
		return r.restoreFailed(ctx, r.failureSoFar(), errors.New("the helper was stopped before it could say that the data was not put back"))
	case r.plan.Server.Service != nil && slices.Contains(wayBackSteps, at.next):
		return r.goBack(ctx, at)
	case r.plan.Server.Service != nil && at.changed != nil:
		return r.serviceContradicted(ctx, at)
	case r.plan.Server.Service != nil:
		return r.updateService(ctx, at)
	case slices.Contains(wayBackSteps, at.next):
		return r.goBack(ctx, at)
	case at.unread != nil:
		return r.lostSight(ctx, at.unread)
	case at.changed != nil:
		return r.contradicted(ctx, at)
	case reason == selfupdatewire.ReasonStopFailed && (step == selfupdatewire.StepRestartOff || step == selfupdatewire.StepStopped):
		return r.keepOld(ctx, step, errors.New("the old server could not be stopped"))
	case at.next == selfupdatewire.StepUpdated:
		return r.finalise(ctx, at)
	case !at.claimed:
		won, err := r.Folder.Claim(selfupdatewire.Claim{UpdateID: r.plan.UpdateID, By: selfupdatewire.PartyHelper, At: r.now()})
		if err != nil {
			return err
		}
		if !won {
			return errors.New("the update was claimed by someone else in this moment")
		}
		at.next = selfupdatewire.StepRestartOff
	}
	return r.replace(ctx, at)
}

// conclude does what is left of an update that has its result.
func (r *run) conclude(ctx context.Context, at standing) error {
	res := *at.res
	switch {
	case res.Outcome == selfupdatewire.OutcomeRolledBack && res.By == selfupdatewire.PartyHelper:
		r.recordRolledBack(res.Reason)
		if at.changed != nil {
			r.Log.Error("the old server's container was removed by someone else, so it cannot be started again. "+
				"The data from before the update is the live database", "guide", guide)
			if err := r.secondResult(ctx, selfupdatewire.ReasonStateChanged); err != nil {
				return err
			}
			return r.removeSelf(ctx)
		}
		f := failure{step: res.Step, reason: res.Reason, exitCode: res.ExitCode, cause: errors.New("the update was rolled back")}
		if r.plan.Server.Service != nil {
			return r.serviceBringBack(ctx, f, res, true)
		}
		return r.bringBack(ctx, f, res, true)
	default:
		return r.finish(ctx, res.Outcome == selfupdatewire.OutcomeUpdated)
	}
}

// failureSoFar is what ended the update, as far as the journal says it.
func (r *run) failureSoFar() failure {
	reason := r.journal.Reason
	if reason == "" {
		reason = selfupdatewire.ReasonStateChanged
	}
	step := selfupdatewire.StepObserving
	switch reason {
	case selfupdatewire.ReasonCreateFailed:
		step = selfupdatewire.StepCreated
	case selfupdatewire.ReasonConnectFailed:
		step = selfupdatewire.StepConnected
	case selfupdatewire.ReasonConfigDiffers:
		step = selfupdatewire.StepCompared
	case selfupdatewire.ReasonStartFailed:
		step = selfupdatewire.StepStarted
	}
	return failure{step: step, reason: reason, exitCode: r.journal.ExitCode, cause: errors.New("the helper was stopped on the way back")}
}

// goBack goes on with a way back that has no result yet.
func (r *run) goBack(ctx context.Context, at standing) error {
	f := r.failureSoFar()
	switch at.next {
	case selfupdatewire.StepOldRenamed, selfupdatewire.StepOldPolicy, selfupdatewire.StepOldStarted, selfupdatewire.StepOldWatched:
		// The data is back, and only the result could not be written.
		if r.plan.Server.Service != nil {
			r.readTaskError()
		}
		res := r.rolledBackResult(f)
		written := r.writeRolledBack(ctx, res, f.reason)
		if passes(ctx, written) {
			return written
		}
		if written != nil {
			r.Log.Error("cannot write the result of the update; the old server is started all the same", "error", written)
		}
		if r.plan.Server.Service != nil {
			return r.serviceBringBack(ctx, f, res, written == nil)
		}
		return r.bringBack(ctx, f, res, written == nil)
	}
	if r.plan.Server.Service != nil {
		return r.serviceBack(ctx, f)
	}
	f.stopSent = at.next != selfupdatewire.StepLogsSaved
	return r.rollback(ctx, f)
}

// lostSight ends an update of which the engine cannot say where it stands, by what the journal says. Only before the
// first change does an engine that is away end it.
func (r *run) lostSight(ctx context.Context, cause error) error {
	switch step := r.journal.Step; step {
	case "", selfupdatewire.StepClaim:
		return r.fail(ctx, selfupdatewire.StepClaim, selfupdatewire.ReasonStateChanged, nil, true, untouched(cause))
	case selfupdatewire.StepRestartOff, selfupdatewire.StepStopped:
		return r.keepOld(ctx, step, cause)
	case selfupdatewire.StepUpdated:
		if passes(ctx, cause) {
			return cause
		}
		return r.makeFinal(ctx)
	default:
		return r.rollback(ctx, failure{step: step, reason: selfupdatewire.ReasonStateChanged, cause: cause})
	}
}

// contradicted ends an update whose containers somebody removed or renamed (D-68): failed, and nothing more is touched.
// Only a new server whose old one is gone is stopped, since there is nothing to go back to and it was not passed.
func (r *run) contradicted(ctx context.Context, at standing) error {
	step := r.journal.Step
	if step == "" {
		step = selfupdatewire.StepClaim
	}
	f := failure{step: step, reason: selfupdatewire.ReasonStateChanged, cause: at.changed}
	if errors.Is(at.changed, errOldGone) {
		id := ""
		if at.made != nil {
			id = at.made.ID
		}
		return r.oldGone(ctx, f, id)
	}
	return r.fail(ctx, f.step, f.reason, nil, false, f.cause)
}

// finalise writes the result of a new server that has passed and whose result is not there.
func (r *run) finalise(ctx context.Context, at standing) error {
	if at.changed != nil {
		return r.fail(ctx, selfupdatewire.StepUpdated, selfupdatewire.ReasonStateChanged, nil, false, at.changed)
	}
	if at.made != nil && !running(*at.made) {
		if err := r.startNew(ctx, at.made.ID, r.runs(at.made.ID)); passes(ctx, err) {
			return err
		} else if err != nil {
			r.Log.Error("cannot start the new server, which has passed", "container", at.made.ID, "error", err)
		}
	}
	return r.makeFinal(ctx)
}

// takeUp is a helper that was started again taking up the watch over the new server, which it starts when it does not
// run. A Verdict ends the update: it was taken up too often, or the server cannot be started.
func (r *run) takeUp(ctx context.Context, made container.InspectResponse) (*Verdict, error) {
	r.again = true
	if v := r.countResume(); v != nil {
		return v, nil
	}
	// A server that the engine has restarted after an exit has failed, as the first look sees (D-29).
	if made.State == nil || made.State.Running || made.State.Restarting || made.RestartCount > 0 {
		return nil, nil
	}
	switch err := r.startNew(ctx, made.ID, r.runs(made.ID)); {
	case passes(ctx, err):
		return nil, err
	case err != nil:
		return &Verdict{Reason: selfupdatewire.ReasonStartFailed, Cause: err}, nil
	}
	return nil, nil
}

// countResume counts a watch that is taken up again, with a Verdict when that was done too often (D-29).
func (r *run) countResume() *Verdict {
	var n int
	if err := r.record(func(j *selfupdatewire.Journal) { j.ResumeStarts++; n = j.ResumeStarts }); err != nil {
		return &Verdict{Reason: selfupdatewire.ReasonStateChanged, Cause: fmt.Errorf("count the watch: %w", err)}
	}
	if n > maxResumes {
		return &Verdict{Reason: selfupdatewire.ReasonRestarted, Cause: errors.New("the watch over the new server was begun too often")}
	}
	return nil
}

// startNew starts the new server's container, unless done says that there is nothing to start.
func (r *run) startNew(ctx context.Context, id string, done func(context.Context) (bool, error)) error {
	return r.insist(ctx, done, func(ctx context.Context) error {
		return r.change(ctx, createTimeout, func(ctx context.Context) error {
			return r.Engine.ContainerAction(ctx, id, dockerx.VerbStart, dockerx.ActionOptions{})
		})
	})
}

// insist brings the engine to what done describes: it looks, changes with try and looks again. Not found and conflict
// are facts about the engine, and a call that ran into its limit was waited for long enough: those end it at once. Every
// other error is tried again, changeTries times in all, after a pause that grows. While the engine is away it is asked
// at every poll, and that counts as no try (waitOut).
func (r *run) insist(ctx context.Context, done func(context.Context) (bool, error), try func(context.Context) error) error {
	if made, err := done(ctx); err == nil && made {
		return nil
	}
	var gone time.Time
	for n, pause := 1, r.Timing.Poll; ; {
		began := r.now()
		err := try(ctx)
		if err == nil || passes(ctx, err) {
			return err
		}
		if made, lerr := done(ctx); lerr == nil && made {
			return nil
		}
		if away, lost := r.waitOut(ctx, &gone, began, err); lost != nil {
			return lost
		} else if away {
			if err := r.pause(ctx); err != nil {
				return err
			}
			continue
		}
		if n == changeTries || dockerx.IsNotFound(err) || dockerx.IsConflict(err) || errors.Is(err, errNoAnswer) {
			return err
		}
		r.Log.Warn("the engine did not make a change; trying again", "error", err)
		if err := r.sleep(ctx, pause); err != nil {
			return err
		}
		n, pause = n+1, 2*pause
	}
}

// peek reads a container once, with the helper's sign repeated.
func (r *run) peek(ctx context.Context, ref string) (in container.InspectResponse, err error) {
	err = r.wait(ctx, callTimeout, func(ctx context.Context) (err error) {
		in, err = r.Engine.ContainerInspectFull(ctx, ref)
		return err
	})
	return in, err
}

// shows is a done of insist that reads the container ref and asks is of it.
func (r *run) shows(ref string, is func(container.InspectResponse) bool) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		in, err := r.peek(ctx, ref)
		if err != nil {
			return false, err
		}
		return is(in), nil
	}
}

func (r *run) runs(id string) func(context.Context) (bool, error) {
	return r.shows(id, func(in container.InspectResponse) bool { return in.State != nil && in.State.Running })
}

// rename gives the container id the name, unless it has it.
func (r *run) rename(ctx context.Context, id, name string) error {
	named := r.shows(id, func(in container.InspectResponse) bool { return strings.TrimPrefix(in.Name, "/") == name })
	return r.insist(ctx, named, func(ctx context.Context) error {
		return r.change(ctx, callTimeout, func(ctx context.Context) error {
			return r.Engine.ContainerRename(ctx, id, name)
		})
	})
}
