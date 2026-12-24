// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// What only the inside of the start helper can reach (plan 49-08): the shapes it refuses at registration and the ways a
// handler can end that no real route takes on demand. The behaviour of a waiting start is in start_wait_test.go.

type probeStartInput struct{ JobStartParams }

type keyedStartInput struct {
	JobStartParams
	IdempotencyParams
}

type probeStartBody struct {
	httpx.JobLink
	JobOutcome
	JobID string `json:"jobId,omitempty"`
}

type probeStartOutput struct {
	httpx.JobLocation
	Status       int
	CacheControl string `header:"Cache-Control"`
	Body         probeStartBody
}

type probeAuth struct{}

func (probeAuth) Authenticate(*http.Request) (*rbac.Principal, error) {
	return &rbac.Principal{Type: rbac.PrincipalUser, ID: "owner", Name: "owner"}, nil
}

const probePath = "/api/probe/start"

// probeStart registers one start route that runs handler, and returns a function that sends it a request. The route is
// public so the test needs no database: the principal is the authenticator's all the same.
func probeStart(t *testing.T, d JobsDeps, handler func(context.Context) (*probeStartOutput, error)) func(ctx context.Context, query string) *httptest.ResponseRecorder {
	t.Helper()
	r := httpx.New(httpx.Options{Authenticator: probeAuth{}, Logger: slog.New(slog.DiscardHandler)})
	registerStart(r, NewJobStarts(d), huma.Operation{OperationID: "probeStart", Method: http.MethodGet, Path: probePath, DefaultStatus: http.StatusAccepted},
		rbac.Public, func(ctx context.Context, _ *probeStartInput) (*probeStartOutput, error) { return handler(ctx) })
	return func(ctx context.Context, query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, probePath+query, nil))
		return rec
	}
}

// Whatever the handler does, the slot it was given comes back: an error, no answer at all and a panic. With one slot in
// all, the next waiting start would be refused if one had been kept.
func TestStartWaitGivesTheSlotBackHoweverTheHandlerEnds(t *testing.T) {
	t.Parallel()
	d := waitReviewDeps(t)
	d.Waits = NewJobWaits(1)
	var end string
	send := probeStart(t, d, func(context.Context) (*probeStartOutput, error) {
		switch end {
		case "error":
			return nil, httpx.Problem(http.StatusConflict, "probe_conflict", "no")
		case "panic":
			panic("the handler broke")
		case "nil":
			return nil, nil
		}
		return &probeStartOutput{}, nil
	})

	for _, tc := range []struct {
		end  string
		want int
	}{{"error", http.StatusConflict}, {"panic", http.StatusInternalServerError}, {"nil", http.StatusAccepted}, {"no job", http.StatusAccepted}} {
		end = tc.end
		rec := send(context.Background(), "?wait=true")
		if rec.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.end, rec.Code, rec.Body, tc.want)
		}
		if n := d.Waits.Held(); n != 0 {
			t.Errorf("%s: Held() = %d, want 0", tc.end, n)
		}
	}
}

// A start that cannot carry the wait panics at registration and names its route, so the server never starts with it.
func TestStartWaitRefusesAShapeItCannotServe(t *testing.T) {
	t.Parallel()
	in, out := reflect.TypeFor[probeStartInput](), reflect.TypeFor[probeStartOutput]()
	planStart("GET "+probePath, in, out) // the good shape does not panic

	type noStatus struct {
		httpx.JobLocation
		Body probeStartBody
	}
	type noLocation struct {
		Status int
		Body   probeStartBody
	}
	type noJobID struct {
		httpx.JobLocation
		Status int
		Body   struct{ JobOutcome }
	}
	type noOutcome struct {
		httpx.JobLocation
		Status int
		Body   struct{ JobID string }
	}
	for name, tc := range map[string]struct {
		in, out reflect.Type
		why     string
	}{
		"a key without the replay":     {reflect.TypeFor[keyedStartInput](), out, "api.JobReplay"},
		"input without the parameters": {reflect.TypeFor[struct{}](), out, "JobStartParams"},
		"output without the link":      {in, reflect.TypeFor[noLocation](), "httpx.JobLocation"},
		"output without a status":      {in, reflect.TypeFor[noStatus](), "Status"},
		"body without a job ID":        {in, reflect.TypeFor[noJobID](), "JobID"},
		"body without the outcome":     {in, reflect.TypeFor[noOutcome](), "api.JobOutcome"},
	} {
		func() {
			defer func() {
				msg := fmt.Sprint(recover())
				if !strings.Contains(msg, "GET "+probePath) || !strings.Contains(msg, tc.why) {
					t.Errorf("%s: panic = %q, want one that names the route and %s", name, msg, tc.why)
				}
			}()
			planStart("GET "+probePath, tc.in, tc.out)
		}()
	}
}

// Once the handler has started a job, only the credential's own end is an error. Every other way a wait can end without its
// job answers the plain 202, which keeps the jobId (D-41). The recheck is faked, so each cause is reached on demand.
func TestStartWaitAfterAStartAnswersAnErrorForTheCredentialOnly(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		cause error
		want  int
	}{
		"hidden":      {errWaitHidden, http.StatusAccepted},
		"unavailable": {errWaitUnavailable, http.StatusAccepted},
		"hub closed":  {jobs.ErrHubClosed, http.StatusAccepted},
		"gone":        {jobs.ErrNotFound, http.StatusAccepted},
		"credential":  {errWaitCredential, http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := waitReviewDeps(t)
			d.RecheckEvery = time.Millisecond
			d.recheck = func(context.Context, JobsDeps, *rbac.Principal, string) error { return tc.cause }
			job, _ := startHeldJob(t, d.Hub, "user:owner")
			rec := testsupport.Await(t, "the start's answer", sendProbe(probeStart(t, d, startedProbe(job.ID))))
			assertProbeAnswer(t, rec, tc.want, job.ID)
			if n := d.Waits.Held(); n != 0 {
				t.Errorf("Held() = %d, want 0", n)
			}
		})
	}
}

// quietRecheck is a recheck that never ends a wait. A probe's router has no checker, so its own recheck would refuse the
// credential at the first tick, and a test would pass or fail on whether its job ended before that.
func quietRecheck(context.Context, JobsDeps, *rbac.Principal, string) error { return nil }

// The hub the start helper waits on does not have the job, and a job whose sight cannot be checked at its end: both are the
// plain 202 too.
func TestStartWaitWithoutItsJobAnswers202(t *testing.T) {
	t.Parallel()

	t.Run("the hub does not have it", func(t *testing.T) {
		t.Parallel()
		d := waitReviewDeps(t)
		d.recheck = quietRecheck
		rec := testsupport.Await(t, "the start's answer", sendProbe(probeStart(t, d, startedProbe("0198-gone"))))
		assertProbeAnswer(t, rec, http.StatusAccepted, "0198-gone")
	})

	t.Run("its sight cannot be checked", func(t *testing.T) {
		t.Parallel()
		d := waitReviewDeps(t)
		d.recheck = quietRecheck
		st := storetest.New(t)
		d.Checker = rbac.NewChecker(st)
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		// Another person's job, so seeing it takes a lookup.
		job, finish := startHeldJob(t, d.Hub, "user:someone-else")
		finish()
		rec := testsupport.Await(t, "the start's answer", sendProbe(probeStart(t, d, startedProbe(job.ID))))
		assertProbeAnswer(t, rec, http.StatusAccepted, job.ID)
	})
}

// A hub that closes during a wait ends its jobs, so the wait ends with its job: interrupted, and no error.
func TestStartWaitWhileTheHubCloses(t *testing.T) {
	t.Parallel()
	d := waitReviewDeps(t)
	d.recheck = quietRecheck
	job, err := d.Hub.Start(jobs.Spec{Kind: pullJobKind, EnvID: "env-a", Owner: "user:owner", Items: []jobs.ItemSpec{{ID: "i1", Label: "one"}}},
		func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() })
	if err != nil {
		t.Fatal(err)
	}
	ch := sendProbe(probeStart(t, d, startedProbe(job.ID)))
	// testsupport: external, the handler opens the wait on its own goroutine and signals nothing
	testsupport.WaitFor(t, "the wait to be open", func() bool { return d.Waits.Held() == 1 })
	d.Hub.Close()
	rec := testsupport.Await(t, "the start's answer", ch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"interrupted"`) {
		t.Fatalf("answer: %d %s, want 200 with the job interrupted", rec.Code, rec.Body)
	}
}

// startedProbe is a handler that says it started the job id.
func startedProbe(id string) func(context.Context) (*probeStartOutput, error) {
	return func(context.Context) (*probeStartOutput, error) {
		return &probeStartOutput{Body: probeStartBody{JobID: id}}, nil
	}
}

func sendProbe(send func(context.Context, string) *httptest.ResponseRecorder) <-chan *httptest.ResponseRecorder {
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() { ch <- send(context.Background(), "?wait=true&timeout=50") }()
	return ch
}

// assertProbeAnswer requires the status, and for a 202 the job's ID and no job.
func assertProbeAnswer(t *testing.T, rec *httptest.ResponseRecorder, status int, id string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("answer: %d %s, want %d", rec.Code, rec.Body, status)
	}
	if status != http.StatusAccepted {
		return
	}
	if body := rec.Body.String(); !strings.Contains(body, `"jobId":"`+id+`"`) || strings.Contains(body, `"job":`) || rec.Header().Get("Location") != "/api/jobs/"+id {
		t.Errorf("the 202 = %s (Location %q), want the jobId %s with its link and no job", body, rec.Header().Get("Location"), id)
	}
}
