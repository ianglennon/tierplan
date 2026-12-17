// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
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
	if rec.Code != http.StatusAccepted {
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
	if rec.Code != http.StatusAccepted {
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

// The container update takes an override as a service's does (D-14, D-15).
func TestContainerUpdateOverrideReachesGate(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	gate.PolicyAnswer.Blocking, gate.PolicyAnswer.OverrideAllowed = true, true
	heads := newScriptedHeads(map[string]headAnswer{"team/app": {digest: updDigest('b')}})
	f, e := containerEnvWith(t, heads, containerEngine(plainContainer()), func(a *updates.Applier) { a.Scan = gate })
	if rec := f.checkNow(t, e); rec.code != http.StatusOK {
		t.Fatalf("check now: %d %s", rec.code, rec.body)
	}
	c := f.overrideCaller(t, e, "overrider-1")

	body := `{"kind":"container","name":"app","expect":{"app":"` + updDigest('b') + `"},"vulnOverride":` + overrideJSON("CVE not reachable here", overrideKey) + `}`
	rec := c.do(http.MethodPost, "updates/run", body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("update with an override: %d %s", rec.Code, rec.Body)
	}
	if job := f.awaitUpdate(t, answerOf[updateRunAnswer](t, rec).JobID); job.State != jobs.JobDone {
		t.Fatalf("job = %+v, want it done", job)
	}
	reqs := gate.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the gate was asked %d times, want once", len(reqs))
	}
	if o := reqs[0].Override; o == nil || o.Reason != "CVE not reachable here" || len(o.Keys) != 1 || o.Keys[0] != overrideKey {
		t.Errorf("the gate's override = %+v, want the reason and the one key", o)
	}
	if p := reqs[0].Caller.Principal; p == nil || p.Name != "overrider-1" {
		t.Errorf("the gate's caller = %+v, want the person who sent the override", reqs[0].Caller)
	}
}

// A stack update (kind stack) reaches the gate with the override on the stack's deploy input, and so does the update of one service of a
// stack; it is the last request, since the shop's first deploy asked the gate too.
func TestStackUpdateOverrideReachesGate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, kind, workload string }{
		{"the stack", "stack", "shop"},
		{"one service of it", "service", "shop_web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gate := stackopstest.NewFakeScanGate()
			gate.PolicyAnswer.Blocking, gate.PolicyAnswer.OverrideAllowed = true, true
			s := newShopWith(t, func(f *envFix) { f.scanGate = gate }, "web", "api")
			s.move(t, "web", 'b')
			c := s.f.overrideCaller(t, s.e, "overrider-1")
			before := gate.Judged()

			body := `{"kind":"` + tc.kind + `","name":"` + tc.workload + `","vulnOverride":` + overrideJSON("CVE not reachable here", overrideKey) + `}`
			rec := c.do(http.MethodPost, "updates/run", body)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("update with an override: %d %s", rec.Code, rec.Body)
			}
			if job := s.f.awaitDeploy(t, answerOf[stackRunAnswer](t, rec).JobID); job.State != "done" {
				t.Fatalf("job = %+v, want it done", job)
			}
			reqs := gate.Requests()
			if len(reqs) != before+1 {
				t.Fatalf("the gate was asked %d times since the shop's deploy, want once", len(reqs)-before)
			}
			got := reqs[len(reqs)-1]
			if o := got.Override; o == nil || o.Reason != "CVE not reachable here" || len(o.Keys) != 1 || o.Keys[0] != overrideKey {
				t.Errorf("the gate's override = %+v, want the reason and the one key", o)
			}
			if got.Caller.Principal == nil || got.Caller.Principal.Name != "overrider-1" {
				t.Errorf("the gate's caller = %+v, want the person who sent the override", got.Caller)
			}
			if got.Automatic {
				t.Error("an update a person started reached the gate as automatic")
			}
		})
	}
}

// D-24: a bulk update never carries an override. The schema of its body refuses the field, on the request and on an item, and nothing
// starts; a later field cannot slip in without this test failing.
func TestBulkRejectsOverride(t *testing.T) {
	t.Parallel()
	heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
	f, e := bulkSwarm(t, heads, nil, plainService("web", 'a'))
	override := overrideJSON("accepted", overrideKey)
	item := `{"envId":"` + e.ID + `","kind":"service","name":"web","expect":{"web":"` + updDigest('b') + `"}`
	for name, body := range map[string]string{
		"on the request": `{"vulnOverride":` + override + `,"items":[` + item + `}]}`,
		"on an item":     `{"items":[` + item + `,"vulnOverride":` + override + `}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := f.req(t, http.MethodPost, "/api/fleet/updates/run", body)
			if rec.code != http.StatusUnprocessableEntity {
				t.Fatalf("bulk update with an override: %d %s, want 422", rec.code, rec.body)
			}
			if n := len(f.fake.ServiceUpdates()); n != 0 {
				t.Errorf("%d service writes, want none", n)
			}
			if started := f.jobHub.List(func(j jobs.Job) bool { return j.Kind == updates.JobKind }); len(started) != 0 {
				t.Errorf("jobs = %+v, want none", started)
			}
		})
	}
}

// getUpdateJobMap reads an update job as the console does, as a generic object so that a field that must be absent can be seen to be.
func (f *envFix) getUpdateJobMap(t *testing.T, e envBody, jobID string) map[string]any {
	t.Helper()
	rec := f.req(t, http.MethodGet, "/api/env/"+e.ID+"/update-jobs/"+jobID, "")
	if rec.code != http.StatusOK {
		t.Fatalf("GET update job: %d %s", rec.code, rec.body)
	}
	return decode[map[string]any](t, rec)
}

// D-16 b: an update job a person started answers the request it was started with, so the console can send it again, and never the
// override, whether it was sent with one or not.
func TestUpdateJobEchoesRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		extra string
	}{
		{"without an override", ""},
		{"with an override", `"vulnOverride":` + overrideJSON("CVE not reachable here", overrideKey)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := newUpdateOverrideFix(t, true)

			extra := `"force":true`
			if tc.extra != "" {
				extra += "," + tc.extra
			}
			rec := o.override.do(http.MethodPost, "updates/run", serviceUpdateJSON(extra))
			if rec.Code != http.StatusAccepted {
				t.Fatalf("update: %d %s", rec.Code, rec.Body)
			}
			jobID := answerOf[updateRunAnswer](t, rec).JobID
			o.f.awaitUpdate(t, jobID)

			job := o.f.getUpdateJobMap(t, o.e, jobID)
			want := map[string]any{"kind": "service", "name": "web", "expect": map[string]any{"web": updDigest('b')}, "force": true}
			if got, ok := job["request"].(map[string]any); !ok || !reflect.DeepEqual(got, want) {
				t.Errorf("request = %v, want %v and no vulnOverride", job["request"], want)
			}
			raw, _ := json.Marshal(job)
			if strings.Contains(string(raw), "vulnOverride") || strings.Contains(string(raw), "CVE not reachable here") {
				t.Errorf("the job answers an override: %s", raw)
			}
		})
	}
}

// The job of a bulk update is nobody's single request: it carries none.
func TestBulkJobHasNoRequest(t *testing.T) {
	t.Parallel()
	heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
	f, e := bulkSwarm(t, heads, nil, plainService("web", 'a'))

	rec := f.bulkRun(t, bulkItem(e.ID, "service", "web", map[string]string{"web": updDigest('b')}))
	if rec.code != http.StatusAccepted {
		t.Fatalf("bulk update: %d %s", rec.code, rec.body)
	}
	jobID := decode[bulkAnswer](t, rec).jobOf(t, e.ID)
	f.awaitUpdate(t, jobID)
	if job := f.getUpdateJobMap(t, e, jobID); job["request"] != nil {
		t.Errorf("request = %v, want none for a bulk job", job["request"])
	}
}

// A stack update the update route started keeps its request on the stack's own job, as updateRequest and never as request (which is
// the deploy route's), without the override.
func TestStackUpdateJobEchoesUpdateRequest(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	gate.PolicyAnswer.Blocking, gate.PolicyAnswer.OverrideAllowed = true, true
	s := newShopWith(t, func(f *envFix) { f.scanGate = gate }, "web", "api")
	s.move(t, "web", 'b')
	c := s.f.overrideCaller(t, s.e, "overrider-1")

	rec := c.do(http.MethodPost, "updates/run", `{"kind":"stack","name":"shop","vulnOverride":`+overrideJSON("CVE not reachable here", overrideKey)+`}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	jobID := answerOf[stackRunAnswer](t, rec).JobID
	s.f.awaitDeploy(t, jobID)

	got := c.do(http.MethodGet, "stacks/"+s.st.ID+"/deploys/"+jobID, "")
	if got.Code != http.StatusOK {
		t.Fatalf("GET stack job: %d %s", got.Code, got.Body)
	}
	job := answerOf[map[string]any](t, got)
	want := map[string]any{"kind": "stack", "name": "shop"}
	if r, ok := job["updateRequest"].(map[string]any); !ok || !reflect.DeepEqual(r, want) {
		t.Errorf("updateRequest = %v, want %v and no vulnOverride", job["updateRequest"], want)
	}
	if job["request"] != nil {
		t.Errorf("request = %v, want none: the update did not come through the deploy route", job["request"])
	}
	if strings.Contains(got.Body.String(), "vulnOverride") || strings.Contains(got.Body.String(), "CVE not reachable here") {
		t.Errorf("the stack job answers an override: %s", got.Body)
	}
}
