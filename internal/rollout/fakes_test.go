// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The tests of the machine are inside the package: they call the pure decision and give the coordinator fake drivers.

var begin = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// handClock stands still until a test moves it.
type handClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *handClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *handClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *handClock) After(time.Duration) <-chan time.Time { return nil }

// site is one environment of a fleet, by the node IDs of its parts.
type site struct {
	id, name              string
	serves                bool
	proxies, vips, agents []string
}

// fleet are the queued rows of the sites. The ordinals run against the order of work, agents first, so that no order can
// come from them.
func fleet(sites ...site) []Row {
	var rows []Row
	add := func(s site, kind Kind, nodes []string) {
		for _, node := range nodes {
			n := len(rows) + 1
			rows = append(rows, Row{
				ID: fmt.Sprintf("%s-%s-%s", s.id, kind, node), RunID: "run", Ordinal: int64(n), EnvID: s.id, EnvName: s.name,
				Kind: kind, NodeID: node, NodeName: node, State: StateQueued, ServesTierPlan: s.serves,
				ToVersion: "v0.5.1",
			})
		}
	}
	for _, s := range sites {
		add(s, KindAgent, s.agents)
	}
	for _, s := range sites {
		add(s, KindKeepalived, s.vips)
	}
	for _, s := range sites {
		add(s, KindProxy, s.proxies)
	}
	return rows
}

func aRun(state RunState) Run {
	return Run{
		ID: "run", UpdateID: "update", ActorID: "u-1", ActorName: "alice", FromVersion: "v0.5.0", ToVersion: "v0.5.1",
		State: state, CreatedAt: begin, UpdatedAt: begin,
	}
}

// label names a part: its environment and kind, and the host where each host is a part.
func label(k PartKey) string {
	s := k.EnvID + "/" + string(k.Kind)
	if k.NodeID != "" {
		s += "/" + k.NodeID
	}
	return s
}

func isUnderWay(r Row) bool { return r.State == StateUpdating || r.State == StateVerifying }

// all gives every row under way of p the same observation.
func all(p part, state RowState, reason Reason) []observation {
	var out []observation
	for _, r := range p.Rows {
		if isUnderWay(r) {
			out = append(out, observation{rowID: r.ID, state: state, reason: reason})
		}
	}
	return out
}

// sim runs the pure decision over rows in memory. A nil answer says go, and a nil saw says that what is under way is done.
type sim struct {
	run     Run
	rows    []Row
	perHost map[string]bool
	now     time.Time
	answer  func(part) readiness
	saw     func(part) []observation
}

func (s *sim) pass() decision {
	seen := observations{
		perHost: s.perHost, ready: map[PartKey]readiness{}, looks: map[PartKey][]observation{},
		waiting: map[PartKey]time.Time{},
	}
	parts := partsOf(s.run, s.rows, s.perHost)
	for _, p := range parts {
		if p.underWay() {
			if s.saw != nil {
				seen.looks[p.Key] = s.saw(p)
			} else {
				seen.looks[p.Key] = all(p, StateDone, "")
			}
		}
	}
	for _, p := range openable(s.run, parts) {
		if s.answer != nil {
			seen.ready[p.Key] = s.answer(p)
		} else {
			seen.ready[p.Key] = readiness{say: sayGo, proxiesAnswer: true}
		}
	}
	d := decide(s.run, s.rows, seen, s.now, Limits{})
	for _, ch := range d.rows {
		i := slices.IndexFunc(s.rows, func(r Row) bool { return r.ID == ch.row.ID })
		s.rows[i] = ch.row
	}
	if d.run != "" {
		s.run.State = d.run
	}
	return d
}

// openings runs passes until the run is closed, and says what each pass opened.
func (s *sim) openings(t *testing.T) []string {
	t.Helper()
	var out []string
	for range 200 {
		if !s.run.State.Open() {
			return out
		}
		var names []string
		for _, p := range s.pass().opened {
			names = append(names, label(p.Key))
		}
		if len(names) > 0 {
			out = append(out, strings.Join(names, " "))
		}
	}
	t.Fatalf("the run is still %s after 200 passes: %v", s.run.State, out)
	return nil
}

// states are the states of the rows of one part, by its label.
func states(rows []Row, envID string, kind Kind) []RowState {
	var out []RowState
	for _, r := range rows {
		if r.EnvID == envID && r.Kind == kind {
			out = append(out, r.State)
		}
	}
	return out
}

// backCall is one call of PutBack.
type backCall struct {
	key   PartKey
	again bool
}

// fakeDriver answers for one kind with what a test sets; unset, it says go, sees nothing and answers that it went back.
type fakeDriver struct {
	perHost func(envID string) bool
	// hosts is what PerHost answers instead, when set.
	hosts   error
	before  func(part) (readiness, error)
	open    func(part) error
	look    func(part) ([]observation, error)
	putBack func(part, bool) (Rollback, error)

	asked, opened []PartKey
	since         []time.Time
	backs         []backCall
}

func (f *fakeDriver) PerHost(_ context.Context, envID string) (bool, error) {
	return f.perHost != nil && f.perHost(envID), f.hosts
}

func (f *fakeDriver) Before(_ context.Context, p part) (readiness, error) {
	f.asked = append(f.asked, p.Key)
	f.since = append(f.since, p.Since)
	if f.before != nil {
		return f.before(p)
	}
	return readiness{say: sayGo, proxiesAnswer: true}, nil
}

func (f *fakeDriver) Open(_ context.Context, p part) error {
	f.opened = append(f.opened, p.Key)
	if f.open != nil {
		return f.open(p)
	}
	return nil
}

func (f *fakeDriver) Look(_ context.Context, p part) ([]observation, error) {
	if f.look != nil {
		return f.look(p)
	}
	return nil, nil
}

func (f *fakeDriver) PutBack(_ context.Context, p part, again bool) (Rollback, error) {
	f.backs = append(f.backs, backCall{key: p.Key, again: again})
	if f.putBack != nil {
		return f.putBack(p, again)
	}
	return RolledBackDone, nil
}

// machineRig is a coordinator on a real database, with one fake driver for each kind and a clock that stands still.
type machineRig struct {
	db      *store.Store
	s       *Store
	clock   *handClock
	drivers map[Kind]*fakeDriver
	options Options
	c       *Coordinator
}

func newMachineRig(t *testing.T) *machineRig {
	t.Helper()
	db := storetest.New(t)
	r := &machineRig{
		db: db, s: NewStore(db), clock: &handClock{now: begin},
		drivers: map[Kind]*fakeDriver{KindProxy: {}, KindKeepalived: {}, KindAgent: {}},
	}
	v, err := vault.New(bytes.Repeat([]byte{7}, 32), "test")
	if err != nil {
		t.Fatal(err)
	}
	aud := audit.NewWriter(db, v, slog.New(slog.DiscardHandler), r.clock.Now)
	r.options = Options{Store: r.s, Audit: aud, Clock: r.clock, drivers: map[Kind]driver{}}
	for kind, d := range r.drivers {
		r.options.drivers[kind] = d
	}
	r.restart()
	return r
}

// restart is a new process on the same database, which hosts may connect to at once: nothing it held in memory is left.
func (r *machineRig) restart() {
	r.restartHeld()
	r.c.HostsMayConnect()
}

// restartHeld is a new process that refuses the hosts, as one that was just updated does.
func (r *machineRig) restartHeld() { r.c = NewCoordinator(r.options) }

// plan forgets every rollout and writes run with rows.
func (r *machineRig) plan(t *testing.T, run Run, rows ...Row) {
	t.Helper()
	ctx := testsupport.Context(t)
	if _, err := r.db.Write.Exec(`DELETE FROM rollout_runs`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Write.Exec(`DELETE FROM audit_log`); err != nil {
		t.Fatal(err)
	}
	err := r.s.InTx(ctx, func(tx *sql.Tx) error {
		if err := r.s.InsertRun(ctx, tx, run); err != nil {
			return err
		}
		for _, row := range rows {
			if err := r.s.InsertRow(ctx, tx, row); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// step takes one pass that must succeed.
func (r *machineRig) step(t *testing.T) {
	t.Helper()
	if err := r.c.Step(testsupport.Context(t)); err != nil {
		t.Fatalf("Step: %v", err)
	}
}

func (r *machineRig) run(t *testing.T) Run {
	t.Helper()
	run, found, err := r.s.RunByID(testsupport.Context(t), nil, "run")
	if err != nil || !found {
		t.Fatalf("read the run: %v, %v", found, err)
	}
	return run
}

func (r *machineRig) rows(t *testing.T) []Row {
	t.Helper()
	rows, err := r.s.Rows(testsupport.Context(t), nil, "run")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// row is the row with the ID.
func (r *machineRig) row(t *testing.T, id string) Row {
	t.Helper()
	for _, row := range r.rows(t) {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("no row %s", id)
	return Row{}
}

// entry is one row of the audit log.
type entry struct {
	actorType, actorID, actorName, action, targetType, targetID, envID, result, reason, details string
}

func (r *machineRig) entries(t *testing.T) []entry {
	t.Helper()
	rows, err := r.db.Read.Query(`SELECT actor_type, actor_id, actor_name, action, target_type, target_id,
		COALESCE(env_id, ''), result, reason, details FROM audit_log ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.actorType, &e.actorID, &e.actorName, &e.action, &e.targetType, &e.targetID, &e.envID,
			&e.result, &e.reason, &e.details); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// actions are the actions of the audit log in their order.
func (r *machineRig) actions(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, e := range r.entries(t) {
		out = append(out, e.action)
	}
	return out
}

// claimed says that the way back of the row is claimed.
func (r *machineRig) claimed(t *testing.T, id string) bool {
	t.Helper()
	return !r.row(t, id).RollbackSentAt.IsZero()
}

// said is what each row of the kind says: its state, and its reason, note and way back where it has them.
func (r *machineRig) said(t *testing.T, kind Kind) []string {
	t.Helper()
	var out []string
	for _, row := range r.rows(t) {
		if row.Kind == kind {
			out = append(out, strings.Join(strings.Fields(fmt.Sprintf("%s %s %s %s", row.State, row.Reason, row.Note, row.Rollback)), " "))
		}
	}
	return out
}

// want fails unless the rows of the kind say want.
func (r *machineRig) want(t *testing.T, when string, kind Kind, want ...string) {
	t.Helper()
	if got := r.said(t, kind); !slices.Equal(got, want) {
		t.Fatalf("%s: the %s rows are %q, want %q", when, kind, got, want)
	}
}

// passes takes n passes.
func (r *machineRig) passes(t *testing.T, n int) {
	t.Helper()
	for range n {
		r.step(t)
	}
}

// at moves the clock so that d have passed since from, and takes a pass.
func (r *machineRig) at(t *testing.T, from time.Time, d time.Duration) {
	t.Helper()
	r.clock.advance(from.Add(d).Sub(r.clock.Now()))
	r.step(t)
}

// The agent updater as a test sets it, and a rig of the agents' driver with it.

const (
	agentOld = "agent:0.5.0"
	agentNew = "agent:0.5.1"
)

// putBackCall is one call of PutBack.
type putBackCall struct{ envID, nodeID, image, version string }

// agentPort is the agent updater with what it reads. Its sweep does what send says, which a rig sets to send as the
// updater does.
type agentPort struct {
	facts map[string]AgentFacts
	// errs fails the facts of an environment.
	errs map[string]error
	// outside is why an agent of a version cannot be updated.
	outside map[string]Reason
	send    func(envID string)
	// onFacts, when set, is called once by the next read of facts, after which the port has the facts it answers.
	onFacts    func()
	putBackErr error
	sweeps     []string
	putBacks   []putBackCall
}

func (p *agentPort) Swarm(_ context.Context, envID string) (bool, error) {
	return p.facts[envID].Swarm || p.errs[envID] != nil, nil
}

func (p *agentPort) AgentFacts(_ context.Context, envID string) (AgentFacts, error) {
	f := p.facts[envID]
	f.Agents = slices.Clone(f.Agents)
	err := p.errs[envID]
	if then := p.onFacts; then != nil {
		p.onFacts = nil
		then()
	}
	return f, err
}

func (p *agentPort) Outside(_, version string) Reason { return p.outside[version] }

func (p *agentPort) Sweep(envID string) {
	p.sweeps = append(p.sweeps, envID)
	p.send(envID)
}

func (p *agentPort) PutBack(_ context.Context, envID, nodeID, image, version string) error {
	p.putBacks = append(p.putBacks, putBackCall{envID, nodeID, image, version})
	return p.putBackErr
}

// agentRig is a coordinator with the agents' driver over the port.
type agentRig struct {
	*machineRig
	port *agentPort
	// sent are the updates that left, each as environment/host, with no host for a swarm. mute says that none can leave.
	sent []string
	mute bool
}

// newAgentRig plans a running run over the agents of the sites, which all run 0.5.0 and were connected at the start.
func newAgentRig(t *testing.T, sites ...site) *agentRig {
	t.Helper()
	r := &agentRig{machineRig: newMachineRig(t), port: &agentPort{facts: map[string]AgentFacts{}, errs: map[string]error{}}}
	r.port.send = func(envID string) { r.updaterSends(t, envID) }
	r.options.drivers, r.options.Agents = nil, r.port
	r.restart()
	rows := fleet(sites...)
	for i := range rows {
		rows[i].ToImage, rows[i].FromVersion, rows[i].ConnectedBefore = agentNew, "0.5.0", true
	}
	r.plan(t, aRun(RunRunning), rows...)
	return r
}

// updaterSends does what the updater does at a sweep: where an agent is behind and the gate opens the part once, it
// claims the write and sends.
func (r *agentRig) updaterSends(t *testing.T, envID string) {
	t.Helper()
	f := r.port.facts[envID]
	holds := NewHolds(r.db, "v0.5.1", slog.New(slog.DiscardHandler)).WithClock(r.clock)
	var keys []string
	for _, a := range f.Agents {
		key := a.ID
		if f.Swarm {
			key = ""
		}
		if a.Connected && a.Version != "0.5.1" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		v, err := holds.Held(testsupport.Context(t), envID, KindAgent, key)
		if err != nil {
			t.Fatal(err)
		}
		if v.Held || r.mute {
			continue
		}
		claimed, err := holds.Claim(testsupport.Context(t), v, 0)
		if err != nil {
			t.Fatal(err)
		}
		if claimed {
			r.sent = append(r.sent, envID+"/"+key)
		}
	}
}

// try takes one pass that may report what it could not do.
func (r *agentRig) try(t *testing.T) { _ = r.c.Step(testsupport.Context(t)) }

// agentOn is a connected agent of version, whose host lets it update itself and which reports the pinned scanner.
func agentOn(id, version string) AgentFact {
	return AgentFact{
		ID: id, Name: id, SwarmNodeID: "s-" + id, Connected: true, Version: version, SelfUpdate: true,
		ScannerDigest: ScannerDigest, Update: AgentIdle,
	}
}

// offline is an agent that is not connected, of which only what is on record is told.
func offline(id string) AgentFact {
	return AgentFact{ID: id, Name: id, SwarmNodeID: "s-" + id, Version: "0.5.0", Update: AgentIdle}
}

// with is a as change makes it.
func (a AgentFact) with(change func(*AgentFact)) AgentFact {
	change(&a)
	return a
}

// failedWith is an agent whose update the updater has on record as failed.
func failedWith(a AgentFact, reason string) AgentFact {
	a.Update, a.UpdateReason = AgentFailed, reason
	return a
}

// swarmOf is a swarm's agent service at index on image, with a running task of it on the node of each agent.
func swarmOf(image string, index uint64, update UpdateState, agents ...AgentFact) AgentFacts {
	digest := digestA
	if image == agentNew {
		digest = digestB
	}
	f := AgentFacts{
		Swarm: true, Agents: agents, ServiceKnown: true,
		Service: ServiceFacts{ID: "svc", Name: "tierplan-agent", Version: index, Image: image, Digest: digest, Update: update},
	}
	for _, a := range agents {
		f.Service.Tasks = append(f.Service.Tasks, runs(a.SwarmNodeID, image))
		f.Service.Nodes = append(f.Service.Nodes, NodeFact{
			ID: a.ID, SwarmNodeID: a.SwarmNodeID, Name: a.Name, Connected: a.Connected, Version: a.Version, Ready: a.Connected,
		})
	}
	return f
}

// unmanaged is a swarm of which no manager is connected, so the service is not known.
func unmanaged(agents ...AgentFact) AgentFacts {
	return AgentFacts{Swarm: true, Agents: agents, Service: ServiceFacts{Update: UpdateNone}}
}

// hostsOf are standalone hosts whose agents' containers run agentOld, and agentNew on an agent that is on 0.5.1.
func hostsOf(agents ...AgentFact) AgentFacts {
	for i := range agents {
		switch a := &agents[i]; {
		case !a.Connected:
		case a.Version == "0.5.1":
			a.Image, a.Digest = agentNew, digestB
		default:
			a.Image, a.Digest = agentOld, digestA
		}
	}
	return AgentFacts{Agents: agents, Service: ServiceFacts{Update: UpdateNone}}
}
