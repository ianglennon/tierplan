// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/internal/updates"
)

// Phase 35, D-14, D-15, D-24: an image update that carries a reasoned override.

// updateOverrideFix is a swarm environment with a fake gate that allows overrides and a service with an update to take, and the
// callers: an Operator, and an Operator who also holds vulns.override.
type updateOverrideFix struct {
	f        *envFix
	e        envBody
	gate     *stackopstest.FakeScanGate
	operator *roleCaller
	override *roleCaller
}

func newUpdateOverrideFix(t *testing.T, overridesAllowed bool) *updateOverrideFix {
	t.Helper()
	gate := stackopstest.NewFakeScanGate()
	gate.PolicyAnswer.Blocking, gate.PolicyAnswer.OverrideAllowed = true, overridesAllowed
	heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
	f, e := updateEnvTuned(t, heads, func(f *envFix) { f.scanGate = gate }, nil, plainService("web", 'a'))
	if rec := f.checkNow(t, e); rec.code != http.StatusOK {
		t.Fatalf("check now: %d %s", rec.code, rec.body)
	}
	return &updateOverrideFix{
		f: f, e: e, gate: gate,
		operator: f.caller(t, e, "operator-1", "operator"),
		override: f.overrideCaller(t, e, "overrider-1"),
	}
}

// serviceUpdateJSON is the update request of the service web, with the given extra fields (a JSON object body's inside, left out when empty).
func serviceUpdateJSON(extra string) string {
	b := `{"kind":"service","name":"web","expect":{"web":"` + updDigest('b') + `"}`
	if extra != "" {
		b += "," + extra
	}
	return b + `}`
}

func TestUpdateOverrideReachesGate(t *testing.T) {
	t.Parallel()
	o := newUpdateOverrideFix(t, true)

	rec := o.override.do(http.MethodPost, "updates/run", serviceUpdateJSON(`"vulnOverride":`+overrideJSON("CVE not reachable here", overrideKey)))
	if rec.Code != http.StatusOK {
		t.Fatalf("update with an override: %d %s", rec.Code, rec.Body)
	}
	job := o.f.awaitUpdate(t, answerOf[updateRunAnswer](t, rec).JobID)
	if job.State != jobs.JobDone {
		t.Fatalf("job = %+v, want it done", job)
	}

	reqs := o.gate.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the gate was asked %d times, want once", len(reqs))
	}
	got := reqs[0]
	if got.Override == nil || got.Override.Reason != "CVE not reachable here" || len(got.Override.Keys) != 1 || got.Override.Keys[0] != overrideKey {
		t.Fatalf("the gate's override = %+v, want the reason and the one key", got.Override)
	}
	if got.Caller.Principal == nil || got.Caller.Principal.Name != "overrider-1" || got.Caller.Actor == "" {
		t.Errorf("the gate's caller = %+v, want the person who sent the override", got.Caller)
	}
	if got.Automatic {
		t.Error("an update a person started reached the gate as automatic")
	}
}

func TestUpdateWithoutOverrideHasNone(t *testing.T) {
	t.Parallel()
	o := newUpdateOverrideFix(t, true)

	rec := o.operator.do(http.MethodPost, "updates/run", serviceUpdateJSON(""))
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	o.f.awaitUpdate(t, answerOf[updateRunAnswer](t, rec).JobID)
	reqs := o.gate.Requests()
	if len(reqs) != 1 || reqs[0].Override != nil {
		t.Fatalf("the gate's requests = %+v, want one with no override", reqs)
	}
}

// D-15: the route refuses an override that could never be honoured before a job starts, with the same codes as a deploy.
func TestUpdateOverridePrecheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		allowed bool
		caller  func(*updateOverrideFix) *roleCaller
		body    string
		status  int
		code    string
	}{
		{"without the permission", true, func(o *updateOverrideFix) *roleCaller { return o.operator },
			overrideJSON("accepted", overrideKey), http.StatusForbidden, "vuln_override_forbidden"},
		{"overrides off for the environment", false, func(o *updateOverrideFix) *roleCaller { return o.override },
			overrideJSON("accepted", overrideKey), http.StatusConflict, "vuln_override_not_allowed"},
		{"a reason of only spaces", true, func(o *updateOverrideFix) *roleCaller { return o.override },
			overrideJSON("   ", overrideKey), http.StatusUnprocessableEntity, "vuln_override_reason"},
		{"a key that does not parse", true, func(o *updateOverrideFix) *roleCaller { return o.override },
			overrideJSON("accepted", "nonsense"), http.StatusUnprocessableEntity, "vuln_override_keys"},
		{"no key at all", true, func(o *updateOverrideFix) *roleCaller { return o.override },
			`{"reason":"accepted","keys":[]}`, http.StatusUnprocessableEntity, "vuln_override_keys"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := newUpdateOverrideFix(t, tc.allowed)

			rec := tc.caller(o).do(http.MethodPost, "updates/run", serviceUpdateJSON(`"vulnOverride":`+tc.body))
			if rec.Code != tc.status {
				t.Fatalf("update: %d %s, want %d", rec.Code, rec.Body, tc.status)
			}
			if problemType(t, rec) != tc.code {
				t.Errorf("problem type = %q, want %q: %s", problemType(t, rec), tc.code, rec.Body)
			}
			if n := o.gate.Judged(); n != 0 {
				t.Errorf("the gate was asked %d times, want none", n)
			}
			if n := len(o.f.fake.ServiceUpdates()); n != 0 {
				t.Errorf("%d service writes, want none: nothing may start", n)
			}
			if started := o.f.jobHub.List(func(j jobs.Job) bool { return j.Kind == updates.JobKind }); len(started) != 0 {
				t.Errorf("jobs = %+v, want none", started)
			}
		})
	}
}
