// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
)

// The cap answers of the start routes carry Retry-After (Phase 43, D-26); the scan interval answer does not.

// fillOwnersCap starts five jobs of the owner on the hub, each waiting on its context, so the owner is at
// the cap of running jobs. The hub's Close at test end cancels them.
func fillOwnersCap(t *testing.T, hub *jobs.Hub, envID, owner string) {
	t.Helper()
	for range 5 {
		if _, err := hub.Start(jobs.Spec{Kind: "pull", EnvID: envID, Owner: owner}, func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() }); err != nil {
			t.Fatalf("starting a job to fill the cap: %v", err)
		}
	}
}

// fillTokensCap starts three jobs for one token of the owner, each waiting on its context, so the token is at its own cap
// of running jobs and its owner has two of five left.
func fillTokensCap(t *testing.T, hub *jobs.Hub, envID, owner, tokenID string) {
	t.Helper()
	for range jobs.DefaultMaxRunningPerToken {
		ctx := jobs.WithRequest(context.Background(), &jobs.Request{TokenID: tokenID})
		if _, err := hub.StartFor(ctx, jobs.Spec{Kind: "pull", EnvID: envID, Owner: owner}, func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() }); err != nil {
			t.Fatalf("starting a job to fill the token's cap: %v", err)
		}
	}
}

// assertRefusedAtCap requires the answer to be a 429 of the problem type with Retry-After 2 and no Location.
func assertRefusedAtCap(t *testing.T, rec *httptest.ResponseRecorder, ptype string) {
	t.Helper()
	if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != ptype {
		t.Fatalf("at the cap: %d %s, want 429 %s", rec.Code, rec.Body, ptype)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	if _, ok := rec.Header()["Location"]; ok {
		t.Errorf("Location = %q, want none on a refused start", rec.Header().Get("Location"))
	}
}

func TestJobCapRetryAfter(t *testing.T) {
	t.Parallel()

	t.Run("pulls", func(t *testing.T) {
		t.Parallel()
		f, e := dashEnv(t, dockertest.FakeConfig{Hostname: "node-1"})
		f.addEnvUser(t, "operator-1", e.ID, "operator")
		_, write := mintModeToken(t, f.authFixture, "operator-1", "write")
		awaitOnline(t, f.mon, e.ID)
		fillOwnersCap(t, f.jobHub, e.ID, "user:id-operator-1")

		rec := f.bearerDo(t, write, http.MethodPost, "/api/env/"+e.ID+"/images/pull", `{"ref":"busybox:1.36"}`)
		assertRefusedAtCap(t, rec, "too_many_pulls")
	})

	t.Run("scans", func(t *testing.T) {
		t.Parallel()
		f := newScanJobsFix(t)
		f.starter.mu.Lock()
		f.starter.err = jobs.ErrTooMany
		f.starter.mu.Unlock()
		c := f.cookies["operator"]

		rec := f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/scan", cookie: c[0], csrf: c[1], body: `{"all":true}`})
		assertRefusedAtCap(t, rec, "too_many_scans")
	})

	t.Run("janitor runs", func(t *testing.T) {
		t.Parallel()
		s := janitorSwarm(t, onWorker(exitedSlot(5)), nil)
		_, preview := s.previewJanitor(t)
		s.addUser(t, "ada", false)
		s.addEnvRole(t, "ada", s.env.ID, "admin")
		cookie, csrf := s.signIn(t, "ada", false)
		fillOwnersCap(t, s.jobHub, s.env.ID, "user:id-ada")

		rec := s.call(t, authReq{method: http.MethodPost, path: "/api/env/" + s.env.ID + "/janitor/runs", body: tick(preview.Items[0]), cookie: cookie, csrf: csrf})
		assertRefusedAtCap(t, rec, "too_many_jobs")
	})

	t.Run("scan interval untouched", func(t *testing.T) {
		t.Parallel()
		f := newScanJobsFix(t)
		c := f.cookies["operator"]
		start := func() *httptest.ResponseRecorder {
			return f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/scan", cookie: c[0], csrf: c[1], body: `{"all":true}`})
		}
		if rec := start(); rec.Code != http.StatusAccepted {
			t.Fatalf("first scan: %d %s, want 202", rec.Code, rec.Body)
		}
		rec := start()
		if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "too_many_requests" {
			t.Fatalf("second scan inside 10 seconds: %d %s, want 429 too_many_requests", rec.Code, rec.Body)
		}
		if _, ok := rec.Header()["Retry-After"]; ok {
			t.Errorf("Retry-After = %q, want none on the scan interval answer (D-26 leaves it alone)", rec.Header().Get("Retry-After"))
		}
	})
}

// tokenCapRow is one start route a token may call. setup builds what the route needs and returns the request that starts the
// job. role is what the caller needs in the environment. records is how many audit rows a refused start leaves: a Clean now
// is on record before its job is asked for, so a refused one is a run that failed, with its row.
type tokenCapRow struct {
	name, role, problem string
	records             int
	setup               func(t *testing.T) capTarget
}

// capTarget is a fixture and the request of one start: the hub its jobs run in, the environment the caller has a role in,
// and the whole path and body.
type capTarget struct {
	f                 *authFixture
	hub               *jobs.Hub
	envID, path, body string
}

// envTarget is the target of a start of a route under the environment e of f.
func envTarget(t *testing.T, f *envFix, e envBody, path, body string) capTarget {
	t.Helper()
	awaitFirstProbe(t, f.mon, e.ID)
	return capTarget{f: f.authFixture, hub: f.jobHub, envID: e.ID, path: "/api/env/" + e.ID + "/" + path, body: body}
}

// deployedStack is a stack named capped with a good deploy behind it, and the operator who deployed it.
func deployedStack(t *testing.T) (*envFix, envBody, *roleCaller, stackAnswer) {
	t.Helper()
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "capped")
	f.deployGood(t, op, st.ID, composeWebAndApi)
	return f, e, op, st
}

// Every start route a token may call has a row here: at its three running jobs the token is told that the limit is its own,
// and its owner can still start work in the browser (D-22, D-24).
func TestTokenCapOnEveryStartRoute(t *testing.T) {
	t.Parallel()
	rows := []tokenCapRow{
		{"pull", "operator", "too_many_pulls", 0, func(t *testing.T) capTarget {
			t.Helper()
			f, e := waitingPullEnv(t, dockertest.FakeConfig{}, nil)
			return envTarget(t, f, e, "images/pull", pullBusybox)
		}},
		{"deploy", "operator", "too_many_deploys", 0, func(t *testing.T) capTarget {
			t.Helper()
			f, e := stackEnv(t, nil)
			stackID, version := deployableStack(t, f, e)
			return envTarget(t, f, e, "stacks/"+stackID+"/deploys", `{"draftVersion":`+itoaT(version)+`}`)
		}},
		{"roll back", "operator", "too_many_deploys", 0, func(t *testing.T) capTarget {
			t.Helper()
			f, e, op, st := deployedStack(t)
			f.deployGood(t, op, st.ID, composeWeb128)
			return envTarget(t, f, e, rollbackPath(st.ID), "")
		}},
		{"stop", "operator", "too_many_deploys", 0, func(t *testing.T) capTarget {
			t.Helper()
			f, e, _, st := deployedStack(t)
			return envTarget(t, f, e, stopPath(st.ID), "")
		}},
		{"start", "operator", "too_many_deploys", 0, func(t *testing.T) capTarget {
			t.Helper()
			f, e, op, st := deployedStack(t)
			rec := op.do(http.MethodPost, stopPath(st.ID), "")
			if rec.Code != http.StatusAccepted {
				t.Fatalf("stop: %d %s, want 202", rec.Code, rec.Body)
			}
			if j := f.awaitDeploy(t, startedJobID(t, rec)); j.State != jobs.JobDone {
				t.Fatalf("stop job = %+v, want it done", j)
			}
			return envTarget(t, f, e, startPath(st.ID), "")
		}},
		{"remove", "admin", "too_many_deploys", 0, func(t *testing.T) capTarget {
			t.Helper()
			f, e, _, st := deployedStack(t)
			return envTarget(t, f, e, removePath(st.ID), removeBody("capped", false))
		}},
		{"image update", "operator", "too_many_deploys", 0, func(t *testing.T) capTarget {
			t.Helper()
			heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
			f, e := updateEnvOf(t, heads, nil, plainService("web", 'a'))
			if rec := f.checkNow(t, e); rec.code != http.StatusOK {
				t.Fatalf("check now: %d %s", rec.code, rec.body)
			}
			return envTarget(t, f, e, "updates/run", updateRunBody("web", map[string]string{"web": updDigest('b')}))
		}},
		{"image update of a stack", "operator", "too_many_deploys", 0, func(t *testing.T) capTarget {
			t.Helper()
			s := newShop(t, "web", "api")
			s.move(t, "web", 'b')
			return envTarget(t, s.f, s.e, "updates/run", stackRunBody("service", "shop_web", map[string]string{"shop_web": updDigest('b')}))
		}},
		{"scan", "operator", "too_many_scans", 0, func(t *testing.T) capTarget {
			t.Helper()
			f := newScanJobsFix(t)
			return capTarget{f: f.authFixture, hub: f.hub, envID: f.envA, path: "/api/env/" + f.envA + "/vulns/scan", body: `{"all":true}`}
		}},
		{"janitor run", "admin", "too_many_jobs", 1, func(t *testing.T) capTarget {
			t.Helper()
			sw := janitorSwarm(t, onWorker(exitedSlot(5)), nil)
			_, preview := sw.previewJanitor(t)
			return capTarget{f: sw.authFixture, hub: sw.jobHub, envID: sw.env.ID, path: "/api/env/" + sw.env.ID + "/janitor/runs", body: tick(preview.Items[0])}
		}},
		{"service create", "admin", "too_many_deploys", 0, func(t *testing.T) capTarget {
			t.Helper()
			f, e := gatedServiceEnv(t, stackopstest.NewFakeScanGate(), editableService(nil))
			return envTarget(t, f, e, "services", chatBody(t, nil, nil))
		}},
		{"service apply", "operator", "too_many_deploys", 0, func(t *testing.T) capTarget {
			t.Helper()
			f, e := gatedServiceEnv(t, stackopstest.NewFakeScanGate(), editableService(nil))
			body := serviceImageChange(f.caller(t, e, "operator-1", "operator"))
			return envTarget(t, f, e, "services/svc-api/apply", body)
		}},
	}
	const user, owner = "capped-1", "user:id-capped-1"
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			tg := row.setup(t)
			f := tg.f
			f.addUser(t, user, false)
			f.addEnvRole(t, user, tg.envID, row.role)
			cookie, csrf := f.signIn(t, user, false)
			tokenID, secret := mintModeToken(t, f, user, "write")
			fillTokensCap(t, tg.hub, tg.envID, owner, tokenID)
			jobsHeld := func() int { return len(tg.hub.List(func(jobs.Job) bool { return true })) }
			before := jobsHeld()
			left := func() [3]int {
				return [3]int{f.count(t, `SELECT COUNT(*) FROM stack_deploys`), f.count(t, `SELECT COUNT(*) FROM audit_log`),
					f.count(t, `SELECT COUNT(*) FROM image_update_runs`)}
			}
			recorded := left()

			// Waiting or not, the answer is the same, and a refused start keeps no wait slot.
			for _, query := range []string{"", "?wait=true"} {
				rec := f.call(t, authReq{method: http.MethodPost, path: tg.path + query, body: tg.body,
					headers: map[string]string{"Authorization": "Bearer " + secret}})
				assertRefusedAtCap(t, rec, row.problem)
				var p struct{ Detail string }
				if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
					t.Fatal(err)
				}
				for _, want := range []string{"API token", "3 jobs running", "owner can still start work"} {
					if !strings.Contains(p.Detail, want) {
						t.Errorf("%q: detail = %q, want it to say %q", query, p.Detail, want)
					}
				}
				recorded[1] += row.records
			}
			if n := f.jobWaits.Held(); n != 0 {
				t.Errorf("Held() = %d, want 0", n)
			}
			if n := jobsHeld(); n != before {
				t.Errorf("the hub holds %d jobs, want the %d from before", n, before)
			}
			// A refused start leaves no lock, no revision that reads as still deploying, no run that reads as going on and no
			// record of a start.
			if held, ok := f.stackLocks.Held(tg.envID); ok {
				t.Errorf("the environment's lock is held by %+v, want it free", held)
			}
			if n := f.count(t, `SELECT COUNT(*) FROM stack_snapshots WHERE kind = 'revision' AND outcome = ?`, stackops.OutcomePending); n != 0 {
				t.Errorf("%d revisions read as still deploying, want none", n)
			}
			if n := f.count(t, `SELECT COUNT(*) FROM janitor_runs WHERE state IN (?, ?)`, janitor.StateRunning, janitor.StateWaiting); n != 0 {
				t.Errorf("%d janitor runs read as going on, want none", n)
			}
			if got := left(); got != recorded {
				t.Errorf("deploy, audit and update run rows = %v, want %v: a refused start is on record", got, recorded)
			}
			rec := f.call(t, authReq{method: http.MethodPost, path: tg.path, body: tg.body, cookie: cookie, csrf: csrf})
			if rec.Code != http.StatusAccepted {
				t.Errorf("the owner's own start: %d %s, want 202", rec.Code, rec.Body)
			}
		})
	}
}

// The owner's cap of five keeps its own words: they are what a session is told, and a token under its own limit too.
func TestJobCapDetailOfTheOwner(t *testing.T) {
	t.Parallel()
	f, e := waitingPullEnv(t, dockertest.FakeConfig{}, nil)
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	_, secret := mintModeToken(t, f.authFixture, "operator-1", "write")
	fillOwnersCap(t, f.jobHub, e.ID, "user:id-operator-1")
	fillOwnersCap(t, f.jobHub, e.ID, "user:id-admin")

	for name, r := range map[string]authReq{"token": bearerPull(secret, e, ""), "session": f.pullReq(e, "")} {
		rec := f.call(t, r)
		assertRefusedAtCap(t, rec, "too_many_pulls")
		if want := `"detail":"You already have 5 pulls running. Wait for one to finish."`; !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: body = %s, want %s", name, rec.Body, want)
		}
	}
}
