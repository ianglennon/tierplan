// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A restart after every transition (D-29, D-35). The hosts answer from their own state, which a restart does not touch.
// The drivers, the gate and the database are the real ones; the ensure loop and the agent updater are played.

// The fleet: the swarm "alpha" with two nodes, its proxies, keepalived and agents; the standalone host "beta" with a proxy
// and an agent; and the standalone host "gamma", which is away and whose proxy the start of the update skipped.
const (
	swarmEnv = "a"
	hostEnv  = "b"
	awayEnv  = "c"
)

// restartTick is how far the clock moves between two passes.
const restartTick = 30 * time.Second

// rsvc is one service, or the proxy's container of a standalone host, as it is.
type rsvc struct {
	image   string
	version uint64
	update  UpdateState
}

type hosts struct {
	t     *testing.T
	r     *machineRig
	proxy map[string]*rsvc
	vip   *rsvc
	// agents is the swarm's agent service, and hostAgent the version of the agent of the standalone host.
	agents    rsvc
	hostAgent string
	// broken is what never comes up healthy on the new image: "b/proxy" or "a/agent".
	broken map[string]bool
	// log is every write and every message, in their order.
	log []string
	// claimed is told of every claim a writer took, and acted of every write and message.
	claimed func(what string)
	acted   func()
}

func newHosts(t *testing.T, r *machineRig) *hosts {
	return &hosts{
		t: t, r: r,
		proxy:     map[string]*rsvc{swarmEnv: {image: proxyOld, version: 7, update: UpdateNone}, hostEnv: {image: proxyOld, update: UpdateNone}},
		vip:       &rsvc{image: keepalivedOld, version: 9, update: UpdateNone},
		agents:    rsvc{image: agentOld, version: 11, update: UpdateNone},
		hostAgent: "0.5.0",
		broken:    map[string]bool{},
		claimed:   func(string) {},
		acted:     func() {},
	}
}

func (h *hosts) did(what string) {
	h.log = append(h.log, what)
	h.acted()
}

func (h *hosts) service(envID string, kind Kind) *rsvc {
	if kind == KindKeepalived {
		return h.vip
	}
	return h.proxy[envID]
}

func versionOf(image string) string {
	if SameImage(image, proxyNew) || SameImage(image, keepalivedNew) || SameImage(image, agentNew) {
		return "0.5.1"
	}
	return "0.5.0"
}

func nodesOf(envID string) []string {
	if envID == swarmEnv {
		return []string{"s-a1", "s-a2"}
	}
	return []string{"b1"}
}

func (h *hosts) Facts(_ context.Context, envID string, kind Kind) (ServiceFacts, error) {
	s := h.service(envID, kind)
	f := ServiceFacts{ID: "svc", Name: "tierplan-" + string(kind), Version: s.version, Image: s.image, Update: s.update}
	healthy := !h.broken[envID+"/"+string(kind)] || versionOf(s.image) != "0.5.1"
	for _, n := range nodesOf(envID) {
		f.Tasks = append(f.Tasks, runs(n, s.image))
		f.Nodes = append(f.Nodes, NodeFact{ID: n, SwarmNodeID: n, Name: n, Connected: healthy, Version: "v" + versionOf(s.image), Ready: healthy})
	}
	return f, nil
}

func (h *hosts) Wake(string) {}

func (h *hosts) Standalone(_ context.Context, envID string) (bool, error) {
	return envID != swarmEnv, nil
}

func (h *hosts) LoopState(context.Context, string, Kind, time.Time) (LoopState, error) {
	return LoopQuiet, nil
}

func (h *hosts) Deploying(string) (bool, time.Time) { return false, time.Time{} }

func (h *hosts) VIPVerdict(context.Context, string, time.Time) (VIPState, error) {
	return VIPState{Known: true, Holder: "s-a1", Standby: "s-a2", HolderSettled: true, Heard: true, Possible: 2}, nil
}

func (h *hosts) StandaloneImage(_ context.Context, envID, _ string) (string, string, error) {
	return h.proxy[envID].image, digestA, nil
}

func (h *hosts) RollBackStandalone(_ context.Context, envID, _, previous string) (Rollback, error) {
	if s := h.proxy[envID]; !SameImage(s.image, previous) {
		s.image = previous
		h.did("put back " + envID + "/proxy")
	}
	return RolledBackDone, nil
}

func (h *hosts) Swarm(_ context.Context, envID string) (bool, error) { return envID == swarmEnv, nil }

func (h *hosts) AgentFacts(_ context.Context, envID string) (AgentFacts, error) {
	switch envID {
	case swarmEnv:
		v := versionOf(h.agents.image)
		if h.agents.update == UpdatePaused {
			v = "0.5.0" // the old tasks still run
		}
		f := swarmOf(h.agents.image, h.agents.version, h.agents.update, agentOn("a1", v), agentOn("a2", v))
		if h.agents.update == UpdatePaused {
			f.Service.Tasks = []TaskFact{
				{NodeID: "s-a1", Image: agentNew, State: TaskExited, Started: true},
				runs("s-a1", agentOld), runs("s-a2", agentOld),
			}
		}
		return f, nil
	case hostEnv:
		return hostsOf(agentOn("b1", h.hostAgent)), nil
	}
	return hostsOf(offline("c1")), nil
}

func (h *hosts) Outside(string, string) Reason { return "" }

// Sweep is the updater: where an agent is behind and the gate opens the part once, it claims the write and sends. A swarm's
// manager writes the service at once, and a standalone host's agent replaces itself at once.
func (h *hosts) Sweep(envID string) {
	key := ""
	switch {
	case envID == swarmEnv && versionOf(h.agents.image) != "0.5.1":
	case envID == hostEnv && h.hostAgent != "0.5.1":
		key = "b1"
	default:
		return
	}
	ctx := testsupport.Context(h.t)
	holds := h.holds()
	v, err := holds.Held(ctx, envID, KindAgent, key)
	if err != nil {
		h.t.Fatal(err)
	}
	if v.Held {
		return
	}
	ok, err := holds.Claim(ctx, v, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	if !ok {
		return
	}
	h.claimed("claim " + envID + "/agent")
	if envID == hostEnv {
		h.hostAgent = "0.5.1"
	} else {
		h.agents.image, h.agents.version, h.agents.update = agentNew, h.agents.version+1, UpdateCompleted
		if h.broken[envID+"/agent"] {
			h.agents.update = UpdatePaused
		}
	}
	h.did("update " + envID + "/agent")
}

// PutBack sends the swarm's agents the image they had.
func (h *hosts) PutBack(_ context.Context, envID, _, image, _ string) error {
	h.agents.image, h.agents.version, h.agents.update = image, h.agents.version+1, UpdateCompleted
	h.did("put back " + envID + "/agent")
	return nil
}

func (h *hosts) holds() *Holds {
	return NewHolds(h.r.db, "v0.5.1", slog.New(slog.DiscardHandler)).WithClock(h.r.clock)
}

// loop is a round of the ensure loop: what is not on this server's image is written when the gate lets it, under a claim
// where the gate gives one write.
func (h *hosts) loop() {
	ctx := testsupport.Context(h.t)
	for _, at := range []struct {
		envID  string
		kind   Kind
		target string
	}{{swarmEnv, KindProxy, proxyNew}, {swarmEnv, KindKeepalived, keepalivedNew}, {hostEnv, KindProxy, proxyNew}} {
		s := h.service(at.envID, at.kind)
		if SameImage(s.image, at.target) {
			continue
		}
		holds := h.holds()
		v, err := holds.Held(ctx, at.envID, at.kind, "")
		if err != nil {
			h.t.Fatal(err)
		}
		unmade := v.Unmade(s.version)
		if v.HeldFor(false) && !unmade {
			continue
		}
		if v.Once && !unmade {
			ok, err := holds.Claim(ctx, v, s.version)
			if err != nil {
				h.t.Fatal(err)
			}
			if !ok {
				continue
			}
			h.claimed("claim " + at.envID + "/" + string(at.kind))
		}
		s.image = at.target
		if at.envID == swarmEnv {
			s.version, s.update = s.version+1, UpdateCompleted
		}
		h.did("write " + at.envID + "/" + string(at.kind))
	}
}

// restartRows are the rows as the start of an update writes them.
func restartRows() []Row {
	rows := fleet(
		site{id: swarmEnv, name: "alpha", proxies: []string{"s-a1", "s-a2"}, vips: []string{"s-a1", "s-a2"}, agents: []string{"a1", "a2"}},
		site{id: hostEnv, name: "beta", proxies: []string{"b1"}, agents: []string{"b1"}},
		site{id: awayEnv, name: "gamma", proxies: []string{"c1"}, agents: []string{"c1"}},
	)
	images := map[Kind]string{KindProxy: proxyNew, KindKeepalived: keepalivedNew, KindAgent: agentNew}
	for i := range rows {
		r := &rows[i]
		r.ToImage, r.ConnectedBefore = images[r.Kind], r.EnvID != awayEnv
		if r.Kind == KindAgent {
			r.FromVersion = "0.5.0"
		}
		if r.EnvID == awayEnv && r.Kind == KindProxy {
			r.State, r.Reason = StateSkipped, ReasonUnreachable
		}
	}
	return rows
}

var errDied = errors.New("the server died")

// death stops the process at the commit of number at: before the act that follows it, or right after that act.
type death struct {
	at    int
	after bool

	commits int
	armed   bool
	// what names the writer's claim the process died at, empty for a commit of the coordinator.
	what string
}

func (d *death) commit(what string) {
	d.commits++
	if d.commits != d.at {
		return
	}
	d.what = what
	if !d.after {
		panic(errDied)
	}
	d.armed = true
}

func (d *death) act() {
	if d.armed {
		d.armed = false
		panic(errDied)
	}
}

// lived runs f and reports whether the process came through it.
func lived(f func()) (ok bool) {
	defer func() {
		if p := recover(); p != nil {
			if err, died := p.(error); !died || !errors.Is(err, errDied) {
				panic(p)
			}
		}
	}()
	f()
	return true
}

// ran is what a rollout came to.
type ran struct {
	run  RunState
	rows []string
	log  []string
}

// play runs the rollout over a new fleet to its end, on the rig's database, with a process that dies as d says and another
// that takes its place.
func play(t *testing.T, r *machineRig, d *death, broken ...string) ran {
	t.Helper()
	h := newHosts(t, r)
	for _, b := range broken {
		h.broken[b] = true
	}
	r.s.committed = nil
	r.plan(t, aRun(RunRunning), restartRows()...)
	r.options.drivers, r.options.Ingress, r.options.Agents = nil, h, h
	r.restart()
	r.s.committed = func() { d.commit("") }
	h.claimed, h.acted = d.commit, d.act

	ctx := testsupport.Context(t)
	quiet := 0
	for range 200 {
		alive := lived(func() {
			r.clock.advance(restartTick)
			if err := r.c.Step(ctx); err != nil {
				t.Fatalf("Step: %v", err)
			}
			h.loop()
			d.act() // a commit that no act followed
		})
		if !alive {
			r.clock.advance(time.Second) // no process is back in the instant it died
			r.restart()
			continue
		}
		if quiet = map[bool]int{true: quiet + 1, false: 0}[nothingLeft(r.run(t), r.rows(t))]; quiet > 10 {
			return ran{run: r.run(t).State, rows: ended(r.rows(t)), log: h.log}
		}
	}
	t.Fatalf("no end: the run is %s with %q after %q", r.run(t).State, ended(r.rows(t)), h.log)
	return ran{}
}

// nothingLeft says that nothing is left to do.
func nothingLeft(run Run, rows []Row) bool {
	if run.State == RunDone {
		return true
	}
	return run.State == RunHalted && !slices.ContainsFunc(rows, func(r Row) bool {
		return isUnderWay(r) || (r.State == StateFailed && r.Rollback == "")
	})
}

// ended is each row of a run as it was left: environment, kind, node, state, reason and way back.
func ended(rows []Row) []string {
	var out []string
	for _, r := range rows {
		out = append(out, strings.Join(strings.Fields(fmt.Sprintf("%s %s %s %s %s %s", r.EnvID, r.Kind, r.NodeID, r.State, r.Reason, r.Rollback)), " "))
	}
	return out
}

// byEnvironment puts the messages to agents in the order of their environments: two go at once (D-12), and which is first
// says nothing. What is written one at a time keeps its order.
func byEnvironment(log []string) []string {
	var agents, rest []string
	for _, l := range log {
		if strings.HasSuffix(l, "/agent") {
			agents = append(agents, l)
		} else {
			rest = append(rest, l)
		}
	}
	slices.SortStableFunc(agents, func(a, b string) int {
		return strings.Compare(a[strings.LastIndex(a, " "):], b[strings.LastIndex(b, " "):])
	})
	return append(rest, agents...)
}

func without(list []string, gone string) []string {
	return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return s == gone })
}

// onceEach fails when a write or a message was made twice.
func onceEach(t *testing.T, when string, log []string) {
	t.Helper()
	for i, l := range log {
		if slices.Contains(log[i+1:], l) {
			t.Fatalf("%s: %q twice in %q", when, l, log)
		}
	}
}

func says(rows []string, envID string, kind Kind, node, want string) []string {
	out := slices.Clone(rows)
	prefix := envID + " " + string(kind) + " " + node + " "
	for i := range out {
		if strings.HasPrefix(out[i], prefix) {
			out[i] = prefix + want
		}
	}
	return out
}

// The one commit after which a server that dies cannot tell what became of a write: a standalone host's agent has no
// version index, and one that was sent the message goes on by itself. So the claim stays, the message is not sent again,
// and the part runs into its limit (every doubt counts as sent).
const unprovable = "claim b/agent"

// TestRestartAfterEveryTransition: a rollout whose server dies at any of its commits, before or right after what follows
// it, ends as an undisturbed one: the same states, the same writes and messages, each made once.
func TestRestartAfterEveryTransition(t *testing.T) {
	r := newMachineRig(t)
	undisturbed := &death{}
	want := play(t, r, undisturbed)
	if want.run != RunDone {
		t.Fatalf("undisturbed: the run is %s with %q", want.run, want.rows)
	}
	onceEach(t, "undisturbed", want.log)
	if got := len(want.log); got != 5 {
		t.Fatalf("undisturbed: %d writes and messages, want 5: %q", got, want.log)
	}
	// Three parts go one after another, each opened, claimed, verifying and done; the two of agents are opened and
	// verified and finished together at the least, each claimed by itself.
	const least = 3*4 + 5
	t.Logf("commits: %d", undisturbed.commits)
	if undisturbed.commits < least {
		t.Fatalf("the rollout went through %d commits, its rows need %d", undisturbed.commits, least)
	}

	unproven := 0
	for at := 1; at <= undisturbed.commits; at++ {
		for _, after := range []bool{false, true} {
			d := &death{at: at, after: after}
			got := play(t, r, d)
			when := fmt.Sprintf("death at commit %d, after the act %v (%s)", at, after, d.what)
			onceEach(t, when, got.log)
			run, rows, log := want.run, want.rows, want.log
			if !after && d.what == unprovable {
				unproven++
				run, rows = RunHalted, says(rows, hostEnv, KindAgent, "b1", "failed timeout done")
				log = without(log, "update b/agent")
			}
			if got.run != run || !slices.Equal(got.rows, rows) || !slices.Equal(byEnvironment(got.log), byEnvironment(log)) {
				t.Fatalf("%s:\n run %s rows %q\n log %q\nwant %s rows %q\n log %q", when, got.run, got.rows, got.log, run, rows, log)
			}
		}
	}
	if unproven != 1 {
		t.Errorf("%d deaths between the claim and the message of the standalone agent, want 1", unproven)
	}
}

// TestRestartDuringAFailure: a rollout that halts does so wherever the server dies, with the way back made once or found
// made, and nothing else opened.
func TestRestartDuringAFailure(t *testing.T) {
	for _, c := range []struct {
		broken, part string
		// writes and messages of the undisturbed run.
		want []string
	}{
		{broken: "b/proxy", want: []string{"write a/proxy", "write a/keepalived", "write b/proxy", "put back b/proxy"}},
		{broken: "a/agent", want: []string{
			"write a/proxy", "write a/keepalived", "write b/proxy", "update a/agent", "update b/agent", "put back a/agent",
		}},
	} {
		t.Run(c.broken, func(t *testing.T) {
			r := newMachineRig(t)
			undisturbed := &death{}
			want := play(t, r, undisturbed, c.broken)
			if want.run != RunHalted || !slices.Equal(want.log, c.want) {
				t.Fatalf("undisturbed: the run is %s after %q, want halted after %q", want.run, want.log, c.want)
			}
			t.Logf("commits: %d", undisturbed.commits)
			agents := c.broken == "a/agent"
			neverSent := 0
			for at := 1; at <= undisturbed.commits; at++ {
				for _, after := range []bool{false, true} {
					d := &death{at: at, after: after}
					got := play(t, r, d, c.broken)
					when := fmt.Sprintf("death at commit %d, after the act %v (%s)", at, after, d.what)
					onceEach(t, when, got.log)
					rows, log := want.rows, want.log
					if !after && d.what == unprovable {
						rows = says(rows, hostEnv, KindAgent, "b1", "failed timeout done")
						log = without(log, "update b/agent")
					}
					// Where a waits out the settling time for its message to be sent again, b is through meanwhile, and gamma's
					// agent, the next in turn, is looked at before anything has failed. Nothing is sent to it.
					if agents && !after && d.what == "claim a/agent" {
						rows = says(rows, awayEnv, KindAgent, "c1", "skipped offline")
					}
					// A process that died between the claim of the way back and its message sends nothing, and says so: not done.
					if agents && !slices.Contains(got.log, "put back a/agent") {
						neverSent++
						if after {
							t.Fatalf("%s: no way back was sent: %q", when, got.log)
						}
						for _, n := range []string{"a1", "a2"} {
							rows = says(rows, swarmEnv, KindAgent, n, "failed not_started not_done")
						}
						log = without(log, "put back a/agent")
					}
					if got.run != RunHalted || !slices.Equal(got.rows, rows) || !slices.Equal(byEnvironment(got.log), byEnvironment(log)) {
						t.Fatalf("%s:\n run %s rows %q\n log %q\nwant halted rows %q\n log %q", when, got.run, got.rows, got.log, rows, log)
					}
				}
			}
			if agents && neverSent == 0 {
				t.Error("no death fell between the claim of the way back and its message")
			}
		})
	}
}

// TestClaimWithoutAWrite: a claim of an earlier process whose write never happened is given back, or made good, where the
// host can show that: a service at the version index on record, or a standalone proxy not on the image. Where the index
// moved on, or where there is none to show anything, it stands.
func TestClaimWithoutAWrite(t *testing.T) {
	for _, c := range []struct {
		name  string
		envID string
		kind  Kind
		// claimedAt is the version index on record, and ofThisProcess a claim taken after the process started.
		claimedAt     uint64
		ofThisProcess bool
		want          []string
	}{
		{name: "swarm proxy at the live version", envID: swarmEnv, kind: KindProxy, claimedAt: 7, want: []string{"write a/proxy"}},
		{name: "swarm proxy that moved on", envID: swarmEnv, kind: KindProxy, claimedAt: 6},
		{name: "keepalived at the live version", envID: swarmEnv, kind: KindKeepalived, claimedAt: 9, want: []string{"write a/keepalived"}},
		{name: "swarm agents at the live version", envID: swarmEnv, kind: KindAgent, claimedAt: 11, want: []string{"update a/agent"}},
		{name: "swarm agents that moved on", envID: swarmEnv, kind: KindAgent, claimedAt: 10},
		{name: "swarm agents, claimed by this process", envID: swarmEnv, kind: KindAgent, claimedAt: 11, ofThisProcess: true},
		{name: "standalone proxy not on the image", envID: hostEnv, kind: KindProxy, want: []string{"write b/proxy"}},
		{name: "standalone proxy, claimed by this process", envID: hostEnv, kind: KindProxy, ofThisProcess: true},
		{name: "standalone agent", envID: hostEnv, kind: KindAgent},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newMachineRig(t)
			h := newHosts(t, r)
			// Everything but the case's part is on the new version already, so that it alone is there to write.
			for envID, s := range h.proxy {
				if envID != c.envID || c.kind != KindProxy {
					s.image = proxyNew
				}
			}
			if c.kind != KindKeepalived {
				h.vip.image = keepalivedNew
			}
			r.options.drivers, r.options.Ingress, r.options.Agents = nil, h, h
			sentAt := begin
			r.clock.advance(time.Second)
			if c.ofThisProcess {
				sentAt = r.clock.Now().Add(time.Second)
			}
			var rows []Row
			for _, row := range restartRows() {
				if row.EnvID == c.envID && row.Kind == c.kind {
					row.State, row.StartedAt, row.SentAt, row.ServiceVersion = StateUpdating, begin, sentAt, c.claimedAt
					row.FromImage = map[Kind]string{KindProxy: proxyOld, KindKeepalived: keepalivedOld, KindAgent: agentOld}[c.kind]
					rows = append(rows, row)
				}
			}
			r.plan(t, aRun(RunRunning), rows...)
			r.restart()
			for range 60 {
				r.clock.advance(restartTick)
				r.step(t)
				h.loop()
			}
			if !slices.Equal(h.log, c.want) {
				t.Errorf("writes and messages %q, want %q; the rows are %q", h.log, c.want, ended(r.rows(t)))
			}
			wantRun := RunDone
			if c.want == nil {
				wantRun = RunHalted
			}
			if got := r.run(t).State; got != wantRun {
				t.Errorf("the run is %s with %q, want %s", got, ended(r.rows(t)), wantRun)
			}
		})
	}
}

// TestLimitsAcrossARestart: time in which no server ran does not count against a part. Its limit runs from the later of
// what it is counted from and the start of this process.
func TestLimitsAcrossARestart(t *testing.T) {
	// opened is a rig whose standalone proxy is opened at begin, with a loop that never writes it.
	opened := func(t *testing.T) *machineRig {
		t.Helper()
		r := newMachineRig(t)
		h := newHosts(t, r)
		r.options.drivers, r.options.Ingress = nil, h
		r.restart()
		var rows []Row
		for _, row := range restartRows() {
			if row.EnvID == hostEnv && row.Kind == KindProxy {
				rows = append(rows, row)
			}
		}
		r.plan(t, aRun(RunRunning), rows...)
		r.step(t)
		r.want(t, "opened", KindProxy, "updating")
		return r
	}
	t.Run("a part opened before the server was down", func(t *testing.T) {
		r := opened(t)
		r.clock.advance(time.Hour)
		r.restart()
		born := r.clock.Now()
		for _, d := range []time.Duration{0, SettleAfterStart, ProxyStandalone - time.Second} {
			r.at(t, born, d)
			r.want(t, fmt.Sprintf("%v after the start", d), KindProxy, "updating")
		}
		r.at(t, born, ProxyStandalone)
		r.want(t, "a limit after the start", KindProxy, "failed timeout done")
	})
	t.Run("and down once more", func(t *testing.T) {
		r := opened(t)
		r.clock.advance(time.Hour)
		r.restart()
		r.clock.advance(3 * time.Minute)
		r.restart()
		born := r.clock.Now()
		r.at(t, born, ProxyStandalone-time.Second)
		r.want(t, "a limit less a second after the second start", KindProxy, "updating")
		r.at(t, born, ProxyStandalone)
		r.want(t, "a limit after the second start", KindProxy, "failed timeout done")
	})
	t.Run("a part opened by this process", func(t *testing.T) {
		r := newMachineRig(t)
		born := r.clock.Now()
		h := newHosts(t, r)
		r.options.drivers, r.options.Ingress = nil, h
		r.restart()
		rows := restartRows()
		rows = slices.DeleteFunc(rows, func(row Row) bool { return row.EnvID != hostEnv || row.Kind != KindProxy })
		r.plan(t, aRun(RunRunning), rows...)
		r.at(t, born, 10*time.Minute)
		r.at(t, born, 10*time.Minute+ProxyStandalone-time.Second)
		r.want(t, "a limit less a second after it was opened", KindProxy, "updating")
		r.at(t, born, 10*time.Minute+ProxyStandalone)
		r.want(t, "a limit after it was opened", KindProxy, "failed timeout done")
	})
	t.Run("a way back that cannot be sent", func(t *testing.T) {
		r := newMachineRig(t)
		r.drivers[KindProxy].putBack = func(part, bool) (Rollback, error) { return "", ErrNotSent }
		row := Row{
			ID: "r", RunID: "run", Ordinal: 1, EnvID: "a", EnvName: "a", Kind: KindProxy, NodeID: "n",
			State: StateFailed, Reason: ReasonTimeout, ToVersion: "v0.5.1", EndedAt: begin,
		}
		r.plan(t, aRun(RunHalted), row)
		r.clock.advance(time.Hour)
		r.restart()
		born := r.clock.Now()
		for _, d := range []time.Duration{0, PutBackRetryFor - time.Second} {
			r.clock.advance(born.Add(d).Sub(r.clock.Now()))
			if err := r.c.Step(testsupport.Context(t)); !errors.Is(err, ErrNotSent) {
				t.Fatalf("%v after the start: Step = %v, want it tried again", d, err)
			}
			r.want(t, fmt.Sprintf("%v after the start", d), KindProxy, "failed timeout")
		}
		r.at(t, born, PutBackRetryFor)
		r.want(t, "the time to try over", KindProxy, "failed timeout not_done")
	})
}

// The time hosts get to come back counts from when the server lets them in, and not from when it started: a server that
// was just updated refuses them until its probation is over.
func TestSettleCountsFromWhenHostsMayConnect(t *testing.T) {
	// proxy is a standalone host's proxy, whose agent was connected before the update.
	newRig := func(t *testing.T, state RowState) (*machineRig, *stagePort) {
		t.Helper()
		r := newMachineRig(t)
		p := &stagePort{alone: true, facts: map[Kind]ServiceFacts{}, answer: RolledBackDone, factsErr: ErrUnreachable}
		r.options.drivers, r.options.Ingress = nil, p
		r.options.Planner = nil
		row := Row{
			ID: "r", RunID: "run", Ordinal: 1, EnvID: "a", EnvName: "a", Kind: KindProxy, NodeID: "n1", State: state,
			ConnectedBefore: true, FromImage: proxyOld, ToImage: proxyNew, ToVersion: "v0.5.1",
		}
		if state == StateUpdating {
			row.StartedAt, row.SentAt = begin, begin
		}
		r.plan(t, aRun(RunRunning), row)
		return r, p
	}

	for name, held := range map[string]time.Duration{
		"a hold longer than the settle time": SettleAfterStart + 5*time.Second,
		"a normal hold":                      36 * time.Second,
	} {
		t.Run(name+": a part is not opened before the hosts may connect", func(t *testing.T) {
			r, p := newRig(t, StateQueued)
			r.restartHeld()
			r.clock.advance(held)
			r.step(t)
			r.want(t, "held", KindProxy, "queued")
			lifted := r.clock.Now()
			r.c.HostsMayConnect()
			// A host that is not back yet is waited for, for all the time that a reconnect may take.
			for _, d := range []time.Duration{0, 58 * time.Second, SettleAfterStart - time.Second} {
				r.at(t, lifted, d)
				r.want(t, fmt.Sprintf("%v after the lift", d), KindProxy, "queued")
			}
			p.factsErr = nil
			p.reference, p.digest = proxyOld+"@"+digestA, digestA
			p.facts[KindProxy] = ServiceFacts{Image: proxyOld, Update: UpdateNone, Nodes: []NodeFact{up("n1", "v0.5.0")}}
			r.step(t)
			r.want(t, "the host is back", KindProxy, "updating")
		})
		t.Run(name+": the limit of a part under way counts from the lift", func(t *testing.T) {
			r, _ := newRig(t, StateUpdating)
			r.clock.advance(time.Hour)
			r.restartHeld()
			r.clock.advance(held)
			r.step(t)
			r.want(t, "held", KindProxy, "updating")
			lifted := r.clock.Now()
			r.c.HostsMayConnect()
			_ = r.c.Step(testsupport.Context(t)) // says that the host cannot be read
			r.clock.advance(ProxyStandalone - time.Second)
			_ = r.c.Step(testsupport.Context(t))
			r.want(t, "a limit less a second after the lift", KindProxy, "updating")
			r.at(t, lifted, ProxyStandalone)
			r.want(t, "a limit after the lift", KindProxy, "failed timeout done")
		})
	}

	// A held server that is taken back never lets hosts in: it wrote nothing about them.
	t.Run("a hold that ends in a rollback", func(t *testing.T) {
		r, p := newRig(t, StateQueued)
		r.restartHeld()
		r.clock.advance(time.Hour)
		r.passes(t, 3)
		r.want(t, "held", KindProxy, "queued")
		if p.wakes != 0 || r.run(t).State != RunRunning {
			t.Errorf("a server that holds its hosts off woke the loop %d times and the run is %s", p.wakes, r.run(t).State)
		}
	})

	// A server that held its hosts off again, for an update that then did not begin, gives them their time once more.
	t.Run("held off once more", func(t *testing.T) {
		r, _ := newRig(t, StateQueued)
		r.restart()
		r.clock.advance(time.Hour)
		r.c.HostsMayConnect()
		again := r.clock.Now()
		for _, d := range []time.Duration{0, SettleAfterStart - time.Second, NotWrittenFor - time.Second} {
			r.at(t, again, d)
			r.want(t, fmt.Sprintf("%v after hosts were let in again", d), KindProxy, "queued")
		}
	})
}
