// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"context"
	"database/sql"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/wire"
)

// refusalNotes is a Notifier that records the code of every refused handshake it is told of.
type refusalNotes struct {
	mu    sync.Mutex
	codes []string
}

func (n *refusalNotes) AgentConnected(*tunnel.Session)            {}
func (n *refusalNotes) AgentDisconnected(*tunnel.Session, string) {}
func (n *refusalNotes) AgentRefused(_, code, _, _, _ string) {
	n.mu.Lock()
	n.codes = append(n.codes, code)
	n.mu.Unlock()
}

func (n *refusalNotes) told() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.codes)
}

// A swarm agent that reports no swarm node once is told to wait, quietly: it stays enrolled, nothing is
// written to the audit log and nobody is notified. The second such hello in a row revokes it as before
// (D-08, D-09, D-10).
func TestHelloQuietFirstStrikeThenRevoke(t *testing.T) {
	notes := &refusalNotes{}
	srv := tunneltest.Start(t, tunneltest.Options{AuditRefusals: true, Notifier: notes})
	env := srv.NewEnvironment(t, "Production")
	first := srv.Dial(t, tunneltest.Agent{Token: env.Token, Facts: swarmFacts("worker-1")})
	if first.Welcome == nil {
		t.Fatalf("enrolment refused: %+v (err %v)", first.Refuse, first.Err)
	}
	id := first.Identity
	var stored sql.NullString
	if err := srv.Store.Read.QueryRow(`SELECT swarm_node_id FROM agents WHERE id = ?`, id.AgentID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored.String != "node-worker-1" {
		t.Fatalf("stored swarm node = %q, want node-worker-1: enrolment did not store it, so the hello check has nothing to judge", stored.String)
	}
	awaitRegistered(t, srv.Hub, id.AgentID)
	_ = first.WS.CloseNow()
	awaitGone(t, srv.Hub, id.AgentID, "the enrolment session to close")

	noSwarm := *swarmFacts("worker-1")
	noSwarm.Swarm = nil

	c := srv.Dial(t, tunneltest.Agent{Identity: &id, Facts: &noSwarm})
	refusedWith(t, c, wire.RefuseRateLimited)
	if c.Refuse.RetryAfterMs != 15000 {
		t.Errorf("retryAfterMs = %d, want 15000", c.Refuse.RetryAfterMs)
	}
	var status string
	if err := srv.Store.Read.QueryRow(`SELECT status FROM agents WHERE id = ?`, id.AgentID).Scan(&status); err != nil || status != "active" {
		t.Fatalf("agent status = %q (%v) after the first strike, want active", status, err)
	}
	if n := scalar(t, srv, `SELECT COUNT(*) FROM audit_log WHERE action = 'agent.enrol_refused'`); n != 0 {
		t.Errorf("%d agent.enrol_refused rows after the first strike, want none", n)
	}
	if n := scalar(t, srv, `SELECT COUNT(*) FROM audit_log WHERE action = 'agent.auto_revoked'`); n != 0 {
		t.Errorf("%d agent.auto_revoked rows after the first strike, want none", n)
	}
	if got := notes.told(); len(got) != 0 {
		t.Errorf("the notifier was told %v after the first strike, want nothing", got)
	}

	refusedWith(t, srv.Dial(t, tunneltest.Agent{Identity: &id, Facts: &noSwarm}), wire.ReasonRevoked)
	if n := scalar(t, srv, `SELECT COUNT(*) FROM audit_log WHERE action = 'agent.auto_revoked' AND details LIKE '%node_changed%'`); n != 1 {
		t.Errorf("%d agent.auto_revoked rows for node_changed after the second hello, want 1", n)
	}
	if got := notes.told(); !slices.Equal(got, []string{wire.ReasonRevoked}) {
		t.Errorf("the notifier was told %v, want the revoked refusal once", got)
	}
}

// helloRefuser wraps the real verifier and refuses every hello with refusal.
type helloRefuser struct {
	tunnel.Verifier
	refusal tunnel.Refusal
}

func (h *helloRefuser) Hello(context.Context, tunnel.HelloRequest) (tunnel.HelloResult, error) {
	r := h.refusal
	return tunnel.HelloResult{}, &r
}

// A quiet refusal is logged and sent to the agent with its wait, and the hub records and notifies nothing for
// it; the same refusal that is not quiet is recorded and notified as before (D-09).
func TestRefuseErrorQuietSkipsTheNotifierAndTheAudit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		quiet bool
		rows  int
		calls int
	}{
		{name: "quiet", quiet: true},
		{name: "not quiet", quiet: false, rows: 1, calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notes := &refusalNotes{}
			ref := &helloRefuser{refusal: tunnel.Refusal{
				Code: wire.RefuseRateLimited, Detail: "wait", AuditReason: "test_wait", RetryAfter: 2 * time.Second, Quiet: tc.quiet,
			}}
			srv := tunneltest.Start(t, tunneltest.Options{
				AuditRefusals: true, Notifier: notes,
				Verifier: func(real tunnel.Verifier) tunnel.Verifier {
					ref.Verifier = real
					return ref
				},
			})
			env := srv.NewEnvironment(t, "Production")
			first := srv.Enrol(t, env)
			awaitRegistered(t, srv.Hub, first.Identity.AgentID)
			id := first.Identity
			_ = first.WS.CloseNow()
			awaitGone(t, srv.Hub, id.AgentID, "the enrolment session to close")

			c := srv.Hello(t, id)
			refusedWith(t, c, wire.RefuseRateLimited)
			if c.Refuse.RetryAfterMs != 2000 {
				t.Errorf("retryAfterMs = %d, want 2000", c.Refuse.RetryAfterMs)
			}
			if n := scalar(t, srv, `SELECT COUNT(*) FROM audit_log WHERE action = 'agent.enrol_refused'`); n != tc.rows {
				t.Errorf("%d agent.enrol_refused rows, want %d", n, tc.rows)
			}
			if got := notes.told(); len(got) != tc.calls {
				t.Errorf("the notifier was told %v, want %d call(s)", got, tc.calls)
			}
		})
	}
}
