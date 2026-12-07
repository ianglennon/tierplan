// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The on-demand scan routes (Phase 32, D-20, D-22, D-24, D-03a): POST /api/env/{envId}/vulns/scan, the job it starts, its
// stream and its cancel. The starter is a fake over a real jobs hub, so the routes, the hub and the stream are the real ones.

// fakeStarter is a VulnScanStarter that records its calls and starts a real job in a real hub.
type fakeStarter struct {
	hub *jobs.Hub
	// items is how many items the job holds. Zero means one.
	items int
	// run is the job's body. Nil finishes every item done with one critical finding.
	run func(ctx context.Context, r *jobs.Reporter)
	// err is what Start answers instead of a job.
	err error

	mu    sync.Mutex
	calls []vulnscan.StartRequest
}

func (s *fakeStarter) Start(_ context.Context, req vulnscan.StartRequest) (jobs.Job, error) {
	s.mu.Lock()
	s.calls = append(s.calls, req)
	err := s.err
	n := s.items
	s.mu.Unlock()
	if err != nil {
		return jobs.Job{}, err
	}
	if n == 0 {
		n = 1
	}
	specs := make([]jobs.ItemSpec, n)
	for i := range specs {
		specs[i] = jobs.ItemSpec{ID: string(rune('1' + i)), Label: "image-" + string(rune('a'+i)) + " (linux/amd64)", Kind: "image"}
	}
	run := s.run
	if run == nil {
		run = func(_ context.Context, r *jobs.Reporter) {
			for _, sp := range specs {
				r.Finish(sp.ID, jobs.ItemDone, "", "", map[string]string{"critical": "1", "high": "0", "medium": "0", "low": "0", "unknown": "0"})
			}
		}
	}
	return s.hub.Start(jobs.Spec{
		Kind: vulnscan.JobKind, EnvID: req.EnvID, Owner: req.Owner, Items: specs,
		Meta: map[string]string{"scope": scopeKind(req.Scope), "image": req.Scope.Image, "platform": req.Scope.Platform, "stack": req.Scope.Stack, "force": boolText(req.Force)},
	}, run)
}

func scopeKind(s vulnscan.ScanScope) string {
	switch {
	case s.Image != "":
		return "image"
	case s.Stack != "":
		return "stack"
	}
	return "environment"
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func (s *fakeStarter) requests() []vulnscan.StartRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]vulnscan.StartRequest(nil), s.calls...)
}

// scanJobsFix is the two-environment scan fixture with an operator of the first environment, the jobs hub and the starter.
type scanJobsFix struct {
	*scanImagesFix
	hub     *jobs.Hub
	starter *fakeStarter
}

func newScanJobsFix(t *testing.T) *scanJobsFix {
	t.Helper()
	f := &scanJobsFix{scanImagesFix: newScanImagesFix(t, &fakeImages{views: map[string][]vulnscan.ImageState{}})}
	f.addUser(t, "operator", false)
	f.addEnvRole(t, "operator", f.envA, "operator")
	cookie, csrf := f.signIn(t, "operator", false)
	f.cookies["operator"] = [2]string{cookie, csrf}

	f.hub = jobs.New(jobs.Options{Coalesce: time.Nanosecond})
	t.Cleanup(f.hub.Close)
	f.starter = &fakeStarter{hub: f.hub}
	f.vulnscan.OnDemand = f.starter
	f.vulnscan.Jobs = f.hub
	f.h = f.build(t)
	return f
}

// scanStarted is the answer of the start route.
type scanStarted struct {
	JobID string `json:"jobId"`
	Items int    `json:"items"`
}

// scanJob is a scan job as the routes answer it.
type scanJob struct {
	ID         string `json:"id"`
	Scope      string `json:"scope"`
	Image      string `json:"image"`
	Platform   string `json:"platform"`
	Stack      string `json:"stack"`
	Force      bool   `json:"force"`
	State      string `json:"state"`
	FinishedAt string `json:"finishedAt"`
	Done       int    `json:"done"`
	Total      int    `json:"total"`
	Items      []struct {
		ID     string            `json:"id"`
		Label  string            `json:"label"`
		State  string            `json:"state"`
		Code   string            `json:"code"`
		Result map[string]string `json:"result"`
	} `json:"items"`
}

func (f *scanJobsFix) start(t *testing.T, who, envID, body string) (int, scanStarted, string) {
	t.Helper()
	c := f.cookies[who]
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + envID + "/vulns/scan", cookie: c[0], csrf: c[1], body: body})
	var got scanStarted
	if rec.Code == http.StatusAccepted {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec.Code, got, rec.Body.String()
}

// refusalType is the problem type a refusal body carries, empty for an answer that is not one.
func refusalType(body string) string {
	var p struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal([]byte(body), &p)
	return p.Type
}

func (f *scanJobsFix) getJob(t *testing.T, who, envID, jobID string) (int, scanJob, string) {
	t.Helper()
	c := f.cookies[who]
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + envID + "/vulns/scan/jobs/" + jobID, cookie: c[0]})
	var got scanJob
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec.Code, got, rec.Body.String()
}

func TestVulnScanOnDemandStart(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)

	code, started, body := f.start(t, "operator", f.envA, `{"image":"sha256:`+fmtHex(1)+`"}`)
	if code != http.StatusAccepted || started.JobID == "" || started.Items != 1 {
		t.Fatalf("start = %d %s, want 202 with a job ID and one item", code, body)
	}
	calls := f.starter.requests()
	if len(calls) != 1 {
		t.Fatalf("starter called %d times, want once", len(calls))
	}
	req := calls[0]
	if req.EnvID != f.envA || req.Scope.Image != "sha256:"+fmtHex(1) || req.Force || req.Owner != "user:id-operator" ||
		req.Actor.ID != "id-operator" || req.Actor.Name != "operator" || req.UserAgent == "" || req.IP == "" {
		t.Errorf("request = %+v, want the operator as owner and actor, force false, with the address and agent", req)
	}

	// The job is followable at once, and reads done when the hub says it ended.
	job, err := f.hub.Wait(testsupport.Context(t), started.JobID)
	if err != nil || job.State != jobs.JobDone {
		t.Fatalf("job = %+v, %v, want done", job, err)
	}
	code, got, body := f.getJob(t, "viewer", f.envA, started.JobID)
	if code != http.StatusOK || got.ID != started.JobID || got.State != "done" || got.Scope != "image" || got.FinishedAt == "" || got.Done != 1 || got.Total != 1 {
		t.Fatalf("get = %d %s, want the finished image scan", code, body)
	}
	if len(got.Items) != 1 || got.Items[0].State != "done" || got.Items[0].Result["critical"] != "1" {
		t.Errorf("items = %+v, want one done item with its counts", got.Items)
	}

	// A viewer holds no vulns.scan.
	if code, _, body := f.start(t, "viewer", f.envA, `{"all":true}`); code != http.StatusForbidden {
		t.Errorf("viewer start = %d %s, want 403", code, body)
	}
	if n := len(f.starter.requests()); n != 1 {
		t.Errorf("starter called %d times after the refusal, want still once", n)
	}
}
