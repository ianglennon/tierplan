// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate/routemount"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// A server that is a task of a swarm service is updated by an update of the service, and its container is not touched:
// swarm stops the old task and starts the new one. The helper makes that one write and then watches the new task's
// container as it watches any new server.
//
// Others can change the service meanwhile. What they wrote is theirs: the helper recognises the places it takes the
// service to by the three things it changes there and by the fingerprint of the rest, and at any other spec it stops,
// writes and stops nothing more, and says where the data from before the update is (D-07).

// errForeign is that somebody else has changed the service.
var errForeign = errors.New("the service has been changed by someone else")

// places are the places of an update that a spec of the service can be at. One spec can be at more than one, when the
// owner's update settings are those of the switch and the old image was named by its digest; none is a foreign change.
type places uint8

const (
	// atAsItWas is the spec as the server read it before the update.
	atAsItWas places = 1 << iota
	// atSwitched is the spec with the new image and the update settings of the switch.
	atSwitched
	// atEmptied is that with no replica.
	atEmptied
	// atBack is the spec with the old image, one replica and still the update settings of the switch.
	atBack
	// atRestored is that with the owner's update settings again.
	atRestored
	// atKept is the new image with the owner's update settings again. It is a place only once the update is final:
	// before that, somebody else has written it.
	atKept
)

// is says whether the spec is at the place w.
func (p places) is(w places) bool { return p&w != 0 }

// switchSettings are the update settings svcspec writes with a new image.
var switchSettings = selfupdatewire.UpdateSettings{Parallelism: 1, FailureAction: "pause", Order: "stop-first"}

// placeOf is where spec stands. What cannot be read stands nowhere.
func (r *run) placeOf(spec json.RawMessage) places {
	svc := r.plan.Server.Service
	fingerprint, err := svcspec.Fingerprint(spec)
	if err != nil || fingerprint != svc.Fingerprint {
		return 0
	}
	image, replicas, err := svcspec.Read(spec)
	if err != nil {
		return 0
	}
	settings, err := svcspec.Settings(spec)
	if err != nil {
		return 0
	}
	owners := reflect.DeepEqual(settings, svc.UpdateSettings)
	switching := settings != nil && *settings == switchSettings
	old, err := svcspec.RollbackImage(svc.Image, r.plan.From.ImageID)
	back := err == nil && image == old && replicas == 1
	var at places
	for w, there := range map[places]bool{
		atAsItWas:  image == svc.Image && owners && replicas == svc.Replicas,
		atSwitched: image == r.plan.To.Image && switching && replicas == svc.Replicas,
		atEmptied:  image == r.plan.To.Image && switching && replicas == 0,
		atBack:     back && switching,
		atRestored: back && owners,
		atKept:     r.final && image == r.plan.To.Image && owners && replicas == svc.Replicas,
	} {
		if there {
			at |= w
		}
	}
	// The fingerprint does not see the host's route file mount. The switch takes it out, and no later place of the
	// update has it: a spec that does is the one from before the update, or somebody else has written it.
	if svcspec.HasRouteMount(spec) {
		at &= atAsItWas
	}
	return at
}

// recognise is where a read of the service, now or the error it ended with, shows it to stand, and errForeign when that
// is nowhere the update takes it. While the helper has not been started again it knows the whole spec it left behind
// with its last write, and so sees a change of a value too, which the fingerprint leaves out.
func (r *run) recognise(now serviceNow, err error) (places, error) {
	switch {
	case errors.Is(err, dockerx.ErrServiceNotFound):
		return 0, fmt.Errorf("%w: it is gone", errForeign)
	case err != nil:
		return 0, err
	}
	at := r.placeOf(now.spec)
	switch {
	case at == 0:
		return 0, errForeign
	case at.is(r.pending):
		// The last write shows: this is what it left behind.
		r.pending, r.left = 0, now.spec
	case r.left != nil && !svcspec.Same(now.spec, r.left):
		return 0, errForeign
	}
	return at, nil
}

// own reads the service, asking until the engine answers, and says where it stands.
func (r *run) own(ctx context.Context) (serviceNow, places, error) {
	now, err := r.readService(ctx, r.asked)
	at, err := r.recognise(now, err)
	return now, at, err
}

// asWritten looks at the service once more before the run ends over the new server, so that a deploy by somebody else is
// told as that and not as what it did to the new server's task. It returns errForeign, or what passes; an engine that
// refuses the read for another reason leaves the run's verdict as it is.
func (r *run) asWritten(ctx context.Context) error {
	_, at, err := r.own(ctx)
	switch {
	case err == nil && !at.is(atSwitched):
		return errForeign
	case err == nil || errors.Is(err, errForeign) || passes(ctx, err):
		return err
	}
	r.Log.Warn("cannot look at the service once more", "error", err)
	return nil
}

// updateService goes on with the update of a swarm service from where it stands.
func (r *run) updateService(ctx context.Context, at standing) error {
	switch {
	case at.next == selfupdatewire.StepUpdated:
		// The new server has passed.
		if err := r.asWritten(ctx); err != nil {
			return r.fail(ctx, selfupdatewire.StepObserving, selfupdatewire.ReasonStateChanged, nil, false, err)
		}
		return r.makeFinal(ctx)
	case !at.claimed:
		won, err := r.Folder.Claim(selfupdatewire.Claim{UpdateID: r.plan.UpdateID, By: selfupdatewire.PartyHelper, At: r.now()})
		if err != nil {
			return err
		}
		if !won {
			return errors.New("the update was claimed by someone else in this moment")
		}
	}
	if r.standsAt() == "" {
		if err := r.step(ctx, selfupdatewire.StepClaim); err != nil {
			return err
		}
	}
	// A run that was taken up again while it watched has nothing left to write, and the new server may have said long
	// ago that it was ready.
	r.again = at.next == selfupdatewire.StepObserving
	if r.again && r.standsAt() != selfupdatewire.StepObserving {
		// The write was made and the helper ended before it could say so.
		if err := r.step(ctx, selfupdatewire.StepObserving); err != nil {
			return err
		}
	}
	if !r.again {
		// A helper that was taken up at this step may have written already.
		resumed := r.standsAt() == selfupdatewire.StepStarted
		if err := r.step(ctx, selfupdatewire.StepStarted); err != nil {
			return err
		}
		// What is written down says whether the switch may be made, so it is read first (A2-IN-01).
		switch _, err := r.recorded(ctx); {
		case err == nil:
		case passes(ctx, err):
			return err
		case resumed:
			// The write may have been made and taken back since: nothing is guessed.
			return fmt.Errorf("%w: %w", errTryLater, err)
		default:
			return r.fail(ctx, selfupdatewire.StepStarted, selfupdatewire.ReasonCreateFailed, nil, true, err)
		}
		// A service that is as it was and had the new image right before that has had the switch taken back again, by a
		// deploy of the old file or a rollback by hand: it is not made a second time.
		switched := r.onlyAt(atAsItWas, func(spec json.RawMessage) (json.RawMessage, error) {
			return svcspec.Forward(spec, r.plan.To.Image)
		})
		leftOut := false
		sent, err := r.writeSpec(ctx, atSwitched, func(now serviceNow) (json.RawMessage, error) {
			if r.takenBack(now) {
				return nil, fmt.Errorf("%w: the new image was taken from it again", errForeign)
			}
			want, err := switched(now)
			if err != nil {
				return nil, err
			}
			// Nothing is switched before the tasks of the time before are written down.
			if err := r.recordTasks(ctx, now.version); err != nil {
				return nil, err
			}
			leftOut = svcspec.HasRouteMount(now.spec)
			return want, nil
		})
		if sent && leftOut {
			r.Log.Warn(routemount.Warning)
		}
		if err != nil && (sent || resumed) && !errors.Is(err, errForeign) && !passes(ctx, err) {
			// The write may have been taken all the same, and then the way back is what is left.
			switch _, at, lerr := r.own(ctx); {
			case lerr == nil && at.is(atSwitched):
				return r.serviceBack(ctx, failure{
					step: selfupdatewire.StepStarted, reason: selfupdatewire.ReasonStateChanged, cause: err,
				})
			case errors.Is(lerr, errForeign) || passes(ctx, lerr):
				err = lerr
			}
		}
		if err != nil {
			reason := selfupdatewire.ReasonStateChanged
			if errors.Is(err, errUnrecorded) {
				reason = selfupdatewire.ReasonCreateFailed
			}
			return r.fail(ctx, selfupdatewire.StepStarted, reason, nil, !sent && !resumed, err)
		}
		if err := r.step(ctx, selfupdatewire.StepObserving); err != nil {
			return err
		}
	}
	verdict, err := r.watchTask(ctx)
	if err != nil {
		return r.fail(ctx, selfupdatewire.StepObserving, selfupdatewire.ReasonStateChanged, nil, false, err)
	}
	// A deploy by somebody else ends the new server's task too, or may leave it running: either way it is looked for.
	if err := r.asWritten(ctx); err != nil {
		return r.fail(ctx, selfupdatewire.StepObserving, selfupdatewire.ReasonStateChanged, nil, false, err)
	}
	if verdict != nil {
		return r.serviceBack(ctx, failure{
			step: selfupdatewire.StepObserving, reason: verdict.Reason, exitCode: verdict.ExitCode, cause: verdict.Cause,
		})
	}
	return r.makeFinal(ctx)
}

// watchTask finds the new server's task and watches its container, with a Verdict when it is not good. A watch that was
// taken up again too often is one of a server that has restarted (D-29). The error is one that passes, or errForeign.
func (r *run) watchTask(ctx context.Context) (*Verdict, error) {
	// The tasks of this update are told from older ones by what is written down: without it nothing is judged. It is
	// read before the watch is counted, so that waiting for it is not taken for restarts of the new server.
	if err := r.needRecord(ctx); err != nil {
		return nil, err
	}
	if r.again {
		if v := r.countResume(); v != nil {
			return v, nil
		}
	}
	r.sight = r.sightTask
	id, verdict, err := r.newTask(ctx)
	if err != nil || verdict != nil {
		return verdict, err
	}
	// The watch is of this container now, on this boot of the host.
	r.heldBoot = ""
	if err := r.record(func(j *selfupdatewire.Journal) { j.NewContainerID = id }); err != nil {
		r.Log.Warn("cannot write the new server's container into the journal", "error", err)
	}
	return r.Observe(ctx, id)
}

// patchOf makes the spec to send from the service as it was just read, or says why none is sent.
type patchOf func(now serviceNow) (json.RawMessage, error)

// writeSpec brings the service to the place to, unless a look shows it there already.
func (r *run) writeSpec(ctx context.Context, to places, patch patchOf) (sent bool, err error) {
	return r.writeSpecUntil(ctx, to, func(_ serviceNow, at places) bool { return at.is(to) }, patch)
}

// writeBack is writeSpec for a write of the way back, without which the service is left half way: the first error does
// not end it (A-WR-01). It is tried changeTries times in all, after a pause that grows. Swarm refusing it for a reason
// that does not go away (refusedForGood) is then returned as it is, so that the update ends; any other error is
// errTryLater, and the helper that is started again goes on. A repeat is safe: each try looks first.
func (r *run) writeBack(ctx context.Context, to places, patch patchOf) error {
	for tries, pause := 1, r.Timing.Poll; ; tries, pause = tries+1, 2*pause {
		_, err := r.writeSpec(ctx, to, patch)
		switch {
		case err == nil || errors.Is(err, errForeign) || passes(ctx, err):
			return err
		case tries >= changeTries && refusedForGood(err):
			return err
		case tries >= changeTries:
			return fmt.Errorf("%w: %w", errTryLater, err)
		}
		r.Log.Warn("a write of the way back did not work; trying again", "error", err)
		if err := r.sleep(ctx, pause); err != nil {
			return err
		}
	}
}

// refusedForGood says that swarm refused a write for what it is or who sends it, which trying on does not change: an
// argument it calls wrong, a permission that is missing or a method that is not let through.
func refusedForGood(err error) bool {
	return cerrdefs.IsInvalidArgument(err) || cerrdefs.IsPermissionDenied(err) || dockerx.IsMethodNotAllowed(err)
}

// writeSpecUntil brings the service to the place to: it looks first, and until made says that the write is made it
// patches the spec it has just read and sends that against the version it was read at. It is the one function of the
// helper that writes a service (D-35). A spec that has moved on is looked at again and, at another spec than one of the update's, is
// left alone. A swarm that does not answer is waited out. sent says that a write went out that the engine did not
// refuse, so that the service may have been changed.
func (r *run) writeSpecUntil(ctx context.Context, to places, made func(serviceNow, places) bool, patch patchOf) (sent bool, err error) {
	var gone time.Time
	taken := false
	for tries := 0; ; {
		now, at, err := r.own(ctx)
		switch {
		case err != nil:
			return sent, err
		case made(now, at):
			return sent, nil
		case taken:
			return sent, fmt.Errorf("%w: it is not as the helper wrote it", errForeign)
		}
		want, err := patch(now)
		if err != nil {
			return sent, err
		}
		before, out := r.pending, false
		r.pending = to
		began := r.now()
		err = r.change(ctx, callTimeout, func(ctx context.Context) error {
			out = true
			return r.Engine.ServiceSpecUpdate(ctx, r.plan.Server.Service.ID, now.version, want)
		})
		switch {
		case err == nil:
			// The next look reads back what the engine took.
			sent, taken = true, true
			continue
		case refusedWrite(err):
			r.pending = before
		default:
			sent = sent || out
		}
		if passes(ctx, err) {
			return sent, err
		}
		away, werr := r.waitOut(ctx, &gone, began, err)
		switch {
		case werr != nil:
			return sent, werr
		case !away:
			// Swarm moves the version also when only the state of its update changes, and one write that does not return
			// from an engine that answers may or may not have been taken: the next look tells.
			again := errors.Is(err, dockerx.ErrServiceChanged) || errors.Is(err, errNoAnswer)
			if tries++; !again || tries >= changeTries {
				return sent, fmt.Errorf("update the service: %w", r.unsaid(err))
			}
		}
		if err := r.pause(ctx); err != nil {
			return sent, err
		}
	}
}

// refusedWrite says that the engine has answered a write of a service with a no, so that nothing of it was taken.
func refusedWrite(err error) bool {
	return errors.Is(err, dockerx.ErrServiceChanged) || errors.Is(err, dockerx.ErrServiceNotFound) ||
		errors.Is(err, dockerx.ErrNotManager) || cerrdefs.IsInvalidArgument(err) || cerrdefs.IsPermissionDenied(err) ||
		dockerx.IsMethodNotAllowed(err)
}
