// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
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

// The agent updater of a built server asks the gate of its database: what a person does by hand is refused while a rollout
// has not reached the agents (D-07).
func TestTheServersUpdaterAsks(t *testing.T) {
	setServerVersion(t, "v0.5.1")
	srv := buildOn(t, dataDir(t), emptyEngine(t))
	ctx := testsupport.Context(t)
	env, err := srv.agents.CreateEnvironment(ctx, audit.SystemCLI, "Production", "", "")
	check(t, err)
	_, err = srv.Store().Write.Exec(`INSERT INTO agents (id, env_id, name, role, engine_id, public_key, cert_serial,
		cert_fingerprint, cert_not_after, agent_version, status, created_at)
		VALUES ('a1', ?, 'host', 'standalone', 'ENG:host', x'00', '1', 'f', 1, '0.5.0', 'active', 1)`, env.EnvID)
	check(t, err)
	update := func() error { return srv.updater.UpdateAgent(ctx, audit.SystemCLI, env.EnvID, "a1", "", "") }

	// Without a rollout the answer is the updater's own: nothing is connected.
	if err := update(); !errors.Is(err, agents.ErrAgentOffline) {
		t.Fatalf("without a rollout: %v, want ErrAgentOffline", err)
	}
	seedRollout(t, srv.Store(), rollout.Run{ID: "run-1", UpdateID: "up-1", ToVersion: "v0.5.1", State: rollout.RunServer})
	if err := update(); !errors.Is(err, agents.ErrRolloutHolds) {
		t.Errorf("under a rollout: %v, want ErrRolloutHolds", err)
	}
}

// A server built without WithRolloutLimits goes by the constants of internal/rollout: the shorter limit of a test is an
// option in Go alone, with no setting behind it that an install could reach (T-54-74).
func TestRolloutLimitsAreNoSetting(t *testing.T) {
	prev := buildinfo.Version
	buildinfo.Version = "v0.5.0" // a release server, so that it has a coordinator
	t.Cleanup(func() { buildinfo.Version = prev })

	limits := func(opts ...Option) rollout.Limits {
		t.Helper()
		cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data"})
		srv, err := Build(testsupport.Context(t), cfg, slog.New(slog.DiscardHandler), append(noSchedules(), opts...)...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = srv.Close() })
		if srv.rollout.coordinator == nil {
			t.Fatal("the server has no coordinator")
		}
		return srv.rollout.coordinator.Limits()
	}
	want := rollout.Limits{PutBackRetry: rollout.PutBackRetryFor, ProxyStandalone: rollout.ProxyStandalone}
	if got := limits(); got != want {
		t.Errorf("the limits of a built server = %+v, want the constants %+v", got, want)
	}
	// The option is what changes them, and only what it names.
	want.ProxyStandalone = time.Second
	if got := limits(WithRolloutLimits(rollout.Limits{ProxyStandalone: time.Second})); got != want {
		t.Errorf("the limits of a server built with the option = %+v, want %+v", got, want)
	}
}

// askedIngress counts how often the coordinator asks it about an environment, and answers that it cannot be reached.
type askedIngress struct {
	rollout.IngressPort
	asked int
}

func (p *askedIngress) LoopState(context.Context, string, rollout.Kind, time.Time) (rollout.LoopState, error) {
	p.asked++
	return "", rollout.ErrUnreachable
}

// An update that does not begin after all lets the hosts in again, and the coordinator is told so: it does nothing before,
// and what it holds against a host counts from then.
func TestLiftTellsTheCoordinator(t *testing.T) {
	st := storetest.New(t)
	seedRollout(t, st, rollout.Run{ID: "run-1", UpdateID: "up-1", FromVersion: "v0.5.0", ToVersion: "v0.5.1", State: rollout.RunRunning},
		rollout.Row{ID: "r1", EnvID: "env-swarm", EnvName: "Swarm", Kind: rollout.KindProxy, NodeID: "n1", State: rollout.StateQueued})
	port := &askedIngress{}
	gate := updateGate{httpx.NewHold(), rollout.NewCoordinator(rollout.Options{Store: rollout.NewStore(st), Ingress: port})}

	gate.Begin()
	check(t, gate.coordinator.Step(t.Context()))
	if port.asked != 0 {
		t.Fatalf("asked %d times while the hosts are held off", port.asked)
	}
	gate.Lift()
	if gate.Held() {
		t.Error("the hold is still closed")
	}
	_ = gate.coordinator.Step(t.Context()) // the port's refusal, which is not looked at here
	if port.asked == 0 {
		t.Error("the coordinator was not told that the hosts may connect")
	}
}
