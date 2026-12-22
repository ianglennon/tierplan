// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The swarm node check on every hello (D-08, D-08a, D-09): a hello whose engine answers, of a
// swarm row with a stored node ID, that reports no swarm or an active one with another or an
// empty node ID, revokes the row as node_changed and is answered revoked.

// helloWith is a hello of m with the facts f.
func (r *rig) helloWith(m member, f wire.Facts) (tunnel.HelloResult, error) {
	req := m.hello(m.cert, m.priv)
	req.Facts = f
	return r.svc.Hello(r.ctx, req)
}

// nodeChangedEntries is the details of every agent.auto_revoked entry of the agent.
func nodeChangedEntries(t *testing.T, r *rig, agentID string) []map[string]string {
	t.Helper()
	rows, err := r.st.Read.Query(`SELECT details FROM audit_log WHERE action = ? AND target_id = ? ORDER BY ts, id`, audit.ActionAgentAutoRevoked, agentID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []map[string]string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		d := map[string]string{}
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatalf("details %q: %v", raw, err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// nodeRig is a worker enrolled on node n1, with a kicker.
func nodeRig(t *testing.T) (*rig, member, *kicks, string) {
	t.Helper()
	r := newRig(t)
	k := &kicks{st: r.st}
	r.svc.WithKicker(k)
	c := r.create(t, "prod")
	m := r.enrolFacts(t, c, worker("ENG:W1", "n1", "wrk-1"))
	return r, m, k, c.EnvID
}

func TestHelloRevokesAnAgentWhoseNodeChanged(t *testing.T) {
	r, m, k, _ := nodeRig(t)

	_, err := r.helloWith(m, worker("ENG:W1", "n2", "wrk-1"))
	if re := refusal(t, err); re.Code != wire.ReasonRevoked || re.AuditReason != wire.ReasonRevoked {
		t.Fatalf("refusal = %+v, want revoked", re)
	}
	if a := r.agentRow(t, m.id); a.status != "revoked" || a.reason != "node_changed" || a.revokedBy != "system:agent-reaper" {
		t.Fatalf("row = %+v, want revoked as node_changed by the reaper's principal", a)
	}
	entries := nodeChangedEntries(t, r, m.id)
	if len(entries) != 1 {
		t.Fatalf("%d agent.auto_revoked entries, want 1", len(entries))
	}
	d := entries[0]
	if d[audit.DetailTag] != audit.TagSecurity || d["stored_node"] != "n1" || d["reported_node"] != "n2" || d["source"] != "hello" || d["reason"] != "node_changed" {
		t.Errorf("details = %v, want tag=security stored_node=n1 reported_node=n2 source=hello reason=node_changed", d)
	}
	if len(k.agents) != 1 || k.agents[0] != m.id || k.codes[0] != tunnel.DisconnectRevoked || k.statusAtKick != "revoked" {
		t.Errorf("sessions closed = %v %v (row was %q), want the agent's, as revoked, after the commit", k.agents, k.codes, k.statusAtKick)
	}
	if n := count(t, r.st, `SELECT COUNT(*) FROM agent_blocks WHERE agent_id = ?`, m.id); n != 0 {
		t.Errorf("%d blocks, want none: the host enrols again", n)
	}
}

func TestHelloRevokesWhenTheSwarmIsGoneOnTheSecondHelloInARow(t *testing.T) {
	r, m, _, _ := nodeRig(t)

	// The first hello of a node that reports no swarm is told to wait: quietly, with the row kept.
	_, err := r.helloWith(m, standalone("ENG:W1", "wrk-1"))
	re := refusal(t, err)
	if re.Code != wire.RefuseRateLimited || re.RetryAfter != 15*time.Second || !re.Quiet {
		t.Fatalf("first refusal = %+v, want a quiet rate_limited with a 15 s wait", re)
	}
	if a := r.agentRow(t, m.id); a.status != "active" {
		t.Fatalf("row = %+v after the first hello, want active", a)
	}
	if n := len(nodeChangedEntries(t, r, m.id)); n != 0 {
		t.Fatalf("%d agent.auto_revoked entries after the first hello, want none", n)
	}

	// The second, in a row, revokes.
	_, err = r.helloWith(m, standalone("ENG:W1", "wrk-1"))
	if re := refusal(t, err); re.Code != wire.ReasonRevoked || re.Quiet {
		t.Fatalf("second refusal = %+v, want revoked and not quiet", re)
	}
	entries := nodeChangedEntries(t, r, m.id)
	if len(entries) != 1 || entries[0]["stored_node"] != "n1" || entries[0]["reported_node"] != "" {
		t.Fatalf("entries = %v, want one with stored n1 and no reported node", entries)
	}
}

func TestHelloRevokesAnActiveSwarmWithNoNodeIDOnTheSecondHelloInARow(t *testing.T) {
	r, m, _, _ := nodeRig(t)

	_, err := r.helloWith(m, worker("ENG:W1", "", "wrk-1"))
	if re := refusal(t, err); re.Code != wire.RefuseRateLimited || !re.Quiet {
		t.Fatalf("first refusal = %+v, want a quiet rate_limited", re)
	}
	if a := r.agentRow(t, m.id); a.status != "active" {
		t.Fatalf("row = %+v after the first hello, want active", a)
	}
	_, err = r.helloWith(m, worker("ENG:W1", "", "wrk-1"))
	if re := refusal(t, err); re.Code != wire.ReasonRevoked {
		t.Fatalf("second refusal = %+v, want revoked", re)
	}
	entries := nodeChangedEntries(t, r, m.id)
	if len(entries) != 1 || entries[0]["stored_node"] != "n1" || entries[0]["reported_node"] != "" {
		t.Fatalf("entries = %v, want one with stored n1 and no reported node", entries)
	}
}

// helloCode is the refusal code of a hello's answer, "" for one that was accepted.
func helloCode(t *testing.T, r *rig, m member, f wire.Facts) string {
	t.Helper()
	_, err := r.helloWith(m, f)
	if err == nil {
		return ""
	}
	return refusal(t, err).Code
}

// The rule table of D-08 and D-10: what a run of hellos of one agent is answered with, and how many
// agent.auto_revoked entries it leaves.
func TestHelloTwoStrikeRuleTable(t *testing.T) {
	const wait, revoked = wire.RefuseRateLimited, wire.ReasonRevoked
	unreachable := standalone("ENG:W1", "wrk-1")
	unreachable.EngineReachable = false
	nilSwarm := standalone("ENG:W1", "wrk-1")
	noID := worker("ENG:W1", "", "wrk-1")
	match := worker("ENG:W1", "n1", "wrk-1")
	other := worker("ENG:W1", "n2", "wrk-1")

	for _, tc := range []struct {
		name    string
		hellos  []wire.Facts
		want    []string
		entries int
	}{
		{"a first nil is a strike", []wire.Facts{nilSwarm}, []string{wait}, 0},
		{"a second nil in a row revokes", []wire.Facts{nilSwarm, nilSwarm}, []string{wait, revoked}, 1},
		{"a match between two nils resets the count", []wire.Facts{nilSwarm, match, nilSwarm}, []string{wait, "", wait}, 0},
		{"a match resets the count, so the fourth hello is the second strike", []wire.Facts{nilSwarm, match, nilSwarm, nilSwarm}, []string{wait, "", wait, revoked}, 1},
		{"an empty node ID then a nil is two strikes", []wire.Facts{noID, nilSwarm}, []string{wait, revoked}, 1},
		{"a nil then an empty node ID is two strikes", []wire.Facts{nilSwarm, noID}, []string{wait, revoked}, 1},
		{"an unreachable engine leaves the strike", []wire.Facts{nilSwarm, unreachable, nilSwarm}, []string{wait, "", revoked}, 1},
		{"a pending swarm leaves the strike", []wire.Facts{nilSwarm, swarmFacts("pending", "n2"), nilSwarm}, []string{wait, "", revoked}, 1},
		{"a locked swarm leaves the strike", []wire.Facts{nilSwarm, swarmFacts("locked", ""), nilSwarm}, []string{wait, "", revoked}, 1},
		{"an error state leaves the strike", []wire.Facts{nilSwarm, swarmFacts("error", "n2"), nilSwarm}, []string{wait, "", revoked}, 1},
		{"an unknown state leaves the strike", []wire.Facts{nilSwarm, swarmFacts("quantum", "n2"), nilSwarm}, []string{wait, "", revoked}, 1},
		{"a skipped hello does not add a strike", []wire.Facts{unreachable, swarmFacts("pending", "n2"), nilSwarm}, []string{"", "", wait}, 0},
		{"another node revokes on the first hello", []wire.Facts{other}, []string{revoked}, 1},
		{"another node revokes at once with a strike pending", []wire.Facts{nilSwarm, other}, []string{wait, revoked}, 1},
		{"another node revokes at once with an empty-ID strike pending", []wire.Facts{noID, other}, []string{wait, revoked}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, m, _, _ := nodeRig(t)
			for i, f := range tc.hellos {
				if got := helloCode(t, r, m, f); got != tc.want[i] {
					t.Fatalf("hello %d answered %q, want %q", i+1, got, tc.want[i])
				}
			}
			if n := len(nodeChangedEntries(t, r, m.id)); n != tc.entries {
				t.Fatalf("%d agent.auto_revoked entries, want %d", n, tc.entries)
			}
		})
	}
}

// The strike lives for five minutes (strikeWindow): a second judged hello inside the window revokes, one
// after it is a new first strike. The agent retries a rate_limited refusal after 15 s, so a genuine second hello
// lands well inside the window. There is no minimum spacing: two hellos at the same instant still revoke.
func TestHelloStrikeWindow(t *testing.T) {
	const wait, revoked = wire.RefuseRateLimited, wire.ReasonRevoked
	nilSwarm := standalone("ENG:W1", "wrk-1")
	match := worker("ENG:W1", "n1", "wrk-1")
	type step struct {
		after time.Duration // how far the clock moves before the hello
		facts wire.Facts
		want  string
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"a second hello at the same instant revokes", []step{{0, nilSwarm, wait}, {0, nilSwarm, revoked}}},
		{"a second hello after the agent's 15 s retry revokes", []step{{0, nilSwarm, wait}, {15 * time.Second, nilSwarm, revoked}}},
		{"a second hello at the end of the window revokes", []step{{0, nilSwarm, wait}, {5 * time.Minute, nilSwarm, revoked}}},
		{"a second hello after the window is a fresh wait, not a revoke", []step{{0, nilSwarm, wait}, {5*time.Minute + time.Second, nilSwarm, wait}}},
		{"the fresh wait after an expired strike is a real first strike", []step{
			{0, nilSwarm, wait}, {time.Hour, nilSwarm, wait}, {15 * time.Second, nilSwarm, revoked},
		}},
		{"a hello the check does not judge does not keep a strike alive", []step{
			{0, nilSwarm, wait}, {4 * time.Minute, swarmFacts("pending", "n2"), ""}, {2 * time.Minute, nilSwarm, wait},
		}},
		{"a match inside the window still clears the strike", []step{
			{0, nilSwarm, wait}, {time.Minute, match, ""}, {time.Minute, nilSwarm, wait},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, m, _, _ := nodeRig(t)
			start := r.clock
			var at time.Duration
			for i, st := range tc.steps {
				at += st.after
				r.clock = start.Add(at)
				if got := helloCode(t, r, m, st.facts); got != st.want {
					t.Fatalf("hello %d (+%s) answered %q, want %q", i+1, at, got, st.want)
				}
			}
		})
	}
}

// A strike is forgotten when its agent is revoked, by an administrator or by any other retire, so the map
// holds entries only for agents that can still say hello.
func TestRevokeForgetsTheAgentsStrike(t *testing.T) {
	r, m, _, envID := nodeRig(t)
	if got := helloCode(t, r, m, standalone("ENG:W1", "wrk-1")); got != wire.RefuseRateLimited {
		t.Fatalf("first hello answered %q, want rate_limited", got)
	}
	if n := r.svc.Strikes(); n != 1 {
		t.Fatalf("%d strikes after the first hello, want 1", n)
	}
	if err := r.svc.Revoke(r.ctx, ops, envID, m.id, "decommissioned", "", ""); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if n := r.svc.Strikes(); n != 0 {
		t.Fatalf("%d strikes after an admin revoke, want none", n)
	}
}

// A revoke that fails does not spend the strike: the hello after it tries the revoke again, and is not
// a new first strike that waits a full extra cycle.
func TestHelloKeepsTheStrikeWhenTheRevokeFails(t *testing.T) {
	r, m, _, _ := nodeRig(t)
	nilSwarm := standalone("ENG:W1", "wrk-1")
	if got := helloCode(t, r, m, nilSwarm); got != wire.RefuseRateLimited {
		t.Fatalf("first hello answered %q, want rate_limited", got)
	}

	// Every update of the agent's status fails, as a database error would.
	if _, err := r.st.Write.Exec(`CREATE TRIGGER fail_revoke BEFORE UPDATE OF status ON agents
		BEGIN SELECT RAISE(ABORT, 'the database is unwell'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.helloWith(m, nilSwarm); err == nil || !strings.Contains(err.Error(), "revoke the agent whose node changed") {
		t.Fatalf("second hello with a failing store: %v, want the revoke error", err)
	}
	if a := r.agentRow(t, m.id); a.status != "active" {
		t.Fatalf("row = %+v after the failed revoke, want active", a)
	}
	if n := r.svc.Strikes(); n != 1 {
		t.Fatalf("%d strikes after the failed revoke, want it put back", n)
	}

	if _, err := r.st.Write.Exec(`DROP TRIGGER fail_revoke`); err != nil {
		t.Fatal(err)
	}
	if got := helloCode(t, r, m, nilSwarm); got != wire.ReasonRevoked {
		t.Fatalf("hello after the store recovered answered %q, want revoked", got)
	}
	if n := len(nodeChangedEntries(t, r, m.id)); n != 1 {
		t.Fatalf("%d agent.auto_revoked entries, want 1", n)
	}
}

// A different node ID never gets a grace hello: it revokes on the first hello of a fresh agent, and a
// strike that had been set is not what spares it.
func TestHelloAnotherNodeIDIsNeverGivenAStrike(t *testing.T) {
	r, m, _, _ := nodeRig(t)
	if got := helloCode(t, r, m, worker("ENG:W1", "n2", "wrk-1")); got != wire.ReasonRevoked {
		t.Fatalf("first hello of another node answered %q, want revoked", got)
	}
	r2, m2, _, _ := nodeRig(t)
	if got := helloCode(t, r2, m2, standalone("ENG:W1", "wrk-1")); got != wire.RefuseRateLimited {
		t.Fatalf("a nil hello answered %q, want rate_limited", got)
	}
	if got := helloCode(t, r2, m2, worker("ENG:W1", "n2", "wrk-1")); got != wire.ReasonRevoked {
		t.Fatalf("another node with a strike pending answered %q, want revoked", got)
	}
	if a := r2.agentRow(t, m2.id); a.reason != "node_changed" {
		t.Fatalf("row = %+v, want node_changed", a)
	}
}

// A row with no stored node ID is never struck: its nil hellos are accepted as they always were, and a
// matching hello still backfills the ID.
func TestHelloNoStoredNodeIsNeverStruck(t *testing.T) {
	r, m, _, envID := nodeRig(t)
	clearNodeID(t, r, m.id)
	for i := range 3 {
		if got := helloCode(t, r, m, standalone("ENG:W1", "wrk-1")); got != "" {
			t.Fatalf("nil hello %d answered %q, want accepted", i+1, got)
		}
	}
	listing(r, envID, "n1")
	if got := helloCode(t, r, m, swarmFacts("active", "n1")); got != "" {
		t.Fatalf("backfilling hello answered %q, want accepted", got)
	}
	if got := storedNodeID(t, r, m.id); got != "n1" {
		t.Fatalf("stored node = %q, want n1", got)
	}
	if n := len(nodeChangedEntries(t, r, m.id)); n != 0 {
		t.Fatalf("%d agent.auto_revoked entries, want none", n)
	}
}

// Two nil hellos at once on a fresh agent are the first and second strike in some order: one is told to wait,
// the other revokes, and the row has one audit entry in all.
func TestHelloNilRaceRevokesOnce(t *testing.T) {
	r, m, _, envID := nodeRig(t)
	row, err := r.st.RQ.GetAgent(r.ctx, m.id)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = r.svc.CheckHelloNode(r.ctx, envID, row, standalone("ENG:W1", "wrk-1"))
		}()
	}
	wg.Wait()
	var waits, revokes int
	for i, err := range errs {
		switch re := refusal(t, err); re.Code {
		case wire.RefuseRateLimited:
			waits++
		case wire.ReasonRevoked:
			revokes++
		default:
			t.Errorf("check %d: %+v, want rate_limited or revoked", i, re)
		}
	}
	if waits != 1 || revokes != 1 {
		t.Fatalf("%d waits and %d revokes, want one of each", waits, revokes)
	}
	if n := len(nodeChangedEntries(t, r, m.id)); n != 1 {
		t.Fatalf("%d agent.auto_revoked entries, want 1", n)
	}
}

func TestHelloSecondAttemptAfterNodeChange(t *testing.T) {
	r, m, _, _ := nodeRig(t)

	if _, err := r.helloWith(m, worker("ENG:W1", "n2", "wrk-1")); err == nil {
		t.Fatal("the first hello was accepted")
	}
	_, err := r.helloWith(m, worker("ENG:W1", "n2", "wrk-1"))
	re := refusal(t, err)
	if re.Code != wire.ReasonRevoked || re.Detail == "an administrator revoked this agent" {
		t.Fatalf("second refusal = %+v, want revoked with the node_changed detail", re)
	}
	if n := len(nodeChangedEntries(t, r, m.id)); n != 1 {
		t.Fatalf("%d agent.auto_revoked entries, want 1", n)
	}
}

func TestHelloNodeRaceRevokesOnce(t *testing.T) {
	r, m, _, envID := nodeRig(t)
	row, err := r.st.RQ.GetAgent(r.ctx, m.id)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = r.svc.CheckHelloNode(r.ctx, envID, row, worker("ENG:W1", "n2", "wrk-1"))
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if re := refusal(t, err); re.Code != wire.ReasonRevoked {
			t.Errorf("check %d: %+v, want revoked", i, re)
		}
	}
	if n := len(nodeChangedEntries(t, r, m.id)); n != 1 {
		t.Fatalf("%d agent.auto_revoked entries, want 1", n)
	}
}

// clearNodeID is a row enrolled before node IDs were stored: its swarm_node_id is NULL.
func clearNodeID(t *testing.T, r *rig, agentID string) {
	t.Helper()
	if _, err := r.st.Write.Exec(`UPDATE agents SET swarm_node_id = NULL WHERE id = ?`, agentID); err != nil {
		t.Fatal(err)
	}
}

// storedNodeID is the swarm_node_id of the row, "" when NULL.
func storedNodeID(t *testing.T, r *rig, agentID string) string {
	t.Helper()
	var id sql.NullString
	if err := r.st.Read.QueryRow(`SELECT swarm_node_id FROM agents WHERE id = ?`, agentID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id.String
}

// listing makes the node list the environment's managers last read hold ids, read just now.
func listing(r *rig, envID string, ids ...string) {
	p := &fakeNodeLists{}
	p.set(envID, nodeList{ids: ids, at: r.clock, ok: true})
	r.svc.WithNodeLists(p)
}

func swarmFacts(state, node string) wire.Facts {
	return wire.Facts{
		EngineID: "ENG:W1", Hostname: "wrk-1", EngineReachable: true,
		Swarm: &wire.SwarmFacts{State: state, NodeID: node, ManagerIDs: []string{"mgr-node"}},
	}
}

func TestHelloBackfillsAnEmptyNodeIDOnAListedNode(t *testing.T) {
	r, m, _, envID := nodeRig(t)
	clearNodeID(t, r, m.id)
	listing(r, envID, "n1")

	if _, err := r.helloWith(m, swarmFacts("active", "n1")); err != nil {
		t.Fatalf("Hello: %v", err)
	}
	if got := storedNodeID(t, r, m.id); got != "n1" {
		t.Fatalf("stored node = %q, want n1", got)
	}
	_, err := r.helloWith(m, swarmFacts("active", "n2"))
	if re := refusal(t, err); re.Code != wire.ReasonRevoked {
		t.Fatalf("a hello of another node after the backfill: %+v, want revoked", re)
	}
	if a := r.agentRow(t, m.id); a.reason != "node_changed" {
		t.Fatalf("row = %+v, want node_changed", a)
	}
}

func TestAdoptingAClusterUnbindsTheEnvironmentsSwarmAgentsAndTheirNextHelloRebindsThem(t *testing.T) {
	r := newRig(t)
	c := r.create(t, "prod")
	m := r.enrolFacts(t, c, manager("ENG:M1", "n1", "CL1", "mgr-1"))
	w := r.enrolFacts(t, c, worker("ENG:W1", "n2", "wrk-1"))
	g := r.enrolFacts(t, c, worker("ENG:W3", "n3", "wrk-3"))
	if _, err := r.st.Write.Exec(`UPDATE agents SET status = 'revoked', revoke_reason = 'admin' WHERE id = ?`, g.id); err != nil {
		t.Fatal(err)
	}
	other := r.create(t, "other")
	o := r.enrolFacts(t, other, manager("ENG:M9", "n9", "CL9", "mgr-9"))

	// The swarm was re-initialised: the manager reports a new cluster and is refused until an admin adopts it.
	_, err := r.helloWith(m, manager("ENG:M1", "n1b", "CL2", "mgr-1"))
	if re := refusal(t, err); re.Code != wire.ReasonClusterChanged {
		t.Fatalf("refusal = %+v, want cluster_changed", re)
	}
	if a := r.agentRow(t, m.id); a.status != "active" || storedNodeID(t, r, m.id) != "n1" {
		t.Fatalf("row = %+v node %q, want it active and still on n1", a, storedNodeID(t, r, m.id))
	}
	if s := r.state(t, c.EnvID); s.pending != "CL2" {
		t.Fatalf("pending cluster = %q, want CL2", s.pending)
	}

	if _, err := r.svc.AdoptCluster(r.ctx, ops, c.EnvID, "", ""); err != nil {
		t.Fatalf("AdoptCluster: %v", err)
	}
	for _, tc := range []struct {
		name string
		id   string
		want string
	}{
		{"manager", m.id, ""}, {"worker", w.id, ""},
		{"a revoked row keeps its ID", g.id, "n3"}, {"another environment's row", o.id, "n9"},
	} {
		if got := storedNodeID(t, r, tc.id); got != tc.want {
			t.Errorf("%s: stored node = %q, want %q", tc.name, got, tc.want)
		}
	}
	rows := auditRows(t, r.st, "environment.cluster_adopted")
	if len(rows) != 1 || !strings.Contains(rows[0], `"agents_unbound":"2"`) {
		t.Fatalf("environment.cluster_adopted = %v, want one with agents_unbound 2", rows)
	}

	// The first hellos with the new node IDs are welcomed and bind them.
	listing(r, c.EnvID, "n1b", "n2b")
	if _, err := r.helloWith(m, manager("ENG:M1", "n1b", "CL2", "mgr-1")); err != nil {
		t.Fatalf("manager hello after the adopt: %v", err)
	}
	if got := storedNodeID(t, r, m.id); got != "n1b" {
		t.Fatalf("manager stored node = %q, want n1b", got)
	}
	if a := r.agentRow(t, m.id); a.status != "active" || len(nodeChangedEntries(t, r, m.id)) != 0 {
		t.Fatalf("row = %+v, want it active with no node_changed entry", a)
	}
	if _, err := r.helloWith(w, worker("ENG:W1", "n2b", "wrk-1")); err != nil {
		t.Fatalf("worker hello after the adopt: %v", err)
	}
	if got := storedNodeID(t, r, w.id); got != "n2b" {
		t.Fatalf("worker stored node = %q, want n2b", got)
	}

	// From then on another node is revoked again.
	_, err = r.helloWith(m, manager("ENG:M1", "n7", "CL2", "mgr-1"))
	if re := refusal(t, err); re.Code != wire.ReasonRevoked {
		t.Fatalf("refusal = %+v, want revoked", re)
	}
	if a := r.agentRow(t, m.id); a.reason != "node_changed" {
		t.Fatalf("row = %+v, want node_changed", a)
	}
}

func TestHelloLeavesAnEmptyNodeIDWhenUnlisted(t *testing.T) {
	for name, setup := range map[string]func(r *rig, envID string){
		"no list at all":          func(r *rig, envID string) {},
		"a list without the node": func(r *rig, envID string) { listing(r, envID, "n9") },
		"a list that is too old to use": func(r *rig, envID string) {
			p := &fakeNodeLists{}
			p.set(envID, nodeList{ids: []string{"n1"}, at: r.clock.Add(-time.Hour), ok: true})
			r.svc.WithNodeLists(p)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, m, _, envID := nodeRig(t)
			clearNodeID(t, r, m.id)
			setup(r, envID)

			if _, err := r.helloWith(m, swarmFacts("active", "n1")); err != nil {
				t.Fatalf("Hello: %v", err)
			}
			if got := storedNodeID(t, r, m.id); got != "" {
				t.Fatalf("stored node = %q, want it left empty", got)
			}
			if a := r.agentRow(t, m.id); a.status != "active" {
				t.Fatalf("row = %+v, want active", a)
			}
		})
	}
}

func TestHelloBackfillIsIdempotent(t *testing.T) {
	r, m, _, envID := nodeRig(t)
	clearNodeID(t, r, m.id)
	listing(r, envID, "n1")

	for i := range 2 {
		if _, err := r.helloWith(m, swarmFacts("active", "n1")); err != nil {
			t.Fatalf("hello %d: %v", i, err)
		}
	}
	if got := storedNodeID(t, r, m.id); got != "n1" {
		t.Fatalf("stored node = %q, want n1", got)
	}
	// The column is filled, so the query changes no row, whatever ID it is given.
	changed, err := r.st.Q.BackfillAgentSwarmNodeID(r.ctx, sqlc.BackfillAgentSwarmNodeIDParams{
		SwarmNodeID: sql.NullString{String: "n2", Valid: true}, ID: m.id,
	})
	if err != nil || changed != 0 {
		t.Fatalf("a third backfill changed %d rows (%v), want 0", changed, err)
	}
	if got := storedNodeID(t, r, m.id); got != "n1" {
		t.Fatalf("stored node = %q after the third backfill, want n1", got)
	}
}

func TestHelloSkips(t *testing.T) {
	for _, tc := range []struct {
		name       string
		standalone bool // the row is a standalone row
		noStored   bool // the row has no stored node ID
		facts      wire.Facts
	}{
		{name: "a standalone row with swarm facts", standalone: true, facts: swarmFacts("active", "n2")},
		{name: "a standalone row with no swarm", standalone: true, facts: standalone("ENG:W1", "wrk-1")},
		{name: "an engine that did not answer", facts: wire.Facts{}},
		{name: "pending with another node", facts: swarmFacts("pending", "n2")},
		{name: "locked with no node", facts: swarmFacts("locked", "")},
		{name: "error with another node", facts: swarmFacts("error", "n2")},
		{name: "a state that is not known", facts: swarmFacts("quantum", "n2")},
		{name: "no stored node and no swarm", noStored: true, facts: standalone("ENG:W1", "wrk-1")},
		{name: "no stored node and another node reported", noStored: true, facts: swarmFacts("active", "n2")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			c := r.create(t, "prod")
			enrolled := worker("ENG:W1", "n1", "wrk-1")
			if tc.standalone {
				enrolled = standalone("ENG:W1", "wrk-1")
			}
			m := r.enrolFacts(t, c, enrolled)
			if tc.noStored {
				clearNodeID(t, r, m.id)
			}

			if _, err := r.helloWith(m, tc.facts); err != nil {
				t.Fatalf("Hello: %v", err)
			}
			if a := r.agentRow(t, m.id); a.status != "active" {
				t.Fatalf("row = %+v, want active", a)
			}
			if n := len(nodeChangedEntries(t, r, m.id)); n != 0 {
				t.Fatalf("%d agent.auto_revoked entries, want none", n)
			}
		})
	}
}

func TestHelloChecksTheHelloAfterATransitionalOne(t *testing.T) {
	r, m, _, _ := nodeRig(t)

	if _, err := r.helloWith(m, swarmFacts("pending", "n2")); err != nil {
		t.Fatalf("the pending hello: %v", err)
	}
	_, err := r.helloWith(m, swarmFacts("active", "n2"))
	if re := refusal(t, err); re.Code != wire.ReasonRevoked {
		t.Fatalf("the next, active hello: %+v, want revoked", re)
	}
	if a := r.agentRow(t, m.id); a.reason != "node_changed" {
		t.Fatalf("row = %+v, want node_changed", a)
	}
}

func TestHelloBadSignatureNeverRevokes(t *testing.T) {
	r, m, _, _ := nodeRig(t)
	_, other, _ := ed25519.GenerateKey(rand.Reader)

	req := m.hello(m.cert, other)
	req.Facts = worker("ENG:W1", "n2", "wrk-1")
	_, err := r.svc.Hello(r.ctx, req)
	if re := refusal(t, err); re.Code != wire.ReasonAuthRejected || re.AuditReason != "bad_signature" {
		t.Fatalf("refusal = %+v, want auth_rejected for bad_signature", re)
	}
	if a := r.agentRow(t, m.id); a.status != "active" {
		t.Fatalf("row = %+v, want active", a)
	}
	if n := len(nodeChangedEntries(t, r, m.id)); n != 0 {
		t.Fatalf("%d agent.auto_revoked entries, want none", n)
	}
}
