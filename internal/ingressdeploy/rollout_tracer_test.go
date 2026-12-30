// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/ingresshub"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	// rolloutVersion is the version that runs, with its v, as the rows and the proxies say it.
	rolloutVersion = "v" + testServerVersion
	olderVersion   = "v1.2.2"
	olderImage     = ingressdeploy.ImageRepository + ":1.2.2"
)

// laterHold is the gate of a rig's deployer, set once the rig and its database are there. Unset, it is open.
type laterHold struct {
	mu   sync.Mutex
	gate *rollout.Holds
}

func (h *laterHold) set(g *rollout.Holds) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gate = g
}

func (h *laterHold) holds() *rollout.Holds {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.gate
}

func (h *laterHold) Held(ctx context.Context, envID string, kind rollout.Kind, nodeID string) (rollout.Verdict, error) {
	if g := h.holds(); g != nil {
		return g.Held(ctx, envID, kind, nodeID)
	}
	return rollout.Verdict{}, nil
}

func (h *laterHold) Claim(ctx context.Context, v rollout.Verdict, serviceVersion uint64) (bool, error) {
	return h.holds().Claim(ctx, v, serviceVersion)
}

func (h *laterHold) Release(ctx context.Context, v rollout.Verdict) error {
	return h.holds().Release(ctx, v)
}

// rolloutNode is the one enrolled proxy of the rig's swarm, on the version a test gives it.
type rolloutNode struct {
	mu      sync.Mutex
	version string
}

func (n *rolloutNode) set(version string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.version = version
}

func (n *rolloutNode) ListNodes(context.Context, string) ([]ingresshub.Node, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return []ingresshub.Node{{
		ID: "proxy-1", SwarmNodeID: "node-1", Name: "manager-1", Status: "active",
		Version: n.version, Health: "ok", AppliedBundleID: "bundle-1",
	}}, nil
}

// rolloutPort is the deployer as the coordinator asks it. It counts the wakes.
type rolloutPort struct {
	svc   *ingressdeploy.Service
	wakes int
}

func (p *rolloutPort) Facts(ctx context.Context, envID string, kind rollout.Kind) (rollout.ServiceFacts, error) {
	return p.svc.RolloutFacts(ctx, envID, kind)
}

func (p *rolloutPort) Wake(string) {
	p.wakes++
	p.svc.Wake()
}

// rolloutRig is a swarm with ingress on, whose live proxy service runs the older image, and whose deployer asks the gate
// of the rig's database.
type rolloutRig struct {
	*rig
	gate  *laterHold
	node  *rolloutNode
	store *rollout.Store
}

func newRolloutRig(t *testing.T, gated bool) *rolloutRig {
	t.Helper()
	gate, node := &laterHold{}, &rolloutNode{version: olderVersion}
	r := enabledRig(t, rigOptions{
		config: func(c *dockertest.FakeConfig) { c.TasksFollowWrites = true },
		deps: func(d *ingressdeploy.Deps) {
			if gated {
				d.Hold = gate
			}
			d.Nodes = node
			d.CurrentBundle = func(string) (string, bool) { return "bundle-1", true }
		},
	})
	gate.set(rollout.NewHolds(r.st, rolloutVersion, slog.New(slog.DiscardHandler)))
	live := r.liveSpec()
	live.TaskTemplate.ContainerSpec.Image = olderImage
	if !r.fake.ReplaceServiceSpec(ingress.ServiceName, live) {
		t.Fatal("could not change the live service")
	}
	return &rolloutRig{rig: r, gate: gate, node: node, store: rollout.NewStore(r.st)}
}

// plan writes a run at the server stage with the one row of the swarm's proxy, as it is changed by with.
func (r *rolloutRig) plan(state rollout.RunState, with func(*rollout.Row)) {
	r.t.Helper()
	ctx := testsupport.Context(r.t)
	at := time.Date(2026, 11, 21, 11, 0, 0, 0, time.UTC)
	row := rollout.Row{
		ID: "row-1", RunID: "run-1", Ordinal: 1, EnvID: r.envID, EnvName: "prod", Kind: rollout.KindProxy,
		NodeID: "node-1", NodeName: "manager-1", State: rollout.StateQueued,
		FromVersion: olderVersion, FromImage: olderImage,
		ToVersion: rolloutVersion, ToImage: ingressdeploy.IngressImage(testServerVersion),
	}
	if with != nil {
		with(&row)
	}
	err := r.store.InTx(ctx, func(tx *sql.Tx) error {
		if err := r.store.InsertRun(ctx, tx, rollout.Run{
			ID: "run-1", UpdateID: "update-1", FromVersion: olderVersion, ToVersion: rolloutVersion, State: state,
			CreatedAt: at, UpdatedAt: at,
		}); err != nil {
			return err
		}
		return r.store.InsertRow(ctx, tx, row)
	})
	if err != nil {
		r.t.Fatalf("plan the rollout: %v", err)
	}
}

// start ends the server stage.
func (r *rolloutRig) start() {
	r.t.Helper()
	ctx := testsupport.Context(r.t)
	err := r.store.InTx(ctx, func(tx *sql.Tx) error {
		ok, err := r.store.MoveRun(ctx, tx, "run-1", rollout.RunServer, rollout.RunMove{To: rollout.RunRunning, At: time.Now()})
		if err == nil && !ok {
			r.t.Fatal("the run was not at the server stage")
		}
		return err
	})
	if err != nil {
		r.t.Fatalf("start the rollout: %v", err)
	}
}

// states are the states of the run and of its row, and the row as it is.
func (r *rolloutRig) states() (rollout.RunState, rollout.Row) {
	r.t.Helper()
	ctx := testsupport.Context(r.t)
	run, found, err := r.store.RunByID(ctx, nil, "run-1")
	if err != nil || !found {
		r.t.Fatalf("read the run: found %v, %v", found, err)
	}
	rows, err := r.store.Rows(ctx, nil, run.ID)
	if err != nil || len(rows) != 1 {
		r.t.Fatalf("read the rows: %d, %v", len(rows), err)
	}
	return run.State, rows[0]
}

func (r *rolloutRig) wantStates(run rollout.RunState, row rollout.RowState) {
	r.t.Helper()
	gotRun, got := r.states()
	if gotRun != run || got.State != row {
		r.t.Fatalf("run %q and row %q, want %q and %q", gotRun, got.State, run, row)
	}
}

// quietRounds takes two rounds of the loop and fails when either wrote anything.
func (r *rolloutRig) quietRounds(when string) {
	r.t.Helper()
	before := len(r.fake.Writes())
	r.round()
	r.round()
	if got := r.fake.Writes(); len(got) != before {
		r.t.Fatalf("%s: the loop wrote %v", when, got[before:])
	}
}

// TestRolloutTracer takes one swarm proxy from the older image to the server's: held by the gate, opened by the
// coordinator, written once by the loop that exists, watched and recorded as done.
func TestRolloutTracer(t *testing.T) {
	t.Run("held, opened, updated and verified", func(t *testing.T) {
		r := newRolloutRig(t, true)
		want := ingressdeploy.IngressImage(testServerVersion)
		port := &rolloutPort{svc: r.svc}
		v, err := vault.New(bytes.Repeat([]byte{7}, 32), "test")
		if err != nil {
			t.Fatalf("vault: %v", err)
		}
		c := rollout.NewCoordinator(rollout.Options{
			Store: r.store, Ingress: port, Clock: newManualClock(),
			Audit: audit.NewWriter(r.st, v, slog.New(slog.DiscardHandler), nil),
		})
		step := func() {
			t.Helper()
			if err := c.Step(testsupport.Context(t)); err != nil {
				t.Fatalf("Step: %v", err)
			}
		}

		r.plan(rollout.RunServer, nil)
		step()
		r.quietRounds("while the server is updated")
		r.wantStates(rollout.RunServer, rollout.StateQueued)

		// The server stage ends: the part still waits until the coordinator opens it.
		r.start()
		r.quietRounds("before the part is opened")
		if port.wakes != 0 {
			t.Fatalf("the loop was woken %d times before the part was opened", port.wakes)
		}
		step()
		r.wantStates(rollout.RunRunning, rollout.StateUpdating)
		if port.wakes != 1 {
			t.Fatalf("wakes = %d, want 1", port.wakes)
		}
		step() // nothing has been written yet
		r.wantStates(rollout.RunRunning, rollout.StateUpdating)

		// The swarm still runs the old task after the write.
		r.fake.SetServiceTasks(ingress.ServiceName, dockertest.FakeServiceTask{Node: "node-1", State: "running", Image: olderImage})
		before, _ := r.service()
		r.round()
		ups := r.fake.ServiceUpdates()
		if len(ups) != 1 {
			t.Fatalf("service updates = %d, want 1", len(ups))
		}
		if got := ups[0].Spec.TaskTemplate.ContainerSpec.Image; got != want {
			t.Fatalf("the update's image = %q, want %q", got, want)
		}
		if _, row := r.states(); row.SentAt.IsZero() || row.ServiceVersion != before.Version {
			t.Fatalf("the claim = sent at %v, version %d; want a time and version %d", row.SentAt, row.ServiceVersion, before.Version)
		}
		r.quietRounds("after the one write")
		step()
		r.wantStates(rollout.RunRunning, rollout.StateUpdating)

		// Every task runs the new image.
		r.fake.SetServiceTasks(ingress.ServiceName)
		step()
		r.wantStates(rollout.RunRunning, rollout.StateVerifying)
		step() // the node still says it runs the older version
		r.wantStates(rollout.RunRunning, rollout.StateVerifying)

		r.node.set(rolloutVersion)
		step()
		r.wantStates(rollout.RunDone, rollout.StateDone)
		step()
		r.quietRounds("after the rollout")
		if got := len(r.fake.ServiceUpdates()); got != 1 {
			t.Fatalf("service updates in all = %d, want 1", got)
		}
	})

	t.Run("no rollout on record", func(t *testing.T) {
		r := newRolloutRig(t, true)
		r.round()
		r.wantUpdatedOnce()
	})

	t.Run("no gate handed in", func(t *testing.T) {
		r := newRolloutRig(t, false)
		r.plan(rollout.RunServer, nil)
		r.round()
		r.wantUpdatedOnce()
	})
}

// wantUpdatedOnce fails unless the loop wrote the proxy service once, with the server's image.
func (r *rolloutRig) wantUpdatedOnce() {
	r.t.Helper()
	ups := r.fake.ServiceUpdates()
	if len(ups) != 1 {
		r.t.Fatalf("service updates = %d, want 1", len(ups))
	}
	if got, want := ups[0].Spec.TaskTemplate.ContainerSpec.Image, ingressdeploy.IngressImage(testServerVersion); got != want {
		r.t.Fatalf("the update's image = %q, want %q", got, want)
	}
}

// TestRolloutTracerOneWrite: a write the swarm refuses gives its claim back, and one it took is never made again, also
// after the swarm rolled it back.
func TestRolloutTracerOneWrite(t *testing.T) {
	r := newRolloutRig(t, true)
	r.plan(rollout.RunRunning, func(row *rollout.Row) { row.State = rollout.StateUpdating })

	r.fake.RefuseServiceUpdates(ingress.ServiceName, "no")
	r.round()
	if _, row := r.states(); !row.SentAt.IsZero() {
		t.Fatalf("a refused write kept its claim, made at %v", row.SentAt)
	}
	r.fake.RefuseServiceUpdates(ingress.ServiceName, "")
	r.round()
	r.wantUpdatedOnce()

	if !r.fake.RollBackService(ingress.ServiceName) {
		t.Fatal("could not roll the service back")
	}
	r.quietRounds("after the swarm rolled the write back")
}

// TestRolloutTracerGoingBack: while the way back of a failure is under way the loop does not make a service that is
// missing, and switching ingress on still does.
func TestRolloutTracerGoingBack(t *testing.T) {
	r := newRolloutRig(t, true)
	r.plan(rollout.RunHalted, func(row *rollout.Row) {
		row.State, row.Reason = rollout.StateFailed, rollout.ReasonNotStarted
		row.RollbackSentAt = time.Date(2026, 11, 21, 11, 30, 0, 0, time.UTC)
	})
	r.removeService()
	r.quietRounds("while the way back is under way")

	wantAllDone(t, r.enable(ingressdeploy.EnableRequest{}))
	if _, ok := r.service(); !ok {
		t.Fatal("switching ingress on made no proxy service")
	}
}
