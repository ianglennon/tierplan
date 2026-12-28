// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The switch writes three update settings of its own, and after the update they are the owner's again (D-08). The write
// is made after the result, so that nothing of it decides how the update ended: one that cannot be made is a flag in the
// result and a command in the log. It is also made when nothing differs, because it is what makes a manual docker
// service rollback take back the settings and not the image (D-51).

// flagTries is how often the flag is written when a server writes the result at the same moment.
const flagTries = 5

// settingsBack writes the owner's update settings into the service again: after a good update, with updated, and after
// the way back. It looks first and leaves a service that somebody else has changed as it is. The error is one that ends
// the run.
func (r *run) settingsBack(ctx context.Context, updated bool) error {
	r.final = updated
	svc := r.plan.Server.Service
	from, to := atBack|atRestored, atRestored
	if updated {
		from, to = atSwitched|atKept, atKept
	}
	// The write is made when the look shows the settings and a rollback by hand would start the image that runs.
	made := func(now serviceNow, at places) bool {
		if !at.is(to) {
			return false
		}
		image, _, err := svcspec.Read(now.spec)
		return err == nil && now.previous == image
	}
	patch := r.onlyAt(from, func(spec json.RawMessage) (json.RawMessage, error) {
		return svcspec.SettingsBack(spec, svc.UpdateSettings)
	})
	var cause error
	if err := r.tidy(ctx, "cannot write the service's update settings", func(ctx context.Context) error {
		_, cause = r.writeSpecUntil(ctx, to, made, patch)
		// Neither is tried again here.
		if errors.Is(cause, errForeign) || errors.Is(cause, errEngineAway) {
			return nil
		}
		return cause
	}); err != nil {
		return err
	}
	switch {
	case cause == nil:
		return nil
	case errors.Is(cause, errEngineAway):
		return cause
	}
	return r.settingsLeft(ctx, cause)
}

// settingsLeft says that the service keeps the update settings of the switch, and how to set the owner's by hand.
func (r *run) settingsLeft(ctx context.Context, cause error) error {
	if passes(ctx, cause) {
		return cause
	}
	svc := r.plan.Server.Service
	// What the owner had not named is Docker's default.
	s := selfupdatewire.UpdateSettings{Parallelism: 1}
	if svc.UpdateSettings != nil {
		s = *svc.UpdateSettings
	}
	if s.FailureAction == "" {
		s.FailureAction = "pause"
	}
	if s.Order == "" {
		s.Order = "stop-first"
	}
	r.Log.Error("the service's update settings could not be put back; the outcome of the update stands. Do not run docker "+
		"service rollback on it; set them on a manager, or with the next stack deploy", "command",
		"docker service update --update-parallelism "+strconv.FormatUint(s.Parallelism, 10)+
			" --update-failure-action "+s.FailureAction+" --update-order "+s.Order+" "+svc.Name,
		"error", cause, "guide", guide)
	return r.setFlag(ctx)
}

// setFlag sets SettingsNotRestored in the result. A server that marks the outcome as told reads the file and writes it
// again, which can cross this write: the result is read right before it is written, and once more afterwards, and what
// either side has added is kept.
func (r *run) setFlag(ctx context.Context) error {
	var told time.Time
	read := func() (selfupdatewire.Result, bool) {
		res, there, err := r.Folder.ReadResult()
		if err != nil {
			r.Log.Warn("cannot read the result, to say in it that the update settings were left behind", "error", err)
		}
		if err != nil || !there || res.UpdateID != r.plan.UpdateID {
			return res, false
		}
		if !res.DeliveredAt.IsZero() {
			told = res.DeliveredAt
		}
		return res, true
	}
	for range flagTries {
		res, there := read()
		if !there || res.SettingsNotRestored && res.DeliveredAt.Equal(told) {
			return nil
		}
		if err := r.look(ctx); err != nil {
			return err
		}
		if res, there = read(); !there {
			return nil
		}
		res.SettingsNotRestored, res.DeliveredAt = true, told
		if err := r.Folder.WriteResult(res); err != nil {
			r.Log.Warn("cannot say in the result that the update settings were left behind", "error", err)
		} else {
			r.point("result flagged")
		}
		if err := r.pause(ctx); err != nil {
			return err
		}
	}
	return nil
}
