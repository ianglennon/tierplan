// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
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

func TestHelloRevokesWhenTheSwarmIsGone(t *testing.T) {
	r, m, _, _ := nodeRig(t)

	_, err := r.helloWith(m, standalone("ENG:W1", "wrk-1"))
	if re := refusal(t, err); re.Code != wire.ReasonRevoked {
		t.Fatalf("refusal = %+v, want revoked", re)
	}
	entries := nodeChangedEntries(t, r, m.id)
	if len(entries) != 1 || entries[0]["stored_node"] != "n1" || entries[0]["reported_node"] != "" {
		t.Fatalf("entries = %v, want one with stored n1 and no reported node", entries)
	}
}

func TestHelloRevokesAnActiveSwarmWithNoNodeID(t *testing.T) {
	r, m, _, _ := nodeRig(t)

	_, err := r.helloWith(m, worker("ENG:W1", "", "wrk-1"))
	if re := refusal(t, err); re.Code != wire.ReasonRevoked {
		t.Fatalf("refusal = %+v, want revoked", re)
	}
	entries := nodeChangedEntries(t, r, m.id)
	if len(entries) != 1 || entries[0]["stored_node"] != "n1" || entries[0]["reported_node"] != "" {
		t.Fatalf("entries = %v, want one with stored n1 and no reported node", entries)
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
