// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"log/slog"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// What the bell says of an update of the proxies, virtual IPs and agents (Phase 54, FLEET-01, FLEET-02; D-33): one item
// while it is halted at a failure, and one once it has finished or was ended, until an admin dismisses it. It never holds
// a node's name, a reason, a command, an image reference or a text of a log.

const (
	warningRolloutStopped  = "rollout_stopped"
	warningRolloutFinished = "rollout_finished"
	warningRolloutEnded    = "rollout_ended"
)

// WarningRollout is the facts of the three rollout_ items. A field that does not apply to the item is left out.
type WarningRollout struct {
	RunID          string   `json:"runId,omitempty" doc:"For rollout_finished and rollout_ended: run.id of GET /api/settings/self-update/rollout, which POST /api/settings/self-update/rollout/dismiss takes"`
	To             string   `json:"to" doc:"The version the update is to, with its v"`
	Environments   []string `json:"environments,omitempty" nullable:"false" doc:"For rollout_stopped: the names of the environments with a failed part that nobody has decided about, in the order the progress page shows them"`
	Count          int      `json:"count,omitempty" doc:"For rollout_stopped: how many environments that is"`
	NotUpdated     *int     `json:"notUpdated,omitempty" doc:"For rollout_finished: how many parts (the proxy, the virtual IP or the agents of one environment) were not updated, wholly or in part"`
	NeedsAttention *bool    `json:"needsAttention,omitempty" doc:"For rollout_finished: true when something needs a command by hand or was skipped after a failure"`
	EndedBy        string   `json:"endedBy,omitempty" doc:"For rollout_ended: the user name of who ended the update"`
}

// rolloutItems is the item of the latest update's proxies, virtual IPs and agents, for an active instance admin only:
// its names of environments are not for others to learn. It is read from the database alone, with no engine call, since
// every open page reads the bell. A failure to read it is logged and lists nothing.
func rolloutItems(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.Checker == nil || d.Store == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	v, err := rollout.NewStore(d.Store).Current(ctx)
	if err != nil {
		rolloutUnread(d, err)
		return nil, nil
	}
	if v == nil {
		return nil, nil
	}

	run := v.Run
	item := WarningBody{Rollout: &WarningRollout{To: run.ToVersion}}
	switch {
	case run.State == rollout.RunHalted:
		names := stoppedEnvironments(v.Rows)
		item.ID, item.Since = warningRolloutStopped, timePtr(run.HaltedAt)
		item.Rollout.Environments, item.Rollout.Count = names, len(names)
	case !run.DismissedAt.IsZero():
		return nil, nil
	case run.State == rollout.RunDone:
		parts, attention := notUpdated(v.Rows)
		item.ID, item.Since = warningRolloutFinished, timePtr(run.EndedAt)
		item.Rollout.RunID, item.Rollout.NotUpdated, item.Rollout.NeedsAttention = run.ID, &parts, &attention
	case run.State == rollout.RunEnded:
		item.ID, item.Since = warningRolloutEnded, timePtr(run.EndedAt)
		item.Rollout.RunID, item.Rollout.EndedBy = run.ID, run.EndedBy
	default:
		// Under way, failed at the server's step, superseded, or a word of another version.
		return nil, nil
	}
	return []WarningBody{item}, nil
}

// rolloutTells says whether the bell tells of the end of this update's proxies and agents, which then takes the place of
// the item that says TierPlan was updated, also once it was dismissed. A failure to read is logged and answers no.
func rolloutTells(ctx context.Context, d AccountDeps, updateID string) bool {
	run, found, err := rollout.NewStore(d.Store).RunByUpdate(ctx, nil, updateID)
	if err != nil {
		rolloutUnread(d, err)
		return false
	}
	return found && (run.State == rollout.RunDone || run.State == rollout.RunEnded)
}

func rolloutUnread(d AccountDeps, err error) {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	log.Warn("warnings: read the update of the proxies and agents", "err", err)
}

// stoppedEnvironments are the names of the environments with a failed part that nobody has decided about, each once, in
// the order the progress page shows them: the proxies and virtual IPs come before the agents, and each of those two takes
// its environments as its rows first name them. A row added when a stage opened has a higher ordinal than its
// environment's place, so the failed rows' own order is not it.
func stoppedEnvironments(rows []rollout.Row) []string {
	var names []string
	listed := map[string]bool{}
	for _, agentStep := range []bool{false, true} {
		var order []rollout.Row // the first row of each environment in this step
		placed, failed := map[string]bool{}, map[string]bool{}
		for _, r := range rows {
			if (r.Kind == rollout.KindAgent) != agentStep {
				continue
			}
			if !placed[r.EnvID] {
				placed[r.EnvID], order = true, append(order, r)
			}
			if r.State == rollout.StateFailed {
				failed[r.EnvID] = true
			}
		}
		for _, r := range order {
			if failed[r.EnvID] && !listed[r.EnvID] {
				listed[r.EnvID], names = true, append(names, r.EnvName)
			}
		}
	}
	return names
}

// notUpdated counts the parts of a finished update with a row that was skipped or needs a command by hand, and says
// whether one of those rows needs an admin: one to do by hand, or one skipped after a failure (D-16).
func notUpdated(rows []rollout.Row) (parts int, attention bool) {
	type part struct {
		envID string
		kind  rollout.Kind
	}
	left := map[part]bool{}
	for _, r := range rows {
		if r.State != rollout.StateSkipped && r.State != rollout.StateManual {
			continue
		}
		left[part{r.EnvID, r.Kind}] = true
		attention = attention || r.State == rollout.StateManual || r.Reason == rollout.ReasonAfterFailure
	}
	return len(left), attention
}
