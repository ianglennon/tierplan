// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Where the update of a service stands for a helper that starts. There are no containers of its own to look at, as for a
// container plan (facts): there is the spec of the service, which only tells where the last write left it. So it is
// read from the result, from the journal's step and from the place the spec is at, in this order. The journal says what
// was about to be done, swarm what was done.

// serviceStanding fills in at what carryOut works with, for an update of a service that this helper has claimed. at.res
// is set when there is a result of the helper's that still asks for work. at.unread is set only to what ends the run
// with nothing decided: the engine or the swarm is away, or the helper is told to stop. at.changed is that somebody
// else has changed the service, where the update is not yet on its way back.
func (r *run) serviceStanding(ctx context.Context, at *standing) {
	at.next = cmp.Or(r.journal.Step, selfupdatewire.StepClaim)
	if at.res != nil {
		// The result rolled_back: the data is back, and the old server still has to run and be watched.
		at.next = selfupdatewire.StepOldStarted
	}
	_, places, err := r.own(ctx)
	switch {
	case passes(ctx, err):
		at.unread = err
	case at.res != nil || slices.Contains(wayBackSteps, at.next):
		// The way back looks for itself before each write and before a file is moved, and knows what of a foreign change
		// to say. Here it is only said what is next.
		switch {
		case err != nil:
		case at.next == selfupdatewire.StepLogsSaved && places.is(atSwitched):
			at.next = selfupdatewire.StepNewRemoved
		case at.next == selfupdatewire.StepNewRemoved && places.is(atEmptied):
			at.next = selfupdatewire.StepDBRestored
		case at.next == selfupdatewire.StepOldStarted && places.is(atBack|atRestored):
			at.next = selfupdatewire.StepOldWatched
		}
	case errors.Is(err, errForeign):
		at.changed = err
	case err != nil:
		// An engine that refuses the read: the update looks again, and decides then.
	case at.next == selfupdatewire.StepStarted && places.is(atSwitched):
		at.next = selfupdatewire.StepObserving
	case places.is(serviceExpects(at.next)):
	default:
		at.changed = fmt.Errorf("%w: it is not where the update left it", errForeign)
	}
}

// serviceContradicted ends an update on its way forward whose service somebody else has changed while the helper was
// away: failed, and nothing is written (D-07).
func (r *run) serviceContradicted(ctx context.Context, at standing) error {
	step := at.next
	if step == selfupdatewire.StepUpdated {
		step = selfupdatewire.StepObserving
	}
	// Before the journal says started, the helper has written nothing.
	return r.fail(ctx, step, selfupdatewire.ReasonStateChanged, nil, step == selfupdatewire.StepClaim, at.changed)
}

// serviceExpects is where the service is while the update goes forward and the journal says step. At started the write
// was about to be made: that it shows already is seen before this is asked.
func serviceExpects(step selfupdatewire.Step) places {
	if step == selfupdatewire.StepClaim || step == selfupdatewire.StepStarted {
		return atAsItWas
	}
	return atSwitched
}
