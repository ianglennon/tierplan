// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/ingresshub"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/ingressbundle"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The stage of the proxies and keepalived over the production parts.

// loopSays fails unless the deployer's port says want of the environment's loop of kind, since since.
func loopSays(t *testing.T, r *rig, kind rollout.Kind, since time.Time, want rollout.LoopState) {
	t.Helper()
	got, err := r.svc.RolloutPort().LoopState(testsupport.Context(t), r.envID, kind, since)
	if err != nil || got != want {
		t.Errorf("the loop of the %s says %q, %v, want %q", kind, got, err, want)
	}
}

// TestRolloutLoopState: the classes of the loop's passes in the rollout's words.
func TestRolloutLoopState(t *testing.T) {
	r := enabledRig(t, rigOptions{})
	ctx := testsupport.Context(t)
	at := time.Date(2026, 11, 21, 12, 30, 0, 0, time.UTC)
	for class, want := range map[string]rollout.LoopState{
		ingressdeploy.EnsureOK:             rollout.LoopQuiet,
		ingressdeploy.EnsureUnreachable:    rollout.LoopUnreachable,
		ingressdeploy.EnsureLocked:         rollout.LoopBusy,
		ingressdeploy.EnsurePaused:         rollout.LoopBusy,
		ingressdeploy.EnsurePrivilegedLost: rollout.LoopNotAllowed,
		ingressdeploy.EnsureWriteFailed:    rollout.LoopWriteFailed,
		ingressdeploy.EnsureUpdateFailed:   rollout.LoopWriteFailed,
	} {
		if err := r.istore.RecordEnsure(ctx, r.envID, at, class); err != nil {
			t.Fatal(err)
		}
		loopSays(t, r, rollout.KindProxy, at, want)
		// A pass that ended before the part was opened says nothing of it.
		loopSays(t, r, rollout.KindProxy, at.Add(time.Nanosecond), rollout.LoopQuiet)
	}
	loopSays(t, r, rollout.KindKeepalived, at, rollout.LoopOff) // no virtual IP
	r.pause()
	loopSays(t, r, rollout.KindProxy, at.Add(time.Hour), rollout.LoopBusy)
	if _, err := r.istore.SetEnabled(ctx, r.envID, false, audit.SystemIngress.ID, nil); err != nil {
		t.Fatal(err)
	}
	loopSays(t, r, rollout.KindProxy, at, rollout.LoopOff)
}

// answer changes what the fake host's next deploy answers.
func (f *fakeSystem) answer(result stackops.DeployResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.result = result
}

// TestRolloutReadOnlyHost: a write refused by a read-only host is the class of any failed write; the port tells it apart,
// so that the part is left to the user and not called failed (D-10).
func TestRolloutReadOnlyHost(t *testing.T) {
	r := newStandaloneRig(t, standaloneRigOptions{})
	wantStandaloneDone(t, r.enable(ingressdeploy.EnableRequest{}))
	r.change(func(h *hostFixture) { h.Proxy = nil })
	r.sys.answer(stackops.DeployResult{Code: stackops.CodeHostReadOnly})
	r.round()
	loopSays(t, r.rig, rollout.KindProxy, time.Time{}, rollout.LoopNotAllowed)
	r.sys.answer(stackops.DeployResult{Code: "deploy_failed"})
	r.round()
	loopSays(t, r.rig, rollout.KindProxy, time.Time{}, rollout.LoopWriteFailed)
}

// stageEngine sends what is asked of a node to that node's own engine, so that each has its own helper and log, and
// everything else to the swarm's manager.
type stageEngine struct {
	ingressdeploy.Engine
	nodes map[string]*dockerx.Client
}

func (e *stageEngine) OnNode(ctx context.Context, envID, agentID string, fn func(*dockerx.Client) error) error {
	if c, ok := e.nodes[agentID]; ok {
		return fn(c)
	}
	return e.Engine.OnNode(ctx, envID, agentID, fn)
}

// envPorts is the deployer of each environment behind one port: the server has one deployer for all, a test one per fake
// engine.
type envPorts map[string]rollout.IngressPort

func (p envPorts) Facts(ctx context.Context, envID string, kind rollout.Kind) (rollout.ServiceFacts, error) {
	return p[envID].Facts(ctx, envID, kind)
}
func (p envPorts) Wake(envID string) { p[envID].Wake(envID) }
func (p envPorts) Standalone(ctx context.Context, envID string) (bool, error) {
	return p[envID].Standalone(ctx, envID)
}
func (p envPorts) LoopState(ctx context.Context, envID string, kind rollout.Kind, since time.Time) (rollout.LoopState, error) {
	return p[envID].LoopState(ctx, envID, kind, since)
}
func (p envPorts) Deploying(envID string) (bool, time.Time) { return p[envID].Deploying(envID) }
func (p envPorts) VIPVerdict(ctx context.Context, envID string, since time.Time) (rollout.VIPState, error) {
	return p[envID].VIPVerdict(ctx, envID, since)
}
func (p envPorts) StandaloneImage(ctx context.Context, envID, nodeID string) (string, string, error) {
	return p[envID].StandaloneImage(ctx, envID, nodeID)
}
func (p envPorts) RollBackStandalone(ctx context.Context, envID, nodeID, previous string) (rollout.Rollback, error) {
	return p[envID].RollBackStandalone(ctx, envID, nodeID, previous)
}

// stageEnv is one environment of the stage: its rig, and what its nodes report.
type stageEnv struct {
	name    string
	rig     *rig
	proxies *factNodes
	// standalone and helpers are set for the environment that is a standalone host and the one with a virtual IP.
	standalone *standaloneRig
	helpers    map[string]*dockertest.Fake
	managers   *fakeManagers
	// updates and deploys are how many writes of the engine are already on record.
	updates, deploys int
}

// onVersion has every proxy of the environment report version.
func (e *stageEnv) onVersion(version string) {
	for i := range e.proxies.rows {
		e.proxies.rows[i].Version = version
	}
}

// stage is the fleet of the test, the coordinator over it and every write of a service in the order it was made.
type stage struct {
	t     *testing.T
	clock *manualClock
	store *rollout.Store
	c     *rollout.Coordinator
	envs  []*stageEnv
	wrote []string
	// onWrite is what an engine and its nodes make of a write.
	onWrite func(e *stageEnv, service string)
	// audit records what an admin does with the run.
	audit *audit.Writer
}

const oldImageTag, newImageTag = ":1.2.2", ":" + testServerVersion

// older sets the image of a swarm's service back to the version before.
func older(t *testing.T, r *rig, service string) {
	t.Helper()
	res, _, err := r.cli.ServiceInspect(testsupport.Context(t), service)
	if err != nil {
		t.Fatalf("inspect %s: %v", service, err)
	}
	var spec swarm.ServiceSpec
	if err := json.Unmarshal(res.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	spec.TaskTemplate.ContainerSpec.Image = strings.Replace(spec.TaskTemplate.ContainerSpec.Image, newImageTag, oldImageTag, 1)
	if !r.fake.ReplaceServiceSpec(service, spec) {
		t.Fatalf("could not change the service %s", service)
	}
}

// newStage builds three environments on one clock and one rollout database: a swarm with a virtual IP, a standalone host,
// and a swarm that carries TierPlan's own route, all on the version before. Its rows are planned and the run is at stage 2.
func newStage(t *testing.T) *stage {
	t.Helper()
	clock := newManualClock()
	db := storetest.New(t)
	gate := rollout.NewHolds(db, rolloutVersion, slog.New(slog.DiscardHandler)).WithClock(clock)
	s := &stage{t: t, clock: clock, store: rollout.NewStore(db).WithClock(clock)}
	nodes := []string{vipNodeA, vipNodeB}

	// The swarm with the virtual IP, on two nodes.
	alpha := &stageEnv{name: "alpha", helpers: map[string]*dockertest.Fake{}, proxies: &factNodes{rows: []ingresshub.Node{
		factNode("proxy-a", vipNodeA, "node-a", olderVersion), factNode("proxy-b", vipNodeB, "node-b", olderVersion),
	}}}
	engines := map[string]*dockerx.Client{}
	labels := map[string]string{ingress.LabelComponent: ingress.ComponentKeepalived, "com.docker.swarm.service.name": ingress.ServiceNameKeepalived}
	for i, node := range nodes {
		f := dockertest.NewFake(t, dockertest.FakeConfig{Containers: []dockertest.FakeContainer{{
			ID: "ka-" + node, Names: []string{"/ka"}, State: "running", Labels: labels,
		}}})
		cli, err := dockerx.New(f)
		if err != nil {
			t.Fatalf("dockerx.New: %v", err)
		}
		t.Cleanup(func() { _ = cli.Close() })
		alpha.helpers[node], engines[fmt.Sprintf("agent-%d", i+1)] = f, cli
	}
	gateA := &laterHold{}
	managers := &fakeManagers{rows: []envs.ManagerPolicyRow{
		{NodeID: vipNodeA, Hostname: "node-a", State: envs.ManagerAllows}, {NodeID: vipNodeB, Hostname: "node-b", State: envs.ManagerAllows},
	}}
	alpha.managers = managers
	alpha.rig = newRig(t, rigOptions{
		config: func(c *dockertest.FakeConfig) {
			c.TasksFollowWrites = true
			c.NodeRows = []dockertest.FakeNode{
				{ID: vipNodeA, Hostname: "node-a", Role: "manager", Leader: true, Address: "10.9.0.11"},
				{ID: vipNodeB, Hostname: "node-b", Role: "manager", Address: "10.9.0.12"},
			}
		},
		deps: func(d *ingressdeploy.Deps) {
			factDeps(alpha.proxies)(d)
			d.Engine = &stageEngine{Engine: d.Engine, nodes: engines}
			d.Hold, d.Clock, d.Managers = gateA, clock, managers
		},
	})
	alpha.rig.envs.set(func(i *ingressdeploy.EnvInfo) {
		i.Nodes = []ingressdeploy.NodeInfo{
			{SwarmNodeID: vipNodeA, AgentID: "agent-1", Name: "node-a", Role: "manager", Connected: true},
			{SwarmNodeID: vipNodeB, AgentID: "agent-2", Name: "node-b", Role: "manager", Connected: true},
		}
	})
	wantAllDone(t, alpha.rig.enable(ingressdeploy.EnableRequest{}))
	v := &vipEnableRig{rig: alpha.rig, managers: managers}
	wantVIPAllDone(t, v.enableVIP(ingressdeploy.VIPRequest{Address: vipTestAddress}))

	// The standalone host.
	beta := &stageEnv{name: "beta", proxies: &factNodes{rows: []ingresshub.Node{factNode("proxy-host", "", "host-1", olderVersion)}}}
	gateB := &laterHold{}
	beta.standalone = enabledStandaloneRig(t, standaloneRigOptions{deps: func(d *ingressdeploy.Deps) {
		factDeps(beta.proxies)(d)
		d.Hold, d.Clock = gateB, clock
	}})
	beta.rig = beta.standalone.rig
	beta.standalone.change(func(h *hostFixture) {
		h.Proxy.Image = strings.Replace(h.Proxy.Image, newImageTag, oldImageTag, 1)
	})

	// The swarm with TierPlan's own route, which goes last whatever its name.
	own := &stageEnv{name: "aardvark", proxies: &factNodes{rows: []ingresshub.Node{factNode("proxy-1", "node-1", "manager-1", olderVersion)}}}
	gateC := &laterHold{}
	own.rig = enabledRig(t, rigOptions{
		config: func(c *dockertest.FakeConfig) { c.TasksFollowWrites = true },
		deps: func(d *ingressdeploy.Deps) {
			factDeps(own.proxies)(d)
			d.Hold, d.Clock = gateC, clock
		},
	})
	older(t, alpha.rig, ingress.ServiceName)
	older(t, alpha.rig, ingress.ServiceNameKeepalived)
	older(t, own.rig, ingress.ServiceName)
	s.envs = []*stageEnv{alpha, beta, own}
	for _, g := range []*laterHold{gateA, gateB, gateC} {
		g.set(gate)
	}

	ports := envPorts{}
	for _, e := range s.envs {
		ports[e.rig.envID] = e.rig.svc.RolloutPort()
		e.updates = len(e.rig.fake.ServiceUpdates())
		if e.standalone != nil {
			e.deploys = e.standalone.sys.deployCount()
		}
	}
	vlt, err := vault.New(bytes.Repeat([]byte{7}, 32), "test")
	if err != nil {
		t.Fatalf("vault: %v", err)
	}
	s.audit = audit.NewWriter(db, vlt, slog.New(slog.DiscardHandler), clock.Now)
	s.store.WithAudit(s.audit)
	s.c = rollout.NewCoordinator(rollout.Options{Store: s.store, Ingress: ports, Clock: clock, Audit: s.audit})
	s.c.HostsMayConnect()

	// The helpers of the virtual IP have elected a holder and a standby, and the reader has read and settled it.
	for i, node := range nodes {
		state := ingressbundle.VIPStateBackup
		if i == 0 {
			state = ingressbundle.VIPStateMaster
		}
		alpha.helpers[node].AppendLogs("ka-"+node, logLine(t, vipT0, vipStateEvent(node, 1, state, "")))
	}
	s.read()
	clock.advance(3 * time.Second)
	s.read()

	s.plan(alpha, beta, own)
	return s
}

// plan writes the run at stage 2 with a row for every proxy and every keepalived node.
func (s *stage) plan(alpha, beta, own *stageEnv) {
	s.t.Helper()
	ctx := testsupport.Context(s.t)
	at := s.clock.Now()
	var rows []rollout.Row
	add := func(e *stageEnv, kind rollout.Kind, node, image string, serves bool) {
		rows = append(rows, rollout.Row{
			ID: fmt.Sprintf("row-%d", len(rows)+1), RunID: "run-1", Ordinal: int64(len(rows) + 1), EnvID: e.rig.envID,
			EnvName: e.name, Kind: kind, NodeID: node, NodeName: node, State: rollout.StateQueued, ServesTierPlan: serves,
			ToVersion: rolloutVersion, ToImage: image,
		})
	}
	proxy := ingressdeploy.IngressImage(testServerVersion)
	add(own, rollout.KindProxy, "node-1", proxy, true)
	add(beta, rollout.KindProxy, testAgentID, proxy, false)
	for _, node := range []string{vipNodeA, vipNodeB} {
		add(alpha, rollout.KindKeepalived, node, ingressdeploy.KeepalivedImage(testServerVersion), false)
		add(alpha, rollout.KindProxy, node, proxy, false)
	}
	err := s.store.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.store.InsertRun(ctx, tx, rollout.Run{
			ID: "run-1", UpdateID: "update-1", FromVersion: olderVersion, ToVersion: rolloutVersion, State: rollout.RunRunning,
			CreatedAt: at, UpdatedAt: at,
		}); err != nil {
			return err
		}
		for _, row := range rows {
			if err := s.store.InsertRow(ctx, tx, row); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.t.Fatalf("plan the rollout: %v", err)
	}
}

// read takes one pass of the virtual IP reader over every environment that has helpers.
func (s *stage) read() {
	for _, e := range s.envs {
		if e.helpers != nil {
			e.rig.svc.ReadVIPOnce(testsupport.Context(s.t), e.rig.envID)
		}
	}
}

// pass is one turn of the server, a few seconds after the last: the coordinator, every environment's loop and the reader,
// and then what the engines and the nodes make of what was written.
func (s *stage) pass() {
	s.t.Helper()
	s.clock.advance(5 * time.Second)
	if err := s.c.Step(testsupport.Context(s.t)); err != nil {
		s.t.Fatalf("Step: %v", err)
	}
	for _, e := range s.envs {
		e.rig.round()
	}
	for _, e := range s.envs {
		if e.standalone != nil {
			for ; e.deploys < e.standalone.sys.deployCount(); e.deploys++ {
				s.wrote = append(s.wrote, e.name+" project")
				s.onWrite(e, "project")
			}
			continue
		}
		for _, u := range e.rig.fake.ServiceUpdates()[e.updates:] {
			e.updates++
			s.wrote = append(s.wrote, e.name+" "+u.Spec.Name)
			s.onWrite(e, u.Spec.Name)
		}
	}
	s.read()
}

func (s *stage) run() rollout.RunState {
	s.t.Helper()
	run, found, err := s.store.RunByID(testsupport.Context(s.t), nil, "run-1")
	if err != nil || !found {
		s.t.Fatalf("read the run: found %v, %v", found, err)
	}
	return run.State
}

// rows are the rows, each as environment, kind, state, reason and way back.
func (s *stage) rows() []string {
	s.t.Helper()
	rows, err := s.store.Rows(testsupport.Context(s.t), nil, "run-1")
	if err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, strings.Join(strings.Fields(fmt.Sprintf("%s %s %s %s %s", r.EnvName, r.Kind, r.State, r.Reason, r.Rollback)), " "))
	}
	slices.Sort(out)
	return out
}

// creates counts the services each swarm was asked to make.
func (s *stage) creates() (n []int) {
	for _, e := range s.envs {
		n = append(n, len(e.rig.fake.ServiceCreates()))
	}
	return n
}

// TestRolloutStageOnTheSwarm is stage 2 over the production parts: the loop, the gate, the facts, the virtual IP reader
// and the coordinator, with fake engines, the nodes' reports and a clock set by the test.
func TestRolloutStageOnTheSwarm(t *testing.T) {
	proxy, keepalived := ingress.ServiceName, ingress.ServiceNameKeepalived
	good := func(e *stageEnv, service string) {
		if e.standalone == nil {
			e.rig.fake.SetUpdateState(service, "completed", "update completed")
		}
		if service != keepalived {
			e.onVersion(rolloutVersion)
		}
	}

	t.Run("in order to the end", func(t *testing.T) {
		s := newStage(t)
		s.onWrite = good
		creates := s.creates()
		for range 40 {
			if s.run() == rollout.RunDone {
				break
			}
			s.pass()
		}
		for range 3 {
			s.pass()
		}
		want := []string{"alpha " + proxy, "alpha " + keepalived, "beta project", "aardvark " + proxy}
		if !slices.Equal(s.wrote, want) {
			t.Fatalf("the writes = %q, want %q", s.wrote, want)
		}
		if got := s.creates(); !slices.Equal(got, creates) {
			t.Errorf("services created: %v, want none beside %v", got, creates)
		}
		done := []string{
			"aardvark proxy done", "alpha keepalived done", "alpha keepalived done", "alpha proxy done", "alpha proxy done",
			"beta proxy done",
		}
		if got := s.rows(); s.run() != rollout.RunDone || !slices.Equal(got, done) {
			t.Fatalf("the run is %s with %q", s.run(), got)
		}
	})

	t.Run("a proxy whose tasks fail halts everything after it", func(t *testing.T) {
		s := newStage(t)
		s.onWrite = func(e *stageEnv, service string) {
			if e.name != "alpha" || service != proxy {
				t.Errorf("a write of %s in %s", service, e.name)
				return
			}
			// The new task ends at once, and swarm takes the update back.
			wrote := e.rig.fake.ServiceUpdates()
			image := wrote[len(wrote)-1].Spec.TaskTemplate.ContainerSpec.Image
			if !e.rig.fake.RollBackService(service) {
				t.Fatal("could not roll the service back")
			}
			e.rig.fake.SetServiceTasks(service,
				dockertest.FakeServiceTask{Node: vipNodeA, State: "running"},
				dockertest.FakeServiceTask{Node: vipNodeB, State: "running"},
				dockertest.FakeServiceTask{Node: vipNodeA, State: "failed", Desired: "shutdown", Image: image, Err: "task: non-zero exit (1)"},
			)
		}
		creates := s.creates()
		for range 10 {
			s.pass()
		}
		halted := []string{
			"aardvark proxy queued", "alpha keepalived queued", "alpha keepalived queued",
			"alpha proxy failed not_started done", "alpha proxy failed not_started done", "beta proxy queued",
		}
		if got := s.rows(); s.run() != rollout.RunHalted || !slices.Equal(got, halted) {
			t.Fatalf("the run is %s with %q", s.run(), got)
		}
		for range 60 {
			s.clock.advance(time.Minute)
			s.pass()
		}
		if want := []string{"alpha " + proxy}; !slices.Equal(s.wrote, want) {
			t.Fatalf("the writes after an hour = %q, want %q", s.wrote, want)
		}
		if got := s.creates(); !slices.Equal(got, creates) {
			t.Errorf("services created: %v, want none beside %v", got, creates)
		}
		if got := s.rows(); !slices.Equal(got, halted) {
			t.Errorf("after an hour the rows are %q", got)
		}
	})
}

// TestRolloutGoesOnWithoutAManager: a manager without a connected agent keeps the loop from writing keepalived for as long
// as it is away, while the engine answers every read. That is no failure: the part is skipped and the rest goes on (D-10).
func TestRolloutGoesOnWithoutAManager(t *testing.T) {
	proxy := ingress.ServiceName
	s := newStage(t)
	s.onWrite = s.good
	s.envs[0].managers.set([]envs.ManagerPolicyRow{
		{NodeID: vipNodeA, Hostname: "node-a", State: envs.ManagerAllows}, {NodeID: vipNodeB, Hostname: "node-b", State: envs.ManagerAllows},
		{NodeID: "node-away", Hostname: "node-c", State: envs.ManagerUnknown},
	}, nil)
	for range 80 {
		if s.run() == rollout.RunDone {
			break
		}
		s.pass()
	}
	want := []string{
		"aardvark proxy done", "alpha keepalived skipped unreachable", "alpha keepalived skipped unreachable",
		"alpha proxy done", "alpha proxy done", "beta proxy done",
	}
	if got := s.rows(); s.run() != rollout.RunDone || !slices.Equal(got, want) {
		t.Fatalf("the run is %s with %q, want %q", s.run(), got, want)
	}
	if want := []string{"alpha " + proxy, "beta project", "aardvark " + proxy}; !slices.Equal(s.wrote, want) {
		t.Errorf("the writes = %q, want %q", s.wrote, want)
	}
}

// good is what the engines and the nodes make of a write that works.
func (s *stage) good(e *stageEnv, service string) {
	if e.standalone == nil {
		e.rig.fake.SetUpdateState(service, "completed", "update completed")
	}
	if service != ingress.ServiceNameKeepalived {
		e.onVersion(rolloutVersion)
	}
}

// takenBack is a write whose new task ends at once: the swarm takes the update back.
func (s *stage) takenBack(e *stageEnv, service string) {
	s.t.Helper()
	wrote := e.rig.fake.ServiceUpdates()
	image := wrote[len(wrote)-1].Spec.TaskTemplate.ContainerSpec.Image
	if !e.rig.fake.RollBackService(service) {
		s.t.Fatalf("could not roll %s back", service)
	}
	e.rig.fake.SetServiceTasks(service,
		dockertest.FakeServiceTask{Node: vipNodeA, State: "running"},
		dockertest.FakeServiceTask{Node: vipNodeB, State: "running"},
		dockertest.FakeServiceTask{Node: vipNodeA, State: "failed", Desired: "shutdown", Image: image, Err: "task: non-zero exit (1)"},
	)
}

// passes takes passes until the run is in state, and then a few more.
func (s *stage) passes(state rollout.RunState) {
	s.t.Helper()
	for range 40 {
		if s.run() == state {
			break
		}
		s.pass()
	}
	for range 3 {
		s.pass()
	}
	if s.run() != state {
		s.t.Fatalf("the run is %s with %q, want %s", s.run(), s.rows(), state)
	}
}

// tryAgain is an admin's Try again of the one failed part of kind.
func (s *stage) tryAgain(kind rollout.Kind) {
	s.t.Helper()
	ctx := testsupport.Context(s.t)
	rows, err := s.store.Rows(ctx, nil, "run-1")
	if err != nil {
		s.t.Fatal(err)
	}
	i := slices.IndexFunc(rows, func(r rollout.Row) bool { return r.Kind == kind && r.State == rollout.StateFailed })
	if i < 0 {
		s.t.Fatalf("no failed %s: %q", kind, s.rows())
	}
	if err := s.store.Retry(ctx, "run-1", rows[i].ID, rollout.By{Actor: testActor}); err != nil {
		s.t.Fatalf("Retry: %v", err)
	}
}

// TestRolloutTryAgainWritesAgain: after a rollback of the swarm the loop holds the spec for an hour (WR-07). An admin's Try
// again takes the place of that wait, for the part it names: the next pass after the part is opened writes it, and nothing
// is written before the admin asks.
func TestRolloutTryAgainWritesAgain(t *testing.T) {
	proxy, keepalived := ingress.ServiceName, ingress.ServiceNameKeepalived
	for kind, service := range map[rollout.Kind]string{rollout.KindProxy: proxy, rollout.KindKeepalived: keepalived} {
		t.Run(string(kind), func(t *testing.T) {
			s := newStage(t)
			broken := true
			s.onWrite = func(e *stageEnv, written string) {
				if broken && e.name == "alpha" && written == service {
					s.takenBack(e, written)
					return
				}
				s.good(e, written)
			}
			s.passes(rollout.RunHalted)
			before := slices.Clone(s.wrote)
			if n := count(before, "alpha "+service); n != 1 {
				t.Fatalf("the writes = %q, want one of %s", before, service)
			}
			for range 5 {
				s.pass()
			}
			if !slices.Equal(s.wrote, before) {
				t.Fatalf("written without being asked: %q after %q", s.wrote, before)
			}

			broken = false
			asked := s.clock.Now()
			s.tryAgain(kind)
			s.passes(rollout.RunDone)
			if passed := s.clock.Now().Sub(asked); passed >= ingressdeploy.UpdateRetryAfter {
				t.Fatalf("the test took %v, past the hour the loop holds the spec for", passed)
			}
			after := s.wrote[len(before):]
			if len(after) == 0 || after[0] != "alpha "+service || count(after, "alpha "+service) != 1 {
				t.Fatalf("the writes after Try again = %q, want %s of alpha first and once", after, service)
			}
		})
	}
}

func count(list []string, want string) (n int) {
	for _, s := range list {
		if s == want {
			n++
		}
	}
	return n
}

// TestRolloutLostAnswer: a write whose answer did not arrive may have been made. It is not made a second time, also when the
// swarm took it back before the next pass; one that was not made, which the service's version tells, is made (D-29).
func TestRolloutLostAnswer(t *testing.T) {
	for kind, service := range map[rollout.Kind]string{rollout.KindProxy: ingress.ServiceName, rollout.KindKeepalived: ingress.ServiceNameKeepalived} {
		t.Run("taken and rolled back: "+string(kind), func(t *testing.T) {
			s := newStage(t)
			alpha := s.envs[0]
			if !alpha.rig.fake.LoseServiceUpdateAnswers(service, true) {
				t.Fatal("no such service")
			}
			s.onWrite = func(e *stageEnv, written string) {
				if e.name == "alpha" && written == service {
					e.rig.fake.AnswerServiceUpdates(service)
					s.takenBack(e, written)
					return
				}
				s.good(e, written)
			}
			s.passes(rollout.RunHalted)
			if n := count(s.wrote, "alpha "+service); n != 1 {
				t.Fatalf("the writes = %q: %s was written %d times", s.wrote, service, n)
			}
			want := "alpha " + string(kind) + " failed not_started done"
			if !slices.Contains(s.rows(), want) {
				t.Errorf("the rows are %q, want %q", s.rows(), want)
			}
		})

		t.Run("never taken: "+string(kind), func(t *testing.T) {
			s := newStage(t)
			alpha := s.envs[0]
			if !alpha.rig.fake.LoseServiceUpdateAnswers(service, false) {
				t.Fatal("no such service")
			}
			s.onWrite = s.good
			// The loop's pass fails for as long as the answers are lost, and the part is not called failed for it at once.
			for range 8 {
				s.pass()
			}
			if s.run() != rollout.RunRunning || count(s.wrote, "alpha "+service) != 0 {
				t.Fatalf("the run is %s with %q after %q", s.run(), s.rows(), s.wrote)
			}
			alpha.rig.fake.AnswerServiceUpdates(service)
			s.passes(rollout.RunDone)
			if n := count(s.wrote, "alpha "+service); n != 1 {
				t.Fatalf("the writes = %q: %s was written %d times", s.wrote, service, n)
			}
		})
	}

	// The server stopped between the claim and the write: the claim names the version the service still has.
	claimed := func(t *testing.T) *rolloutRig {
		t.Helper()
		r := newRolloutRig(t, true)
		r.plan(rollout.RunRunning, func(row *rollout.Row) { row.State = rollout.StateUpdating })
		gate := r.gate.holds()
		v, err := gate.Held(testsupport.Context(t), r.envID, rollout.KindProxy, "")
		if err != nil {
			t.Fatal(err)
		}
		live, _ := r.service()
		if ok, err := gate.Claim(testsupport.Context(t), v, live.Version); err != nil || !ok {
			t.Fatalf("Claim = %v, %v", ok, err)
		}
		return r
	}
	t.Run("claimed and never written", func(t *testing.T) {
		r := claimed(t)
		r.round()
		r.wantUpdatedOnce()
		r.round()
		r.wantUpdatedOnce()
		if !r.fake.RollBackService(ingress.ServiceName) {
			t.Fatal("could not roll the service back")
		}
		r.quietRounds("after the swarm rolled the write back")
	})
	t.Run("claimed, and the service has moved on since", func(t *testing.T) {
		r := claimed(t)
		if !r.fake.ReplaceServiceSpec(ingress.ServiceName, r.liveSpec()) {
			t.Fatal("could not change the live service")
		}
		r.quietRounds("with a claim of an earlier version")
	})
}

// TestRolloutEndReleasesTheHold: End releases everything at once (D-50). What the swarm took back under the ended rollout is
// written once more on the loop's next pass, without the hour's wait, and when the swarm takes that back too it is waited for
// as ever.
func TestRolloutEndReleasesTheHold(t *testing.T) {
	for kind, service := range map[rollout.Kind]string{rollout.KindProxy: ingress.ServiceName, rollout.KindKeepalived: ingress.ServiceNameKeepalived} {
		t.Run(string(kind), func(t *testing.T) {
			s := newStage(t)
			s.onWrite = func(e *stageEnv, written string) {
				if e.name == "alpha" && written == service {
					s.takenBack(e, written)
					return
				}
				s.good(e, written)
			}
			s.passes(rollout.RunHalted)
			before := slices.Clone(s.wrote)
			for range 5 {
				s.pass()
			}
			if !slices.Equal(s.wrote, before) {
				t.Fatalf("written while halted: %q after %q", s.wrote, before)
			}

			asked := s.clock.Now()
			if err := s.store.End(testsupport.Context(t), "run-1", rollout.By{Actor: testActor}); err != nil {
				t.Fatalf("End: %v", err)
			}
			for range 3 {
				s.pass()
			}
			if n := count(s.wrote[len(before):], "alpha "+service); n != 1 {
				t.Fatalf("after End the writes = %q, want one of %s of alpha", s.wrote[len(before):], service)
			}
			for range 20 {
				s.pass()
			}
			if passed := s.clock.Now().Sub(asked); passed >= ingressdeploy.UpdateRetryAfter {
				t.Fatalf("the test took %v, past the hour the loop holds the spec for", passed)
			}
			if n := count(s.wrote[len(before):], "alpha "+service); n != 1 {
				t.Errorf("taken back again, the writes after End = %q, want still one of %s", s.wrote[len(before):], service)
			}
		})
	}
}
