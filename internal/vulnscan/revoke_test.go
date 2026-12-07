// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// auditLog is an AuditSink that keeps what it is given.
type auditLog struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *auditLog) Record(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func (a *auditLog) list() []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.entries)
}

// revokeFix is a Revoker over a rig whose service is not running, so what it queues stays queued and can be read
// back through Live.
type revokeFix struct {
	*rig
	rv   *Revoker
	log  *auditLog
	done chan struct{}
}

func newRevokeFix(t *testing.T, envs ...string) *revokeFix {
	t.Helper()
	r := newRig(t, envs...)
	for _, env := range envs {
		r.setPolicy(env, Overrides{Enabled: ptr(true)})
	}
	f := &revokeFix{rig: r, log: &auditLog{}, done: make(chan struct{}, 8)}
	f.rv = &Revoker{Store: r.store, Service: r.svc, Policy: r.cache, Audit: f.log, Done: func() { f.done <- struct{}{} }}
	return f
}

// seed stores a result of k in scope that agent produced.
func (f *revokeFix) seed(k Key, scope Scope, agent string) {
	f.t.Helper()
	in := saveInput(k, scope, storeT0, testFinding("CVE-1"))
	in.Source.AgentID = agent
	if err := f.store.Save(testsupport.Context(f.t), in); err != nil {
		f.t.Fatal(err)
	}
}

func (f *revokeFix) awaitDone() { testsupport.Await(f.t, "the revoke to be handled", f.done) }

func (f *revokeFix) revoked(k Key, scope Scope) bool {
	f.t.Helper()
	r, ok, err := f.store.ResultFor(testsupport.Context(f.t), k, scope)
	if err != nil || !ok {
		f.t.Fatalf("ResultFor(%v, %s): ok %v err %v", k, scope, ok, err)
	}
	return r.SourceRevoked
}

func details(e audit.Entry) [3]string {
	return [3]string{e.Details["agent"], e.Details["results"], e.Details["requeued"]}
}

func TestRevokeMarksAndRequeues(t *testing.T) {
	f := newRevokeFix(t, "env-a", "env-b")
	shared, own, other := storeKey(1), storeKey(2), storeKey(3)
	f.seed(shared, ScopeShared, "agent-a")
	f.seed(own, "env-a", "agent-a")
	f.seed(other, ScopeShared, "agent-b")

	f.rv.OnRevoked("env-a", []string{"agent-a"})
	f.awaitDone()

	if !f.revoked(shared, ScopeShared) || !f.revoked(own, "env-a") {
		t.Error("agent-a's results are not marked")
	}
	if f.revoked(other, ScopeShared) {
		t.Error("agent-b's result was marked")
	}
	// Both are still readable, marked, until a scan replaces them.
	for _, k := range []Key{shared, own} {
		r, ok, err := f.store.ReadResult(testsupport.Context(t), k, "env-a")
		if err != nil || !ok || !r.SourceRevoked {
			t.Errorf("ReadResult(%v) = ok %v err %v revoked %v, want a readable, marked result", k, ok, err, r.SourceRevoked)
		}
	}

	rows := f.log.list()
	if len(rows) != 1 {
		t.Fatalf("audit rows = %+v, want one", rows)
	}
	e := rows[0]
	// Two requests for the shared key (one per scanning environment that shares), one for env-a's own.
	if e.Action != audit.ActionVulnResultSourceRevoked || e.Actor != audit.SystemVulnScan || e.EnvID != "env-a" ||
		e.TargetType != "agent" || e.TargetID != "agent-a" || e.Result != audit.ResultSuccess ||
		details(e) != [3]string{"agent-a", "2", "3"} {
		t.Errorf("audit row = %+v", e)
	}

	viewsOf := func(env string) map[Key]ItemView {
		m := map[Key]ItemView{}
		for _, v := range f.svc.Live(env) {
			m[*v.Target.Key] = v
		}
		return m
	}
	a, b := viewsOf("env-a"), viewsOf("env-b")
	if len(a) != 2 || len(b) != 1 {
		t.Fatalf("queued for env-a %v, env-b %v; want two and one", a, b)
	}
	for key, scope := range map[Key]Scope{shared: ScopeShared, own: "env-a"} {
		v, ok := a[key]
		if !ok || v.Scope != scope || v.Priority != PriorityOnDemand || v.Mode != ModeScan || v.State != ViewQueued {
			t.Errorf("env-a queued %+v for %v, want a queued on-demand scan in scope %s", v, key, scope)
		}
	}
	if v, ok := b[shared]; !ok || v.Scope != ScopeShared || v.Priority != PriorityOnDemand {
		t.Errorf("env-b queued %+v, want the shared key at on-demand priority", b)
	}
	if _, ok := b[own]; ok {
		t.Error("an environment's own result was queued for another environment")
	}
}

func TestRevokeNoResults(t *testing.T) {
	f := newRevokeFix(t, "env-a")
	f.rv.OnRevoked("env-a", []string{"agent-x"})
	f.awaitDone()
	rows := f.log.list()
	if len(rows) != 1 || details(rows[0]) != [3]string{"agent-x", "0", "0"} {
		t.Fatalf("audit rows = %+v, want one with results 0 and requeued 0", rows)
	}
	if live := f.svc.Live("env-a"); len(live) != 0 {
		t.Errorf("queued = %+v, want nothing", live)
	}
}

func TestRevokeOrderAndScanOff(t *testing.T) {
	// env-b does not scan, so a shared key is queued for env-a only.
	f := newRevokeFix(t, "env-a", "env-b")
	f.setPolicy("env-b", Overrides{Enabled: ptr(false)})
	f.seed(storeKey(1), ScopeShared, "agent-1")
	f.seed(storeKey(2), "env-b", "agent-2")
	f.seed(storeKey(3), ScopeShared, "agent-2")

	f.rv.OnRevoked("env-a", []string{"agent-2", "agent-1", "agent-2", ""})
	f.awaitDone()

	rows := f.log.list()
	if len(rows) != 2 {
		t.Fatalf("audit rows = %+v, want one per agent", rows)
	}
	// The order given, a repeat and an empty ID dropped. agent-2's own result is in a scope that does not scan.
	if details(rows[0]) != [3]string{"agent-2", "2", "1"} || details(rows[1]) != [3]string{"agent-1", "1", "1"} {
		t.Errorf("rows = %v, %v", details(rows[0]), details(rows[1]))
	}
	if live := f.svc.Live("env-b"); len(live) != 0 {
		t.Errorf("queued for an environment that does not scan: %+v", live)
	}
	if live := f.svc.Live("env-a"); len(live) != 2 {
		t.Errorf("queued for env-a: %+v, want the two shared keys", live)
	}
}

func TestRevokeDoesNotBlock(t *testing.T) {
	f := newRevokeFix(t, "env-a")
	f.seed(storeKey(1), ScopeShared, "agent-a")

	// Hold the store's one writer, so the marking cannot start.
	tx, err := f.store.St.Write.BeginTx(testsupport.Context(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			_ = tx.Rollback()
		}
	}
	defer release()

	returned := make(chan struct{})
	go func() {
		f.rv.OnRevoked("env-a", []string{"agent-a"})
		close(returned)
	}()
	testsupport.Await(t, "OnRevoked to return while the write is held", returned)
	select {
	case <-f.done:
		t.Fatal("the background work ended while the write was held")
	default:
	}
	if rows := f.log.list(); len(rows) != 0 {
		t.Fatalf("audited before the write was released: %+v", rows)
	}

	release()
	f.awaitDone()
	if rows := f.log.list(); len(rows) != 1 || details(rows[0])[1] != "1" {
		t.Errorf("audit rows after the release = %+v", rows)
	}
}

// insertAgentRow puts an agent row, as an enrolment and a later revoke would leave it.
func (f *revokeFix) insertAgentRow(env, id, status string) {
	f.t.Helper()
	if _, err := f.store.St.Write.Exec(`INSERT INTO agents (id, env_id, name, role, engine_id, public_key, cert_serial, cert_fingerprint, cert_not_after, agent_version, status, created_at)
		VALUES (?, ?, 'node', 'worker', 'ENG', x'00', '1', 'ff', 0, '0.2.0', ?, 0)`, id, env, status); err != nil {
		f.t.Fatal(err)
	}
}

// TestRevokeReconcile: a revoke whose marking failed or was lost to a restart is made good from the agents table:
// the results are marked, audited once and queued, and a second run finds nothing to do (review WR-07).
func TestRevokeReconcile(t *testing.T) {
	f := newRevokeFix(t, "env-a")
	revokedKey, activeKey, marked := storeKey(1), storeKey(2), storeKey(3)
	f.insertAgentRow("env-a", "agent-r", "revoked")
	f.insertAgentRow("env-a", "agent-ok", "active")
	f.seed(revokedKey, ScopeShared, "agent-r")
	f.seed(activeKey, ScopeShared, "agent-ok")
	f.seed(marked, "env-a", "agent-r")
	// One of the revoked agent's results was marked by the hook already.
	f.seed(marked, "env-a", "agent-r")
	if _, err := f.store.St.Write.Exec(`UPDATE vuln_results SET source_revoked = 1 WHERE digest = ?`, marked.Digest); err != nil {
		t.Fatal(err)
	}

	if n := f.rv.Reconcile(testsupport.Context(t)); n != 1 {
		t.Fatalf("Reconcile marked %d results, want only the unmarked one", n)
	}
	if !f.revoked(revokedKey, ScopeShared) || f.revoked(activeKey, ScopeShared) {
		t.Error("the revoked agent's result is not marked, or the active agent's is")
	}
	rows := f.log.list()
	if len(rows) != 1 || details(rows[0]) != [3]string{"agent-r", "1", "1"} || rows[0].EnvID != "env-a" {
		t.Fatalf("audit rows = %+v, want one for agent-r with 1 result and 1 scan queued", rows)
	}
	if live := f.svc.Live("env-a"); len(live) != 1 || *live[0].Target.Key != revokedKey || live[0].Priority != PriorityOnDemand {
		t.Errorf("queued = %+v, want the revoked key at on-demand priority", live)
	}
	if n := f.rv.Reconcile(testsupport.Context(t)); n != 0 || len(f.log.list()) != 1 {
		t.Errorf("a second Reconcile marked %d and left %d rows, want nothing done twice", n, len(f.log.list()))
	}
}

// TestRevokeRunReconcilesAtStartAndOnTheClock: Run reconciles when it starts, so a revoke lost to a restart is made
// good, and again every period on the clock it was given (review WR-07).
func TestRevokeRunReconcilesAtStartAndOnTheClock(t *testing.T) {
	f := newRevokeFix(t, "env-a")
	f.insertAgentRow("env-a", "agent-1", "revoked")
	f.insertAgentRow("env-a", "agent-2", "revoked")
	f.seed(storeKey(1), ScopeShared, "agent-1")
	clk := newTestClock(storeT0)
	counts := make(chan int, 4)
	f.rv.Clock, f.rv.Every, f.rv.Reconciled = clk, time.Hour, func(n int) { counts <- n }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.rv.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		testsupport.Await(t, "the reconcile loop to stop", done)
	})

	if n := testsupport.Await(t, "the first reconcile", counts); n != 1 {
		t.Fatalf("the first reconcile marked %d, want 1", n)
	}
	// A result of the second revoked agent turns up (its marking failed): the next period finds it.
	f.seed(storeKey(2), ScopeShared, "agent-2")
	clk.Tick(t, time.Hour)
	if n := testsupport.Await(t, "the second reconcile", counts); n != 1 {
		t.Fatalf("the second reconcile marked %d, want 1", n)
	}
	if !f.revoked(storeKey(2), ScopeShared) {
		t.Error("the second agent's result is not marked")
	}
}
