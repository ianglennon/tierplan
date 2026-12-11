// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
)

// The paths that retire an agent row each write a security-tagged audit entry, so the audit
// log's Security view lists them (HARD-03, D-06). This file enumerates them: the admin Revoke
// is here, with the enrolment replace, the reaper's duplicate retire, the left-swarm and removed-node
// revokes and the node_changed revoke. An environment's removal is in package envs, and
// TestEveryAgentRowRetireIsEnumerated fails when a new retire path appears without being listed.

// detailsOf decodes the details of the audit entries of one action, oldest first.
func detailsOf(t *testing.T, r *rig, action string) []map[string]string {
	t.Helper()
	var out []map[string]string
	for _, raw := range auditRows(t, r.st, action) {
		d := map[string]string{}
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatalf("details %q: %v", raw, err)
		}
		out = append(out, d)
	}
	return out
}

func TestRevokeAuditIsSecurityTagged(t *testing.T) {
	r := newRig(t)
	c := r.create(t, "Swarm")
	res, err := r.enrolWith(t, c.JoinToken, swarmWorker)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Revoke(r.ctx, ops, c.EnvID, res.AgentID, "decommissioned", "203.0.113.5", "test"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	got := detailsOf(t, r, "agent.revoked")
	if len(got) != 1 {
		t.Fatalf("%d agent.revoked entries, want 1", len(got))
	}
	d := got[0]
	if d[audit.DetailTag] != audit.TagSecurity || d["node"] != "worker-1" || d["fingerprint"] == "" || d["reason"] != "decommissioned" {
		t.Errorf("details = %v, want tag=security with the node, fingerprint and reason as before", d)
	}
}

func TestRevokeAndBlockTagsOnlyTheRevoke(t *testing.T) {
	r := newRig(t)
	c := r.create(t, "Swarm")
	res, err := r.enrolWith(t, c.JoinToken, swarmWorker)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Revoke(r.ctx, ops, c.EnvID, res.AgentID, "", "", ""); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if got := detailsOf(t, r, "agent.revoked"); len(got) != 1 || got[0][audit.DetailTag] != audit.TagSecurity {
		t.Errorf("agent.revoked = %v, want one entry tagged security", got)
	}
	blocked := detailsOf(t, r, "agent.blocked")
	if len(blocked) != 2 {
		t.Fatalf("agent.blocked = %v, want one per identity", blocked)
	}
	for _, d := range blocked {
		if tag, ok := d[audit.DetailTag]; ok {
			t.Errorf("agent.blocked carries tag %q, want none: a block is not a retire", tag)
		}
	}
}

// onlyEntry is the details of the one entry of the action, failing when there are not exactly one.
func onlyEntry(t *testing.T, r *rig, action string) map[string]string {
	t.Helper()
	got := detailsOf(t, r, action)
	if len(got) != 1 {
		t.Fatalf("%d %s entries, want 1: %v", len(got), action, got)
	}
	return got[0]
}

func TestReplaceRetireIsSecurityTagged(t *testing.T) {
	r := newRig(t)
	c := r.create(t, "edge")
	host := standalone("ENG:EDGE-1", "edge-1")
	first := r.enrolFacts(t, c, host)
	second := r.enrolFacts(t, c, host)

	d := onlyEntry(t, r, "agent.revoked")
	if d[audit.DetailTag] != audit.TagSecurity || d["reason"] != "replaced" || d["replaced_by"] != second.id || d["node"] != "edge-1" {
		t.Errorf("details = %v, want tag=security reason=replaced replaced_by=%s node=edge-1", d, second.id)
	}
	var target string
	if err := r.st.Read.QueryRow(`SELECT target_id FROM audit_log WHERE action = 'agent.revoked'`).Scan(&target); err != nil || target != first.id {
		t.Errorf("target %q, %v; want the earlier agent %s", target, err, first.id)
	}
}

func TestReaperDuplicateRetireIsSecurityTagged(t *testing.T) {
	r, s, again := unverifiedDuplicate(t)
	r.svc.WithLive(liveSet{again.id: true})
	s.reaper.Observe(r.ctx, s.c.EnvID, s.list("prod", "w1", "w2"), s.managerRow.ID)

	d := onlyEntry(t, r, "agent.revoked")
	if d[audit.DetailTag] != audit.TagSecurity || d["source"] != "node_list" || d["replaced_by"] != again.id || d["reason"] != "replaced" {
		t.Errorf("details = %v, want tag=security source=node_list replaced_by=%s reason=replaced", d, again.id)
	}
}

func TestAutoRevokeLeftSwarmIsSecurityTagged(t *testing.T) {
	r := newRig(t)
	s := newSwarmEnv(t, r, "prod")
	missing := s.list("prod", "w1") // w2 has left
	s.reaper.Observe(r.ctx, s.c.EnvID, missing, s.managerRow.ID)
	s.reaper.Observe(r.ctx, s.c.EnvID, missing, s.managerRow.ID)

	d := onlyEntry(t, r, "agent.auto_revoked")
	if d[audit.DetailTag] != audit.TagSecurity || d["node"] != "wrk-2" || d["fingerprint"] == "" || d["reason"] == "" {
		t.Errorf("details = %v, want tag=security with the node, fingerprint and reason as before", d)
	}
}

func TestRemovedNodeRevokeIsSecurityTagged(t *testing.T) {
	r := newRig(t)
	s := newSwarmEnv(t, r, "prod")
	if err := r.svc.RevokeRemovedNode(r.ctx, admin, s.c.EnvID, s.w2.id, "203.0.113.9", "test-agent"); err != nil {
		t.Fatalf("RevokeRemovedNode: %v", err)
	}
	d := onlyEntry(t, r, "agent.revoked")
	if d[audit.DetailTag] != audit.TagSecurity || d["reason"] != "node_removed" || d["node"] != "wrk-2" {
		t.Errorf("details = %v, want tag=security reason=node_removed node=wrk-2", d)
	}
}

func TestNodeChangedRevokeStaysSecurityTagged(t *testing.T) {
	r, m, _, _ := nodeRig(t)
	if _, err := r.helloWith(m, worker("ENG:W1", "n2", "wrk-1")); err == nil {
		t.Fatal("the hello of a changed node was accepted")
	}
	entries := nodeChangedEntries(t, r, m.id)
	if len(entries) != 1 {
		t.Fatalf("%d agent.auto_revoked entries, want 1", len(entries))
	}
	d := entries[0]
	if d[audit.DetailTag] != audit.TagSecurity || d["stored_node"] != "n1" || d["reported_node"] != "n2" || d["source"] != "hello" {
		t.Errorf("details = %v, want tag=security stored_node=n1 reported_node=n2 source=hello", d)
	}
}

// An extra map a caller passes cannot drop or replace the tag: the helpers set it after the merge.
func TestARetireExtraCannotDropTheTag(t *testing.T) {
	t.Run("retireRows", func(t *testing.T) {
		r := newRig(t)
		c := r.create(t, "edge")
		first := r.enrolFacts(t, c, standalone("ENG:EDGE-1", "edge-1"))
		if err := r.svc.RetireRowsWithExtra(r.ctx, c.EnvID, first.id, map[string]string{audit.DetailTag: "other", "source": "test"}); err != nil {
			t.Fatal(err)
		}
		d := onlyEntry(t, r, "agent.revoked")
		if d[audit.DetailTag] != audit.TagSecurity || d["source"] != "test" {
			t.Errorf("details = %v, want tag=security and the extra source kept", d)
		}
	})
	t.Run("revokeKeepingHost", func(t *testing.T) {
		r := newRig(t)
		s := newSwarmEnv(t, r, "prod")
		if err := r.svc.RevokeKeepingHostWithExtra(r.ctx, s.c.EnvID, s.w2.id, map[string]string{audit.DetailTag: "other", "source": "test"}); err != nil {
			t.Fatal(err)
		}
		d := onlyEntry(t, r, "agent.auto_revoked")
		if d[audit.DetailTag] != audit.TagSecurity || d["source"] != "test" {
			t.Errorf("details = %v, want tag=security and the extra source kept", d)
		}
	})
}

// retireCallSites is the names of the functions in files that call a selector named RevokeAgent,
// the sqlc query that turns an agent row to revoked, sorted and without repeats.
func retireCallSites(fset *token.FileSet, files []*ast.File) []string {
	seen := map[string]bool{}
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "RevokeAgent" {
					seen[fn.Name.Name] = true
				}
				return true
			})
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// TestEveryAgentRowRetireIsEnumerated fails when a function other than the three below calls the
// RevokeAgent query: a new path that retires an agent row. Add it to the tests in this file, make it
// tag its audit entry security (D-06), and add its name to the set here.
func TestEveryAgentRowRetireIsEnumerated(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || filepath.Ext(name) != ".go" || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("no non-test .go files parsed: the guard would pass on nothing")
	}

	// A new retire path must also be added to the tests in this file and must tag its entry (D-06).
	want := []string{"Revoke", "retireRows", "revokeKeepingHost"}
	if got := retireCallSites(fset, files); !slices.Equal(got, want) {
		t.Errorf("functions that call RevokeAgent = %v, want %v: a new retire path must be listed here, tested above and security-tagged (D-06)", got, want)
	}

	// The checker reports a call in a function it was not told about.
	seeded, err := parser.ParseFile(fset, "seeded.go", `package agents
type svc struct{ q interface{ RevokeAgent() } }
func (s *svc) newRetire() { s.q.RevokeAgent() }
func (s *svc) unrelated() { s.q.GetAgent() }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := retireCallSites(fset, []*ast.File{seeded}); !slices.Equal(got, []string{"newRetire"}) {
		t.Errorf("the seeded source reported %v, want [newRetire]", got)
	}
}
