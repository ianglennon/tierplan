// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// A server that is a task of a swarm service is updated by an update of the service, and its container is not touched:
// swarm stops the old task and starts the new one. The helper makes that one write and then watches the new task's
// container as it watches any new server.

// updateService goes on with the update of a swarm service from where it stands.
func (r *run) updateService(ctx context.Context, at standing) error {
	switch {
	case at.next == selfupdatewire.StepUpdated:
		// The new server has passed.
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
	if !r.again {
		if err := r.step(ctx, selfupdatewire.StepStarted); err != nil {
			return err
		}
		sent, err := r.writeSpec(ctx, func(spec json.RawMessage) (json.RawMessage, error) {
			return svcspec.Forward(spec, r.plan.To.Image)
		})
		if err != nil {
			return r.fail(ctx, selfupdatewire.StepStarted, selfupdatewire.ReasonStateChanged, nil, !sent, err)
		}
		if err := r.step(ctx, selfupdatewire.StepObserving); err != nil {
			return err
		}
	}
	r.sight = r.sightTask
	id, verdict, err := r.newTask(ctx)
	if err != nil {
		return r.fail(ctx, selfupdatewire.StepObserving, selfupdatewire.ReasonStateChanged, nil, false, err)
	}
	if verdict == nil {
		// The watch is of this container now, on this boot of the host.
		r.heldBoot = ""
		if err := r.record(func(j *selfupdatewire.Journal) { j.NewContainerID = id }); err != nil {
			r.Log.Warn("cannot write the new server's container into the journal", "error", err)
		}
		if verdict, err = r.Observe(ctx, id); err != nil {
			return err
		}
	}
	if verdict != nil {
		return r.fail(ctx, selfupdatewire.StepObserving, verdict.Reason, verdict.ExitCode, false, verdict.Cause)
	}
	return r.makeFinal(ctx)
}

// writeSpec changes the spec of the plan's service with patch and sends it back against the version it was read at. It
// is the one function of the helper that writes a service (D-35). A spec that patch leaves as it was is not sent. sent
// says that the write went out, so that the service may have been changed.
func (r *run) writeSpec(ctx context.Context, patch func(json.RawMessage) (json.RawMessage, error)) (sent bool, err error) {
	now, err := r.readService(ctx, r.asked)
	if err != nil {
		return false, err
	}
	want, err := patch(now.spec)
	if err != nil {
		return false, err
	}
	if svcspec.Same(want, now.spec) {
		return false, nil
	}
	err = r.change(ctx, callTimeout, func(ctx context.Context) error {
		sent = true
		return r.Engine.ServiceSpecUpdate(ctx, r.plan.Server.Service.ID, now.version, want)
	})
	if err != nil {
		return sent, fmt.Errorf("update the service: %w", err)
	}
	return sent, nil
}
