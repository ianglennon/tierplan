// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const selfUpdateStartPath = "/api/settings/self-update/start"

// fakeUpdateStarter is what the route starts an update with in place of the driver: it keeps what it was asked and answers
// what the test says.
type fakeUpdateStarter struct {
	mu      sync.Mutex
	asked   []driver.Request
	started driver.Started
	err     error
}

func (s *fakeUpdateStarter) Start(_ context.Context, req driver.Request) (driver.Started, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, req)
	if s.err != nil {
		return driver.Started{}, s.err
	}
	return s.started, nil
}

func (s *fakeUpdateStarter) Pending() (selfupdatewire.Plan, bool) {
	return selfupdatewire.Plan{}, false
}

func (s *fakeUpdateStarter) requests() []driver.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]driver.Request(nil), s.asked...)
}

// updateStartFix is the routes with a fake starter and an admin who is signed in.
type updateStartFix struct {
	*authFixture
	starter      *fakeUpdateStarter
	cookie, csrf string
}

func newUpdateStartFix(t *testing.T) *updateStartFix {
	t.Helper()
	f := &updateStartFix{
		authFixture: newAuthFixture(t, config.Config{}),
		starter:     &fakeUpdateStarter{started: driver.Started{UpdateID: "up-1", JobID: "job-1", GiveUpAfter: 13 * time.Minute}},
	}
	f.updateStarter = f.starter
	f.h = f.build(t)
	f.cookie, f.csrf = f.signIn(t, "admin", false)
	return f
}

// start sends body to the start route as the admin.
func (f *updateStartFix) start(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodPost, path: selfUpdateStartPath, body: body, cookie: f.cookie, csrf: f.csrf})
}

func selfUpdateStartBody(password, confirmation string) string {
	b, _ := json.Marshal(map[string]string{"currentPassword": password, "confirmation": confirmation})
	return string(b)
}

// The body is the password and the confirmation value and nothing else: a caller cannot name what runs (D-03).
func TestStartRouteBody(t *testing.T) {
	t.Parallel()
	f := newUpdateStartFix(t)
	right := selfUpdateStartBody(goodPassword, "update-abc")
	with := func(member string) string { return strings.TrimSuffix(right, "}") + "," + member + "}" }

	cases := []struct{ name, body, location string }{
		{"a version", with(`"version":"v9.9.9"`), ""},
		{"a tag", with(`"tag":"latest"`), ""},
		{"a digest", with(`"digest":"sha256:0000"`), ""},
		{"an image", with(`"image":"registry.example/other:1"`), ""},
		{"a registry", with(`"registry":"registry.example"`), ""},
		{"force", with(`"force":true`), ""},
		{"no password", `{"confirmation":"update-abc"}`, ""},
		{"no confirmation", `{"currentPassword":"` + goodPassword + `"}`, ""},
		{"an empty password", selfUpdateStartBody("", "update-abc"), "body.currentPassword"},
		{"a password that is too long", selfUpdateStartBody(strings.Repeat("p", 1025), "update-abc"), "body.currentPassword"},
		{"a confirmation that is too long", selfUpdateStartBody(goodPassword, strings.Repeat("c", 129)), "body.confirmation"},
	}
	for _, c := range cases {
		rec := f.start(t, c.body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s, want 422", c.name, rec.Code, rec.Body)
			continue
		}
		if c.location != "" {
			p := decodeProblem(t, rec)
			if len(p.Errors) != 1 || p.Errors[0].Location != c.location {
				t.Errorf("%s: %s, want the one error at %s", c.name, rec.Body, c.location)
			}
		}
		if strings.Contains(rec.Body.String(), goodPassword) || strings.Contains(rec.Body.String(), strings.Repeat("p", 1025)) {
			t.Errorf("%s: the refusal holds the password: %s", c.name, rec.Body)
		}
	}
	if got := f.starter.requests(); len(got) != 0 {
		t.Fatalf("the starter was asked %d times by a body that is refused", len(got))
	}
}

// A second update of the whole fleet is not started on top of one that runs, and the page is told why (D-45).
func TestStartUpdateWhileARollout(t *testing.T) {
	t.Parallel()
	f := newUpdateStartFix(t)
	f.starter.err = &driver.Refusal{Code: driver.CodeRolloutRunning}

	rec := f.start(t, selfUpdateStartBody(goodPassword, "update-abc"))

	var got struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	if rec.Code != http.StatusConflict || got.Type != "rollout_running" ||
		got.Detail != "An update of the proxies and agents is still running." {
		t.Errorf("%d %s, want 409 rollout_running with its sentence", rec.Code, rec.Body)
	}
	rows := f.ingressAudit(t, audit.ActionUpdateStarted)
	if len(rows) != 1 || rows[0].Result != string(audit.ResultFailure) || rows[0].Reason != "rollout_running" {
		t.Errorf("rows = %+v, want one failure with the code as its reason", rows)
	}
}

// Every refusal of the start has a status and a type of its own, and leaves a row in the audit log (D-02, D-04).
func TestStartRouteRefusals(t *testing.T) {
	t.Parallel()
	f := newUpdateStartFix(t)
	checks := []selfupdate.Check{
		{ID: selfupdate.SocketCheck, State: selfupdate.Passed},
		{ID: selfupdate.SpaceCheck, State: selfupdate.Failed, Reason: selfupdate.CheckNotEnoughSpace, Free: 1, Needed: 3, Dir: "/data"},
		{ID: selfupdate.IdleCheck, State: selfupdate.Failed, Reason: selfupdate.CheckBusy,
			Busy: []selfupdate.Busy{{Kind: selfupdate.BusyJob, Count: 2}}},
		{ID: selfupdate.VerifiedCheck, State: selfupdate.Passed},
		{ID: selfupdate.PulledCheck, State: selfupdate.Failed, Reason: selfupdate.CheckNotPulled, Command: "docker pull x"},
	}
	const wantChecks = `[
		{"id":"socket","state":"passed","reason":"","free":0,"needed":0,"dir":"","path":"","node":"","service":"","command":"","busy":[]},
		{"id":"space","state":"failed","reason":"not_enough_space","free":1,"needed":3,"dir":"/data","path":"","node":"","service":"","command":"","busy":[]},
		{"id":"idle","state":"failed","reason":"busy","free":0,"needed":0,"dir":"","path":"","node":"","service":"","command":"","busy":[{"kind":"job","count":2}]},
		{"id":"verified","state":"passed","reason":"","free":0,"needed":0,"dir":"","path":"","node":"","service":"","command":"","busy":[]},
		{"id":"pulled","state":"failed","reason":"not_pulled","free":0,"needed":0,"dir":"","path":"","node":"","service":"","command":"docker pull x","busy":[]}
	]`

	refusals := []driver.Code{
		driver.CodeShapeUnsupported, driver.CodeInstallUnreadable, driver.CodeOfferChanged, driver.CodeImageSettingsUnreadable, driver.CodeDataVolumeUnsupported,
		driver.CodeReleaseNotVerified, driver.CodeBusy, driver.CodeNotReady, driver.CodeUpdateInProgress, driver.CodeRolloutRunning,
	}
	for i, code := range refusals {
		refusal := &driver.Refusal{Code: code}
		if code == driver.CodeNotReady {
			refusal.Checks = checks
		}
		f.starter.err = refusal

		rec := f.start(t, selfUpdateStartBody(goodPassword, "update-abc"))

		var got struct {
			Type   string `json:"type"`
			Status int    `json:"status"`
			Detail string `json:"detail"`
			Checks []any  `json:"checks"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %v: %s", code, err, rec.Body)
		}
		if rec.Code != http.StatusConflict || got.Type != string(code) || got.Status != http.StatusConflict || got.Detail == "" {
			t.Errorf("%s: %d %s, want 409 with the code as its type and a detail", code, rec.Code, rec.Body)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Errorf("%s: Content-Type %q", code, ct)
		}
		if code == driver.CodeNotReady {
			var want []any
			if err := json.Unmarshal([]byte(wantChecks), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Checks, want) {
				t.Errorf("not_ready: checks = %v, want %v", got.Checks, want)
			}
		} else if got.Checks != nil {
			t.Errorf("%s: it carries checks: %s", code, rec.Body)
		}

		rows := f.ingressAudit(t, audit.ActionUpdateStarted)
		if len(rows) != i+1 {
			t.Fatalf("%s: %d rows of update.started, want %d", code, len(rows), i+1)
		}
		if r := rows[i]; r.Result != string(audit.ResultFailure) || r.Reason != string(code) || r.TargetType != audit.TargetTypeTierPlan ||
			r.ActorID != "id-admin" {
			t.Errorf("%s: row = %+v, want a failure of the admin with the code as its reason, about tierplan", code, r)
		}
	}

	t.Run("what the starter was given", func(t *testing.T) {
		got := f.starter.requests()[0]
		want := driver.Request{
			Actor: selfupdatewire.Actor{ID: "id-admin", Name: "admin"}, Confirmation: "update-abc", IP: authIP, UserAgent: authUA, Own: 1,
		}
		if got != want {
			t.Errorf("Start was given %+v, want %+v", got, want)
		}
	})

	t.Run("any other error", func(t *testing.T) {
		rows := len(f.ingressAudit(t, audit.ActionUpdateStarted))
		f.starter.err = errors.New("canary-52-cause of the failure")
		rec := f.start(t, selfUpdateStartBody(goodPassword, "update-abc"))
		var got struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusInternalServerError || got.Type != "" || strings.Contains(rec.Body.String(), "canary-52-cause") {
			t.Errorf("%d %s, want 500 without a type and without the cause", rec.Code, rec.Body)
		}
		if !strings.Contains(f.logs.String(), "canary-52-cause") {
			t.Error("the log does not hold the cause")
		}
		// C-IN-02: a start that failed is in the audit log as a refused one is.
		got52 := f.ingressAudit(t, audit.ActionUpdateStarted)
		if len(got52) != rows+1 {
			t.Fatalf("%d rows of update.started after a failure, want %d", len(got52), rows+1)
		}
		if r := got52[rows]; r.Result != string(audit.ResultFailure) || r.Reason != "internal_error" || r.TargetType != audit.TargetTypeTierPlan ||
			r.ActorID != "id-admin" || strings.Contains(fmt.Sprintf("%+v", r), "canary-52-cause") {
			t.Errorf("row = %+v, want a failure of the admin, internal_error, without the cause", r)
		}
	})

	// The driver wrote update.started and then failed: that row and the one of the end are what is told.
	t.Run("an error after the update was recorded", func(t *testing.T) {
		rows := len(f.ingressAudit(t, audit.ActionUpdateStarted))
		f.starter.err = fmt.Errorf("canary-52-cause: %w", driver.ErrRecorded)
		if rec := f.start(t, selfUpdateStartBody(goodPassword, "update-abc")); rec.Code != http.StatusInternalServerError {
			t.Errorf("%d %s, want 500", rec.Code, rec.Body)
		}
		if n := len(f.ingressAudit(t, audit.ActionUpdateStarted)); n != rows {
			t.Errorf("%d rows of update.started, want %d", n, rows)
		}
	})

	t.Run("a server that has nothing to start one with", func(t *testing.T) {
		f.updateStarter = nil
		f.h = f.build(t)
		refusedCheck(t, f.start(t, selfUpdateStartBody(goodPassword, "update-abc")), "self_update_unavailable")
	})
}

// pendingUpdate is a starter whose process has begun an update that no file says yet.
type pendingUpdate struct{ fakeUpdateStarter }

func (*pendingUpdate) Pending() (selfupdatewire.Plan, bool) {
	return selfupdatewire.Plan{UpdateID: "up-2"}, true
}
