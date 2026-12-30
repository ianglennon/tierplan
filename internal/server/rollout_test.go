// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"database/sql"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// seedRollout writes a run and its rows in their order into the server's database.
func seedRollout(t *testing.T, st *store.Store, run rollout.Run, rows ...rollout.Row) {
	t.Helper()
	ctx := context.Background()
	s := rollout.NewStore(st)
	check(t, s.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.InsertRun(ctx, tx, run); err != nil {
			return err
		}
		for i, r := range rows {
			r.RunID, r.Ordinal = run.ID, int64(i+1)
			if err := s.InsertRow(ctx, tx, r); err != nil {
				return err
			}
		}
		return nil
	}))
}

// The progress is read while the server holds every change, and of environments that nothing has connected to (D-31,
// D-32): the database is all the route asks.
func TestRolloutReadIsDatabaseOnly(t *testing.T) {
	s := newScene(t, "v0.5.1", nil)
	srv := s.start(t)
	ts := serve(t, srv)
	if !srv.hold.Held() {
		t.Fatal("the server holds nothing")
	}
	for id, envType := range map[string]string{"env-swarm": "swarm", "env-host": "standalone"} {
		_, err := srv.Store().Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at, env_type)
			VALUES (?, 'agent', ?, '', 1, 1, 1, ?)`, id, id, envType)
		check(t, err)
	}
	seedRollout(t, srv.Store(), rollout.Run{ID: "run-1", UpdateID: "up-1", FromVersion: "v0.5.0", ToVersion: "v0.5.1", State: rollout.RunServer},
		rollout.Row{ID: "r1", EnvID: "env-swarm", EnvName: "Swarm", Kind: rollout.KindProxy, NodeID: "n1", State: rollout.StateFailed,
			Rollback: rollout.RolledBackNotDone, ServiceName: "tierplan-ingress", FromImage: "registry.example/proxy:0.5.0"},
		rollout.Row{ID: "r2", EnvID: "env-swarm", EnvName: "Swarm", Kind: rollout.KindAgent, NodeID: "a1", State: rollout.StateManual},
		rollout.Row{ID: "r3", EnvID: "env-host", EnvName: "Host", Kind: rollout.KindAgent, NodeID: "a2", State: rollout.StateQueued},
	)

	var body struct {
		Run  *struct{ State string }
		Rows []struct{ ID, Command string }
	}
	if code, _ := s.ask(t, ts, http.MethodGet, "/api/settings/self-update/rollout", &body); code != http.StatusOK {
		t.Fatalf("the progress: %d", code)
	}
	if body.Run == nil || body.Run.State != "server" || len(body.Rows) != 3 {
		t.Fatalf("the progress is %+v", body)
	}
	for i, wants := range []bool{true, true, false} {
		if got := body.Rows[i]; (got.Command != "") != wants {
			t.Errorf("row %s: command %q, want one: %v", got.ID, got.Command, wants)
		}
	}
}

// The ingress deployer of a built server asks the gate of its database, which is open while there is no rollout (D-05).
func TestGateIsOpenInTheServer(t *testing.T) {
	setServerVersion(t, "v0.5.1")
	srv := buildOn(t, dataDir(t), emptyEngine(t))
	if srv.ingressGate == nil {
		t.Fatal("the ingress deployer was given no gate")
	}
	kinds := []rollout.Kind{rollout.KindProxy, rollout.KindKeepalived, rollout.KindAgent}
	for _, kind := range kinds {
		v, err := srv.ingressGate.Held(testsupport.Context(t), "env", kind, "")
		if err != nil || v.Held || v.Once || v.GoingBack {
			t.Errorf("%s: %+v %v, want an open gate", kind, v, err)
		}
	}
	// It is the gate of this server's database and version: a rollout that runs and has nothing of the part holds it.
	seedRollout(t, srv.Store(), rollout.Run{ID: "run-1", UpdateID: "up-1", ToVersion: "v0.5.1", State: rollout.RunRunning})
	for _, kind := range kinds {
		if v, err := srv.ingressGate.Held(testsupport.Context(t), "env", kind, ""); err != nil || !v.Held {
			t.Errorf("%s under a running rollout: %+v %v, want held", kind, v, err)
		}
	}
	// Without a gate the deployer's dependency is nil, not an interface around a nil pointer.
	if g := ingressDeployOf(ingressDeployDeps{}).Hold; g != nil {
		t.Errorf("with no gate the deployer has %#v", g)
	}
}
