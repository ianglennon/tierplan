// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Phase 35, D-14, D-15, D-19: a stack deploy that carries a reasoned override.

// overrideKey is a content key in the form the gate answers: a digest and a platform.
const overrideKey = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa linux/amd64"

// overrideCaller signs an Operator who also holds vulns.override, which no role has without the grant.
func (f *envFix) overrideCaller(t *testing.T, e envBody, user string) *roleCaller {
	t.Helper()
	id := f.addUser(t, user, false)
	if rec := f.putGrant(t, f.cookie, f.csrf, "users", id, `{"scope":"env","envId":"`+e.ID+`","role":"operator","extras":["vulns.override"]}`); rec.Code != http.StatusCreated {
		t.Fatalf("grant: %d %s", rec.Code, rec.Body)
	}
	awaitFirstProbe(t, f.mon, e.ID)
	cookie, csrf := f.signIn(t, user, false)
	return &roleCaller{f: f, t: t, e: e, cookie: cookie, csrf: csrf}
}

// overrideFix is a swarm environment with a fake gate that allows overrides, a stack with a saved draft, and the callers.
type overrideFix struct {
	f        *envFix
	e        envBody
	gate     *stackopstest.FakeScanGate
	admin    *roleCaller
	operator *roleCaller
	override *roleCaller
	stack    stackAnswer
	version  int64
}

func newOverrideFix(t *testing.T, overridesAllowed bool) *overrideFix {
	t.Helper()
	gate := stackopstest.NewFakeScanGate()
	gate.PolicyAnswer.Blocking, gate.PolicyAnswer.OverrideAllowed = true, overridesAllowed
	f, e := stackEnvTuned(t, func(f *envFix) { f.scanGate = gate })
	o := &overrideFix{f: f, e: e, gate: gate}
	o.admin = f.caller(t, e, "envadmin-1", "admin")
	o.operator = f.caller(t, e, "operator-1", "operator")
	o.override = f.overrideCaller(t, e, "overrider-1")
	o.stack = newStack(t, o.admin, "overridden")
	o.version = saveCompose(t, o.operator, o.stack.ID, composeWeb127, `[]`)
	return o
}

// body is a deploy request for the saved draft with the given vulnOverride JSON, left out when empty.
func (o *overrideFix) body(override string) string {
	b := `{"draftVersion":` + itoaT(o.version)
	if override != "" {
		b += `,"vulnOverride":` + override
	}
	return b + `}`
}

func overrideJSON(reason string, keys ...string) string {
	return `{"reason":"` + reason + `","keys":["` + strings.Join(keys, `","`) + `"]}`
}

func TestDeployOverrideReachesGate(t *testing.T) {
	t.Parallel()
	o := newOverrideFix(t, true)

	rec := o.override.deploy(o.stack.ID, o.body(overrideJSON("CVE not reachable here", overrideKey)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("deploy with an override: %d %s", rec.Code, rec.Body)
	}
	jobID := answerOf[struct {
		JobID string `json:"jobId"`
	}](t, rec).JobID
	if job := o.f.awaitDeploy(t, jobID); job.State != "done" {
		t.Fatalf("deploy = %+v, want it done", job)
	}

	reqs := o.gate.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the gate was asked %d times, want once", len(reqs))
	}
	got := reqs[0]
	want := &stackops.GateOverride{Reason: "CVE not reachable here", Keys: []string{overrideKey}}
	if got.Override == nil || got.Override.Reason != want.Reason || len(got.Override.Keys) != 1 || got.Override.Keys[0] != overrideKey {
		t.Fatalf("the gate's override = %+v, want %+v", got.Override, want)
	}
	if got.Automatic {
		t.Error("a deploy a person started reached the gate as automatic")
	}
	if got.Caller.Principal == nil || got.Caller.Principal.Name != "overrider-1" {
		t.Errorf("the gate's caller = %+v, want the person who sent the override", got.Caller)
	}
}

func TestDeployWithoutOverrideHasNone(t *testing.T) {
	t.Parallel()
	o := newOverrideFix(t, true)

	rec := o.operator.deploy(o.stack.ID, o.body(""))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body)
	}
	jobID := answerOf[struct {
		JobID string `json:"jobId"`
	}](t, rec).JobID
	if job := o.f.awaitDeploy(t, jobID); job.State != "done" {
		t.Fatalf("deploy = %+v, want it done", job)
	}

	reqs := o.gate.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the gate was asked %d times, want once", len(reqs))
	}
	if reqs[0].Override != nil {
		t.Fatalf("a deploy without vulnOverride reached the gate with %+v", reqs[0].Override)
	}
}

// D-15: the route refuses an override that could never be honoured before anything starts, and each refusal has its own
// code for the dialog to word. The gate is not asked and no revision is taken.
func TestDeployOverridePrecheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		allowed bool
		caller  func(*overrideFix) *roleCaller
		body    string
		status  int
		code    string
	}{
		{"without the permission", true, func(o *overrideFix) *roleCaller { return o.operator },
			overrideJSON("accepted", overrideKey), http.StatusForbidden, "vuln_override_forbidden"},
		{"overrides off for the environment", false, func(o *overrideFix) *roleCaller { return o.override },
			overrideJSON("accepted", overrideKey), http.StatusConflict, "vuln_override_not_allowed"},
		{"a reason of only spaces", true, func(o *overrideFix) *roleCaller { return o.override },
			overrideJSON("    ", overrideKey), http.StatusUnprocessableEntity, "vuln_override_reason"},
		{"a reason of 501 characters", true, func(o *overrideFix) *roleCaller { return o.override },
			overrideJSON(strings.Repeat("r", 501), overrideKey), http.StatusUnprocessableEntity, "vuln_override_reason"},
		{"a key that does not parse", true, func(o *overrideFix) *roleCaller { return o.override },
			overrideJSON("accepted", "nonsense"), http.StatusUnprocessableEntity, "vuln_override_keys"},
		{"a key list with one good key and one that does not parse", true, func(o *overrideFix) *roleCaller { return o.override },
			overrideJSON("accepted", overrideKey, "sha256:short linux/amd64"), http.StatusUnprocessableEntity, "vuln_override_keys"},
		{"no key at all", true, func(o *overrideFix) *roleCaller { return o.override },
			`{"reason":"accepted","keys":[]}`, http.StatusUnprocessableEntity, ""},
		{"no keys field", true, func(o *overrideFix) *roleCaller { return o.override },
			`{"reason":"accepted"}`, http.StatusUnprocessableEntity, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := newOverrideFix(t, tc.allowed)

			rec := tc.caller(o).deploy(o.stack.ID, o.body(tc.body))
			if rec.Code != tc.status {
				t.Fatalf("deploy: %d %s, want %d", rec.Code, rec.Body, tc.status)
			}
			// An empty key list is refused by the schema (minItems 1) before the handler runs, with the generic problem.
			if tc.code != "" && problemType(t, rec) != tc.code {
				t.Errorf("problem type = %q, want %q: %s", problemType(t, rec), tc.code, rec.Body)
			}
			if revs := o.f.revisions(t, o.stack.ID); len(revs) != 0 {
				t.Errorf("revisions = %+v, want none: nothing may start", revs)
			}
			if n := o.gate.Judged(); n != 0 {
				t.Errorf("the gate was asked %d times, want none", n)
			}
		})
	}
}

// D-19: a deploy a poll or a webhook started reaches the gate with no override and as automatic, whatever the request it
// was started with holds (T-35-37), and nothing the route's check does applies to it.
func TestAutomaticDeployDropsOverride(t *testing.T) {
	t.Parallel()
	for _, trigger := range []string{"poll", "webhook"} {
		t.Run(trigger, func(t *testing.T) {
			t.Parallel()
			o := newOverrideFix(t, true)

			p := rbac.OnBehalf("system:gitsync", "id-operator-1")
			started, err := deployerOf(o.f).DeployDraftWithOverride(testsupport.Context(t), p, o.e.ID, o.stack.ID, o.version, trigger,
				&api.VulnOverrideBody{Reason: "sneaked in", Keys: []string{overrideKey}})
			if err != nil {
				t.Fatalf("deploy: %v", err)
			}
			if job := o.f.awaitDeploy(t, started.JobID); job.State != "done" {
				t.Fatalf("deploy = %+v, want it done", job)
			}

			reqs := o.gate.Requests()
			if len(reqs) != 1 {
				t.Fatalf("the gate was asked %d times, want once", len(reqs))
			}
			if reqs[0].Override != nil {
				t.Errorf("an automatic deploy reached the gate with %+v", reqs[0].Override)
			}
			if !reqs[0].Automatic {
				t.Error("an automatic deploy reached the gate as not automatic")
			}
		})
	}
}
