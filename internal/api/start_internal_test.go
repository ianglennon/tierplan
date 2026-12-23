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

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// What only the inside of the start helper can reach (plan 49-08): the shapes it refuses at registration and the ways a
// handler can end that no real route takes on demand. The behaviour of a waiting start is in start_wait_test.go.

type probeStartInput struct{ JobStartParams }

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
