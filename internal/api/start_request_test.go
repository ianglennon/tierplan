// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Every start of the api package hands the request that asked to the job hub (plan 49-15, JOB-04, JOB-01, D-08, D-22), so a
// token's jobs are counted as its own and a requested job never runs without its row. The request is put into the request's
// context here, around the router, which is what the start routes' own helper does.
//
// A route that goes through that helper (behindStartHelper) makes its own request and shadows one put around the router, so
// its rows are sent as they are: every start over HTTP is then a requested one, and a token's own start is in
// start_wait_test.go and in TestTokenCapOnEveryStartRoute.

// startRow is one start of the api package. setup builds a fixture up to the request that starts the job, and send sends
// it. tune sets a field of the fixture before its routes are built; nil changes nothing.
type startRow struct {
	name  string
	setup func(t *testing.T, tune func(*envFix)) (f *envFix, e envBody, send func() *httptest.ResponseRecorder)
}

// startRows are the starts of the api package that have to hand their request on.
func startRows() []startRow {
	stacksEnv := func(t *testing.T, tune func(*envFix)) (*envFix, envBody) {
		t.Helper()
		if tune == nil {
			return stackEnv(t, nil)
		}
		return stackEnvTuned(t, tune)
	}
	// deployed is a stack with a good deploy behind it, with its admin and its operator.
	deployed := func(t *testing.T, tune func(*envFix)) (f *envFix, e envBody, admin, op *roleCaller, st stackAnswer) {
		t.Helper()
		f, e = stacksEnv(t, tune)
		admin = f.caller(t, e, "envadmin-1", "admin")
		op = f.caller(t, e, "operator-1", "operator")
		st = newStack(t, admin, "hand")
		f.deployGood(t, op, st.ID, composeWebAndApi)
		return f, e, admin, op, st
	}
	serviceEnv := func(t *testing.T, tune func(*envFix)) (*envFix, envBody) {
		t.Helper()
		return gatedServiceEnvTuned(t, stackopstest.NewFakeScanGate(), tune, editableService(nil))
	}
	return []startRow{
		{"pull", func(t *testing.T, tune func(*envFix)) (*envFix, envBody, func() *httptest.ResponseRecorder) {
			t.Helper()
			f, e := dashEnv(t, swarmManagerEngine())
			if tune != nil {
				tune(f)
				f.h = f.build(t)
			}
			op := f.caller(t, e, "operator-1", "operator")
			awaitOnline(t, f.mon, e.ID)
			return f, e, func() *httptest.ResponseRecorder {
				return op.do(http.MethodPost, "images/pull", `{"ref":"busybox:1.36"}`)
			}
		}},
		{"deploy", func(t *testing.T, tune func(*envFix)) (*envFix, envBody, func() *httptest.ResponseRecorder) {
			t.Helper()
			f, e := stacksEnv(t, tune)
			stackID, version := deployableStack(t, f, e)
			op := f.caller(t, e, "operator-1", "operator")
			return f, e, func() *httptest.ResponseRecorder {
				return op.deploy(stackID, `{"draftVersion":`+itoaT(version)+`}`)
			}
		}},
		{"roll back", func(t *testing.T, tune func(*envFix)) (*envFix, envBody, func() *httptest.ResponseRecorder) {
			t.Helper()
			f, e, _, op, st := deployed(t, tune)
			f.deployGood(t, op, st.ID, composeWeb128)
			return f, e, func() *httptest.ResponseRecorder { return op.do(http.MethodPost, rollbackPath(st.ID), "") }
		}},
		{"stop", func(t *testing.T, tune func(*envFix)) (*envFix, envBody, func() *httptest.ResponseRecorder) {
			t.Helper()
			f, e, _, op, st := deployed(t, tune)
			return f, e, func() *httptest.ResponseRecorder { return op.do(http.MethodPost, stopPath(st.ID), "") }
		}},
		{"start", func(t *testing.T, tune func(*envFix)) (*envFix, envBody, func() *httptest.ResponseRecorder) {
			t.Helper()
			f, e, _, op, st := deployed(t, tune)
			rec := op.do(http.MethodPost, stopPath(st.ID), "")
			if rec.Code != http.StatusAccepted {
				t.Fatalf("stop: %d %s, want 202", rec.Code, rec.Body)
			}
			if j := f.awaitDeploy(t, startedJobID(t, rec)); j.State != "done" {
				t.Fatalf("stop job = %+v, want it done", j)
			}
			return f, e, func() *httptest.ResponseRecorder { return op.do(http.MethodPost, startPath(st.ID), "") }
		}},
		{"remove", func(t *testing.T, tune func(*envFix)) (*envFix, envBody, func() *httptest.ResponseRecorder) {
			t.Helper()
			f, e, admin, _, st := deployed(t, tune)
			return f, e, func() *httptest.ResponseRecorder {
				return admin.do(http.MethodPost, removePath(st.ID), removeBody("hand", false))
			}
		}},
		{"service create", func(t *testing.T, tune func(*envFix)) (*envFix, envBody, func() *httptest.ResponseRecorder) {
			t.Helper()
			f, e := serviceEnv(t, tune)
			admin := f.caller(t, e, "envadmin-1", "admin")
			body := chatBody(t, nil, nil)
			return f, e, func() *httptest.ResponseRecorder { return admin.create(body) }
		}},
		{"service apply", func(t *testing.T, tune func(*envFix)) (*envFix, envBody, func() *httptest.ResponseRecorder) {
			t.Helper()
			f, e := serviceEnv(t, tune)
			op := f.caller(t, e, "operator-1", "operator")
			_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
				containerSpecOf(spec)["Image"] = "localhost:5000/app/api:2"
			})
			return f, e, func() *httptest.ResponseRecorder { return op.apply("svc-api", body) }
		}},
		{"image update", func(t *testing.T, tune func(*envFix)) (*envFix, envBody, func() *httptest.ResponseRecorder) {
			t.Helper()
			heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
			f, e := updateEnvTuned(t, heads, tune, nil, plainService("web", 'a'))
			if rec := f.checkNow(t, e); rec.code != http.StatusOK {
				t.Fatalf("check now: %d %s", rec.code, rec.body)
			}
			op := f.caller(t, e, "operator-1", "operator")
			return f, e, func() *httptest.ResponseRecorder {
				return op.do(http.MethodPost, "updates/run", updateRunBody("web", map[string]string{"web": updDigest('b')}))
			}
		}},
		{"image update of a stack", func(t *testing.T, tune func(*envFix)) (*envFix, envBody, func() *httptest.ResponseRecorder) {
			t.Helper()
			if tune == nil {
				tune = func(*envFix) {}
			}
			s := newShopWith(t, tune, "web", "api")
			s.move(t, "web", 'b')
			return s.f, s.e, func() *httptest.ResponseRecorder {
				return s.operator.do(http.MethodPost, "updates/run", stackRunBody("service", "shop_web", map[string]string{"shop_web": updDigest('b')}))
			}
		}},
	}
}

// behindStartHelper names the rows whose route goes through registerStart. A plan that moves a route adds its row.
var behindStartHelper = map[string]bool{
	"pull": true, "deploy": true, "roll back": true, "stop": true, "start": true, "remove": true,
	"service create": true, "service apply": true, "image update": true, "image update of a stack": true,
}

// startCase is one way a row is sent: with a request put around the router or without.
type startCase struct {
	name  string
	asked bool
}

func startCases(row startRow) []startCase {
	if behindStartHelper[row.name] {
		return []startCase{{row.name + ", through the start helper", false}}
	}
	return []startCase{{row.name + ", for a token", true}, {row.name + ", without a request", false}}
}

// askedBy puts q into the context of every request the fixture's router is sent from now on.
func askedBy(f *envFix, q *jobs.Request) {
	next := f.h
	f.h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(jobs.WithRequest(r.Context(), q)))
	})
}

func TestStartHandsTheRequestOn(t *testing.T) {
	t.Parallel()
	for _, row := range startRows() {
		for _, c := range startCases(row) {
			asked := c.asked
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				f, _, send := row.setup(t, nil)
				q := &jobs.Request{TokenID: "tok-1"}
				if asked {
					askedBy(f, q)
				}

				rec := send()
				if rec.Code != http.StatusAccepted {
					t.Fatalf("start: %d %s, want 202", rec.Code, rec.Body)
				}
				id := startedJobID(t, rec)
				assertLinked(t, rec, id)
				job, ok := f.jobHub.Get(id)
				if !ok {
					t.Fatalf("the hub does not have job %s", id)
				}
				want, ids := "", []string(nil)
				if asked {
					want, ids = "tok-1", []string{id}
				}
				if job.TokenID != want {
					t.Errorf("the job's token = %q, want %q", job.TokenID, want)
				}
				if got := q.JobIDs(); !slices.Equal(got, ids) {
					t.Errorf("the request's jobs = %v, want %v", got, ids)
				}
				if _, err := f.jobHub.Wait(testsupport.Context(t), id); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// flakyRecord is a Persister that records every start until fail is set.
type flakyRecord struct {
	fail atomic.Bool
	// to, when set before the first start, is the record of jobs that is written to.
	to jobs.Persister
}

func (p *flakyRecord) Started(ctx context.Context, job jobs.Job) error {
	if p.fail.Load() {
		return errors.New("the database is read-only")
	}
	if p.to != nil {
		return p.to.Started(ctx, job)
	}
	return nil
}

func (p *flakyRecord) Ended(ctx context.Context, job jobs.Job) error {
	if p.to != nil {
		return p.to.Ended(ctx, job)
	}
	return nil
}

// A requested start whose row cannot be written is refused and leaves no job, no lock, no revision or write as going on and
// no audit row. The same start with no request behind it, as a deploy by git or webhook is, runs all the same (D-08).
func TestStartNotRecordedLeavesNothing(t *testing.T) {
	t.Parallel()
	checks := map[string]func(t *testing.T, f *envFix, e envBody){
		"pull": func(t *testing.T, f *envFix, _ envBody) {
			t.Helper()
			if writes := f.fake.Writes(); len(writes) != 0 {
				t.Errorf("the engine was asked to write: %v, want no pull", writes)
			}
		},
		"deploy": func(t *testing.T, f *envFix, _ envBody) {
			t.Helper()
			repo := stackops.Repo{Store: f.st, Vault: f.v}
			var stackID string
			if err := f.st.Read.QueryRow(`SELECT id FROM stacks`).Scan(&stackID); err != nil {
				t.Fatal(err)
			}
			rev, err := repo.Revision(context.Background(), stackID, 1)
			if err != nil {
				t.Fatal(err)
			}
			if rev.Outcome != stackops.OutcomeFailed {
				t.Errorf("the revision's outcome = %q, want %q", rev.Outcome, stackops.OutcomeFailed)
			}
			if row, found, err := repo.LatestDeploy(context.Background(), stackID); err != nil || found {
				t.Errorf("a deploy is on record: %+v (%v), want none", row, err)
			}
		},
		"roll back": func(t *testing.T, f *envFix, _ envBody) {
			t.Helper()
			if n := f.count(t, `SELECT COUNT(*) FROM stack_snapshots WHERE kind = 'revision' AND outcome = ?`, stackops.OutcomePending); n != 0 {
				t.Errorf("%d revisions read as still deploying, want none", n)
			}
		},
		"stop": func(t *testing.T, f *envFix, _ envBody) {
			t.Helper()
			if n := f.count(t, `SELECT COUNT(*) FROM stacks WHERE stopped = 0`); n != 1 {
				t.Errorf("stacks that read as running = %d, want the one", n)
			}
		},
		"start": func(t *testing.T, f *envFix, _ envBody) {
			t.Helper()
			if n := f.count(t, `SELECT COUNT(*) FROM stacks WHERE stopped <> 0`); n != 1 {
				t.Errorf("stopped stacks = %d, want the one, still stopped", n)
			}
		},
		"remove": func(t *testing.T, f *envFix, _ envBody) {
			t.Helper()
			if n := f.count(t, `SELECT COUNT(*) FROM stacks`); n != 1 {
				t.Errorf("stacks = %d, want the one that was not removed", n)
			}
		},
		"image update": func(t *testing.T, f *envFix, _ envBody) {
			t.Helper()
			if n := f.count(t, `SELECT COUNT(*) FROM image_update_runs`); n != 0 {
				t.Errorf("%d update runs are on record, want none", n)
			}
			if n := len(f.fake.ServiceUpdates()); n != 0 {
				t.Errorf("%d service updates, want none", n)
			}
		},
		"image update of a stack": func(t *testing.T, f *envFix, _ envBody) {
			t.Helper()
			if n := f.count(t, `SELECT COUNT(*) FROM image_update_runs`); n != 0 {
				t.Errorf("%d update runs are on record, want none", n)
			}
			if n := f.count(t, `SELECT COUNT(*) FROM stack_snapshots WHERE kind = 'revision' AND outcome = ?`, stackops.OutcomePending); n != 0 {
				t.Errorf("%d revisions read as still deploying, want none", n)
			}
			if n := len(f.fake.ServiceUpdates()); n != 0 {
				t.Errorf("%d service updates, want none", n)
			}
		},
		"service create": func(t *testing.T, f *envFix, _ envBody) {
			t.Helper()
			if writes := f.fake.Writes(); len(writes) != 0 {
				t.Errorf("the engine was asked to write: %v, want nothing made", writes)
			}
		},
		"service apply": func(t *testing.T, f *envFix, _ envBody) {
			t.Helper()
			if n := len(f.fake.ServiceUpdates()); n != 0 {
				t.Errorf("service updates = %d, want none", n)
			}
		},
	}
	for _, row := range startRows() {
		check, listed := checks[row.name]
		if !listed {
			continue
		}
		for _, c := range startCases(row) {
			asked, helped := c.asked, behindStartHelper[row.name]
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				record := &flakyRecord{}
				f, e, send := row.setup(t, func(f *envFix) {
					f.jobHub = jobs.New(jobs.Options{Store: record})
					t.Cleanup(f.jobHub.Close)
				})
				q := &jobs.Request{TokenID: "tok-1"}
				if asked {
					askedBy(f, q)
				}
				audited := f.count(t, `SELECT COUNT(*) FROM audit_log`)
				deploys := f.count(t, `SELECT COUNT(*) FROM stack_deploys`)
				before := len(f.jobHub.List(func(jobs.Job) bool { return true }))
				record.fail.Store(true)

				rec := send()
				if !asked && !helped {
					if rec.Code != http.StatusAccepted {
						t.Fatalf("a start without a request: %d %s, want 202", rec.Code, rec.Body)
					}
					if _, err := f.jobHub.Wait(testsupport.Context(t), startedJobID(t, rec)); err != nil {
						t.Fatal(err)
					}
					return
				}
				// A route of the start helper answers it 503 jobs_unavailable; the others, until they are on it, with a refusal of
				// their own.
				if rec.Code < http.StatusBadRequest {
					t.Fatalf("start: %d %s, want a refusal", rec.Code, rec.Body)
				}
				if helped && (rec.Code != http.StatusServiceUnavailable || problemType(t, rec) != "jobs_unavailable" || rec.Header().Get("Retry-After") != "2") {
					t.Errorf("start: %d %v %s, want 503 jobs_unavailable with Retry-After 2", rec.Code, rec.Header(), rec.Body)
				}
				if helped && problemDetail(t, rec) != notRecordedDetail {
					t.Errorf("start: %s, want the detail %q", rec.Body, notRecordedDetail)
				}
				if got := rec.Header().Get("Location"); got != "" {
					t.Errorf("Location = %q, want none on a refused start", got)
				}
				if asked && !q.NotRecorded() {
					t.Error("the request does not say its start was not recorded")
				}
				if n := len(f.jobHub.List(func(jobs.Job) bool { return true })); n != before {
					t.Errorf("the hub holds %d jobs, want the %d from before", n, before)
				}
				if got := f.count(t, `SELECT COUNT(*) FROM stack_deploys`); got != deploys {
					t.Errorf("deploy rows went from %d to %d, want none for a start that was refused", deploys, got)
				}
				if held, ok := f.stackLocks.Held(e.ID); ok {
					t.Errorf("the environment's lock is still held by %+v", held)
				}
				if got := f.count(t, `SELECT COUNT(*) FROM audit_log`); got != audited {
					t.Errorf("audit rows went from %d to %d, want none for a start that was refused", audited, got)
				}
				check(t, f, e)
			})
		}
	}
}
