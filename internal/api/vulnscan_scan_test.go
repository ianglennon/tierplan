// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/janitor"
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

func (s *fakeStarter) Start(ctx context.Context, req vulnscan.StartRequest) (jobs.Job, error) {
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
	return s.hub.StartFor(ctx, jobs.Spec{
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
	f.jobHub = f.hub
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

// afterLimit moves the fixture clock past the start limit, so the next start by the same person is not refused for coming too soon.
func (f *scanJobsFix) afterLimit() { f.clk.t = f.clk.t.Add(11 * time.Second) }

func TestVulnScanOnDemandScopes(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)

	// A body that names no scope, two, or a platform with no image is refused before anything is started, and does not use
	// the person's slot: the start right after it is not too soon.
	for name, body := range map[string]string{
		"nothing":           `{}`,
		"all false":         `{"all":false}`,
		"image and stack":   `{"image":"x","stack":"y"}`,
		"stack and all":     `{"stack":"shop","all":true}`,
		"platform no image": `{"all":true,"platform":"linux/arm64"}`,
		"force alone":       `{"force":true}`,
	} {
		code, _, got := f.start(t, "operator", f.envA, body)
		if code != http.StatusUnprocessableEntity || refusalType(got) != "invalid_scan_scope" {
			t.Errorf("%s: start = %d %s, want 422 invalid_scan_scope", name, code, got)
		}
	}
	if n := len(f.starter.requests()); n != 0 {
		t.Fatalf("starter called %d times for refused bodies, want none", n)
	}

	for _, tc := range []struct {
		name, body string
		scope      vulnscan.ScanScope
		force      bool
	}{
		{"whole environment", `{"all":true}`, vulnscan.ScanScope{All: true}, false},
		{"stack", `{"stack":"shop"}`, vulnscan.ScanScope{Stack: "shop"}, false},
		{"image with a platform", `{"image":"nginx:1.27","platform":"linux/arm64"}`, vulnscan.ScanScope{Image: "nginx:1.27", Platform: "linux/arm64"}, false},
		{"force", `{"all":true,"force":true}`, vulnscan.ScanScope{All: true}, true},
	} {
		code, started, got := f.start(t, "operator", f.envA, tc.body)
		if code != http.StatusAccepted || started.JobID == "" {
			t.Fatalf("%s: start = %d %s, want 202", tc.name, code, got)
		}
		calls := f.starter.requests()
		last := calls[len(calls)-1]
		if last.Scope != tc.scope || last.Force != tc.force {
			t.Errorf("%s: request = %+v, want scope %+v force %v", tc.name, last, tc.scope, tc.force)
		}
		f.afterLimit()
	}

	// A body with a field the route does not know is refused by the schema.
	if code, _, got := f.start(t, "operator", f.envA, `{"all":true,"images":["x"]}`); code != http.StatusUnprocessableEntity {
		t.Errorf("unknown field: start = %d %s, want 422", code, got)
	}
}

func TestVulnScanOnDemandRefusals(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)
	for _, tc := range []struct {
		name string
		err  error
		code int
		typ  string
	}{
		{"scanning off", vulnscan.ErrScanningOff, http.StatusConflict, "scanning_off"},
		{"nothing in scope", vulnscan.ErrNothingToScan, http.StatusUnprocessableEntity, "nothing_to_scan"},
		{"a scope the service refuses", vulnscan.ErrBadScope, http.StatusUnprocessableEntity, "invalid_scan_scope"},
		{"too many running", jobs.ErrTooMany, http.StatusTooManyRequests, "too_many_scans"},
	} {
		f.starter.mu.Lock()
		f.starter.err = tc.err
		f.starter.mu.Unlock()
		code, _, got := f.start(t, "operator", f.envA, `{"all":true}`)
		if code != tc.code || refusalType(got) != tc.typ {
			t.Errorf("%s: start = %d %s, want %d %s", tc.name, code, got, tc.code, tc.typ)
		}
		f.afterLimit()
	}
	// The empty edge: an environment that holds no image starts no job.
	if n := len(f.hub.List(func(jobs.Job) bool { return true })); n != 0 {
		t.Errorf("hub holds %d jobs after the refusals, want none", n)
	}
}

// AP-06: a start that the service refuses began no scan, so it gives the slot back and the next valid start within the
// 10 seconds is not 429. The clock does not move between the starts.
func TestVulnScanOnDemandRefusalKeepsTheSlot(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)
	for _, err := range []error{vulnscan.ErrScanningOff, vulnscan.ErrNothingToScan, vulnscan.ErrBadScope, jobs.ErrTooMany, jobs.ErrTooManyForToken, jobs.ErrNotRecorded,
		errors.New("audit write failed")} {
		f.starter.mu.Lock()
		f.starter.err = err
		f.starter.mu.Unlock()
		if code, _, got := f.start(t, "operator", f.envA, `{"all":true}`); code == http.StatusAccepted || (code == http.StatusTooManyRequests && refusalType(got) == "too_many_requests") {
			t.Fatalf("start refused with %v = %d %s, want its own refusal", err, code, got)
		}
	}
	f.starter.mu.Lock()
	f.starter.err = nil
	f.starter.mu.Unlock()
	if code, _, got := f.start(t, "operator", f.envA, `{"all":true}`); code != http.StatusAccepted {
		t.Fatalf("the valid start after the refusals = %d %s, want 202: a refused start used up the slot", code, got)
	}
	// A start that went through still uses it.
	if code, _, got := f.start(t, "operator", f.envA, `{"all":true}`); code != http.StatusTooManyRequests || refusalType(got) != "too_many_requests" {
		t.Errorf("the start right after a good one = %d %s, want 429 too_many_requests", code, got)
	}
}

func TestVulnScanOnDemandRateLimit(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)
	f.addUser(t, "operator2", false)
	f.addEnvRole(t, "operator2", f.envA, "operator")
	f.addEnvRole(t, "operator", f.envB, "operator")
	c2, csrf2 := f.signIn(t, "operator2", false)
	f.cookies["operator2"] = [2]string{c2, csrf2}

	if code, _, got := f.start(t, "operator", f.envA, `{"all":true}`); code != http.StatusAccepted {
		t.Fatalf("first start = %d %s, want 202", code, got)
	}
	first := f.clk.t

	// 9.999 s later the same person is too soon, and the starter is not called.
	f.clk.t = first.Add(10*time.Second - time.Millisecond)
	code, _, got := f.start(t, "operator", f.envA, `{"all":true}`)
	if code != http.StatusTooManyRequests || refusalType(got) != "too_many_requests" || !strings.Contains(got, "10 seconds") {
		t.Fatalf("second start = %d %s, want 429 too_many_requests that says to wait 10 seconds", code, got)
	}
	if n := len(f.starter.requests()); n != 1 {
		t.Fatalf("starter called %d times, want once", n)
	}
	// Another person, and the same person on another environment, are not limited.
	if code, _, got := f.start(t, "operator2", f.envA, `{"all":true}`); code != http.StatusAccepted {
		t.Errorf("another person: start = %d %s, want 202", code, got)
	}
	if code, _, got := f.start(t, "operator", f.envB, `{"all":true}`); code != http.StatusAccepted {
		t.Errorf("another environment: start = %d %s, want 202", code, got)
	}

	// At exactly 10 s it goes through.
	f.clk.t = first.Add(10 * time.Second)
	if code, _, got := f.start(t, "operator", f.envA, `{"all":true}`); code != http.StatusAccepted {
		t.Errorf("start at 10 s = %d %s, want 202", code, got)
	}
}

// scanFrame is the job as the stream's snapshot and done frames carry it, and an item as an item frame carries it.
type scanItemFrame struct {
	ID     string            `json:"id"`
	Label  string            `json:"label"`
	State  string            `json:"state"`
	Code   string            `json:"code"`
	Result map[string]string `json:"result"`
}

func (f *scanJobsFix) streamPath(envID, jobID string) string {
	return "/api/env/" + envID + "/vulns/scan/jobs/" + jobID + "/stream"
}

func TestVulnScanJobStream(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)
	// The run holds until the stream is open, then updates the items in turn.
	open := make(chan struct{})
	f.starter.items = 3
	f.starter.run = func(ctx context.Context, r *jobs.Reporter) {
		select {
		case <-open:
		case <-ctx.Done():
			return
		}
		r.Update("1", func(it *jobs.Item) { it.State = jobs.ItemRunning; it.Detail = "scanning" })
		for _, id := range []string{"1", "2", "3"} {
			r.Finish(id, jobs.ItemDone, "", "", map[string]string{"critical": id})
		}
	}
	_, started, body := f.start(t, "operator", f.envA, `{"all":true}`)
	if started.JobID == "" {
		t.Fatalf("start = %s", body)
	}
	cookie := f.cookies["viewer"][0]

	c := openSSE(t, f.authFixture, f.streamPath(f.envA, started.JobID), cookie, "")
	if c.status0() != http.StatusOK || c.header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream status = %d headers = %v", c.status0(), c.header)
	}
	first := nextFrame(t, c)
	var snap scanJob
	if first.event != "snapshot" || first.id != "" || json.Unmarshal([]byte(first.data), &snap) != nil || snap.ID != started.JobID || snap.State != "running" {
		t.Fatalf("first frame = %+v, want the snapshot of job %s without an event id", first, started.JobID)
	}
	// The ordering edge: the items are in the order the job created them.
	if len(snap.Items) != 3 || snap.Items[0].ID != "1" || snap.Items[1].ID != "2" || snap.Items[2].ID != "3" ||
		snap.Items[0].Label != "image-a (linux/amd64)" || snap.Items[2].Label != "image-c (linux/amd64)" {
		t.Fatalf("snapshot items = %+v, want 1, 2, 3 in creation order", snap.Items)
	}
	close(open)

	var firstItemID string
	var seen []string
	var done scanJob
	for {
		fr := nextFrame(t, c)
		if fr.event == "item" {
			var it scanItemFrame
			if err := json.Unmarshal([]byte(fr.data), &it); err != nil {
				t.Fatalf("item frame %q: %v", fr.data, err)
			}
			if firstItemID == "" {
				firstItemID = fr.id
			}
			seen = append(seen, it.ID+":"+it.State)
			continue
		}
		if fr.event != "done" {
			t.Fatalf("unexpected frame %+v", fr)
		}
		if err := json.Unmarshal([]byte(fr.data), &done); err != nil {
			t.Fatalf("done frame %q: %v", fr.data, err)
		}
		break
	}
	if len(seen) == 0 || seen[0] != "1:running" {
		t.Errorf("item frames = %v, want the first item running first", seen)
	}
	if done.State != "done" || done.Done != 3 || done.Total != 3 || done.FinishedAt == "" || len(done.Items) != 3 || done.Items[0].ID != "1" || done.Items[2].ID != "3" {
		t.Fatalf("done job = %+v, want three finished items in creation order", done)
	}
	c.awaitEnd(t, "the done frame")

	// A reconnect after the first item frame is sent a new snapshot and what it missed after that id, and ends with done.
	r := openSSE(t, f.authFixture, f.streamPath(f.envA, started.JobID), cookie, firstItemID)
	if fr := nextFrame(t, r); fr.event != "snapshot" || fr.id != "" {
		t.Fatalf("resumed first frame = %+v, want the snapshot", fr)
	}
	firstN, err := strconv.ParseUint(firstItemID, 10, 64)
	if err != nil {
		t.Fatalf("first item frame id %q: %v", firstItemID, err)
	}
	var replay int
	for {
		fr := nextFrame(t, r)
		if fr.event == "done" {
			break
		}
		if n, err := strconv.ParseUint(fr.id, 10, 64); fr.event != "item" || err != nil || n <= firstN {
			t.Fatalf("resumed frame = %+v, want only item frames after id %s", fr, firstItemID)
		}
		replay++
	}
	if replay != len(seen)-1 {
		t.Errorf("resumed with %d item frames, want the %d after the first", replay, len(seen)-1)
	}
	r.awaitEnd(t, "the done frame of the resumed stream")
}

func TestVulnScanJobCancel(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)
	f.starter.run = func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() }
	_, started, body := f.start(t, "operator", f.envA, `{"all":true}`)
	if started.JobID == "" {
		t.Fatalf("start = %s", body)
	}
	cancelPath := "/api/env/" + f.envA + "/vulns/scan/jobs/" + started.JobID + "/cancel"
	call := func(who string) *httptest.ResponseRecorder {
		c := f.cookies[who]
		return f.call(t, authReq{method: http.MethodPost, path: cancelPath, cookie: c[0], csrf: c[1]})
	}

	if rec := call("viewer"); rec.Code != http.StatusForbidden {
		t.Errorf("viewer cancel = %d %s, want 403", rec.Code, rec.Body)
	}
	if job, ok := f.hub.Get(started.JobID); !ok || job.Finished() {
		t.Fatalf("the viewer's refused cancel ended the job: %+v", job)
	}
	rec := call("operator")
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), started.JobID) {
		t.Fatalf("cancel = %d %s, want 202 naming the job", rec.Code, rec.Body)
	}
	job, err := f.hub.Wait(testsupport.Context(t), started.JobID)
	if err != nil || job.State != jobs.JobCancelled {
		t.Fatalf("job = %+v, %v, want cancelled", job, err)
	}
	code, got, body := f.getJob(t, "viewer", f.envA, started.JobID)
	if code != http.StatusOK || got.State != "cancelled" {
		t.Errorf("get = %d %s, want the cancelled job", code, body)
	}
	// An ended job cannot be cancelled again.
	if rec := call("operator"); rec.Code != http.StatusConflict || refusalType(rec.Body.String()) != "job_finished" {
		t.Errorf("second cancel = %d %s, want 409 job_finished", rec.Code, rec.Body)
	}
}

// T-32-40: a job is reached only through its own environment, as a scan. The same 404 answers a job of another environment, a job
// of another kind and a job that is not there.
func TestVulnScanJobOtherEnv(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)
	hold := func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() }
	f.starter.run = hold
	other, err := f.starter.Start(context.Background(), vulnscan.StartRequest{EnvID: f.envB, Scope: vulnscan.ScanScope{All: true}, Owner: "user:x"})
	if err != nil {
		t.Fatal(err)
	}
	janitorJob, err := f.hub.Start(jobs.Spec{Kind: janitor.JobKind, EnvID: f.envA, Owner: "user:x"}, hold)
	if err != nil {
		t.Fatal(err)
	}
	mine, err := f.starter.Start(context.Background(), vulnscan.StartRequest{EnvID: f.envA, Scope: vulnscan.ScanScope{All: true}, Owner: "user:x"})
	if err != nil {
		t.Fatal(err)
	}

	for name, id := range map[string]string{"another environment's scan": other.ID, "a janitor job": janitorJob.ID, "no such job": "no-such-job"} {
		c := f.cookies["operator"]
		base := "/api/env/" + f.envA + "/vulns/scan/jobs/" + id
		for _, rq := range []authReq{
			{method: http.MethodGet, path: base, cookie: c[0]},
			{method: http.MethodGet, path: base + "/stream", cookie: c[0]},
			{method: http.MethodPost, path: base + "/cancel", cookie: c[0], csrf: c[1]},
		} {
			rec := f.call(t, rq)
			if rec.Code != http.StatusNotFound || refusalType(rec.Body.String()) != "vuln_scan_job_not_found" {
				t.Errorf("%s: %s %s = %d %s, want 404 vuln_scan_job_not_found", name, rq.method, rq.path, rec.Code, rec.Body)
			}
		}
	}
	for _, id := range []string{other.ID, janitorJob.ID} {
		if job, ok := f.hub.Get(id); !ok || job.Finished() {
			t.Errorf("job %s was ended through another environment's routes: %+v", id, job)
		}
	}

	// A person with no role on the environment reads nothing: the policy layer's own 404.
	sc := f.cookies["stranger"]
	for _, rq := range []authReq{
		{method: http.MethodGet, path: "/api/env/" + f.envA + "/vulns/scan/jobs/" + mine.ID, cookie: sc[0]},
		{method: http.MethodGet, path: f.streamPath(f.envA, mine.ID), cookie: sc[0]},
		{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/scan/jobs/" + mine.ID + "/cancel", cookie: sc[0], csrf: sc[1]},
	} {
		if rec := f.call(t, rq); rec.Code != http.StatusNotFound || refusalType(rec.Body.String()) == "vuln_scan_job_not_found" {
			t.Errorf("stranger %s %s = %d %s, want the policy layer's 404", rq.method, rq.path, rec.Code, rec.Body)
		}
	}
}
