// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingress/ingressstore"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// recordingHub stands between the agent updater and the tunnel hub: it answers with the agents a test says are connected
// and keeps what was written to one.
type recordingHub struct {
	mu        sync.Mutex
	connected []agents.Agent
	sent      []string
}

func (h *recordingHub) SendUpdate(agentID string, msg wire.Update) error {
	h.keep("update " + agentID + " " + msg.Image)
	return nil
}

func (h *recordingHub) SendUninstall(agentID string, _ wire.Uninstall) error {
	h.keep("uninstall " + agentID)
	return nil
}

func (h *recordingHub) keep(line string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sent = append(h.sent, line)
}

func (h *recordingHub) Connected(envID string) []agents.Agent {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []agents.Agent
	for _, a := range h.connected {
		if a.EnvID == envID {
			out = append(out, a)
		}
	}
	return out
}

func (h *recordingHub) messages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.sent)
}

func (h *recordingHub) option() Option {
	return func(o *buildOptions) { o.updateHub = func(agents.UpdateHub) agents.UpdateHub { return h } }
}

func rolloutClock(c rollout.Clock) Option {
	return func(o *buildOptions) { o.rolloutClock = c }
}

func settleStep(f func(string)) Option {
	return func(o *buildOptions) { o.settleStep = f }
}

// proxyFleet is a data directory of a server of v0.5.1 whose own host is a swarm with TierPlan's proxy of v0.5.0 on it,
// beside a standalone host whose agent is a version behind.
type proxyFleet struct {
	*heldScene
	hub *recordingHub
	// rolls is the clock of the rollout, which a test moves to let the coordinator act, and loops the one of the ingress
	// loop, which says when it has made a round.
	rolls, loops *acmetest.Clock
	agent        agents.Agent
}

// newProxyFleet makes the fleet. seed, when given, writes the rollout the server finds; held leaves the update under way
// in the data directory.
func newProxyFleet(t *testing.T, held bool, seed func(f *proxyFleet, st *store.Store)) *proxyFleet {
	t.Helper()
	// The server asks its swarm and its proxy nothing here that a round of the loops would not: one engine serves both.
	f := &proxyFleet{hub: &recordingHub{}, rolls: acmetest.NewClock(time.Now()), loops: acmetest.NewClock(time.Now())}
	f.heldScene = newScene(t, "v0.5.1", func(s *heldScene) {
		s.unattended = true
		s.arrange = func() { f.arrange(t, s, seed) }
	})
	if !held {
		check(t, os.RemoveAll(filepath.Join(f.dir, selfupdatewire.Dir)))
	}
	f.writesBefore = len(f.fake.Writes())
	return f
}

func (f *proxyFleet) arrange(t *testing.T, s *heldScene, seed func(*proxyFleet, *store.Store)) {
	t.Helper()
	f.heldScene = s
	ctx := testsupport.Context(t)
	// The host joins a swarm once it is the local environment: a swarm's own node is not added as one.
	s.cfg.SwarmState, s.cfg.SwarmControl, s.cfg.SwarmClusterID = "active", true, "cluster-1"
	s.cfg.Networks = append(s.cfg.Networks, dockertest.FakeNetwork{
		ID: "ing1", Name: "ingress", Driver: "overlay", Scope: "swarm", Ingress: true, Subnets: []string{"10.0.0.0/24"},
	})
	s.cfg.NodeRows = []dockertest.FakeNode{{ID: "node-1", Hostname: "node-1", Role: "manager", State: "ready", Availability: "active"}}
	s.cfg.TasksFollowWrites = true
	s.fake.Reconfigure(s.cfg)

	setServerVersion(t, "v0.5.0")
	srv := buildOn(t, s.dir, s.fake, observersOnly(), WithSelfContainerID(s.selfID))
	tx, err := srv.Store().Write.BeginTx(ctx, nil)
	check(t, err)
	check(t, srv.inst.SetTx(ctx, tx, srv.Store().Q.WithTx(tx), "TierPlan", "https://tierplan.example"))
	check(t, tx.Commit())
	ing := ingressstore.New(ingressstore.Deps{St: srv.store, Vault: srv.vault, Notifier: ingress.NewNotifier()})
	_, err = ing.SetEnabled(ctx, s.envID, true, "u1", nil)
	check(t, err)
	env, err := srv.agents.CreateEnvironment(ctx, audit.SystemCLI, "Edge", "", "")
	check(t, err)
	_, err = srv.Store().Write.Exec(`INSERT INTO agents (id, env_id, name, role, engine_id, public_key, cert_serial,
		cert_fingerprint, cert_not_after, agent_version, status, created_at)
		VALUES ('a1', ?, 'edge', 'standalone', 'ENG:edge', x'00', '1', 'f', 1, '0.5.0', 'active', 1)`, env.EnvID)
	check(t, err)
	f.agent = agents.Agent{ID: "a1", EnvID: env.EnvID, Node: "edge", Version: "0.5.0", Role: "standalone", SelfUpdate: true}
	f.hub.connected = []agents.Agent{f.agent}
	check(t, srv.Close())

	// The server before the update puts its proxy on the swarm.
	before := buildOn(t, s.dir, s.fake, append(noSchedules(), WithSelfContainerID(s.selfID))...)
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s.fake.Await(wait, func() bool { return f.proxyImage(t) == ingressdeploy.IngressImage("v0.5.0") }); err != nil {
		t.Fatalf("the proxy of v0.5.0 was never made: %v", err)
	}
	check(t, before.Close())

	setServerVersion(t, "v0.5.1")
	if seed != nil {
		// The rows go straight into the database: no server has to be built to write them.
		st, err := store.Open(ctx, s.dir)
		check(t, err)
		seed(f, st)
		check(t, st.Close())
	}
}

// proxy is the proxy's service as the engine has it.
func (f *proxyFleet) proxy(t *testing.T) (swarm.Service, bool) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DialContext: f.fake.DialContext, DisableKeepAlives: true}}
	req, err := http.NewRequestWithContext(testsupport.Context(t), http.MethodGet, "http://docker/services/"+ingress.ServiceName, nil)
	check(t, err)
	resp, err := client.Do(req)
	check(t, err)
	defer func() { _ = resp.Body.Close() }()
	var svc swarm.Service
	if resp.StatusCode != http.StatusOK {
		return svc, false
	}
	check(t, json.NewDecoder(resp.Body).Decode(&svc))
	return svc, true
}

func (f *proxyFleet) proxyImage(t *testing.T) string {
	t.Helper()
	svc, found := f.proxy(t)
	if !found || svc.Spec.TaskTemplate.ContainerSpec == nil {
		return ""
	}
	image, _, _ := strings.Cut(svc.Spec.TaskTemplate.ContainerSpec.Image, "@")
	return image
}

// swarmWrites are the writes to what a swarm runs since the fleet was made.
func (f *proxyFleet) swarmWrites() []string {
	var out []string
	for _, w := range f.writes() {
		_, path, _ := strings.Cut(w, " ")
		for _, of := range []string{"/services", "/secrets", "/configs", "/networks"} {
			if strings.HasPrefix(path, of) {
				out = append(out, w)
			}
		}
	}
	return out
}

// untouched fails when the swarm or an agent was written to.
func (f *proxyFleet) untouched(t *testing.T, when string) {
	t.Helper()
	if w, sent := f.swarmWrites(), f.hub.messages(); len(w) != 0 || len(sent) != 0 {
		t.Errorf("%s: the engine was written %q and the agents were sent %q", when, w, sent)
	}
}

// onlyClaimed fails when the swarm or the agent was written to without a claim of the rollout, which only a part has that
// the coordinator opened. A coordinator that finds every host in place opens the first part without waiting. A claim comes
// before its write, so the writes are read first.
func (f *proxyFleet) onlyClaimed(t *testing.T, srv *Server, when string) {
	t.Helper()
	image, w, sent := f.proxyImage(t), f.swarmWrites(), f.hub.messages()
	_, rows := latest(t, srv)
	if rows[0].SentAt.IsZero() && (len(w) != 0 || image != ingressdeploy.IngressImage("v0.5.0")) {
		t.Fatalf("%s: the proxy runs %q and the engine was written %q before the coordinator opened it", when, image, w)
	}
	if rows[1].SentAt.IsZero() && len(sent) != 0 {
		t.Fatalf("%s: the agents were sent %q before the coordinator opened them", when, sent)
	}
}

// build starts the server under test, whose start stops right before and right after the rollout is settled to see that
// nothing was written by then and that no worker runs.
func (f *proxyFleet) build(t *testing.T, opts ...Option) (*Server, *[]string) {
	t.Helper()
	steps := &[]string{}
	hook := settleStep(func(step string) {
		*steps = append(*steps, step)
		f.untouched(t, step+" the rollout is settled")
		if f.workersStarted() {
			t.Errorf("%s the rollout is settled a worker runs", step)
		}
	})
	all := append(noSchedules(), f.hub.option(), rolloutClock(f.rolls), WithJanitorClock(f.loops), hook)
	return f.start(t, append(all, opts...)...), steps
}

// final ends the held start of the fleet as an update that succeeded.
func (f *proxyFleet) final(t *testing.T, srv *Server) {
	t.Helper()
	f.clock.AwaitTimer(t, updatePass)
	writeResult(t, f.folder, helperResult(selfupdatewire.OutcomeUpdated, ""))
	f.clock.Advance(updatePass)
	testsupport.Await(t, "the hold to be lifted", srv.update.lifted)
}

// looped waits until there is true, and lets the ingress loop take another round for as long as it is not: a round that
// comes before the server has found its host to answer sees and changes nothing.
func (f *proxyFleet) looped(t *testing.T, srv *Server, there func() bool) error {
	t.Helper()
	f.online(t, srv)
	ctx, cancel := context.WithTimeout(testsupport.Context(t), time.Minute)
	defer cancel()
	for {
		round, done := context.WithTimeout(ctx, 250*time.Millisecond) // wall-clock: only paces how often the loop's clock is moved; what comes out holds whatever the timing
		err := f.fake.Await(round, there)
		done()
		if err == nil || ctx.Err() != nil {
			return err
		}
		f.loops.Advance(ingressdeploy.EnsureTick)
	}
}

// rounds waits until the ingress loop has made a round from now on that read the swarm, and lets the updater look at the
// standalone host's agent, as the hub does when it connects.
func (f *proxyFleet) rounds(t *testing.T, srv *Server) {
	t.Helper()
	f.online(t, srv)
	f.loops.Advance(ingressdeploy.EnsureTick)
	from := f.loops.Now()
	var seen string
	if err := f.looped(t, srv, func() bool {
		st, err := srv.Store().RQ.GetIngressDeployState(testsupport.Context(t), f.envID)
		check(t, err)
		seen = st.EnsureError
		return st.EnsureAt >= from.UnixNano() && seen != ingressdeploy.EnsureUnreachable && seen != ingressdeploy.EnsureLocked
	}); err != nil {
		t.Fatalf("the ingress loop made no round over the swarm, the last came to %q: %v", seen, err)
	}
	srv.updater.OnConnected(f.agent)
}

// online waits until the server has found its own host to answer.
func (f *proxyFleet) online(t *testing.T, srv *Server) {
	t.Helper()
	online := func(st envs.Status) bool { return st.State == envs.StateOnline }
	if st, err := srv.monitor.AwaitStatus(testsupport.Context(t), f.envID, online); err != nil {
		t.Fatalf("the environment never came online: %+v: %v", st, err)
	}
}

// coordinate lets the coordinator make a pass after the time a start waits for the hosts to come back. The host is back by
// then: the coordinator goes on without one that is not.
func (f *proxyFleet) coordinate(t *testing.T, srv *Server) {
	t.Helper()
	f.online(t, srv)
	f.rolls.AwaitTimer(t, rollout.CoordinatorPoll)
	f.rolls.Advance(rollout.SettleAfterStart)
}

// converged waits until the proxy runs the image of version.
func (f *proxyFleet) converged(t *testing.T, srv *Server, version string) {
	t.Helper()
	there := func() bool { return f.proxyImage(t) == ingressdeploy.IngressImage(version) }
	if err := f.looped(t, srv, there); err != nil {
		t.Fatalf("the proxy runs %q, want the image of %s: %v", f.proxyImage(t), version, err)
	}
}

// runState is the state the server's database holds of a rollout. The gate's latest run leaves out one that failed at
// the server stage, so it is read by its ID.
func runState(t *testing.T, srv *Server, id string) rollout.RunState {
	t.Helper()
	var state string
	check(t, srv.Store().Read.QueryRow(`SELECT state FROM rollout_runs WHERE id = ?`, id).Scan(&state))
	return rollout.RunState(state)
}

// latest is the newest rollout of the server's database with its rows.
func latest(t *testing.T, srv *Server) (run rollout.Run, rows []rollout.Row) {
	t.Helper()
	ctx := testsupport.Context(t)
	s := rollout.NewStore(srv.Store())
	check(t, s.InTx(ctx, func(tx *sql.Tx) error {
		var err error
		if run, _, err = s.Latest(ctx, tx); err != nil {
			return err
		}
		rows, err = s.Rows(ctx, tx, run.ID)
		return err
	}))
	return run, rows
}

// parts are a proxy and the agent of the standalone host, in the order a rollout takes them.
func (f *proxyFleet) parts(proxy rollout.Row) []rollout.Row {
	proxy.ID, proxy.EnvID, proxy.EnvName, proxy.Kind, proxy.NodeID = "r1", f.envID, "Local", rollout.KindProxy, "node-1"
	proxy.ServiceName = ingress.ServiceName
	return []rollout.Row{proxy, {
		ID: "r2", EnvID: f.agent.EnvID, EnvName: "Edge", Kind: rollout.KindAgent, NodeID: f.agent.ID, State: rollout.StateQueued,
	}}
}

func theRun(state rollout.RunState) rollout.Run {
	return rollout.Run{ID: "run-1", UpdateID: "up-1", FromVersion: "v0.5.0", ToVersion: "v0.5.1", State: state}
}

// Nothing is written to a swarm or an agent between the start of a server that finds a rollout and the moment its
// coordinator opens a part: the gate holds what the rollout has not reached, and the start settles the rollout before any
// loop runs (D-05, D-06).
func TestShutBeforeTheFirstWorker(t *testing.T) {
	for _, c := range []struct {
		state rollout.RunState
		held  bool
		// opens says that the coordinator then has a part to open.
		opens bool
	}{
		{rollout.RunServer, false, true},
		{rollout.RunHalted, false, false},
		{rollout.RunRunning, false, true},
		{rollout.RunServer, true, true},
		{rollout.RunHalted, true, false},
		{rollout.RunRunning, true, true},
	} {
		start := "normal start"
		if c.held {
			start = "held start"
		}
		t.Run(string(c.state)+", "+start, func(t *testing.T) {
			f := newProxyFleet(t, c.held, func(f *proxyFleet, st *store.Store) {
				proxy := rollout.Row{State: rollout.StateQueued}
				if !c.opens {
					proxy = rollout.Row{State: rollout.StateFailed, Rollback: rollout.RolledBackNotDone}
				}
				run := theRun(c.state)
				if c.held {
					run.UpdateID = probationID
				}
				seedRollout(t, st, run, f.parts(proxy)...)
			})
			srv, steps := f.build(t)
			if c.held {
				f.untouched(t, "while the server holds every change")
				f.final(t, srv)
			}
			if !slices.Equal(*steps, []string{"before", "after"}) {
				t.Fatalf("the start settled the rollout at %q", *steps)
			}
			f.rounds(t, srv)
			f.onlyClaimed(t, srv, "after a round of the loops")

			f.coordinate(t, srv)
			if c.opens {
				f.converged(t, srv, "v0.5.1")
				return
			}
			// A halted rollout opens nothing of the failed part, however long it takes.
			f.rolls.AwaitTimer(t, rollout.CoordinatorPoll)
			f.rounds(t, srv)
			if got := f.proxyImage(t); got != ingressdeploy.IngressImage("v0.5.0") || len(f.hub.messages()) != 0 {
				t.Errorf("a halted rollout let the proxy run %q and the agents be sent %q", got, f.hub.messages())
			}
		})
	}
}

// Without a rollout the same fleet is written to at once: the recorders of the tests above see what they would refuse.
func TestTheFleetIsWrittenToWithoutARollout(t *testing.T) {
	f := newProxyFleet(t, false, nil)
	srv := f.start(t, append(noSchedules(), f.hub.option(), rolloutClock(f.rolls), WithJanitorClock(f.loops))...)
	f.converged(t, srv, "v0.5.1")
	srv.updater.OnConnected(f.agent)
	want := []string{"update a1 " + agents.AgentImage("v0.5.1")}
	if got := f.hub.messages(); !slices.Equal(got, want) {
		t.Errorf("the agents were sent %q, want %q", got, want)
	}
}

// A restart with a rollout under way and a part of it in flight: on the version it is to, the part goes on under the claim
// it has; on another version the run is over and the loops take the hosts to that version. Where the run cannot be settled
// the server serves all the same and the gate keeps holding (D-17).
func TestSettleBeforeTheFirstWorker(t *testing.T) {
	sent := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, version string
		broken        bool
		state         rollout.RunState
		image         string
	}{
		{"on the version of the run", "v0.5.1", false, rollout.RunRunning, "v0.5.1"},
		{"on another version", "v0.5.2", false, rollout.RunSuperseded, "v0.5.2"},
		{"and the run cannot be settled", "v0.5.2", true, rollout.RunRunning, "v0.5.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProxyFleet(t, false, func(f *proxyFleet, st *store.Store) {
				svc, found := f.proxy(t)
				if !found {
					t.Fatal("there is no proxy service")
				}
				// The one write of the part was claimed at the version the service still has, so it was never made.
				seedRollout(t, st, theRun(rollout.RunRunning), f.parts(rollout.Row{
					State: rollout.StateUpdating, Attempt: 1, SentAt: sent, ServiceVersion: svc.Version.Index,
					FromImage: ingressdeploy.IngressImage("v0.5.0"), ToImage: ingressdeploy.IngressImage("v0.5.1"),
				})...)
				if c.broken {
					_, err := st.Write.Exec(`CREATE TRIGGER no_settle BEFORE UPDATE ON rollout_runs
						BEGIN SELECT RAISE(ABORT, 'the run cannot be moved'); END`)
					check(t, err)
				}
			})
			setServerVersion(t, c.version)
			srv, steps := f.build(t)
			if !slices.Equal(*steps, []string{"before", "after"}) {
				t.Fatalf("the start settled the rollout at %q", *steps)
			}
			if c.image == "v0.5.0" {
				f.rounds(t, srv)
				f.untouched(t, "with a run that cannot be settled")
				if !strings.Contains(f.log.String(), "could not settle the update of the proxies and agents") {
					t.Error("nothing was logged of the run that cannot be settled")
				}
				ts := serve(t, srv)
				req, err := http.NewRequestWithContext(testsupport.Context(t), http.MethodGet, ts.URL+"/api/version", nil)
				check(t, err)
				resp, err := ts.Client().Do(req)
				check(t, err)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("the server answers %d", resp.StatusCode)
				}
			} else {
				f.converged(t, srv, c.image)
			}
			run, rows := latest(t, srv)
			if run.State != c.state {
				t.Errorf("the run is %s, want %s", run.State, c.state)
			}
			// The claim was confirmed once for the write that was never made, which moves its time by the smallest step
			// (ConfirmRolloutWrite). A claim taken anew would have the time of this start.
			if c.name == "on the version of the run" && (rows[0].Attempt != 1 || !rows[0].SentAt.Equal(sent.Add(time.Nanosecond))) {
				t.Errorf("the part did not go on under its claim: attempt %d, claimed %v", rows[0].Attempt, rows[0].SentAt)
			}
		})
	}
}

// What a real start makes of the rollout it finds, by the version that runs and by how the server's update ended. No worker
// runs: the first pass of a coordinator would go on with the run, whose environment is not there, before it is looked at.
func TestSettleAtAStart(t *testing.T) {
	proxy := rollout.Row{ID: "r1", EnvID: "env-1", EnvName: "One", Kind: rollout.KindProxy, NodeID: "n1", State: rollout.StateQueued}
	seeded := func(t *testing.T, version string, run rollout.Run, row rollout.Row) string {
		t.Helper()
		setServerVersion(t, version)
		dir := dataDir(t)
		srv := buildOn(t, dir, emptyEngine(t), observersOnly())
		seedRollout(t, srv.Store(), run, row)
		check(t, srv.Close())
		return dir
	}
	held := func(t *testing.T, srv *Server) bool {
		t.Helper()
		v, err := srv.ingressGate.Held(testsupport.Context(t), "env-1", rollout.KindProxy, "")
		check(t, err)
		return v.Held
	}
	for _, c := range []struct {
		name, version string
		want          rollout.RunState
		held          bool
	}{
		{"the target runs", "v0.5.1", rollout.RunRunning, true},
		{"the starting version runs", "v0.5.0", rollout.RunFailed, false},
		{"another version runs", "v0.5.2", rollout.RunSuperseded, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := seeded(t, c.version, theRun(rollout.RunServer), proxy)
			srv := buildOn(t, dir, emptyEngine(t), observersOnly())
			if got := runState(t, srv, "run-1"); got != c.want {
				t.Errorf("the run is %s, want %s", got, c.want)
			}
			if got := held(t, srv); got != c.held {
				t.Errorf("the gate holds: %v, want %v", got, c.held)
			}
		})
	}

	// The old server that its own update left: the rollout that update closed when it began is open again.
	t.Run("its own update was rolled back", func(t *testing.T) {
		setServerVersion(t, "v0.5.0")
		failed := proxy
		failed.State = rollout.StateFailed
		dir := seeded(t, "v0.5.0", rollout.Run{ID: "run-0", UpdateID: "up-0", FromVersion: "v0.4.0", ToVersion: "v0.5.0", State: rollout.RunHalted}, failed)
		f := exchange.Open(dir)
		ctx := testsupport.Context(t)
		beginUpdate(t, dir, probationID, updateJobID, false)
		srv := buildOn(t, dir, emptyEngine(t), observersOnly())
		runs := rollout.NewStore(srv.Store()).WithAudit(srv.audit)
		check(t, runs.InTx(ctx, func(tx *sql.Tx) error {
			return runs.Begin(ctx, tx, rollout.Start{
				UpdateID: probationID, JobID: updateJobID, From: "v0.5.0", To: "v0.5.1",
				Actor: selfupdatewire.Actor{ID: "u1", Name: "admin"},
			})
		}))
		check(t, srv.Close())
		writePlan(t, f)
		writeClaim(t, f, selfupdatewire.PartyHelper)
		writeResult(t, f, helperResult(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited))

		next, err := Build(context.Background(), testConfig(t, engineEnv(dir, emptyEngine(t))), slog.New(slog.DiscardHandler), observersOnly())
		check(t, err)
		t.Cleanup(func() { _ = next.Close() })
		run, _ := latest(t, next)
		var states []string
		rows, err := next.Store().Read.Query(`SELECT id, state FROM rollout_runs ORDER BY rowid`)
		check(t, err)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, state string
			check(t, rows.Scan(&id, &state))
			if id != "run-0" {
				id = "new"
			}
			states = append(states, id+" "+state)
		}
		check(t, rows.Err())
		if want := []string{"run-0 halted", "new failed"}; !slices.Equal(states, want) || run.ID != "run-0" {
			t.Errorf("the runs are %q, the latest %s; want %q", states, run.ID, want)
		}
		if !held(t, next) {
			t.Error("the gate does not hold the part that failed before the update")
		}
	})
}

// A build that is no release can be updated to nothing: its driver and its records know of no rollout, nothing is carried
// out and the gate is open (D-05).
func TestNoRolloutWithoutARelease(t *testing.T) {
	for version, released := range map[string]bool{"dev": false, "v0.5.1": true} {
		setServerVersion(t, version)
		srv := buildOn(t, dataDir(t), emptyEngine(t))
		if got := srv.rollout.coordinator != nil; got != released {
			t.Errorf("%s: a coordinator: %v, want %v", version, got, released)
		}
		// An interface around a nil pointer is not nil, and the driver would call it.
		if (srv.rollout.driver != nil) != released || (srv.rollout.outcome != nil) != released {
			t.Errorf("%s: the driver is handed %#v and the records %#v", version, srv.rollout.driver, srv.rollout.outcome)
		}
		if (srv.update.deps.Rollout != nil) != released {
			t.Errorf("%s: the outcome of an update is told to %#v", version, srv.update.deps.Rollout)
		}
		v, err := srv.ingressGate.Held(testsupport.Context(t), "env", rollout.KindProxy, "")
		if err != nil || v.Held {
			t.Errorf("%s: the gate answers %+v %v, want open", version, v, err)
		}
	}
}

// A rollout that cannot be told how the server's update ended does not stop the server or keep it on probation: the run
// stays where it is, and the gate holds (D-06, D-44).
func TestServerStartsWithABrokenRollout(t *testing.T) {
	setServerVersion(t, "v0.5.1")
	s := newScene(t, "v0.5.1", nil)
	seed := buildOn(t, s.dir, s.fake, observersOnly(), WithSelfContainerID(s.selfID))
	run := theRun(rollout.RunServer)
	run.UpdateID = probationID
	seedRollout(t, seed.Store(), run)
	_, err := seed.Store().Write.Exec(`CREATE TRIGGER no_move BEFORE UPDATE ON rollout_runs
		BEGIN SELECT RAISE(ABORT, 'the run cannot be moved'); END`)
	check(t, err)
	check(t, seed.Close())
	s.writesBefore = len(s.fake.Writes())

	srv := s.start(t, rolloutClock(acmetest.NewClock(time.Now())))
	s.clock.AwaitTimer(t, updatePass)
	writeResult(t, s.folder, helperResult(selfupdatewire.OutcomeUpdated, ""))
	s.clock.Advance(updatePass)
	testsupport.Await(t, "the hold to be lifted", srv.update.lifted)

	ts := serve(t, srv)
	if code, _ := s.ask(t, ts, http.MethodGet, "/api/version", nil); code != http.StatusOK || srv.hold.Held() {
		t.Errorf("the server answers %d and holds: %v", code, srv.hold.Held())
	}
	if got, _ := latest(t, srv); got.State != rollout.RunServer {
		t.Errorf("the run is %s, want it left at the server stage", got.State)
	}
	if v, err := srv.ingressGate.Held(testsupport.Context(t), "env", rollout.KindProxy, ""); err != nil || !v.Held {
		t.Errorf("the gate answers %+v %v, want held", v, err)
	}
	if !strings.Contains(s.log.String(), "could not record how the update ended") {
		t.Error("nothing was logged of the outcome that could not be told")
	}
}

// Closing a server ends its coordinator and waits for it.
func TestCoordinatorEndsWithTheServer(t *testing.T) {
	setServerVersion(t, "v0.5.1")
	clock := acmetest.NewClock(time.Now())
	srv := buildOn(t, dataDir(t), emptyEngine(t), rolloutClock(clock))
	clock.AwaitTimer(t, rollout.CoordinatorPoll)
	check(t, srv.Close())
	stacks := make([]byte, 1<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	if strings.Contains(string(stacks), "rollout.(*Coordinator).Run") {
		t.Error("the coordinator still runs after the server was closed")
	}
}
