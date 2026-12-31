// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// How far an update of TierPlan and of what it runs has come (Phase 54, FLEET-02). It is read from the database alone, so
// that it answers at every moment of an update, also while the server holds every change (D-31, D-32).

// SelfUpdateRolloutRunBody is one update as a whole.
type SelfUpdateRolloutRunBody struct {
	ID        string     `json:"id" doc:"The ID of this record of the update"`
	UpdateID  string     `json:"updateId" doc:"The ID of the server's update that it followed"`
	State     string     `json:"state" doc:"server (TierPlan's own update is under way), running, halted (stopped at a failure and waiting for an admin), done, ended (by an admin), failed (at the server step) or superseded (closed because TierPlan moved to another version). A reader must accept words it does not know"`
	From      string     `json:"from" doc:"The version before the update, with its v"`
	To        string     `json:"to" doc:"The version the update is to, with its v"`
	StartedBy *string    `json:"startedBy" nullable:"true" doc:"The user name of who started the update; null when it is not recorded"`
	StartedAt time.Time  `json:"startedAt" doc:"When the update was started"`
	EndedAt   *time.Time `json:"endedAt" nullable:"true" doc:"When it was closed; null while it goes on"`
	EndedBy   *string    `json:"endedBy" nullable:"true" doc:"The user name of who ended it; null when nobody did"`
	StoppedAt *time.Time `json:"stoppedAt" nullable:"true" doc:"When it last stopped at a failure; null when it never did"`
}

// SelfUpdateRolloutRowBody is one node of one kind in one environment. A field that does not apply to the row is empty.
type SelfUpdateRolloutRowBody struct {
	ID             string `json:"id" doc:"The row's ID"`
	Kind           string `json:"kind" doc:"proxy, keepalived or agent. A reader must accept words it does not know"`
	EnvironmentID  string `json:"environmentId" doc:"The environment's ID; the environment may have been removed since"`
	Environment    string `json:"environment" doc:"The environment's name as the update recorded it"`
	Node           string `json:"node" doc:"The node's or host's name as the update recorded it"`
	State          string `json:"state" doc:"queued, updating, verifying, done, failed, skipped or manual (needs a command by hand). A reader must accept words it does not know"`
	Reason         string `json:"reason" doc:"Why the row was skipped (offline, unreachable, auto_off, after_failure, busy or removed), needs a command (version_window, too_old, self_update_off or not_allowed) or failed (not_started, not_connected, wrong_version, not_ready, not_finished, no_standby, holder_unsettled, scanner_differs, image_unavailable, write_failed or timeout). A reader must accept words it does not know"`
	Note           string `json:"note" doc:"More about a row that is under way: waiting_standby, waiting_reconnect or rolling_back. A reader must accept words it does not know"`
	Rollback       string `json:"rollback" doc:"What came of the way back of a failed row: done, unchanged (nothing had been changed), not_done or unknown; empty while there is no answer. A reader must accept words it does not know"`
	Command        string `json:"command" doc:"A command for a POSIX shell, already quoted: it puts the previous image back on a swarm service that was not rolled back, or updates the agent of a manual row by hand. Empty for every other row and where no command can be built"`
	FromVersion    string `json:"fromVersion" doc:"The version the row had, with its v; empty when it was not recorded"`
	ToVersion      string `json:"toVersion" doc:"The version the row is moved to, with its v; empty when it was not recorded"`
	Scanner        string `json:"scanner" doc:"The scanner version that the host's updated agent reported; empty when it reported none"`
	ServesTierPlan bool   `json:"servesTierplan" doc:"True when the row is of the environment that serves TierPlan itself"`
}

// SelfUpdateRolloutBody is the latest update and its rows.
type SelfUpdateRolloutBody struct {
	Run  Nullable[SelfUpdateRolloutRunBody] `json:"run" doc:"The update that goes on, or else the latest one; null when none is on record"`
	Rows []SelfUpdateRolloutRowBody         `json:"rows" nullable:"false" doc:"What the update works on, in its order; empty without a run, and until the update has listed it"`
}

// SelfUpdateRolloutOutput wraps SelfUpdateRolloutBody for huma.
type SelfUpdateRolloutOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         SelfUpdateRolloutBody
}

// registerSelfUpdateRollout registers GET /api/settings/self-update/rollout. It needs the permission that starts an
// update, because its rows name every environment and node (D-31).
func registerSelfUpdateRollout(r *httpx.Router, d SettingsDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "getSelfUpdateRollout",
		Method:      http.MethodGet,
		Path:        "/api/settings/self-update/rollout",
		Summary:     "Get the progress of an update of TierPlan and of what it runs",
		Description: "The update that goes on, or else the latest one, with one row for each node of each ingress proxy, virtual IP and agent that it works on, in its order. " +
			"run is null and rows is empty when no update is on record. The words are codes, and a newer version may add to them: a reader must accept words it does not know. " +
			"A command is built when it is read. The request reads the database only, asks no host, agent or registry and changes nothing, and a server that holds every change for an update answers it too. " +
			"Needs self_update.manage, an instance admin; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSelfUpdateManage, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*SelfUpdateRolloutOutput, error) {
		body, err := selfUpdateRollout(ctx, d)
		if err != nil {
			d.Log.Error("settings request failed", "step", "read the progress of an update", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		return &SelfUpdateRolloutOutput{CacheControl: "no-store", Body: body}, nil
	})
}

// selfUpdateRollout is what the route tells, from the database and the settings.
func selfUpdateRollout(ctx context.Context, d SettingsDeps) (SelfUpdateRolloutBody, error) {
	b := SelfUpdateRolloutBody{Rows: []SelfUpdateRolloutRowBody{}}
	v, err := rollout.NewStore(d.Store).Current(ctx)
	if err != nil || v == nil {
		return b, err
	}
	run := v.Run
	b.Run = Some(SelfUpdateRolloutRunBody{
		ID: run.ID, UpdateID: run.UpdateID, State: string(run.State), From: run.FromVersion, To: run.ToVersion,
		StartedBy: nameOrNull(run.ActorName), StartedAt: run.CreatedAt, EndedAt: timePtr(run.EndedAt),
		EndedBy: nameOrNull(run.EndedBy), StoppedAt: timePtr(run.HaltedAt),
	})
	// The type of each environment that a command was asked for, read once.
	envTypes := map[string]string{}
	for _, row := range v.Rows {
		command, err := rolloutCommand(ctx, d, envTypes, row)
		if err != nil {
			return b, err
		}
		b.Rows = append(b.Rows, SelfUpdateRolloutRowBody{
			ID: row.ID, Kind: string(row.Kind), EnvironmentID: row.EnvID, Environment: row.EnvName, Node: row.NodeName,
			State: string(row.State), Reason: string(row.Reason), Note: string(row.Note), Rollback: string(row.Rollback),
			Command: command, FromVersion: row.FromVersion, ToVersion: row.ToVersion, Scanner: row.Scanner,
			ServesTierPlan: row.ServesTierPlan,
		})
	}
	return b, nil
}

// rolloutCommand is the command a person runs for row, or empty. It is built now, from the row and the settings, and is
// stored nowhere (D-33).
func rolloutCommand(ctx context.Context, d SettingsDeps, envTypes map[string]string, row rollout.Row) (string, error) {
	switch {
	case row.State == rollout.StateFailed && row.Rollback == rollout.RolledBackNotDone:
		// A row without a service, as of a standalone host, gets none.
		return agents.PreviousImageCommand(row.FromImage, row.ServiceName), nil
	case row.State == rollout.StateManual && row.Kind == rollout.KindAgent:
		envType, read := envTypes[row.EnvID]
		if !read {
			env, err := d.Store.RQ.GetEnvironment(ctx, row.EnvID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", fmt.Errorf("read the environment of a row: %w", err)
			}
			envType = env.EnvType.String // empty for an environment that was removed, which has no command
			envTypes[row.EnvID] = envType
		}
		// The agent is brought to the version of the server that runs, as the node list's command does.
		return manualAgentCommand(d, envType, buildinfo.Get().Version), nil
	}
	return "", nil
}

// manualAgentCommand is the command that brings the agent of an environment of envType to version by hand, or empty
// where none can be built.
func manualAgentCommand(d SettingsDeps, envType, version string) string {
	p := agents.InstallParams{Endpoint: d.Instance.AgentEndpoint(), ServerVersion: version}
	if d.TLSPin != nil {
		p.Pin = d.TLSPin()
	}
	return agents.ManualUpdateCommand(envType, agents.AgentImage(version), p)
}
