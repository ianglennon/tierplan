// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

// fakeOverrideChecker answers every permission question the same, and keeps what it was asked.
type fakeOverrideChecker struct {
	mu    sync.Mutex
	allow bool
	perms []rbac.Perm
	envs  []string
}

func (c *fakeOverrideChecker) Check(_ context.Context, _ *rbac.Principal, req rbac.Requirement, envID string) rbac.Decision {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.perms = append(c.perms, req.Perm)
	c.envs = append(c.envs, envID)
	return rbac.Decision{Allowed: c.allow}
}

var alice = &rbac.Principal{Type: rbac.PrincipalUser, ID: "u-alice", Name: "alice"}

// blockingFix is a gate fixture whose environment blocks, with the findings stored for the key of the one image.
func blockingFix(t *testing.T, n int, fs ...scanwire.Finding) (*gateFix, Key) {
	t.Helper()
	f, k := bareBlockingFix(t, n)
	f.addClassic("env-a", "agent-a", k)
	f.named("env-a", "agent-a", gateRef)
	if len(fs) > 0 {
		f.storeCurrent(k, ScopeShared, "agent-a", fs...)
	}
	return f, k
}

// bareBlockingFix is a gate fixture whose environment blocks, with no holder of the key yet.
func bareBlockingFix(t *testing.T, n int) (*gateFix, Key) {
	t.Helper()
	f := newGateFix(t, "env-a")
	f.setPolicy("env-a", Overrides{Enabled: ptr(true), BlockEnabled: ptr(true)})
	return f, storeKey(n)
}

// overrideReq is a manual deploy request that carries an override naming keys.
func overrideReq(reason string, keys ...string) stackops.GateRequest {
	return stackops.GateRequest{
		EnvID: "env-a", Subject: "web", SubjectKind: "stack", Images: []stackops.GateImage{gateImageOn("agent-a")},
		Override: &stackops.GateOverride{Reason: reason, Keys: keys},
		Caller:   stackops.Caller{Principal: alice, Actor: "alice"},
	}
}

func (f *gateFix) judgeReq(req stackops.GateRequest) (jobs.Job, stackops.GateVerdict) {
	f.t.Helper()
	return f.finish(f.startJudgeReq(req))
}

func TestGateRefusesBlocked(t *testing.T) {
	f, k := blockingFix(t, 1, score("CVE-9-8", "libz", 9.8))
	job, v := f.judge("env-a", gateImageOn("agent-a"))
	if v.Outcome != stackops.GateRefused || v.Code != stackops.CodeVulnBlocked || v.Image != gateRef || !v.Blocking {
		t.Fatalf("verdict = %+v, want refused vuln_blocked for %s with Blocking", v, gateRef)
	}
	if v.Service != "web" {
		t.Errorf("Service = %q, want the service of the refused image (web)", v.Service)
	}
	if len(v.Keys) != 1 || v.Keys[0] != k.String() {
		t.Errorf("Keys = %v, want [%s]", v.Keys, k.String())
	}
	if want := gateRef + " has 1 finding at or above 9.0."; v.Message != want {
		t.Errorf("Message = %q, want %q", v.Message, want)
	}
	row := oneRow(t, job)
	if row.State != jobs.ItemDone || row.Result[rkOutcome] != "blocked" || row.Result[rkBlockCount] != "1" || row.Result[rkPhase] != "done" {
		t.Errorf("row = %s %v, want done, blocked, blockCount 1", row.State, row.Result)
	}
}

func TestGateBlockBoundary(t *testing.T) {
	unscored := scanwire.Finding{ID: "CVE-U", Pkg: "libu", PkgType: "os", Installed: "1", Severity: "UNKNOWN"}
	cases := []struct {
		name     string
		blockMin *int
		fs       []scanwire.Finding
		ignore   string
		blocks   bool
	}{
		{"exactly the threshold", nil, []scanwire.Finding{score("CVE-A", "libz", 9.0)}, "", true},
		{"just under", nil, []scanwire.Finding{score("CVE-A", "libz", 8.9)}, "", false},
		{"8.94 rounds down", nil, []scanwire.Finding{score("CVE-A", "libz", 8.94)}, "", false},
		{"unscored", nil, []scanwire.Finding{unscored}, "", false},
		{"ignored", nil, []scanwire.Finding{score("CVE-IGN", "libz", 9.8)}, "CVE-IGN", false},
		{"7.44 under 7.5", ptr(75), []scanwire.Finding{score("CVE-A", "libz", 7.44)}, "", false},
		{"7.5 at 7.5", ptr(75), []scanwire.Finding{score("CVE-A", "libz", 7.5)}, "", true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := blockingFix(t, 10+i, tc.fs...)
			if tc.blockMin != nil {
				f.setPolicy("env-a", Overrides{Enabled: ptr(true), BlockEnabled: ptr(true), BlockMin: tc.blockMin})
			}
			if tc.ignore != "" {
				f.view.Ignores = fakeIgnores{{ID: "ig-1", VulnID: tc.ignore, Reason: "accepted"}}
			}
			_, v := f.judge("env-a", gateImageOn("agent-a"))
			if tc.blocks != (v.Outcome == stackops.GateRefused) {
				t.Errorf("outcome = %q, want blocked=%v", v.Outcome, tc.blocks)
			}
		})
	}
}

func TestGateBlockingOffStillWarns(t *testing.T) {
	f, _ := blockingFix(t, 2, score("CVE-9-8", "libz", 9.8))
	f.setPolicy("env-a", Overrides{Enabled: ptr(true), BlockEnabled: ptr(false)})
	job, v := f.judge("env-a", gateImageOn("agent-a"))
	if v.Outcome != stackops.GateWarned || v.Blocking {
		t.Fatalf("verdict = %+v, want warned and not blocking (D-26)", v)
	}
	if row := oneRow(t, job); row.Result[rkOutcome] != stackops.GateWarned {
		t.Errorf("row = %v, want warned", row.Result)
	}
}

func TestGateUnverifiedRefusesWhenBlocking(t *testing.T) {
	failed := func(code string) func(*gateFix, Key) {
		return func(f *gateFix, k Key) {
			f.addClassic("env-a", "agent-a", k)
			f.hub.script("agent-a", answer(errOutcome(code), nil))
		}
	}
	cases := []struct {
		name  string
		code  string
		setup func(*gateFix, Key)
	}{
		{"db_missing", scanwire.ErrDBMissing, failed(scanwire.ErrDBMissing)},
		{"db_schema", scanwire.ErrDBSchema, failed(scanwire.ErrDBSchema)},
		{"too_large", scanwire.ErrTooLarge, failed(scanwire.ErrTooLarge)},
		{"resource_limit", scanwire.ErrResourceLimit, failed(scanwire.ErrResourceLimit)},
		{"result_too_large", scanwire.ErrResultTooLarge, failed(scanwire.ErrResultTooLarge)},
		{"scanner_error", scanwire.ErrScannerError, failed(scanwire.ErrScannerError)},
		{"no_capable_holder", ReasonNoCapableHolder, func(f *gateFix, k Key) {
			f.addClassic("env-a", "agent-a", k)
			hs := f.holdersOf("env-a")
			hs[0].Connected = false
			f.holders.set("env-a", hs...)
		}},
		{"agent_needs_update", ReasonAgentNeedsUpdate, func(f *gateFix, k Key) {
			f.holders.set("env-a", classicHolder("env-a", "agent-a", k))
		}},
		{"disabled_by_host", ReasonDisabledByHost, func(f *gateFix, k Key) {
			f.addClassic("env-a", "agent-a", k)
			f.hub.mu.Lock()
			v := f.hub.views["agent-a"]
			v.Facts.State = wire.ScanStateDisabledByHost
			f.hub.views["agent-a"] = v
			f.hub.mu.Unlock()
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, k := bareBlockingFix(t, 100+i)
			tc.setup(f, k)
			f.named("env-a", "agent-a", gateRef)
			f.start()
			job, v := f.judge("env-a", gateImageOn("agent-a"))
			if v.Outcome != stackops.GateRefused || v.Code != stackops.CodeVulnUnverified || v.Image != gateRef {
				t.Fatalf("verdict = %+v, want refused vuln_unverified for %s", v, gateRef)
			}
			row := oneRow(t, job)
			if row.State != jobs.ItemDone || row.Result[rkOutcome] != "unverified" || row.Result[rkReasonCode] != tc.code ||
				row.Result[rkPhase] != "done" {
				t.Errorf("row = %s %v, want done, unverified, reasonCode %s", row.State, row.Result, tc.code)
			}
			if !strings.Contains(v.Message, tc.code) {
				t.Errorf("Message = %q, want it to name %s", v.Message, tc.code)
			}
		})
	}
}

func TestGateTimeoutBlockingKeepsScan(t *testing.T) {
	f, _ := blockingFix(t, 8)
	// The service is not running, so the scan waits in the queue for the whole budget.
	sj := f.startJudge("env-a", gateImageOn("agent-a"))
	f.awaitRow(sj.id, "scan:"+gateRef, func(jobs.Item) bool { return true })
	f.clk.Advance(GateBudget)

	job, v := f.finish(sj)
	if v.Outcome != stackops.GateRefused || v.Code != stackops.CodeVulnUnverified {
		t.Fatalf("verdict = %+v, want refused vuln_unverified for a timeout under blocking", v)
	}
	if row := oneRow(t, job); row.Result[rkOutcome] != "unverified" || row.Result[rkReasonCode] != CodeGateTimeout {
		t.Errorf("row = %v, want unverified with gate_timeout", row.Result)
	}
	if live := f.svc.Live("env-a"); len(live) != 1 {
		t.Fatalf("queue = %+v, want the scan left in place (D-07)", live)
	}
}

func TestGateOverrideCoversExactKeys(t *testing.T) {
	f, k := blockingFix(t, 20, score("CVE-9-8", "libz", 9.8))
	chk := &fakeOverrideChecker{allow: true}
	f.gate.Audit = &fakeAudit{} // an override is honoured only with a row to record it in
	f.gate.Checker = chk
	job, v := f.judgeReq(overrideReq("accepted risk", k.String()))
	if v.Outcome != stackops.GateOverridden || v.Code != stackops.CodeVulnBlocked || !v.Blocking || !v.OverrideAllowed {
		t.Fatalf("verdict = %+v, want overridden", v)
	}
	if row := oneRow(t, job); row.State != jobs.ItemDone || row.Result[rkOutcome] != stackops.GateOverridden {
		t.Errorf("row = %s %v, want done and overridden", row.State, row.Result)
	}
	if len(chk.perms) != 1 || chk.perms[0] != rbac.PermVulnsOverride || chk.envs[0] != "env-a" {
		t.Errorf("checker asked %v on %v, want vulns.override on env-a", chk.perms, chk.envs)
	}
	if strings.Contains(v.Message, "accepted risk") {
		t.Errorf("Message = %q, must not carry the override reason", v.Message)
	}
}

func TestGateOverrideAcceptsTokenForm(t *testing.T) {
	f, k := blockingFix(t, 21, score("CVE-9-8", "libz", 9.8))
	f.gate.Checker = &fakeOverrideChecker{allow: true}
	f.gate.Audit = &fakeAudit{} // an override is honoured only with a row to record it in
	_, v := f.judgeReq(overrideReq("accepted risk", k.Token()))
	if v.Outcome != stackops.GateOverridden {
		t.Fatalf("verdict = %+v, want a key given as its token to be honoured", v)
	}
}

func TestGateOverrideMissingKeyStillRefused(t *testing.T) {
	f, k := blockingFix(t, 22, score("CVE-9-8", "libz", 9.8))
	f.gate.Checker = &fakeOverrideChecker{allow: true}
	moved := storeKey(999) // the digest a moved tag produced
	for name, keys := range map[string][]string{
		"another digest":              {moved.String()},
		"same digest, other platform": {Key{Digest: k.Digest, Platform: "linux/arm64"}.String()},
	} {
		t.Run(name, func(t *testing.T) {
			_, v := f.judgeReq(overrideReq("accepted risk", keys...))
			if v.Outcome != stackops.GateRefused || v.Code != stackops.CodeVulnBlocked {
				t.Fatalf("verdict = %+v, want refused vuln_blocked", v)
			}
			if !strings.Contains(v.Message, "does not name") {
				t.Errorf("Message = %q, want it to say the override does not name the image", v.Message)
			}
		})
	}
}

// TestGateOverrideNeedsAKey pins that an override naming no key is never honoured, even when every refused row
// has no key of its own to name (an image no node holds).
func TestGateOverrideNeedsAKey(t *testing.T) {
	for name, keys := range map[string][]string{
		"no keys":    nil,
		"unparsable": {"not a key"},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := bareBlockingFix(t, 23)
			f.gate.Checker = &fakeOverrideChecker{allow: true}
			f.start()
			job, v := f.judgeReq(overrideReq("accepted risk", keys...))
			if row := oneRow(t, job); row.Result[rkKey] != "" {
				t.Fatalf("row keys = %v, want a refused row with no key", row.Result[rkKey])
			}
			if v.Outcome != stackops.GateRefused || v.Code != stackops.CodeVulnUnverified {
				t.Fatalf("verdict = %+v, want refused vuln_unverified", v)
			}
			if !strings.Contains(v.Message, "names no image") {
				t.Errorf("Message = %q, want it to say the override names no image", v.Message)
			}
		})
	}
}

func TestGateOverrideRejudged(t *testing.T) {
	cases := []struct {
		name  string
		allow bool
		setup func(*gateFix)
		want  string
	}{
		{"permission lost", false, nil, "permission"},
		{"overrides off", true, func(f *gateFix) {
			f.setPolicy("env-a", Overrides{Enabled: ptr(true), BlockEnabled: ptr(true), OverrideAllowed: ptr(false)})
		}, "turned off"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, k := blockingFix(t, 30+i, score("CVE-9-8", "libz", 9.8))
			f.gate.Checker = &fakeOverrideChecker{allow: tc.allow}
			if tc.setup != nil {
				tc.setup(f)
			}
			job, v := f.judgeReq(overrideReq("accepted risk", k.String()))
			if v.Outcome != stackops.GateRefused || !strings.Contains(v.Message, tc.want) {
				t.Fatalf("verdict = %+v, want a refusal whose Message says %q", v, tc.want)
			}
			if row := oneRow(t, job); row.Result[rkOutcome] != "blocked" {
				t.Errorf("row = %v, want it left blocked", row.Result)
			}
		})
	}
	t.Run("no checker", func(t *testing.T) {
		f, k := blockingFix(t, 40, score("CVE-9-8", "libz", 9.8))
		_, v := f.judgeReq(overrideReq("accepted risk", k.String()))
		if v.Outcome != stackops.GateRefused {
			t.Fatalf("verdict = %+v, want a gate with no checker to honour no override", v)
		}
	})
}

func TestGateAutomaticNeverOverrides(t *testing.T) {
	f, k := blockingFix(t, 50, score("CVE-9-8", "libz", 9.8))
	f.gate.Checker = &fakeOverrideChecker{allow: true}
	req := overrideReq("accepted risk", k.String())
	req.Automatic = true
	_, v := f.judgeReq(req)
	if v.Outcome != stackops.GateRefused || !v.Automatic || !strings.Contains(v.Message, "never overridden") {
		t.Fatalf("verdict = %+v, want an automatic refusal that says so", v)
	}
}

func TestGateOverrideUnverified(t *testing.T) {
	f, k := blockingFix(t, 60)
	f.gate.Checker = &fakeOverrideChecker{allow: true}
	f.gate.Audit = &fakeAudit{} // an override is honoured only with a row to record it in
	f.hub.script("agent-a", answer(errOutcome(scanwire.ErrDBMissing), nil))
	f.start()
	job, v := f.judgeReq(overrideReq("db is being rebuilt", k.String()))
	if v.Outcome != stackops.GateOverridden || v.Code != stackops.CodeVulnUnverified {
		t.Fatalf("verdict = %+v, want an unverified key named in the override to be overridden", v)
	}
	if row := oneRow(t, job); row.Result[rkOutcome] != stackops.GateOverridden || row.Result[rkReasonCode] != scanwire.ErrDBMissing {
		t.Errorf("row = %v, want overridden, keeping its reason code", row.Result)
	}
}

// auditFix is a blocking gate with a recording sink and a checker that allows.
func auditFix(t *testing.T, n int, fs ...scanwire.Finding) (*gateFix, Key, *fakeAudit) {
	t.Helper()
	f, k := blockingFix(t, n, fs...)
	sink := &fakeAudit{}
	f.gate.Audit = sink
	f.gate.Checker = &fakeOverrideChecker{allow: true}
	return f, k, sink
}

func TestGateAuditBlockRecorded(t *testing.T) {
	// Ten findings at or above 9.0, highest first, and two under it that do not count.
	var fs []scanwire.Finding
	for i, v3 := range []float64{9.9, 9.8, 9.7, 9.6, 9.5, 9.4, 9.3, 9.2, 9.1, 9.0, 8.9, 8.8} {
		fs = append(fs, score("CVE-"+string(rune('A'+i)), "libz", v3))
	}
	f, k, sink := auditFix(t, 70, fs...)
	req := overrideReq("")
	req.Override = nil
	_, v := f.judgeReq(req)
	if v.Outcome != stackops.GateRefused {
		t.Fatalf("verdict = %+v, want refused", v)
	}
	rows := sink.rows()
	if len(rows) != 1 {
		t.Fatalf("%d audit rows, want one vuln.block_recorded", len(rows))
	}
	e := rows[0]
	if e.Action != audit.ActionVulnBlockRecorded || e.TargetType != "environment" || e.TargetID != "env-a" || e.EnvID != "env-a" ||
		e.Result != audit.ResultDenied || e.Actor.ID != "u-alice" || e.Actor.Type != audit.ActorUser {
		t.Errorf("entry = %+v, want vuln.block_recorded on env-a by alice", e)
	}
	d := e.Details
	if d["subject_kind"] != "stack" || d["subject"] != "web" || d["image"] != gateRef || d["digests"] != k.String() ||
		d["outcome"] != "blocked" || d["block_count"] != "10" || d["threshold"] != "9.0" ||
		d["db_built"] != ingestDBBuilt.UTC().Format(time.RFC3339) {
		t.Errorf("details = %v", d)
	}
	ids := strings.Split(d["finding_ids"], ",")
	if len(ids) != 10 { // only the findings at or above 9.0 count; the others do not block
		t.Errorf("finding_ids = %q, want the 10 blocking ones", d["finding_ids"])
	}
	if ids[0] != "CVE-A" {
		t.Errorf("finding_ids = %q, want the highest score first", d["finding_ids"])
	}
	if _, has := d["reason"]; has {
		t.Errorf("details = %v, a refusal carries no override reason", d)
	}
}

func TestGateAuditFindingIDsCapped(t *testing.T) {
	var fs []scanwire.Finding
	for i := range 14 {
		fs = append(fs, score("CVE-"+string(rune('A'+i)), "libz", 9.9))
	}
	f, _, sink := auditFix(t, 71, fs...)
	f.judgeReq(overrideReq("x", "nope"))
	rows := sink.rows()
	if len(rows) != 1 {
		t.Fatalf("%d audit rows, want 1", len(rows))
	}
	if got := len(strings.Split(rows[0].Details["finding_ids"], ",")); got != 10 {
		t.Errorf("finding_ids has %d IDs, want at most 10", got)
	}
	if rows[0].Details["block_count"] != "14" {
		t.Errorf("block_count = %q, want 14", rows[0].Details["block_count"])
	}
}

func TestGateAuditUnverified(t *testing.T) {
	f, k, sink := auditFix(t, 72)
	f.hub.script("agent-a", answer(errOutcome(scanwire.ErrResourceLimit), nil))
	f.start()
	req := overrideReq("")
	req.Override = nil
	_, v := f.judgeReq(req)
	if v.Outcome != stackops.GateRefused {
		t.Fatalf("verdict = %+v, want refused", v)
	}
	rows := sink.rows()
	if len(rows) != 1 || rows[0].Action != audit.ActionVulnBlockRecorded {
		t.Fatalf("audit rows = %+v, want one vuln.block_recorded", rows)
	}
	d := rows[0].Details
	if d["outcome"] != "unverified" || d["reason_code"] != scanwire.ErrResourceLimit || d["digests"] != k.String() {
		t.Errorf("details = %v, want unverified with reason_code and the digest", d)
	}
	if _, has := d["finding_ids"]; has {
		t.Errorf("details = %v, an unverified row lists no findings", d)
	}
	if _, has := d["db_built"]; has {
		t.Errorf("details = %v, no result was judged so there is no db_built", d)
	}
}

func TestGateAuditOverrideUsed(t *testing.T) {
	f, k, sink := auditFix(t, 73, score("CVE-9-8", "libz", 9.8))
	_, v := f.judgeReq(overrideReq("accepted until the patch lands", k.String()))
	if v.Outcome != stackops.GateOverridden {
		t.Fatalf("verdict = %+v, want overridden", v)
	}
	rows := sink.rows()
	if len(rows) != 1 {
		t.Fatalf("%d audit rows, want exactly one vuln.override_used and no block_recorded", len(rows))
	}
	e := rows[0]
	if e.Action != audit.ActionVulnOverrideUsed || e.Result != audit.ResultSuccess {
		t.Errorf("entry = %+v, want vuln.override_used", e)
	}
	d := e.Details
	if d["reason"] != "accepted until the patch lands" || d["image"] != gateRef || d["digests"] != k.String() ||
		d["outcome"] != "blocked" || d["block_count"] != "1" || d["finding_ids"] != "CVE-9-8" {
		t.Errorf("details = %v", d)
	}
}

func TestGateAuditAutomaticActor(t *testing.T) {
	f, k, sink := auditFix(t, 74, score("CVE-9-8", "libz", 9.8))
	req := overrideReq("x", k.String())
	req.Automatic = true
	f.judgeReq(req)
	rows := sink.rows()
	if len(rows) != 1 || rows[0].Action != audit.ActionVulnBlockRecorded {
		t.Fatalf("audit rows = %+v, want one vuln.block_recorded", rows)
	}
	if rows[0].Actor != audit.SystemVulnScan {
		t.Errorf("actor = %+v, want the system actor for an automatic refusal", rows[0].Actor)
	}
	if _, has := rows[0].Details["reason"]; has {
		t.Errorf("details = %v, an override that is not honoured leaves no reason", rows[0].Details)
	}
}

func TestGateAuditOverrideReasonLength(t *testing.T) {
	f, k, sink := auditFix(t, 75, score("CVE-9-8", "libz", 9.8))
	reason := strings.Repeat("é", 500)
	f.judgeReq(overrideReq(reason, k.String()))
	rows := sink.rows()
	if len(rows) != 1 || rows[0].Details["reason"] != reason {
		t.Fatalf("audit rows = %+v, want the 500-character reason whole", rows)
	}
}

func TestGateOverrideNotRecordedIsRefused(t *testing.T) {
	f, k, sink := auditFix(t, 76, score("CVE-9-8", "libz", 9.8))
	sink.err = errors.New("disk full")
	_, v := f.judgeReq(overrideReq("accepted", k.String()))
	if v.Outcome != stackops.GateRefused || !strings.Contains(v.Message, "could not be recorded") {
		t.Fatalf("verdict = %+v, want an override that cannot be audited not to be used", v)
	}
}

func TestGateNoAuditSinkStillRefuses(t *testing.T) {
	f, _ := blockingFix(t, 77, score("CVE-9-8", "libz", 9.8))
	_, v := f.judge("env-a", gateImageOn("agent-a"))
	if v.Outcome != stackops.GateRefused {
		t.Fatalf("verdict = %+v, want refused with no audit sink wired", v)
	}
}
