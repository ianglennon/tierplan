// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The list of what an update covers, over a fleet as a test sets it.

const (
	vipOld = "vip:0.5.0"
	vipNew = "vip:0.5.1"
	// versionFar is one that the target's window does not take, and versionEarly one older than the update message.
	versionFar   = "0.3.0"
	versionEarly = "0.0.9"
)

// worldEnv is one environment as it is.
type worldEnv struct {
	env               FleetEnvironment
	standalone        bool
	readOnly          bool
	proxy, keepalived *worldService // nil is switched off
	agents            AgentFacts
	agentsGone        bool
	// possible is how many nodes could hold the virtual IP.
	possible int
	// hangs makes its hosts answer only when the caller gives up.
	hangs bool
}

type worldService struct {
	facts ServiceFacts
	err   error
	loop  LoopState
}

// world is the fleet, and every port over it. It counts what would change a host.
type world struct {
	envs []*worldEnv

	mu     sync.Mutex
	writes []string
	// entered, when set, is told of every read of agents before it answers, and release holds them back until closed.
	entered chan string
	release chan struct{}
	// hung is told that a host was asked that does not answer.
	hung     chan string
	inFlight int
	most     int
}

func (w *world) planner(clock Clock) *Planner {
	return &Planner{Fleet: w, Ingress: w, Agents: w, Clock: clock}
}

func (w *world) env(id string) *worldEnv {
	i := slices.IndexFunc(w.envs, func(e *worldEnv) bool { return e.env.ID == id })
	if i < 0 {
		return &worldEnv{agentsGone: true}
	}
	return w.envs[i]
}

func (w *world) wrote(what string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, what)
}

func (w *world) Environments(context.Context) ([]FleetEnvironment, error) {
	var out []FleetEnvironment
	for _, e := range w.envs {
		out = append(out, e.env)
	}
	return out, nil
}

func (w *world) ReadOnly(_ context.Context, envID string) (bool, error) {
	return w.env(envID).readOnly, nil
}

func (w *world) Images(string) Images {
	return Images{Proxy: proxyNew, Keepalived: vipNew, Agent: agentNew}
}

func (w *world) service(envID string, kind Kind) *worldService {
	if kind == KindKeepalived {
		return w.env(envID).keepalived
	}
	return w.env(envID).proxy
}

// hang blocks a read of a host that does not answer until the caller gives up.
func (w *world) hang(ctx context.Context, envID string) error {
	select {
	case w.hung <- envID:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

func (w *world) Facts(ctx context.Context, envID string, kind Kind) (ServiceFacts, error) {
	if w.env(envID).hangs {
		return ServiceFacts{}, w.hang(ctx, envID)
	}
	s := w.service(envID, kind)
	return s.facts, s.err
}

func (w *world) Wake(envID string) { w.wrote("wake " + envID) }

func (w *world) Standalone(_ context.Context, envID string) (bool, error) {
	return w.env(envID).standalone, nil
}

func (w *world) LoopState(_ context.Context, envID string, kind Kind, _ time.Time) (LoopState, error) {
	s := w.service(envID, kind)
	if s == nil {
		return LoopOff, nil
	}
	return s.loop, nil
}

func (w *world) Deploying(string) (bool, time.Time) { return false, time.Time{} }

func (w *world) VIPVerdict(_ context.Context, envID string, _ time.Time) (VIPState, error) {
	return VIPState{Possible: w.env(envID).possible}, nil
}

func (w *world) StandaloneImage(context.Context, string, string) (string, string, error) {
	return "", "", nil
}

func (w *world) RollBackStandalone(_ context.Context, envID, _, _ string) (Rollback, error) {
	w.wrote("roll back " + envID)
	return RolledBackDone, nil
}

func (w *world) Swarm(_ context.Context, envID string) (bool, error) {
	return w.env(envID).agents.Swarm, nil
}

func (w *world) AgentFacts(ctx context.Context, envID string) (AgentFacts, error) {
	e := w.env(envID)
	w.mu.Lock()
	w.inFlight++
	w.most = max(w.most, w.inFlight)
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.inFlight--
		w.mu.Unlock()
	}()
	if w.entered != nil {
		w.entered <- envID
	}
	if w.release != nil {
		<-w.release
	}
	switch {
	case e.hangs:
		return AgentFacts{}, w.hang(ctx, envID)
	case e.agentsGone:
		return AgentFacts{}, ErrRemoved
	}
	f := e.agents
	f.Agents = slices.Clone(f.Agents)
	return f, nil
}

func (w *world) Outside(_, version string) Reason {
	switch version {
	case versionFar:
		return ReasonVersionWindow
	case versionEarly:
		return ReasonTooOld
	}
	return ""
}

func (w *world) Sweep(envID string) { w.wrote("sweep " + envID) }

func (w *world) PutBack(_ context.Context, envID, _, _, _ string) error {
	w.wrote("put back " + envID)
	return nil
}

// onNodes is a service on image with a running task on each node, whose proxy is enrolled, connected and on 0.5.0.
func onNodes(image string, nodes ...string) *worldService {
	f := ServiceFacts{ID: "svc", Name: "tierplan-ingress", Version: 7, Image: image, Update: UpdateNone}
	for _, n := range nodes {
		f.Tasks = append(f.Tasks, runs(n, image))
		f.Nodes = append(f.Nodes, NodeFact{
			ID: "p-" + n, SwarmNodeID: n, Name: n, Connected: true, Version: "0.5.0", Ready: true,
		})
	}
	return &worldService{facts: f}
}

// named is an environment of agents.
func named(id, name string) FleetEnvironment {
	return FleetEnvironment{ID: id, Name: name, Agents: true}
}

func managed(agents ...AgentFact) AgentFacts {
	return swarmOf(agentOld, 10, UpdateNone, agents...)
}

func rowText(rows []Row) []string {
	var out []string
	for _, r := range rows {
		out = append(out, strings.Join(strings.Fields(fmt.Sprintf("%s %s %s %s %s",
			r.EnvID, r.Kind, r.NodeID, r.State, r.Reason)), " "))
	}
	return out
}

func entryText(entries []PlanEntry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, strings.Join(strings.Fields(fmt.Sprintf("%s %s %s %s", e.EnvID, e.Kind, e.NodeID, e.Reason)), " "))
	}
	return out
}

func envText(envs []PlanEnvironment) []string {
	var out []string
	for _, e := range envs {
		s := fmt.Sprintf("%s proxies=%d vip=%v agents=%d", e.ID, e.ProxyNodes, e.VIP, e.AgentNodes)
		if e.VIPSingleNode {
			s += " single"
		}
		if e.ServesTierPlan {
			s += " own"
		}
		out = append(out, s)
	}
	return out
}

type planWant struct {
	envs, skipped, manual, rows []string
}

func makePlan(t *testing.T, p *Planner) Plan {
	t.Helper()
	plan, err := p.Plan(testsupport.Context(t), "v0.5.0", "v0.5.1")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return plan
}

func checkPlan(t *testing.T, plan Plan, want planWant) {
	t.Helper()
	for _, c := range []struct {
		what      string
		got, want []string
	}{
		{"environments", envText(plan.Environments), want.envs},
		{"skipped", entryText(plan.Skipped), want.skipped},
		{"manual", entryText(plan.Manual), want.manual},
		{"rows", rowText(plan.Rows), want.rows},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.what, c.got, c.want)
		}
	}
}

// TestPlan: what will be updated, what will be left out and what needs a command, each with its reason (D-08, D-10, D-46).
func TestPlan(t *testing.T) {
	away := onNodes(proxyOld, "n1")
	away.facts.Nodes = append(away.facts.Nodes,
		NodeFact{ID: "p-n2", SwarmNodeID: "n2", Name: "n2", Version: "0.5.0", Away: true},
		NodeFact{SwarmNodeID: "n3", Name: "n3", Away: true}) // away and without a proxy: not one of them
	notEnrolled := onNodes(proxyOld, "n1")
	notEnrolled.facts.Nodes = nil

	for name, c := range map[string]struct {
		envs []*worldEnv
		want planWant
	}{
		"a swarm with proxies, keepalived and agents": {
			envs: []*worldEnv{{
				env: named("s", "Swarm"), proxy: onNodes(proxyOld, "n2", "n1"), keepalived: onNodes(vipOld, "n1", "n2"), possible: 2,
				agents: managed(agentOn("a2", "0.5.0"), agentOn("a1", "0.5.0")),
			}},
			want: planWant{
				envs: []string{"s proxies=2 vip=true agents=2"},
				rows: []string{
					"s proxy n1 queued", "s proxy n2 queued", "s keepalived n1 queued", "s keepalived n2 queued",
					"s agent a1 queued", "s agent a2 queued",
				},
			},
		},
		"one possible keepalived node, and proxies that have the target already": {
			envs: []*worldEnv{{env: named("s", "Swarm"), proxy: onNodes(proxyNew, "n1"), keepalived: onNodes(vipOld, "n1"), possible: 1}},
			want: planWant{
				envs: []string{"s proxies=0 vip=true agents=0 single"},
				rows: []string{"s proxy n1 queued", "s keepalived n1 queued"},
			},
		},
		"a standalone host": {
			envs: []*worldEnv{{
				env: named("h", "Host"), standalone: true, proxy: onNodes(proxyOld, "h1"), agents: hostsOf(agentOn("h1", "0.5.0")),
			}},
			want: planWant{
				envs: []string{"h proxies=1 vip=false agents=1"},
				rows: []string{"h proxy h1 queued", "h agent h1 queued"},
			},
		},
		"the local host, which has no agents": {
			envs: []*worldEnv{{env: FleetEnvironment{ID: "l", Name: "Local"}, standalone: true, proxy: onNodes(proxyOld, "l"), agentsGone: true}},
			want: planWant{envs: []string{"l proxies=1 vip=false agents=0"}, rows: []string{"l proxy l queued"}},
		},
		"ingress off": {
			envs: []*worldEnv{{env: named("s", "Swarm"), agents: managed(agentOn("a1", "0.5.0"))}},
			want: planWant{envs: []string{"s proxies=0 vip=false agents=1"}, rows: []string{"s agent a1 queued"}},
		},
		"nothing behind, so no rows at all": {
			envs: []*worldEnv{{env: named("s", "Swarm"), proxy: onNodes(proxyNew, "n1"), agents: managed(agentOn("a1", "0.5.1"))}},
		},
		"an environment whose service is not there": {
			envs: []*worldEnv{{env: named("s", "Swarm"), proxy: &worldService{facts: ServiceFacts{Update: UpdateNone}}}},
		},
		"an environment that was removed meanwhile": {
			envs: []*worldEnv{{env: named("s", "Swarm"), agentsGone: true}},
		},
		"an environment that is not connected": {
			envs: []*worldEnv{{
				env: named("s", "Swarm"), proxy: &worldService{err: ErrUnreachable}, keepalived: &worldService{err: ErrUnreachable},
				agents: unmanaged(offline("a1"), offline("a2")),
			}},
			want: planWant{
				skipped: []string{"s proxy unreachable", "s agent a1 offline", "s agent a2 offline"},
				rows:    []string{"s proxy skipped unreachable", "s keepalived skipped unreachable", "s agent a1 skipped offline", "s agent a2 skipped offline"},
			},
		},
		"a standalone host that is not connected": {
			envs: []*worldEnv{{env: named("h", "Host"), standalone: true, proxy: &worldService{err: ErrUnreachable}, agents: hostsOf(offline("h1"))}},
			want: planWant{
				skipped: []string{"h proxy unreachable", "h agent h1 offline"},
				rows:    []string{"h proxy h1 skipped unreachable", "h agent h1 skipped offline"},
			},
		},
		"a swarm whose manager does not answer": {
			envs: []*worldEnv{{env: named("s", "Swarm"), agents: unmanaged(agentOn("a1", "0.5.0"), agentOn("a2", "0.5.0"))}},
			want: planWant{
				skipped: []string{"s agent unreachable"},
				rows:    []string{"s agent a1 skipped unreachable", "s agent a2 skipped unreachable"},
			},
		},
		"automatic agent updates off": {
			envs: []*worldEnv{{
				env: named("s", "Swarm"), proxy: onNodes(proxyOld, "n1"), keepalived: onNodes(vipOld, "n1"),
				agents: func() AgentFacts {
					f := managed(agentOn("a1", "0.5.0"), agentOn("a2", "0.5.0"))
					f.AutoUpdateOff = true
					return f
				}(),
			}},
			want: planWant{
				envs:    []string{"s proxies=1 vip=true agents=0"},
				skipped: []string{"s agent auto_off"},
				rows:    []string{"s proxy n1 queued", "s keepalived n1 queued", "s agent a1 skipped auto_off", "s agent a2 skipped auto_off"},
			},
		},
		"agents that are not sent an update": {
			envs: []*worldEnv{{
				env: named("s", "Swarm"),
				agents: managed(
					agentOn("a-far", versionFar).with(func(a *AgentFact) { a.Connected = false }),
					agentOn("b-early", versionEarly),
					agentOn("c-forbids", "0.5.0").with(func(a *AgentFact) { a.SelfUpdate = false }),
					offline("d-away"),
					agentOn("e-current", "0.5.1"),
					agentOn("f-behind", "0.5.0"),
				),
			}},
			want: planWant{
				envs:    []string{"s proxies=0 vip=false agents=1"},
				skipped: []string{"s agent d-away offline"},
				manual:  []string{"s agent a-far version_window", "s agent b-early too_old", "s agent c-forbids self_update_off"},
				rows: []string{
					"s agent a-far manual version_window", "s agent b-early manual too_old", "s agent c-forbids manual self_update_off",
					"s agent d-away skipped offline", "s agent e-current queued", "s agent f-behind queued",
				},
			},
		},
		"a host that TierPlan may not write to": {
			envs: []*worldEnv{{env: named("s", "Swarm"), readOnly: true, proxy: onNodes(proxyOld, "n1", "n2"), keepalived: onNodes(vipOld, "n1")}},
			want: planWant{
				manual: []string{"s proxy not_allowed"},
				rows:   []string{"s proxy n1 manual not_allowed", "s proxy n2 manual not_allowed", "s keepalived n1 manual not_allowed"},
			},
		},
		"a host that refuses the read": {
			envs: []*worldEnv{{env: named("s", "Swarm"), proxy: &worldService{err: ErrNotAllowed}}},
			want: planWant{manual: []string{"s proxy not_allowed"}, rows: []string{"s proxy manual not_allowed"}},
		},
		"privileged services refused": {
			envs: []*worldEnv{{
				env: named("s", "Swarm"), proxy: onNodes(proxyOld, "n1"),
				keepalived: &worldService{facts: onNodes(vipOld, "n1").facts, loop: LoopNotAllowed},
			}},
			want: planWant{
				envs:   []string{"s proxies=1 vip=false agents=0"},
				manual: []string{"s keepalived not_allowed"},
				rows:   []string{"s proxy n1 queued", "s keepalived n1 manual not_allowed"},
			},
		},
		"a proxy node that is away": {
			envs: []*worldEnv{{env: named("s", "Swarm"), proxy: away}},
			want: planWant{
				envs:    []string{"s proxies=1 vip=false agents=0"},
				skipped: []string{"s proxy n2 offline"},
				rows:    []string{"s proxy n1 queued", "s proxy n2 skipped offline"},
			},
		},
		"a node that runs the proxy without having enrolled": {
			envs: []*worldEnv{{env: named("s", "Swarm"), proxy: notEnrolled}},
			want: planWant{envs: []string{"s proxies=1 vip=false agents=0"}, rows: []string{"s proxy n1 queued"}},
		},
		"the environment with TierPlan's own route goes last with its proxies": {
			envs: []*worldEnv{
				{
					env:   FleetEnvironment{ID: "a", Name: "alpha", Agents: true, ServesTierPlan: true},
					proxy: onNodes(proxyOld, "n1"), agents: managed(agentOn("a1", "0.5.0")),
				},
				{env: named("b", "Beta"), proxy: onNodes(proxyOld, "n2"), agents: managed(agentOn("b1", "0.5.0"))},
			},
			want: planWant{
				envs: []string{"b proxies=1 vip=false agents=1", "a proxies=1 vip=false agents=1 own"},
				rows: []string{"b proxy n2 queued", "a proxy n1 queued", "a agent a1 queued", "b agent b1 queued"},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := &world{envs: c.envs}
			plan := makePlan(t, w.planner(&handClock{now: begin}))
			checkPlan(t, plan, c.want)
			if plan.From != "v0.5.0" || plan.To != "v0.5.1" {
				t.Errorf("the versions are %s and %s", plan.From, plan.To)
			}
		})
	}

	t.Run("what the rows hold", func(t *testing.T) {
		w := &world{envs: []*worldEnv{{
			env:   FleetEnvironment{ID: "s", Name: "Swarm", Agents: true, ServesTierPlan: true},
			proxy: onNodes(proxyOld, "n1"), agents: managed(agentOn("a1", "0.5.0")),
		}}}
		plan := makePlan(t, w.planner(&handClock{now: begin}))
		want := []Row{
			{
				EnvID: "s", EnvName: "Swarm", Kind: KindProxy, NodeID: "n1", NodeName: "n1", State: StateQueued,
				ServiceName: "tierplan-ingress", ConnectedBefore: true, ServesTierPlan: true, FromVersion: "0.5.0",
				ToVersion: "v0.5.1", ToImage: proxyNew,
			},
			{
				EnvID: "s", EnvName: "Swarm", Kind: KindAgent, NodeID: "a1", NodeName: "a1", State: StateQueued,
				ConnectedBefore: true, ServesTierPlan: true, FromVersion: "0.5.0", ToVersion: "v0.5.1", ToImage: agentNew,
			},
		}
		if !slices.Equal(plan.Rows, want) {
			t.Errorf("rows:\n got %+v\nwant %+v", plan.Rows, want)
		}
		if len(plan.Environments) != 1 || plan.Environments[0].Name != "Swarm" {
			t.Errorf("the environments are %+v", plan.Environments)
		}
	})

	t.Run("an environment that does not answer in time", func(t *testing.T) {
		w := &world{hung: make(chan string, 1), entered: make(chan string, 64)}
		w.envs = append(w.envs, &worldEnv{
			env: named("z", "Zulu"), hangs: true,
			proxy: &worldService{}, keepalived: &worldService{},
		})
		var others []string
		for i := range 2 * planAtOnce {
			id := fmt.Sprintf("e%02d", i)
			w.envs = append(w.envs, &worldEnv{env: named(id, id), agents: managed(agentOn("a-"+id, "0.5.0"))})
			others = append(others, id)
		}
		clock := &limitClock{}
		done := make(chan Plan, 1)
		go func() {
			plan, err := w.planner(clock).Plan(testsupport.Context(t), "v0.5.0", "v0.5.1")
			if err != nil {
				t.Errorf("Plan: %v", err)
			}
			done <- plan
		}()
		// Every other environment is read while the one hangs.
		waitFor(t, w.hung)
		for range len(w.envs) {
			waitFor(t, w.entered)
		}
		clock.fire(t, planReadLimit)
		plan := waitFor(t, done)
		if len(plan.Environments) != len(others) {
			t.Errorf("%d environments are updated, want %d", len(plan.Environments), len(others))
		}
		if got, want := entryText(plan.Skipped), []string{"z proxy unreachable"}; !slices.Equal(got, want) {
			t.Errorf("skipped %q, want %q", got, want)
		}
		var hung []string
		for _, r := range plan.Rows {
			if r.EnvID == "z" {
				hung = append(hung, strings.Join(strings.Fields(fmt.Sprintf("%s %s %s %s", r.Kind, r.NodeID, r.State, r.Reason)), " "))
			}
		}
		want := []string{"proxy skipped unreachable", "keepalived skipped unreachable", "agent skipped unreachable"}
		if !slices.Equal(hung, want) {
			t.Errorf("the rows of the hung environment are %q, want %q", hung, want)
		}
	})

	t.Run("eight environments at once", func(t *testing.T) {
		w := &world{entered: make(chan string, 64), release: make(chan struct{})}
		for i := range 2*planAtOnce + 1 {
			id := fmt.Sprintf("e%02d", i)
			w.envs = append(w.envs, &worldEnv{env: named(id, id), agents: managed(agentOn("a-"+id, "0.5.0"))})
		}
		done := make(chan error, 1)
		go func() {
			_, err := w.planner(&handClock{now: begin}).Plan(testsupport.Context(t), "v0.5.0", "v0.5.1")
			done <- err
		}()
		for range planAtOnce {
			waitFor(t, w.entered)
		}
		close(w.release)
		if err := waitFor(t, done); err != nil {
			t.Fatal(err)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.most != planAtOnce {
			t.Errorf("%d environments were asked at once, want %d", w.most, planAtOnce)
		}
	})
}

// limitClock hands out timers that a test fires.
type limitClock struct {
	handClock
	mu     sync.Mutex
	timers []chan time.Time
	asked  []time.Duration
}

func (c *limitClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.timers, c.asked = append(c.timers, ch), append(c.asked, d)
	return ch
}

// fire ends every timer armed so far for d. Beside those only the limit on the whole list is armed, which stays.
func (c *limitClock) fire(t *testing.T, d time.Duration) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, ch := range c.timers {
		switch c.asked[i] {
		case d:
			ch <- begin
		case planAllLimit:
		default:
			t.Errorf("a timer of %v was armed, want %v", c.asked[i], d)
		}
	}
}

// waitFor takes the next value of ch, and fails when the test's time is up first.
func waitFor[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	ctx := testsupport.Context(t)
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal("waited in vain")
		var none T
		return none
	}
}

// TestPlanOnlyReads: making the list changes nothing on any host.
func TestPlanOnlyReads(t *testing.T) {
	w := &world{envs: []*worldEnv{
		{
			env: named("s", "Swarm"), proxy: onNodes(proxyOld, "n1"), keepalived: onNodes(vipOld, "n1"), possible: 1,
			agents: managed(agentOn("a1", "0.5.0"), offline("a2")),
		},
		{env: named("h", "Host"), standalone: true, proxy: onNodes(proxyOld, "h1"), agents: hostsOf(agentOn("h1", "0.5.0"))},
		{env: named("u", "Unreached"), proxy: &worldService{err: ErrUnreachable}, agents: unmanaged(offline("u1"))},
	}}
	plan := makePlan(t, w.planner(&handClock{now: begin}))
	if len(plan.Rows) == 0 || len(plan.Environments) == 0 || len(plan.Skipped) == 0 {
		t.Fatalf("the list is %+v: the fleet was not read", plan)
	}
	if len(w.writes) != 0 {
		t.Errorf("making the list wrote: %v", w.writes)
	}
}

// TestPlanOfNothing: an install with neither proxies nor agents has an empty list, and the update is the server's alone.
func TestPlanOfNothing(t *testing.T) {
	for name, envs := range map[string][]*worldEnv{
		"no environment":              nil,
		"neither proxies nor agents":  {{env: FleetEnvironment{ID: "l", Name: "Local"}, agentsGone: true}},
		"an environment without both": {{env: named("s", "Swarm"), agents: managed()}},
	} {
		t.Run(name, func(t *testing.T) {
			w := &world{envs: envs}
			plan := makePlan(t, w.planner(&handClock{now: begin}))
			if len(plan.Environments)+len(plan.Skipped)+len(plan.Manual)+len(plan.Rows) != 0 {
				t.Errorf("the list is %+v, want an empty one", plan)
			}
		})
	}
}
