// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The Idempotency-Key on every route that starts one job (plan 49-17, JOB-03: D-15, D-17, D-19, D-20), with the record of
// jobs the server has behind the hub. The fleet update run takes a key too and has tests of its own (plan 49-13).

// recordJobs gives the fixture a hub that records its jobs, and their keys, in the fixture's database. Call it before the
// routes are built.
func recordJobs(t *testing.T, f *authFixture) *jobs.Hub {
	t.Helper()
	record := jobstore.New(f.st, time.Now, slog.New(slog.DiscardHandler))
	hub := jobs.New(jobs.Options{Store: record})
	t.Cleanup(hub.Close)
	f.jobHub, f.jobRecord, f.jobNow = hub, record, time.Now
	return hub
}

// heldWrites holds the writes a fake daemon receives while it is shut, so that a job which writes stays running. Its pass
// is the daemon's OnWrite.
type heldWrites struct {
	held atomic.Pointer[chan struct{}]
}

func (g *heldWrites) pass(string) {
	if ch := g.held.Load(); ch != nil {
		<-*ch
	}
}

// shut holds every write from now on until the function it returns is called, which the end of the test does too.
func (g *heldWrites) shut(t *testing.T) (open func()) {
	t.Helper()
	ch := make(chan struct{})
	g.held.Store(&ch)
	open = sync.OnceFunc(func() {
		g.held.Store(nil)
		close(ch)
	})
	t.Cleanup(open)
	return open
}

func (g *heldWrites) engine(c *dockertest.FakeConfig) { c.OnWrite = g.pass }

// keyedStart is one start, set up to the request that starts its job.
type keyedStart struct {
	f    *authFixture
	kind string
	// req starts the job, and changed is another request of the same sender: another body where the route has one, else
	// another query. Neither has a key yet.
	req, changed authReq
	// hold keeps the job of the next start running until the function it returns is called.
	hold func(t *testing.T) (release func())
	// secrets are what the request, or what it changes, holds and nothing stored may.
	secrets []string
	// envID is the environment of an ingress start; empty for the others.
	envID string
}

// keyedSecret is the value of a variable a service request sends.
const keyedSecret = "sentinel-VALUE-9b1d4f7a2c"

// sessionReq is c's request of an environment's route.
func sessionReq(c *roleCaller, path, body string) authReq {
	return authReq{method: http.MethodPost, path: "/api/env/" + c.e.ID + "/" + path, body: body, cookie: c.cookie, csrf: c.csrf}
}

// keyedStack is a swarm environment with one stack whose writes can be held, its hub recording its jobs.
type keyedStack struct {
	f         *envFix
	e         envBody
	admin, op *roleCaller
	st        stackAnswer
	gate      *heldWrites
}

func newKeyedStack(t *testing.T, tune func(*envFix)) *keyedStack {
	t.Helper()
	gate := &heldWrites{}
	f, e := stackEnvCfg(t, gate.engine, func(f *envFix) {
		recordJobs(t, f.authFixture)
		if tune != nil {
			tune(f)
		}
	})
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	return &keyedStack{f: f, e: e, admin: admin, op: op, st: newStack(t, admin, "keyed"), gate: gate}
}

// deployed deploys compose and waits for the deploy to end.
func (k *keyedStack) deployed(t *testing.T, compose string) {
	t.Helper()
	if rec := deployNow(t, k.op, k.st.ID, compose, waitQuery); rec.Code != http.StatusOK {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body)
	}
}

func (k *keyedStack) start(kind string, c *roleCaller, path, body, otherPath, otherBody string) keyedStart {
	return keyedStart{f: k.f.authFixture, kind: kind, req: sessionReq(c, path, body), changed: sessionReq(c, otherPath, otherBody), hold: k.gate.shut}
}

// keyedShop is newShop with the writes of the next update held and the jobs recorded.
func keyedShop(t *testing.T, gate *heldWrites) *shopFix {
	t.Helper()
	s := newShopCfg(t, gate.engine, func(f *envFix) { recordJobs(t, f.authFixture) }, "web", "api")
	s.move(t, "web", 'b')
	return s
}

// idempotentStarts has a row for every operation that starts one job and takes a key, on a fixture of its own.
var idempotentStarts = []struct {
	name, op string
	setup    func(t *testing.T) keyedStart
}{
	{"pull", "startPull", func(t *testing.T) keyedStart {
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		t.Cleanup(release)
		f, e, _ := keyedPullEnv(t, dockertest.FakeConfig{PullHold: gate})
		req := f.pullReq(e, "")
		changed := req
		changed.body = `{"ref":"alpine:3.20"}`
		return keyedStart{f: f.authFixture, kind: "pull", req: req, changed: changed, hold: func(*testing.T) func() { return release }}
	}},
	{"download of TierPlan", "downloadSelfUpdate", func(t *testing.T) keyedStart {
		f := &downloadFix{authFixture: newAuthFixture(t, config.Config{})}
		recordJobs(t, f.authFixture)
		// The hold of a download that the row's hold function sets before the first start.
		f.downloads = &fakeDownloads{hub: func() *jobs.Hub { return f.jobHub }}
		f.updateDownloads = f.downloads
		f.h = f.build(t)
		f.cookie, f.csrf = f.signIn(t, "admin", false)
		req := authReq{method: http.MethodPost, path: selfUpdateDownloadPath, cookie: f.cookie, csrf: f.csrf}
		changed := req
		changed.path += "?again=1"
		return keyedStart{f: f.authFixture, kind: "self_update_download", req: req, changed: changed, hold: func(t *testing.T) func() {
			hold := make(chan struct{})
			release := sync.OnceFunc(func() { close(hold) })
			t.Cleanup(release)
			f.downloads.hold = hold
			return release
		}}
	}},
	{"deploy", "deployStack", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		v := saveCompose(t, k.op, k.st.ID, composeWeb127, `[]`)
		path := "stacks/" + k.st.ID + "/deploys"
		return k.start("stack_deploy", k.op, path, `{"draftVersion":`+itoaT(v)+`}`, path, `{"draftVersion":`+itoaT(v+1)+`}`)
	}},
	{"roll back", "rollbackStack", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		k.deployed(t, composeWeb127)
		k.deployed(t, composeWeb128)
		path := rollbackPath(k.st.ID)
		return k.start("stack_deploy", k.op, path, `{}`, path, `{"mode":"rollback"}`)
	}},
	{"stop", "stopStack", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		k.deployed(t, composeWeb127)
		return k.start("stack_stop", k.op, stopPath(k.st.ID), "", stopPath(k.st.ID)+"?again=1", "")
	}},
	{"start", "startStack", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		k.deployed(t, composeWeb127)
		if rec := k.op.do(http.MethodPost, stopPath(k.st.ID)+waitQuery, ""); rec.Code != http.StatusOK {
			t.Fatalf("stop: %d %s", rec.Code, rec.Body)
		}
		return k.start("stack_start", k.op, startPath(k.st.ID), "", startPath(k.st.ID)+"?again=1", "")
	}},
	{"remove", "removeStack", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		k.deployed(t, composeWeb127)
		path := removePath(k.st.ID)
		return k.start("stack_remove", k.admin, path, removeBody("keyed", false), path, removeBody("keyed", true))
	}},
	{"image update", "runImageUpdate", func(t *testing.T) keyedStart {
		gate := &heldWrites{}
		f, e := updateEnvTuned(t, newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}}),
			func(f *envFix) { recordJobs(t, f.authFixture) }, gate.engine, plainService("web", 'a'))
		if rec := f.checkNow(t, e); rec.code != http.StatusOK {
			t.Fatalf("check now: %d %s", rec.code, rec.body)
		}
		op := f.caller(t, e, "operator-1", "operator")
		return keyedStart{f: f.authFixture, kind: "image_update", hold: gate.shut,
			req:     sessionReq(op, "updates/run", updateRunBody("web", nil)),
			changed: sessionReq(op, "updates/run", updateRunBody("web", map[string]string{"web": updDigest('b')}))}
	}},
	// An update of a service of a stack is a deploy of the stack, and the key names that deploy.
	{"image update of a stack", "runImageUpdate", func(t *testing.T) keyedStart {
		gate := &heldWrites{}
		s := keyedShop(t, gate)
		return keyedStart{f: s.f.authFixture, kind: "stack_deploy", hold: gate.shut,
			req:     sessionReq(s.operator, "updates/run", stackRunBody("service", "shop_web", nil)),
			changed: sessionReq(s.operator, "updates/run", stackRunBody("stack", "shop", nil))}
	}},
	{"scan", "startVulnScan", func(t *testing.T) keyedStart {
		f, release := keyedScan(t)
		c := f.cookies["operator"]
		req := authReq{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/scan", body: `{"all":true}`, cookie: c[0], csrf: c[1]}
		changed := req
		changed.body = `{"all":true,"force":true}`
		return keyedStart{f: f.authFixture, kind: vulnscan.JobKind, req: req, changed: changed, hold: func(*testing.T) func() { return release }}
	}},
	{"janitor run", "startJanitorRun", func(t *testing.T) keyedStart {
		gate := &heldWrites{}
		sw := janitorSwarm(t, onWorker(exitedSlot(5)), func(_ string, c *dockertest.FakeConfig) { c.OnWrite = gate.pass })
		recordJobs(t, sw.authFixture)
		sw.h = sw.build(t)
		_, preview := sw.previewJanitor(t)
		req := authReq{method: http.MethodPost, path: "/api/env/" + sw.env.ID + "/janitor/runs", body: tick(preview.Items[0]), cookie: sw.cookie, csrf: sw.csrf}
		changed := req
		changed.body = " " + req.body
		return keyedStart{f: sw.authFixture, kind: janitor.JobKind, req: req, changed: changed, hold: gate.shut}
	}},
	// The staged objects and the variable stand for what a body may hold and the stored answer must not.
	{"service create", "createService", func(t *testing.T) keyedStart {
		f, e, gate := keyedServices(t, stackopstest.NewFakeScanGate())
		admin := f.caller(t, e, "envadmin-1", "admin")
		body := func(name string) string {
			return chatBody(t, func(spec map[string]any) {
				spec["Name"] = name
				refsStaged(spec)
				containerSpecOf(spec)["Env"] = []any{"PASSWORD=" + keyedSecret}
			}, stagedObjects())
		}
		return keyedStart{f: f.authFixture, kind: "service_write", hold: gate.shut, secrets: []string{keyedSecret, stagedValue, b64(stagedValue)},
			req: sessionReq(admin, "services", body("chat")), changed: sessionReq(admin, "services", body("talk"))}
	}},
	{"service apply", "applyServiceUpdate", func(t *testing.T) keyedStart {
		f, e, gate := keyedServices(t, stackopstest.NewFakeScanGate())
		admin := f.caller(t, e, "envadmin-1", "admin")
		_, body := admin.maskedSpec("svc-api", func(spec map[string]any) {
			refsStaged(spec)
			cs := containerSpecOf(spec)
			cs["Image"] = "localhost:5000/app/api:2"
			env, _ := cs["Env"].([]any)
			cs["Env"] = append(env, "PASSWORD="+keyedSecret)
		})
		body = withObjects(t, body, stagedObjects())
		path := "services/svc-api/apply"
		return keyedStart{f: f.authFixture, kind: "service_write", hold: gate.shut,
			secrets: append([]string{keyedSecret, stagedValue, b64(stagedValue)}, editSecrets...),
			req:     sessionReq(admin, path, body), changed: sessionReq(admin, path, " "+body)}
	}},
	{"ingress enable", "enableIngress", func(t *testing.T) keyedStart {
		gate := &heldWrites{}
		f := newDeployFixWith(t, false, gate.engine)
		recordIngressJobs(t, f)
		return keyedIngress(f, ingressdeploy.JobKindEnable, gate, f.adminA, http.MethodPost, "/enable", `{}`, "/enable", `{"subnet":"10.0.8.0/22"}`)
	}},
	{"ingress switch-off", "disableIngress", func(t *testing.T) keyedStart {
		gate := &heldWrites{}
		f := newDeployFixWith(t, false, gate.engine)
		recordIngressJobs(t, f)
		f.enableThroughTheRoute(t)
		return keyedIngress(f, ingressdeploy.JobKindDisable, gate, f.adminA, http.MethodPost, "/disable", "", "/disable?again=1", "")
	}},
	{"virtual IP enable", "enableIngressVIP", func(t *testing.T) keyedStart {
		gate := &heldWrites{}
		f := newVIPWriteFix(t, gate.engine)
		recordIngressJobs(t, f.deployFix)
		return keyedIngress(f.deployFix, ingressdeploy.JobKindVIPEnable, gate, f.adminA, http.MethodPost, "/vip", vipBody(vipWriteAddress), "/vip", vipBody("10.9.0.60/24"))
	}},
	{"virtual IP change", "changeIngressVIP", func(t *testing.T) keyedStart {
		gate := &heldWrites{}
		f := keyedEnabledVIP(t, gate)
		return keyedIngress(f.deployFix, ingressdeploy.JobKindVIPChange, gate, f.adminA, http.MethodPut, "/vip", vipBody("10.9.0.60/24"), "/vip", vipBody("10.9.0.61/24"))
	}},
	{"virtual IP switch-off", "disableIngressVIP", func(t *testing.T) keyedStart {
		gate := &heldWrites{}
		f := keyedEnabledVIP(t, gate)
		return keyedIngress(f.deployFix, ingressdeploy.JobKindVIPDisable, gate, f.adminA, http.MethodDelete, "/vip", "", "/vip?again=1", "")
	}},
	// TierPlan's own route writes nothing to the swarm itself: its jobs are held at their wait for the ensure loop.
	{"own route on", "enableIngressSelfRoute", func(t *testing.T) keyedStart {
		f, gate := keyedSelfRoute(t, runningHere)
		return keyedIngress(f.deployFix, ingressdeploy.JobKindSelfRouteEnable, gate, f.admin, http.MethodPost, "/self", selfRouteHostBody, "/self", " "+selfRouteHostBody)
	}},
	{"own route off", "disableIngressSelfRoute", func(t *testing.T) keyedStart {
		f, gate := keyedSelfRoute(t, nil)
		f.claim(t)
		return keyedIngress(f.deployFix, ingressdeploy.JobKindSelfRouteDisable, gate, f.admin, http.MethodDelete, "/self", "", "/self?again=1", "")
	}},
	{"certificate issue", "issueACMECertificate", func(t *testing.T) keyedStart {
		f := keyedACME(t)
		f.register(t, "")
		return f.keyedRun(acmeIssuePath)
	}},
	{"certificate renewal", "renewACMECertificate", func(t *testing.T) keyedStart {
		f := keyedACME(t)
		f.issued(t)
		f.clock.Advance(time.Minute)
		return f.keyedRun(acmeRenewPath)
	}},
}

// recordIngressJobs has the deploy fixture's hub record its jobs, and their keys, in its database, and lets the job route
// read that hub. Call it before the first job starts.
func recordIngressJobs(t *testing.T, f *deployFix) {
	t.Helper()
	record := jobstore.New(f.st, time.Now, slog.New(slog.DiscardHandler))
	f.record.to = record
	f.jobHub, f.jobRecord, f.jobNow = f.hub, record, time.Now
	f.h = f.build(t)
}

// keyedIngress is the row of an ingress start of f, sent by cred.
func keyedIngress(f *deployFix, kind string, gate *heldWrites, cred credentialUser, method, rest, body, otherRest, otherBody string) keyedStart {
	req := func(rest, body string) authReq {
		return authReq{method: method, path: "/api/env/" + f.envA + "/ingress" + rest, body: body, cookie: cred.cookie, csrf: cred.csrf}
	}
	return keyedStart{f: f.authFixture, envID: f.envA, kind: kind, hold: gate.shut, req: req(rest, body), changed: req(otherRest, otherBody)}
}

// keyedEnabledVIP is enabledVIPFix with the jobs recorded and the writes held by gate.
func keyedEnabledVIP(t *testing.T, gate *heldWrites) *vipWriteFix {
	t.Helper()
	f := newVIPWriteFix(t, gate.engine)
	recordIngressJobs(t, f.deployFix)
	if job := f.startAndWait(t, http.MethodPost, "/api/env/"+f.envA+"/ingress/vip", vipBody(vipWriteAddress)); job.State != jobs.JobDone {
		t.Fatalf("enable job = %+v, want done", job)
	}
	return f
}

// heldClock is selfRouteClock whose waits end only when its gate is open.
type heldClock struct {
	fixtureClock
	gate *heldWrites
}

func (c heldClock) After(time.Duration) <-chan time.Time {
	out := make(chan time.Time, 1)
	ch := c.gate.held.Load()
	if ch == nil {
		out <- time.Time{}
		return out
	}
	go func() {
		<-*ch
		out <- time.Time{}
	}()
	return out
}

// keyedSelfRoute is newSelfRouteFix with the jobs recorded and their waits held by the returned gate.
func keyedSelfRoute(t *testing.T, deps func(*deployFix, *ingressdeploy.Deps)) (*selfRouteFix, *heldWrites) {
	t.Helper()
	gate := &heldWrites{}
	f := newSelfRouteFix(t, func(df *deployFix, d *ingressdeploy.Deps) {
		d.Clock = heldClock{fixtureClock{df.clk}, gate}
		if deps != nil {
			deps(df, d)
		}
	})
	recordIngressJobs(t, f.deployFix)
	return f, gate
}

// keyedACME is the certificate fixture with its hub recording its jobs.
func keyedACME(t *testing.T) *acmeFix {
	t.Helper()
	record := &flakyRecord{}
	f := newACMEFix(t, acmeOpts{record: record})
	store := jobstore.New(f.st, f.clock.Now, slog.New(slog.DiscardHandler))
	record.to = store
	f.jobRecord, f.jobNow = store, f.clock.Now
	f.h = f.build(t)
	return f
}

// keyedRun is the row of an admin's issue or renewal, held at the CA until it is let go.
func (f *acmeFix) keyedRun(path string) keyedStart {
	req := authReq{method: http.MethodPost, path: path, cookie: f.cookie, csrf: f.csrf}
	changed := req
	changed.path += "?again=1"
	return keyedStart{f: f.authFixture, kind: acme.JobKind, req: req, changed: changed, hold: func(t *testing.T) func() {
		release := f.fake.HoldFinalize()
		return func() { f.releaseFinalize(t, release) }
	}}
}

// keyedScan is the scan fixture with its hub recording its jobs, and a scan that runs until release is called.
func keyedScan(t *testing.T) (f *scanJobsFix, release func()) {
	t.Helper()
	f = newScanJobsFix(t)
	hub := recordJobs(t, f.authFixture)
	f.hub, f.starter.hub, f.vulnscan.Jobs = hub, hub, hub
	gate := make(chan struct{})
	release = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	f.starter.run = func(_ context.Context, r *jobs.Reporter) {
		<-gate
		r.Finish("1", jobs.ItemDone, "", "", nil)
	}
	f.h = f.build(t)
	return f, release
}

// keyedServices is gatedServiceEnv with the writes held and the jobs recorded.
func keyedServices(t *testing.T, scan *stackopstest.FakeScanGate) (*envFix, envBody, *heldWrites) {
	t.Helper()
	gate := &heldWrites{}
	cfg := swarmManagerEngine(editableService(nil))
	gate.engine(&cfg)
	f, e := gatedServiceEnvOf(t, scan, func(f *envFix) { recordJobs(t, f.authFixture) }, cfg)
	return f, e, gate
}

// Every start that takes a key starts one job however often it is sent: 409 while the job runs, 422 for another request
// under the key, and once it has ended 200 with the first answer and the job (D-15, D-17).
func TestIdempotencyOnEveryStart(t *testing.T) {
	t.Parallel()
	for _, row := range idempotentStarts {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			assertStartsOnce(t, row.setup(t))
		})
	}

	t.Run("every operation that takes a key has a row", func(t *testing.T) {
		t.Parallel()
		documented := keyedOperations(t)
		// The fleet update run starts a job in every environment and has tests of its own (plan 49-13).
		delete(documented, "runFleetUpdates")
		rows := map[string]bool{}
		for _, row := range idempotentStarts {
			rows[row.op] = true
		}
		got, want := slices.Sorted(maps.Keys(rows)), slices.Sorted(maps.Keys(documented))
		if !slices.Equal(got, want) {
			t.Errorf("rows for %v\nopenapi.json documents Idempotency-Key on %v", got, want)
		}
	})
}

// keyedOperations are the operations of openapi.json that document the Idempotency-Key header.
func keyedOperations(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile("../../openapi.json")
	if err != nil {
		t.Fatalf("read openapi.json: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode openapi.json: %v", err)
	}
	ops := map[string]bool{}
	for _, item := range doc.Paths {
		for _, rawOp := range item {
			var op struct {
				OperationID string `json:"operationId"`
				Parameters  []struct {
					Name string `json:"name"`
				} `json:"parameters"`
			}
			// A path item also holds members that are not operations.
			if json.Unmarshal(rawOp, &op) != nil {
				continue
			}
			for _, p := range op.Parameters {
				if p.Name == "Idempotency-Key" {
					ops[op.OperationID] = true
				}
			}
		}
	}
	return ops
}

// assertStartsOnce sends one start of s with a key as often as a client that lost the answers would.
func assertStartsOnce(t *testing.T, s keyedStart) {
	t.Helper()
	release := s.hold(t)
	jobsBefore := s.f.tableRows(t, "jobs")
	heldBefore := len(s.f.jobHub.List(func(jobs.Job) bool { return true }))
	req := keyed(s.req, "k-1")

	first := s.f.call(t, req)
	id := assertAccepted(t, first)
	if first.Header().Get("Idempotency-Replayed") != "" {
		t.Errorf("Idempotency-Replayed on the first answer")
	}
	assertStoredAnswer(t, s.f, first, s.secrets...)
	assertKeyRunning(t, s.f.call(t, req), id)
	if rec := s.f.call(t, keyed(s.changed, "k-1")); rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "idempotency_key_mismatch" {
		t.Errorf("another request under the key: %d %s, want 422 idempotency_key_mismatch", rec.Code, rec.Body)
	}

	release()
	ended, err := s.f.jobHub.Wait(testsupport.Context(t), id)
	if err != nil {
		t.Fatalf("job %s: %v", id, err)
	}
	if ended.Kind != s.kind {
		t.Errorf("the job is a %s, want a %s", ended.Kind, s.kind)
	}
	audits := s.f.auditRows(t)
	assertReplayOfFirst(t, s, first, s.f.call(t, req), id)

	if n := s.f.tableRows(t, "jobs"); n != jobsBefore+1 {
		t.Errorf("%d jobs on record, want %d: the repeats start nothing", n, jobsBefore+1)
	}
	if n := len(s.f.jobHub.List(func(jobs.Job) bool { return true })); n != heldBefore+1 {
		t.Errorf("the hub holds %d jobs, want %d", n, heldBefore+1)
	}
	if n := s.f.auditRows(t); n != audits {
		t.Errorf("%d audit rows after the repeat, want the %d before it", n, audits)
	}
}

// assertReplayOfFirst requires the 200 of a repeat whose job has ended: the first answer, as the route's body type reads it
// back, field for field, and in job what the job route answers the same caller.
func assertReplayOfFirst(t *testing.T, s keyedStart, first, rec *httptest.ResponseRecorder, id string) {
	t.Helper()
	if rec.Code != http.StatusOK || rec.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("repeat after the job ended: %d %v %s, want a replayed 200", rec.Code, rec.Header(), rec.Body)
	}
	if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
		t.Errorf("Cache-Control = %v, want one no-store", cc)
	}
	a := answerStart(t, rec)
	if a.JobID != id || a.StatusURL != "/api/jobs/"+id || a.Job == nil {
		t.Fatalf("the repeat = %s, want jobId, statusUrl and job", rec.Body)
	}
	// The state as the job route words it: a certificate run that skips the account step reads done there.
	var shown struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(a.Job, &shown); err != nil || shown.State != jobs.JobDone {
		t.Errorf("job = %s, want done", a.Job)
	}
	read := s.req
	read.method, read.path, read.body = http.MethodGet, a.StatusURL, ""
	if want := s.f.call(t, read); want.Code != http.StatusOK || string(bytes.TrimSpace(want.Body.Bytes())) != string(a.Job) {
		t.Errorf("job = %s\nwant what the job route answers: %d %s", a.Job, want.Code, want.Body)
	}
	var was, is map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &was); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &is); err != nil {
		t.Fatal(err)
	}
	delete(is, "job")
	if !reflect.DeepEqual(was, is) {
		t.Errorf("the repeat = %s\nwant the first answer: %s", rec.Body, first.Body)
	}
}

// assertStoredAnswer requires that what is kept of the first answer, in clear for a day, is the body the caller was sent and
// nothing more: every field of it, less statusUrl, which a repeat derives from jobId again. None of secrets is in it.
func assertStoredAnswer(t *testing.T, f *authFixture, first *httptest.ResponseRecorder, secrets ...string) {
	t.Helper()
	var stored string
	if err := f.st.Read.QueryRow(`SELECT COALESCE(answer, '') FROM idempotency_keys`).Scan(&stored); err != nil {
		t.Fatalf("read the stored answer: %v", err)
	}
	var was, is map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &was); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(stored), &is); err != nil {
		t.Fatalf("decode the stored answer %q: %v", stored, err)
	}
	delete(was, "statusUrl")
	if !reflect.DeepEqual(was, is) {
		t.Errorf("stored %s\nwant the body that was sent, less statusUrl: %s", stored, first.Body)
	}
	for _, secret := range secrets {
		if strings.Contains(stored, secret) {
			t.Errorf("the stored answer holds %q: %s", secret, stored)
		}
	}
}

func (f *authFixture) tableRows(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil { //nolint:gosec // G202: the table names are the test's own
		t.Fatal(err)
	}
	return n
}

func (f *authFixture) auditRows(t *testing.T) int {
	t.Helper()
	return f.tableRows(t, "audit_log")
}

// Two deploys sent with one key while the first is still in its handler store one revision, take one lock and start one
// job: the second waits for the first and is told its job (D-19).
func TestIdempotencyDeployTwiceIsOneRevision(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 2)
	through := make(chan struct{})
	letThrough := sync.OnceFunc(func() { close(through) })
	k := newKeyedStack(t, func(f *envFix) {
		f.stackBeforeJob = func(context.Context) {
			entered <- struct{}{}
			<-through
		}
	})
	t.Cleanup(letThrough)
	v := saveCompose(t, k.op, k.st.ID, composeWeb127, `[]`)
	req := keyed(sessionReq(k.op, "stacks/"+k.st.ID+"/deploys", `{"draftVersion":`+itoaT(v)+`}`), "k-1")
	open := k.gate.shut(t)

	firstCh := sendWait(t, k.f, req)
	testsupport.Await(t, "the first deploy to reach its job's start", entered)
	secondCh := sendWait(t, k.f, req)
	waitHeld(t, k.f, 1)
	letThrough()
	first, second := testsupport.Await(t, "the first deploy", firstCh), testsupport.Await(t, "the second deploy", secondCh)

	id := assertAccepted(t, first)
	assertKeyRunning(t, second, id)
	if revs := k.f.revisions(t, k.st.ID); len(revs) != 1 {
		t.Errorf("revisions = %+v, want one", revs)
	}
	if held, ok := k.f.stackLocks.Held(k.e.ID); !ok {
		t.Error("the deploy holds no lock while it runs")
	} else if n := len(k.f.jobHub.List(func(j jobs.Job) bool { return !j.Finished() })); n != 1 {
		t.Errorf("%d jobs run with the lock %+v, want one", n, held)
	}
	if n := len(entered); n != 0 {
		t.Errorf("%d more deploys reached their job's start, want none", n)
	}
	open()
	k.f.awaitDeploy(t, id)
	assertNoLock(t, k.f, k.e.ID)
	if n := k.f.tableRows(t, "jobs"); n != 1 {
		t.Errorf("%d jobs on record, want one", n)
	}
	if n := k.f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}

// A deploy refused because the draft changed or the environment is locked stores no key: the same key starts the deploy
// once the refusal is past (D-20).
func TestIdempotencyDeployTwiceRefusedLeavesTheKeyFree(t *testing.T) {
	t.Parallel()
	k := newKeyedStack(t, nil)
	v := saveCompose(t, k.op, k.st.ID, composeWeb127, `[]`)
	path := "stacks/" + k.st.ID + "/deploys"
	req := keyed(sessionReq(k.op, path, `{"draftVersion":`+itoaT(v)+`}`), "k-1")

	// The draft is saved again, so the version the request names is old.
	saveCompose(t, k.op, k.st.ID, composeWeb128, `[]`)
	if rec := k.f.call(t, req); rec.Code != http.StatusConflict || rec.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("a deploy of an old draft: %d %s, want 409", rec.Code, rec.Body)
	}
	if n := k.f.tableRows(t, "idempotency_keys"); n != 0 {
		t.Fatalf("%d key rows after a refusal, want none", n)
	}
	open := k.gate.shut(t)
	// The key is free, so it takes the request for the new draft: no mismatch.
	now := keyed(sessionReq(k.op, path, `{"draftVersion":`+itoaT(v+1)+`}`), "k-1")

	other := newStack(t, k.admin, "locks")
	ov := saveCompose(t, k.op, other.ID, composeWeb127, `[]`)
	running := assertAccepted(t, k.f.call(t, sessionReq(k.op, "stacks/"+other.ID+"/deploys", `{"draftVersion":`+itoaT(ov)+`}`)))
	if rec := k.f.call(t, now); rec.Code != http.StatusConflict || problemType(t, rec) != "operation_locked" {
		t.Fatalf("a deploy while another holds the lock: %d %s, want 409 operation_locked", rec.Code, rec.Body)
	}
	open()
	k.f.awaitDeploy(t, running)
	id := assertAccepted(t, k.f.call(t, now))
	k.f.awaitDeploy(t, id)
}

// A scan sent again is answered from its key although the person's 10 second interval is running, and a scan that the
// interval refuses remembers no key (D-20).
func TestIdempotencyScanInterval(t *testing.T) {
	t.Parallel()
	f, release := keyedScan(t)
	c := f.cookies["operator"]
	req := authReq{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/scan", body: `{"all":true}`, cookie: c[0], csrf: c[1]}

	id := assertAccepted(t, f.call(t, keyed(req, "k-1")))
	assertKeyRunning(t, f.call(t, keyed(req, "k-1")), id)
	// The fixture's clock stands still, so the interval does not run out: any other start is refused.
	for name, r := range map[string]authReq{"without a key": req, "with another key": keyed(req, "k-2")} {
		if rec := f.call(t, r); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s: %d %s, want 429", name, rec.Code, rec.Body)
		}
	}
	if n := f.tableRows(t, "idempotency_keys"); n != 1 {
		t.Errorf("%d key rows, want the one of the scan that started", n)
	}
	release()
	if _, err := f.hub.Wait(testsupport.Context(t), id); err != nil {
		t.Fatal(err)
	}
	if rec := f.call(t, keyed(req, "k-1")); rec.Code != http.StatusOK || rec.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("repeat after the job: %d %s, want a replayed 200", rec.Code, rec.Body)
	}
	f.clk.t = f.clk.t.Add(time.Minute)
	if again := assertAccepted(t, f.call(t, keyed(req, "k-2"))); again == id {
		t.Error("the refused key was remembered")
	}
}

// A service create or change that starts no job remembers no key: sent again with it, it is judged again as a first
// request (D-20).
func TestIdempotencyServiceWithoutAJob(t *testing.T) {
	t.Parallel()
	noReplay := func(t *testing.T, f *envFix, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Header().Get("Idempotency-Replayed") != "" {
			t.Errorf("Idempotency-Replayed on %d %s", rec.Code, rec.Body)
		}
		if n := f.tableRows(t, "idempotency_keys"); n != 0 {
			t.Errorf("%d key rows, want none for an answer without a job", n)
		}
	}

	t.Run("create", func(t *testing.T) {
		t.Parallel()
		scan := stackopstest.NewFakeScanGate()
		scan.PolicyAnswer = stackops.GatePolicy{Gated: false, Skip: stackops.SkipAgentNeeded}
		f, e, _ := keyedServices(t, scan)
		admin := f.caller(t, e, "envadmin-1", "admin")
		req := keyed(sessionReq(admin, "services", chatBody(t, nil, nil)), "k-1")

		rec := f.call(t, req)
		if rec.Code != http.StatusCreated || answerStart(t, rec).JobID != "" {
			t.Fatalf("create: %d %s, want 201 without a jobId", rec.Code, rec.Body)
		}
		noReplay(t, f, rec)
		again := f.call(t, req)
		if again.Code != http.StatusConflict || problemType(t, again) != "service_name_taken" {
			t.Errorf("the same create again: %d %s, want 409 service_name_taken", again.Code, again.Body)
		}
		noReplay(t, f, again)
	})

	t.Run("apply", func(t *testing.T) {
		t.Parallel()
		f, e, _ := keyedServices(t, stackopstest.NewFakeScanGate())
		op := f.caller(t, e, "operator-1", "operator")
		_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
			containerSpecOf(spec)["Env"] = []any{"DB=<hidden>", "LEVEL=debug"}
		})
		req := keyed(sessionReq(op, "services/svc-api/apply", body), "k-1")

		rec := f.call(t, req)
		if rec.Code != http.StatusAccepted || answerStart(t, rec).JobID != "" {
			t.Fatalf("apply: %d %s, want 202 without a jobId", rec.Code, rec.Body)
		}
		noReplay(t, f, rec)
		writes := len(f.fake.Writes())
		again := f.call(t, req)
		// The service has a new version since the body was made, so the handler refuses it now.
		if again.Code != http.StatusConflict || problemType(t, again) == "job_running" {
			t.Errorf("the same apply again: %d %s, want the handler's 409", again.Code, again.Body)
		}
		if n := len(f.fake.Writes()); n != writes {
			t.Errorf("%d writes after the refused repeat, want %d", n, writes)
		}
		noReplay(t, f, again)
	})
}

// The service routes read a body of up to 8 MiB. A key changes nothing about that: a longer one is the same 413 and leaves
// the key free, and a long one that fits is taken.
func TestIdempotencyLargeServiceBody(t *testing.T) {
	t.Parallel()
	// padded is body with that many spaces inside, which JSON ignores.
	padded := func(body string, spaces int) string { return "{" + strings.Repeat(" ", spaces) + body[1:] }

	for _, tc := range []struct {
		name, path string
		body       func(t *testing.T, op *roleCaller) string
	}{
		{"create", "services", func(t *testing.T, _ *roleCaller) string { return chatBody(t, nil, nil) }},
		{"apply", "services/svc-api/apply", func(_ *testing.T, op *roleCaller) string { return serviceImageChange(op) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, e, _ := keyedServices(t, stackopstest.NewFakeScanGate())
			admin := f.caller(t, e, "envadmin-1", "admin")
			body := tc.body(t, admin)

			long := sessionReq(admin, tc.path, padded(body, 9<<20))
			without := f.call(t, long)
			with := f.call(t, keyed(long, "k-1"))
			if without.Code != http.StatusRequestEntityTooLarge || with.Code != without.Code || with.Body.String() != without.Body.String() {
				t.Fatalf("a 9 MiB body: %d %s without a key, %d %s with one, want the same 413", without.Code, without.Body, with.Code, with.Body)
			}
			if n := f.tableRows(t, "idempotency_keys"); n != 0 {
				t.Errorf("%d key rows after a 413, want none", n)
			}

			fits := keyed(sessionReq(admin, tc.path, padded(body, 7<<20)), "k-1")
			rec := f.call(t, fits)
			id := assertAccepted(t, rec)
			if _, err := f.jobHub.Wait(testsupport.Context(t), id); err != nil {
				t.Fatal(err)
			}
			if again := f.call(t, fits); again.Code != http.StatusOK || answerStart(t, again).JobID != id {
				t.Errorf("a 7 MiB body sent again: %d %s, want 200 for job %s", again.Code, again.Body, id)
			}
		})
	}
}

// A certificate that is already there starts no run, so its issue remembers no key: sent again with it, it is judged as a
// first request (D-20).
func TestIdempotencyCertificateReused(t *testing.T) {
	t.Parallel()
	f := keyedACME(t)
	f.issued(t)
	req := keyed(authReq{method: http.MethodPost, path: acmeIssuePath, cookie: f.cookie, csrf: f.csrf}, "k-1")
	for range 2 {
		rec := f.call(t, req)
		a := decodeBody[acmeRunAnswer](t, rec)
		if rec.Code != http.StatusOK || !a.Reused || a.JobID != "" || rec.Header().Get("Idempotency-Replayed") != "" {
			t.Fatalf("issue with the certificate in place: %d %v %s, want 200 reused and no replay", rec.Code, rec.Header(), rec.Body)
		}
	}
	if n := f.tableRows(t, "idempotency_keys"); n != 0 {
		t.Errorf("%d key rows, want none", n)
	}
}

// While a run goes on, the request that started it is answered from its key and does not meet the refusal of a second run,
// which stores no key.
func TestIdempotencyCertificateWhileRunning(t *testing.T) {
	t.Parallel()
	f := keyedACME(t)
	f.register(t, "")
	req := authReq{method: http.MethodPost, path: acmeIssuePath, cookie: f.cookie, csrf: f.csrf}
	release := f.fake.HoldFinalize()

	id := assertAccepted(t, f.call(t, keyed(req, "k-1")))
	assertKeyRunning(t, f.call(t, keyed(req, "k-1")), id)
	if rec := f.call(t, keyed(req, "k-2")); rec.Code != http.StatusConflict || problemType(t, rec) == "job_running" {
		t.Errorf("a second run: %d %s, want the certificate manager's 409", rec.Code, rec.Body)
	}
	if n := f.tableRows(t, "idempotency_keys"); n != 1 {
		t.Errorf("%d key rows, want the one of the run that started", n)
	}
	f.releaseFinalize(t, release)
	f.awaitRun(t, id)
}

// A repeat passes the route's access checks again: who is no longer an instance admin is refused on a certificate run and
// on TierPlan's own route, and told nothing of the job (D-16).
func TestIdempotencyRepeatByAnAdminWhoLostTheFlag(t *testing.T) {
	t.Parallel()
	demote := func(t *testing.T, f *authFixture) {
		t.Helper()
		if _, err := f.st.Write.Exec(`UPDATE users SET instance_admin = 0 WHERE id = 'id-admin'`); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range idempotentStarts {
		switch row.op {
		case "issueACMECertificate", "renewACMECertificate", "enableIngressSelfRoute", "disableIngressSelfRoute":
		default:
			continue
		}
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			s := row.setup(t)
			// The environment's Admin, so that on TierPlan's own route it is the instance rule that refuses.
			if s.envID != "" {
				s.f.addEnvRole(t, "admin", s.envID, "admin")
			}
			release := s.hold(t)
			req := keyed(s.req, "k-1")
			id := assertAccepted(t, s.f.call(t, req))
			demote(t, s.f)
			refused := func(when string) {
				t.Helper()
				rec := s.f.call(t, req)
				want := problemType(t, rec) == "instance_admin_required" || s.envID == ""
				if rec.Code != http.StatusForbidden || !want || rec.Header().Get("Idempotency-Replayed") != "" || strings.Contains(rec.Body.String(), id) {
					t.Errorf("repeat %s: %d %v %s, want 403 and nothing of the job", when, rec.Code, rec.Header(), rec.Body)
				}
			}
			refused("while the job runs")
			release()
			if _, err := s.f.jobHub.Wait(testsupport.Context(t), id); err != nil {
				t.Fatal(err)
			}
			refused("after the job")
		})
	}
}
