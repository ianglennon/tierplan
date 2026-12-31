// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"reflect"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/wire"
)

// TestAgentUpdateHeldByTheRollout: while a rollout has not reached an environment's agents, both routes that update them
// by hand answer with a problem of their own, which names nothing of the rollout, send nothing and record nothing (D-07).
func TestAgentUpdateHeldByTheRollout(t *testing.T) {
	t.Parallel()
	f := newAgentFix(t)
	f.updater.WithHold(rollout.NewHolds(f.st, f.serverVersion, slog.New(slog.DiscardHandler)))

	swarm := f.srv.NewEnvironment(t, "Production")
	manager := f.connect(t, swarm, dockertest.FakeConfig{Hostname: "alpha", SwarmState: "active", SwarmControl: true},
		swarmFacts("alpha", true, true))
	alone := f.srv.NewEnvironment(t, "Edge")
	host := f.connect(t, alone, dockertest.FakeConfig{Hostname: "beta"}, selfUpdating("beta"))
	f.srv.Events.WaitLen(t, 2)
	f.addEnvUser(t, "envadmin", swarm.ID, "admin")
	f.addEnvRole(t, "envadmin", alone.ID, "admin")

	// An update is running and both environments' agents wait for their turn.
	runs := rollout.NewStore(f.st)
	ctx := context.Background()
	if err := runs.InTx(ctx, func(tx *sql.Tx) error {
		if err := runs.InsertRun(ctx, tx, rollout.Run{
			ID: "run-1", UpdateID: "up-1", ToVersion: f.serverVersion, State: rollout.RunRunning, CreatedAt: rolloutStarted,
		}); err != nil {
			return err
		}
		for i, r := range []rollout.Row{
			{ID: "r1", EnvID: swarm.ID, EnvName: "Production", NodeID: manager.id, NodeName: "alpha"},
			{ID: "r2", EnvID: alone.ID, EnvName: "Edge", NodeID: host.id, NodeName: "beta"},
		} {
			r.RunID, r.Ordinal, r.Kind, r.State = "run-1", int64(i+1), rollout.KindAgent, rollout.StateQueued
			if err := runs.InsertRow(ctx, tx, r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// written counts the audit entries that are not of signing in.
	written := func() int {
		t.Helper()
		var n int
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action NOT LIKE 'auth.%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	routes := map[string]string{
		"update of one swarm agent":    "/api/env/" + swarm.ID + "/agents/" + manager.id + "/update",
		"update-all of the swarm":      "/api/env/" + swarm.ID + "/update-agents",
		"update of a standalone agent": "/api/env/" + alone.ID + "/agents/" + host.id + "/update",
		"update-all of the standalone": "/api/env/" + alone.ID + "/update-agents",
	}
	// The whole answer: no name, no state of the update, no link.
	want := map[string]any{
		"type": "agent_update_waits", "title": "Conflict", "status": float64(http.StatusConflict),
		"detail": "Agents can't be updated by hand until the TierPlan update reaches them.",
	}
	refused := func(when string) {
		t.Helper()
		before := written()
		for name, path := range routes {
			for who, rec := range map[string]*envRec{
				"the instance admin":   f.req(t, http.MethodPost, path, ``),
				"an environment admin": f.asUser(t, "envadmin", http.MethodPost, path, ``),
			} {
				got := jsonValue(t, string(rec.body))
				delete(got, "$schema")
				if rec.code != http.StatusConflict || !reflect.DeepEqual(got, want) {
					t.Errorf("%s, %s as %s: %d %s, want %v", when, name, who, rec.code, rec.body, want)
				}
			}
		}
		if after := written(); after != before {
			t.Errorf("%s: the refusals wrote %d audit entries, want none", when, after-before)
		}
		for env, id := range map[string]string{swarm.ID: manager.id, alone.ID: host.id} {
			if got := f.node(t, env, id).UpdateState.State; got != "idle" {
				t.Errorf("%s: an agent's update state is %q, want idle: nothing was sent", when, got)
			}
		}
	}
	refused("while they wait")

	// A rollout that cannot be read is refused the same way (D-44).
	if _, err := f.st.Write.Exec(`ALTER TABLE rollout_components RENAME TO rollout_components_gone`); err != nil {
		t.Fatal(err)
	}
	refused("unread")
	if _, err := f.st.Write.Exec(`ALTER TABLE rollout_components_gone RENAME TO rollout_components`); err != nil {
		t.Fatal(err)
	}

	// Once the update is over, the same request is taken: the refusals were the rollout's.
	if err := runs.InTx(ctx, func(tx *sql.Tx) error {
		_, err := runs.MoveRun(ctx, tx, "run-1", rollout.RunRunning, rollout.RunMove{To: rollout.RunEnded, At: rolloutStarted, EndedBy: "admin"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if rec := f.req(t, http.MethodPost, routes["update of one swarm agent"], ``); rec.code != http.StatusAccepted {
		t.Fatalf("after the update: %d %s, want 202", rec.code, rec.body)
	}
	if u := controlLine(t, manager.control); u.T != wire.TypeUpdate {
		t.Fatalf("the agent was sent %+v", u)
	}
}
