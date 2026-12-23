// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// wait=true on the seven ingress starts (plan 49-11, JOB-02: D-11 to D-13, D-32). The deployer is the real one over the fake
// swarm; the job route reads the same hub as the deployer, as on a server.

// ingressStart is one of the seven starts, set up to the request that starts its job.
type ingressStart struct {
	op, kind string
	f        *deployFix
	cred     credentialUser
	// owner is how the hub records the caller.
	owner              string
	method, path, body string
}

// send calls the start with query appended.
func (s ingressStart) send(t *testing.T, query string) *httptest.ResponseRecorder {
	t.Helper()
	return s.f.credCall(t, s.cred, s.method, s.path+query, s.body)
}

// ingressStarts builds each of the seven starts on a fixture of its own.
var ingressStarts = []struct {
	op    string
	setup func(t *testing.T) ingressStart
}{
	{"enableIngress", func(t *testing.T) ingressStart {
		f := newDeployFix(t, false)
		return envAdminStart(f, ingressdeploy.JobKindEnable, http.MethodPost, "/enable", `{}`)
	}},
	{"disableIngress", func(t *testing.T) ingressStart {
		f := newDeployFix(t, false)
		f.enableThroughTheRoute(t)
		return envAdminStart(f, ingressdeploy.JobKindDisable, http.MethodPost, "/disable", "")
	}},
	{"enableIngressSelfRoute", func(t *testing.T) ingressStart {
		f := newSelfRouteFix(t, runningHere)
		return instanceAdminStart(f.deployFix, ingressdeploy.JobKindSelfRouteEnable, http.MethodPost, "/self", selfRouteHostBody)
	}},
	{"disableIngressSelfRoute", func(t *testing.T) ingressStart {
		f := newSelfRouteFix(t, nil)
		f.claim(t)
		return instanceAdminStart(f.deployFix, ingressdeploy.JobKindSelfRouteDisable, http.MethodDelete, "/self", "")
	}},
	{"enableIngressVIP", func(t *testing.T) ingressStart {
		f := newVIPWriteFix(t, nil)
		return envAdminStart(f.deployFix, ingressdeploy.JobKindVIPEnable, http.MethodPost, "/vip", vipBody(vipWriteAddress))
	}},
	{"changeIngressVIP", func(t *testing.T) ingressStart {
		f := enabledVIPFix(t)
		return envAdminStart(f.deployFix, ingressdeploy.JobKindVIPChange, http.MethodPut, "/vip", vipBody("10.9.0.60/24"))
	}},
	{"disableIngressVIP", func(t *testing.T) ingressStart {
		f := enabledVIPFix(t)
		return envAdminStart(f.deployFix, ingressdeploy.JobKindVIPDisable, http.MethodDelete, "/vip", "")
	}},
}

// runningHere makes TierPlan a service of the fake swarm on the self network, so the switch-on of its route passes its checks.
func runningHere(_ *deployFix, d *ingressdeploy.Deps) {
	d.LocalSwarm = func(context.Context) (envs.SwarmMembership, error) {
		return envs.SwarmMembership{Known: true, Member: true, ClusterID: "cluster-1", NodeID: "node-1"}, nil
	}
	d.Self = func(context.Context) (ingressdeploy.SelfFacts, error) {
		return ingressdeploy.SelfFacts{
			ContainerID: "c-self", ServiceName: "tierplan_tierplan", ServiceID: "svc-self", StackNamespace: "tierplan",
			Networks: []string{ingress.SelfNetworkName}, Swarm: true,
		}, nil
	}
}

// enabledVIPFix is the virtual IP fixture with the virtual IP switched on.
func enabledVIPFix(t *testing.T) *vipWriteFix {
	t.Helper()
	f := newVIPWriteFix(t, nil)
	if job := f.startAndWait(t, http.MethodPost, "/api/env/"+f.envA+"/ingress/vip", vipBody(vipWriteAddress)); job.State != jobs.JobDone {
		t.Fatalf("enable job = %+v, want done", job)
	}
	return f
}

func envAdminStart(f *deployFix, kind, method, rest, body string) ingressStart {
	return ingressStart{kind: kind, f: f, cred: f.adminA, owner: "user:id-ing-admin-a", method: method, path: "/api/env/" + f.envA + "/ingress" + rest, body: body}
}

func instanceAdminStart(f *deployFix, kind, method, rest, body string) ingressStart {
	s := envAdminStart(f, kind, method, rest, body)
	s.cred, s.owner = f.admin, "user:id-admin"
	return s
}

// serveIngressJobs makes the job route read the deployer's hub, as a server's one hub does.
func serveIngressJobs(t *testing.T, f *deployFix) {
	t.Helper()
	f.jobHub = f.hub
	f.h = f.build(t)
}

// endedIngressJob requires the 200 of an ingress start that waited: statusUrl, no Location or Retry-After, and a job that is
// byte for byte what the job route answers the same caller. It returns the job.
func endedIngressJob(t *testing.T, s ingressStart, rec *httptest.ResponseRecorder) jobResp {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("waiting start: %d %s, want 200", rec.Code, rec.Body)
	}
	a := decodeBody[startAnswer](t, rec)
	if a.JobID == "" || a.StatusURL != "/api/jobs/"+a.JobID || a.Job == nil {
		t.Fatalf("the 200 = %s, want jobId, statusUrl and job", rec.Body)
	}
	for _, h := range []string{"Location", "Retry-After"} {
		if _, ok := rec.Header()[h]; ok {
			t.Errorf("header %s = %q, want none on a 200", h, rec.Header().Get(h))
		}
	}
	if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
		t.Errorf("Cache-Control = %v, want one no-store", cc)
	}
	read := s.f.credCall(t, s.cred, http.MethodGet, a.StatusURL, "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET the job: %d %s", read.Code, read.Body)
	}
	if want := string(bytes.TrimSpace(read.Body.Bytes())); string(a.Job) != want {
		t.Errorf("job = %s\nwant what the job route answers: %s", a.Job, want)
	}
	var job jobResp
	if err := json.Unmarshal(a.Job, &job); err != nil {
		t.Fatalf("decode %s: %v", a.Job, err)
	}
	if job.ID != a.JobID || job.Kind != s.kind {
		t.Errorf("job = %s, want job %s of kind %s", a.Job, a.JobID, s.kind)
	}
	return job
}

// Each of the seven ingress starts answers with how its job ended when asked to wait (D-11, D-12).
func TestStartWaitIngressAnswersTheFinishedJob(t *testing.T) {
	t.Parallel()
	for _, row := range ingressStarts {
		t.Run(row.op, func(t *testing.T) {
			t.Parallel()
			s := row.setup(t)
			serveIngressJobs(t, s.f)

			rec := s.send(t, "?wait=true&timeout=50")
			job := endedIngressJob(t, s, rec)
			if job.State != jobs.JobDone {
				t.Errorf("job.state = %q, want done: %s", job.State, rec.Body)
			}
			if h, held := s.f.stackLocks.Held(s.f.envA); held {
				t.Errorf("the environment is still locked: %+v", h)
			}
			if n := s.f.jobWaits.Held(); n != 0 {
				t.Errorf("Held() = %d after the answer, want 0", n)
			}
			if v, ok := strings.CutSuffix(row.op, "IngressVIP"); ok && v != "disable" {
				(&vipWriteFix{deployFix: s.f}).wantNoVIPKey(t, "the waiting "+row.op, rec.Body.String())
			}
		})
	}

	// A job that a check refuses, here because TierPlan cannot tell that it runs in this swarm, is a 200 too: the script reads
	// job.state.
	t.Run("a job that failed", func(t *testing.T) {
		t.Parallel()
		f := newSelfRouteFix(t, nil)
		s := instanceAdminStart(f.deployFix, ingressdeploy.JobKindSelfRouteEnable, http.MethodPost, "/self", selfRouteHostBody)
		serveIngressJobs(t, s.f)

		job := endedIngressJob(t, s, s.send(t, "?wait=true"))
		if job.State != jobs.JobFailed || len(job.Items) == 0 || job.Items[0].State != "failed" {
			t.Errorf("job = %+v, want failed at its first item", job)
		}
	})
}

// holdWaitSlots takes all eight wait slots of the caller of s with waits on a job that does not end until the test does.
func holdWaitSlots(t *testing.T, s ingressStart) {
	t.Helper()
	end := make(chan struct{})
	held, err := s.f.hub.Start(jobs.Spec{Kind: "pull", EnvID: s.f.envA, Owner: s.owner}, func(ctx context.Context, _ *jobs.Reporter) {
		select {
		case <-end:
		case <-ctx.Done():
		}
	})
	if err != nil {
		t.Fatalf("start the held job: %v", err)
	}
	done := make(chan struct{}, api.DefaultMaxWaits)
	for range api.DefaultMaxWaits {
		go func() {
			s.f.do(t, s.f.h, authReq{method: http.MethodGet, path: "/api/jobs/" + held.ID + "?wait=true&timeout=50", cookie: s.cred.cookie, csrf: s.cred.csrf})
			done <- struct{}{}
		}()
	}
	t.Cleanup(func() {
		close(end)
		for range api.DefaultMaxWaits {
			testsupport.Await(t, "a held wait to end", done)
		}
	})
	// testsupport: external, the handler opens each wait on the server's own goroutine and signals nothing
	testsupport.WaitFor(t, "the waits to be open", func() bool { return s.f.jobWaits.Held() == api.DefaultMaxWaits })
}

// With every wait slot held a waiting start is refused before the handler: no job, no lock, no write and no audit row (D-13).
func TestStartWaitIngressWithEverySlotHeldStartsNothing(t *testing.T) {
	t.Parallel()
	for _, row := range ingressStarts {
		t.Run(row.op, func(t *testing.T) {
			t.Parallel()
			s := row.setup(t)
			serveIngressJobs(t, s.f)
			holdWaitSlots(t, s)
			before := ingressState(t, s.f)

			rec := s.send(t, "?wait=true")
			if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "too_many_streams" || rec.Header().Get("Retry-After") == "" {
				t.Fatalf("with every slot held: %d %v %s, want 429 too_many_streams with Retry-After", rec.Code, rec.Header(), rec.Body)
			}
			before.wantUnchanged(t, s.f)
		})
	}
}

// The instance-admin gate of the self route starts runs before a wait takes a slot: a caller it refuses is told 403 although
// every slot of theirs is held.
func TestStartWaitIngressSelfRouteGateComesFirst(t *testing.T) {
	t.Parallel()
	for _, o := range []selfRouteOp{selfRouteOps[1], selfRouteOps[3]} {
		t.Run(o.op, func(t *testing.T) {
			t.Parallel()
			f := newSelfRouteFix(t, nil)
			f.claim(t)
			s := envAdminStart(f.deployFix, "", o.method, "/self"+o.rest, o.body)
			serveIngressJobs(t, s.f)
			holdWaitSlots(t, s)

			rec := s.send(t, "?wait=true")
			if rec.Code != http.StatusForbidden || problemType(t, rec) != "instance_admin_required" {
				t.Fatalf("the environment's Admin with every slot held: %d %s, want 403 instance_admin_required", rec.Code, rec.Body)
			}
		})
	}
}

// ingressWritten is what a refused start must leave as it was.
type ingressWritten struct {
	jobs, writes, audited int
	// claim, vip and enabled are TierPlan's own route, the virtual IP row and the switch, as printed values.
	claim, vip, enabled string
}

func ingressState(t *testing.T, f *deployFix) ingressWritten {
	t.Helper()
	ctx := testsupport.Context(t)
	claim, held, err := f.ingressStore.SystemClaim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	vip, vipErr := f.ingressStore.GetVIP(ctx, f.envA)
	var enabled string
	if err := f.st.Read.QueryRow(`SELECT COALESCE(group_concat(env_id || ':' || enabled), '') FROM ingress_env`).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	return ingressWritten{
		jobs:    len(f.hub.List(func(jobs.Job) bool { return true })),
		writes:  len(f.fake.Writes()),
		audited: f.count(t, `SELECT COUNT(*) FROM audit_log`),
		claim:   jsonText(t, []any{held, claim}),
		vip:     jsonText(t, []any{vipErr == nil, vip}),
		enabled: enabled,
	}
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (w ingressWritten) wantUnchanged(t *testing.T, f *deployFix) {
	t.Helper()
	if got := ingressState(t, f); got != w {
		t.Errorf("a refused start changed the state:\n got %+v\nwant %+v", got, w)
	}
	if h, held := f.stackLocks.Held(f.envA); held {
		t.Errorf("a refused start left the environment locked: %+v", h)
	}
}

// A start whose job cannot be recorded is 503 jobs_unavailable with Retry-After, waiting or not: nothing is started, written
// or audited, the environment is not locked, and it is not logged as a failure of the ingress (D-08).
func TestStartWaitIngressNotRecordedStartsNothing(t *testing.T) {
	t.Parallel()
	for _, row := range ingressStarts {
		t.Run(row.op, func(t *testing.T) {
			t.Parallel()
			s := row.setup(t)
			serveIngressJobs(t, s.f)
			before := ingressState(t, s.f)
			logged := len(s.f.logs.String())
			s.f.record.fail.Store(true)

			for _, query := range []string{"", "?wait=true"} {
				rec := s.send(t, query)
				if rec.Code != http.StatusServiceUnavailable || problemType(t, rec) != "jobs_unavailable" || rec.Header().Get("Retry-After") != "2" {
					t.Fatalf("%q: %d %v %s, want 503 jobs_unavailable with Retry-After 2", query, rec.Code, rec.Header(), rec.Body)
				}
				if got := problemDetail(t, rec); got != notRecordedDetail {
					t.Errorf("%q: detail = %q, want %q", query, got, notRecordedDetail)
				}
				if got := rec.Header().Get("Location"); got != "" {
					t.Errorf("%q: Location = %q, want none", query, got)
				}
				before.wantUnchanged(t, s.f)
			}
			if n := s.f.jobWaits.Held(); n != 0 {
				t.Errorf("Held() = %d, want 0", n)
			}
			if out := s.f.logs.String()[logged:]; strings.Contains(out, `"level":"ERROR"`) {
				t.Errorf("a start that could not be recorded was logged as an error: %s", out)
			}
		})
	}
}

// startRoutesWithAWait are the operations of the ingress and certificate registrations that take wait and timeout: the
// starts, and no preview or other action that shared an input type with one.
var startRoutesWithAWait = []string{
	"changeIngressVIP", "disableIngress", "disableIngressSelfRoute", "disableIngressVIP",
	"enableIngress", "enableIngressSelfRoute", "enableIngressVIP",
}

func TestStartWaitIngressAndCertificateParameters(t *testing.T) {
	t.Parallel()
	r := httpx.New(httpx.Options{})
	api.RegisterIngressDeploy(r, api.IngressDeployDeps{})
	api.RegisterIngressSelfRoute(r, api.IngressDeployDeps{})
	api.RegisterIngressVIP(r, api.IngressDeployDeps{})

	var waits, timeouts []string
	for _, item := range r.API().OpenAPI().Paths {
		for _, op := range []any{item.Get, item.Post, item.Put, item.Delete} {
			raw, err := json.Marshal(op)
			if err != nil {
				t.Fatal(err)
			}
			var o struct {
				OperationID string `json:"operationId"`
				Parameters  []struct {
					Name string `json:"name"`
				} `json:"parameters"`
			}
			if err := json.Unmarshal(raw, &o); err != nil {
				t.Fatal(err)
			}
			for _, p := range o.Parameters {
				switch p.Name {
				case "wait":
					waits = append(waits, o.OperationID)
				case "timeout":
					timeouts = append(timeouts, o.OperationID)
				}
			}
		}
	}
	slices.Sort(waits)
	slices.Sort(timeouts)
	if !slices.Equal(waits, startRoutesWithAWait) || !slices.Equal(timeouts, startRoutesWithAWait) {
		t.Errorf("wait on %v\ntimeout on %v\nwant both on %v", waits, timeouts, startRoutesWithAWait)
	}
}
