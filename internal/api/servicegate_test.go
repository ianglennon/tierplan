// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Gap 1 of phase 35 (GATE-01, D-09, D-10): a service create or edit from the Services page that switches the image to a new
// digest, in an environment the gate checks, runs as a job that holds the operation lock, scans the pinned image and then
// writes. Docker is a fake daemon behind the real monitor, aggregator and cluster reader; the gate is the scripted
// stackopstest.FakeScanGate.

// gatedServiceEnv is a local swarm manager environment whose routes are built with the scan gate (nil means no gate).
func gatedServiceEnv(t *testing.T, gate *stackopstest.FakeScanGate, services ...dockertest.FakeService) (*envFix, envBody) {
	t.Helper()
	return gatedServiceEnvTuned(t, gate, nil, services...)
}

// gatedServiceEnvTuned is gatedServiceEnv for a test that sets a field of the fixture before the routes are built.
func gatedServiceEnvTuned(t *testing.T, gate *stackopstest.FakeScanGate, tune func(*envFix), services ...dockertest.FakeService) (*envFix, envBody) {
	t.Helper()
	return gatedServiceEnvOf(t, gate, tune, swarmManagerEngine(services...))
}

// gatedServiceEnvOf is gatedServiceEnvTuned for a manager the caller configured: its images, and the failures it raises.
func gatedServiceEnvOf(t *testing.T, gate *stackopstest.FakeScanGate, tune func(*envFix), cfg dockertest.FakeConfig) (*envFix, envBody) {
	t.Helper()
	f := newEnvFix(t, cfg)
	f.clusters = envs.NewClusters(f.svc, f.snaps, envs.ClusterOptions{Now: f.clk.now})
	f.svc.WithClusters(f.clusters)
	if gate != nil {
		f.scanGate = gate
	}
	if tune != nil {
		tune(f)
	}
	f.h = f.build(t)
	e := f.add(t)
	awaitOnline(t, f.mon, e.ID)
	return f, e
}

// serviceJobAnswer is the part of GET .../service-jobs/{jobId} these tests read.
type serviceJobAnswer struct {
	ID        string `json:"id"`
	Mode      string `json:"mode"`
	Service   string `json:"service"`
	ServiceID string `json:"serviceId"`
	State     string `json:"state"`
	Items     []struct {
		ID      string            `json:"id"`
		State   string            `json:"state"`
		Code    string            `json:"code"`
		Message string            `json:"message"`
		Result  map[string]string `json:"result"`
	} `json:"items"`
	Result *struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Image  string `json:"image"`
		Digest string `json:"digest"`
	} `json:"result"`
}

// item is the item of the job with that ID, nil when it has none.
func (a serviceJobAnswer) item(id string) *struct {
	ID      string            `json:"id"`
	State   string            `json:"state"`
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Result  map[string]string `json:"result"`
} {
	for i := range a.Items {
		if a.Items[i].ID == id {
			return &a.Items[i]
		}
	}
	return nil
}

// serviceJob is the answer of the job's GET route for the caller.
func (c *roleCaller) serviceJob(jobID string) *httptest.ResponseRecorder {
	return c.do(http.MethodGet, "service-jobs/"+jobID, "")
}

// The tracer: an Operator edits a service to a tag that resolves to a new digest, in an environment the gate checks. The
// route answers 202 with a job at once, the job judges the exact pinned reference under the environment's lock before any
// write, and then updates the service with that same reference.
func TestServiceGateEditRunsAsAJob(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	op := f.caller(t, e, "operator-1", "operator")
	seen := watchGate(gate, f, e.ID, engineWrites(f))
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
		containerSpecOf(spec)["Image"] = "localhost:5000/app/api:2"
	})

	rec := op.apply("svc-api", body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body)
	}
	var got struct {
		JobID string `json:"jobId"`
		Steps []any  `json:"steps"`
		Clean struct {
			Removed    []any `json:"removed"`
			NotRemoved []any `json:"notRemoved"`
		} `json:"cleanup"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.JobID == "" || got.Steps == nil || got.Clean.Removed == nil || got.Clean.NotRemoved == nil {
		t.Fatalf("answer = %s, want a jobId and empty, non-null lists", rec.Body)
	}
	noSecrets(t, "the apply answer", rec.Body.Bytes())
	job, err := f.jobHub.Wait(testsupport.Context(t), got.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != jobs.JobDone {
		t.Fatalf("job = %+v, want it done", job)
	}

	wantJudgedFirst(t, gate, 0, seen, false)
	digest := dockertest.FakeDigestOf("localhost:5000/app/api:2")
	pinned := "localhost:5000/app/api:2@" + digest
	reqs := gate.Requests()
	if len(reqs) != 1 || reqs[0].EnvID != e.ID || reqs[0].SubjectKind != "service" || reqs[0].Subject != "api" ||
		len(reqs[0].Images) != 1 || reqs[0].Images[0].Ref != pinned {
		t.Fatalf("gate requests = %+v, want one for service api with the pinned reference %s", reqs, pinned)
	}
	ups := f.fake.ServiceUpdates()
	if len(ups) != 1 || ups[0].Spec.TaskTemplate.ContainerSpec.Image != pinned {
		t.Fatalf("updates = %+v, want one that carries the judged reference %s", ups, pinned)
	}
	if _, held := f.stackLocks.Held(e.ID); held {
		t.Error("the environment's lock is still held after the job")
	}

	rec = op.serviceJob(got.JobID)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET job: %d %s", rec.Code, rec.Body)
	}
	noSecrets(t, "the job", rec.Body.Bytes())
	var ans serviceJobAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	if ans.Mode != "edit" || ans.Service != "api" || ans.ServiceID != "svc-api" || ans.State != jobs.JobDone {
		t.Errorf("job = %+v, want an edit of api (svc-api), done", ans)
	}
	if it := ans.item("image"); it == nil || it.State != jobs.ItemDone || it.Result["ref"] != pinned {
		t.Errorf("image item = %+v, want done with the pinned ref", it)
	}
	if it := ans.item("scan"); it == nil || it.State != jobs.ItemDone || it.Result["outcome"] != "passed" {
		t.Errorf("scan item = %+v, want done, passed", it)
	}
	if it := ans.item("service"); it == nil || it.State != jobs.ItemDone {
		t.Errorf("service item = %+v, want done", it)
	}
	if ans.Result == nil || ans.Result.Image != pinned || ans.Result.Digest != digest {
		t.Errorf("result = %+v, want the pinned image and digest", ans.Result)
	}

	rows := f.serviceAudits(t)
	if len(rows) != 1 || rows[0].Action != audit.ActionServiceUpdated || rows[0].Details["code"] != "done" || rows[0].TargetID != "svc-api" {
		t.Fatalf("audit rows = %+v, want one service.updated, done", rows)
	}
	var ip string
	if err := f.st.Read.QueryRow(`SELECT ip FROM audit_log WHERE action = ?`, string(audit.ActionServiceUpdated)).Scan(&ip); err != nil || ip != authIP {
		t.Errorf("the audit row's ip = %q (%v), want the caller's %s", ip, err, authIP)
	}

	// A job of another environment is not found through this one.
	other, err := f.jobHub.Start(jobs.Spec{Kind: "service_write", EnvID: "env-elsewhere", Owner: "user:operator-1"}, func(_ context.Context, r *jobs.Reporter) {})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.jobHub.Wait(testsupport.Context(t), other.ID); err != nil {
		t.Fatal(err)
	}
	if rec := op.serviceJob(other.ID); rec.Code != http.StatusNotFound || problemType(t, rec) != "service_job_not_found" {
		t.Errorf("GET a job of another environment: %d %s, want 404 service_job_not_found", rec.Code, rec.Body)
	}
}

// syncApplyAnswer is the part of a synchronous apply's answer these tests read.
type syncApplyAnswer struct {
	JobID  string `json:"jobId"`
	Image  string `json:"image"`
	Digest string `json:"digest"`
	Steps  []struct {
		Step, State string
	} `json:"steps"`
}

// wantSyncApply fails unless the apply answered 202 with no job, the gate was never asked and one update reached the engine.
func wantSyncApply(t *testing.T, f *envFix, gate *stackopstest.FakeScanGate, rec *httptest.ResponseRecorder) syncApplyAnswer {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body)
	}
	var got syncApplyAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.JobID != "" || len(got.Steps) == 0 {
		t.Errorf("answer = %s, want the synchronous answer with its steps and no jobId", rec.Body)
	}
	if gate != nil && gate.Judged() != 0 {
		t.Errorf("the gate judged %d times, want none for a write that is not checked", gate.Judged())
	}
	if n := len(f.fake.ServiceUpdates()); n != 1 {
		t.Errorf("service updates = %d, want the one the synchronous write made", n)
	}
	return got
}

// An edit that changes no image keeps today's synchronous answer, with no job and no Judge (D-20, GATE-05).
func TestServiceGateEditThatKeepsTheImageAnswersSynchronously(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
		cs := containerSpecOf(spec)
		cs["Env"] = []any{"DB=<hidden>", "LEVEL=debug"}
	})

	wantSyncApply(t, f, gate, op.apply("svc-api", body))
}

// A re-typed tag that resolves to the digest the service runs is a redeploy of the same content: no job and no Judge (D-20).
func TestServiceGateEditThatRetypesTheRunningDigestAnswersSynchronously(t *testing.T) {
	t.Parallel()
	digest := dockertest.FakeDigestOf(editImage)
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(func(fs *dockertest.FakeService) {
		fs.Spec.TaskTemplate.ContainerSpec.Image = editImage + "@" + digest
	}))
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
		cs := containerSpecOf(spec)
		cs["Image"] = editImage
		cs["Env"] = []any{"DB=<hidden>", "LEVEL=debug"}
	})

	got := wantSyncApply(t, f, gate, op.apply("svc-api", body))
	if got.Image != editImage+"@"+digest {
		t.Errorf("image = %s, want the running pin kept", got.Image)
	}
}

// An environment that is not checked (scanning off, or no agent) answers as before, whatever the image does.
func TestServiceGateEditInAnEnvironmentThatIsNotCheckedAnswersSynchronously(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	gate.PolicyAnswer = stackops.GatePolicy{Gated: false, Skip: stackops.SkipScanningOff}
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
		containerSpecOf(spec)["Image"] = "localhost:5000/app/api:2"
	})

	got := wantSyncApply(t, f, gate, op.apply("svc-api", body))
	if want := "localhost:5000/app/api:2@" + dockertest.FakeDigestOf("localhost:5000/app/api:2"); got.Image != want {
		t.Errorf("image = %s, want %s", got.Image, want)
	}
}

// A server with no gate answers as before.
func TestServiceGateEditOnAServerWithNoGateAnswersSynchronously(t *testing.T) {
	t.Parallel()
	f, e := gatedServiceEnv(t, nil, editableService(nil))
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
		containerSpecOf(spec)["Image"] = "localhost:5000/app/api:2"
	})

	wantSyncApply(t, f, nil, op.apply("svc-api", body))
}

// allAuditDetails is the details of every audit row, as the log holds them.
func (f *envFix) allAuditDetails(t *testing.T) []string {
	t.Helper()
	rows, err := f.st.Read.Query(`SELECT action || ' ' || details FROM audit_log ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// An Admin's create in an environment the gate checks answers 202 with a job. The job judges the pinned reference with no
// write made and the lock held, then sends one ServiceCreate with that same reference.
func TestServiceGateCreateRunsAsAJob(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	admin := f.caller(t, e, "envadmin-1", "admin")
	seen := watchGate(gate, f, e.ID, engineWrites(f))

	rec := admin.create(chatBody(t, nil, nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var got struct {
		JobID string `json:"jobId"`
		Steps []any  `json:"steps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.JobID == "" || got.Steps == nil {
		t.Fatalf("answer = %s, want a jobId and a non-null steps list", rec.Body)
	}
	job, err := f.jobHub.Wait(testsupport.Context(t), got.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != jobs.JobDone {
		t.Fatalf("job = %+v, want it done", job)
	}

	wantJudgedFirst(t, gate, 0, seen, false)
	digest := dockertest.FakeDigestOf(chatImageRef)
	pinned := chatImageRef + "@" + digest
	if reqs := gate.Requests(); len(reqs) != 1 || reqs[0].Subject != "chat" || reqs[0].SubjectKind != "service" || len(reqs[0].Images) != 1 || reqs[0].Images[0].Ref != pinned {
		t.Fatalf("gate requests = %+v, want one for service chat with %s", reqs, pinned)
	}
	creates := f.fake.ServiceCreates()
	if len(creates) != 1 || creates[0].Spec.TaskTemplate.ContainerSpec.Image != pinned {
		t.Fatalf("creates = %+v, want one that carries the judged reference %s", creates, pinned)
	}
	if _, held := f.stackLocks.Held(e.ID); held {
		t.Error("the environment's lock is still held after the job")
	}

	rec = admin.serviceJob(got.JobID)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET job: %d %s", rec.Code, rec.Body)
	}
	var ans serviceJobAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	if ans.Mode != "create" || ans.Service != "chat" || ans.ServiceID == "" || ans.State != jobs.JobDone {
		t.Errorf("job = %+v, want a create of chat with its new ID, done", ans)
	}
	if ans.Result == nil || ans.Result.ID != ans.ServiceID || ans.Result.Name != "chat" || ans.Result.Image != pinned || ans.Result.Digest != digest {
		t.Errorf("result = %+v, want the new service's ID, name, image and digest", ans.Result)
	}
	rows := f.serviceAudits(t)
	if len(rows) != 1 || rows[0].Action != audit.ActionServiceCreated || rows[0].Details["code"] != "done" || rows[0].TargetID != ans.ServiceID {
		t.Fatalf("audit rows = %+v, want one service.created, done, for the new service", rows)
	}
}

// A create the gate does not apply to answers 201, as before.
func TestServiceGateCreateThatIsNotCheckedAnswers201(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	gate.PolicyAnswer = stackops.GatePolicy{Gated: false, Skip: stackops.SkipAgentNeeded}
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	admin := f.caller(t, e, "envadmin-1", "admin")

	rec := admin.create(chatBody(t, nil, nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "jobId") || gate.Judged() != 0 || len(f.fake.ServiceCreates()) != 1 {
		t.Errorf("answer = %s, judged %d, creates %d, want the synchronous create with no job and no Judge", rec.Body, gate.Judged(), len(f.fake.ServiceCreates()))
	}
}

// The staged secret, config and network of a gated write are made after the Judge, and the value of the secret is in no part of
// the answer, the job, its meta, its items, its output or the audit log (T-35-47).
func TestServiceGateStagedValuesAreMadeAfterTheJudgeAndNeverShown(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	admin := f.caller(t, e, "envadmin-1", "admin")
	atJudge := make(chan []string, 1)
	gate.OnJudge = func(stackops.GateRequest) { atJudge <- writeVerbs(f.fake.Writes()) }

	rec := admin.create(chatBody(t, func(spec map[string]any) {
		refsStaged(spec)
		containerSpecOf(spec)["Image"] = chatImageRef
	}, stagedObjects()))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	noStagedValue(t, "the 202 answer", rec.Body.String())
	var got struct {
		JobID string `json:"jobId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	job, err := f.jobHub.Wait(testsupport.Context(t), got.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != jobs.JobDone {
		t.Fatalf("job = %+v, want it done", job)
	}

	if w := <-atJudge; len(w) != 0 {
		t.Errorf("writes at the Judge = %v, want none: the objects are made after the scan", w)
	}
	if got, want := writeVerbs(f.fake.Writes()), []string{"POST /networks", "POST /secrets", "POST /configs", "POST /services"}; !slices.Equal(got, want) {
		t.Errorf("writes = %v, want %v", got, want)
	}
	noStagedValue(t, "the job in the hub", job)
	noStagedValue(t, "the job's output", outputOf(t, f, got.JobID))
	noStagedValue(t, "the audit log", f.allAuditDetails(t))
	jobRec := admin.serviceJob(got.JobID)
	if jobRec.Code != http.StatusOK {
		t.Fatalf("GET job: %d %s", jobRec.Code, jobRec.Body)
	}
	noStagedValue(t, "the GET body", jobRec.Body.String())
	if len(job.Meta) != 3 || job.Meta["mode"] != "create" || job.Meta["service"] != "chat" || job.Meta["by"] == "" {
		t.Errorf("meta = %v, want only mode, service and by", job.Meta)
	}
}

// An environment whose operation lock another operation holds refuses the gated write at the handoff: 409 naming the holder,
// nothing written, no job and no audit row.
func TestServiceGateEditWhileTheEnvironmentIsLockedIs409(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	op := f.caller(t, e, "operator-1", "operator")
	release, _, ok := f.stackLocks.TryAcquire(e.ID, stackops.Holder{Kind: stackops.HolderKindJanitor, RunID: "run-1"})
	if !ok {
		t.Fatal("the lock was held already")
	}
	defer release()
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
		containerSpecOf(spec)["Image"] = "localhost:5000/app/api:2"
	})

	rec := op.apply("svc-api", body)
	if rec.Code != http.StatusConflict || problemType(t, rec) != "operation_locked" {
		t.Fatalf("apply: %d %s, want 409 operation_locked", rec.Code, rec.Body)
	}
	if n := len(f.fake.ServiceUpdates()); n != 0 || gate.Judged() != 0 {
		t.Errorf("updates = %d, judged = %d, want nothing written and nothing judged", n, gate.Judged())
	}
	if rows := f.serviceAudits(t); len(rows) != 0 {
		t.Errorf("audit rows = %+v, want none: the write never started", rows)
	}
	if got := f.jobHub.List(func(j jobs.Job) bool { return j.Kind == "service_write" }); len(got) != 0 {
		t.Errorf("jobs = %+v, want none", got)
	}
}

// The images, the gate and the jobs of Gap 1's endings (GATE-02, GATE-03, GATE-06, D-17, D-18).

// editNewImage is the tag an edit switches the service to.
const editNewImage = "localhost:5000/app/api:2"

// pinnedRef is a reference as a write pins it: the tag and the digest the registry fake answers for it.
func pinnedRef(ref string) string { return ref + "@" + dockertest.FakeDigestOf(ref) }

// engineHolding is a manager that holds the images the gate "pulled": each ref's pinned name, so a removal can be seen.
func engineHolding(refs []string, services ...dockertest.FakeService) dockertest.FakeConfig {
	cfg := swarmManagerEngine(services...)
	cfg.SwarmNodeID = "swarm-node-1"
	for i, ref := range refs {
		cfg.Images = append(cfg.Images, dockertest.FakeImage{ID: "sha256:" + strings.Repeat(string(rune('a'+i)), 64), RepoTags: []string{pinnedRef(ref)}})
	}
	return cfg
}

// refusingGate is a gate that refuses the image with code, having pulled it on the manager first.
func refusingGate(code, ref, service string) *stackopstest.FakeScanGate {
	gate := stackopstest.NewFakeScanGate()
	gate.Verdict = stackops.GateVerdict{
		Outcome: stackops.GateRefused, Code: code, Image: pinnedRef(ref), Service: service,
		Message: pinnedRef(ref) + " has 2 findings at or above 9.0.", Keys: []string{"sha256:k1 linux/amd64"},
		Blocking: true, OverrideAllowed: true,
	}
	return gate
}

// pulledOn says the gate pulled the image on the environment's one node, which a local environment names by its own ID.
func pulledOn(gate *stackopstest.FakeScanGate, e envBody, ref string) {
	gate.Verdict.Pulled = []stackops.PulledImage{{NodeID: e.ID, Ref: pinnedRef(ref)}}
}

// imageDeletes are the image deletes the engine served, as "DELETE /images/<name>?<query>".
func imageDeletes(f *envFix) []string {
	var out []string
	for _, w := range f.fake.Writes() {
		if strings.HasPrefix(w, "DELETE /images/") {
			out = append(out, w)
		}
	}
	return out
}

// wantNothingWritten fails when the engine got a write other than the removal of an image.
func wantNothingWritten(t *testing.T, f *envFix) {
	t.Helper()
	for _, w := range f.fake.Writes() {
		if !strings.HasPrefix(w, "DELETE /images/") {
			t.Errorf("the engine was written to with %q, want nothing but the removal of a pulled image", w)
		}
	}
}

// wantServiceJob reads the job's GET as the caller and fails unless it ends in the state. A write that stops after its image
// was looked up reads partial, as the hub counts it for any job with a done step and a failed one.
func wantServiceJob(t *testing.T, c *roleCaller, jobID, state string) serviceJobAnswer {
	t.Helper()
	rec := c.serviceJob(jobID)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET job: %d %s", rec.Code, rec.Body)
	}
	var ans serviceJobAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	if ans.State != state {
		t.Fatalf("job = %+v, want it %s", ans, state)
	}
	return ans
}

// jobIDOf is the jobId of a gated write's 202 answer.
func jobIDOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusAccepted && rec.Code != http.StatusCreated {
		t.Fatalf("write: %d %s", rec.Code, rec.Body)
	}
	var got struct {
		JobID string `json:"jobId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.JobID == "" {
		t.Fatalf("answer = %s (%v), want a jobId", rec.Body, err)
	}
	return got.JobID
}

// waitServiceJob answers a gated write's 202 and waits for its job to end.
func waitServiceJob(t *testing.T, f *envFix, rec *httptest.ResponseRecorder) string {
	t.Helper()
	id := jobIDOf(t, rec)
	if _, err := f.jobHub.Wait(testsupport.Context(t), id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A refused edit ends at the scan: the gate's code and sentence on the scan item with the refusal's result, the service item
// skipped, nothing written, the gate's pull removed, one failure row, and the lock free (GATE-02, GATE-06, D-17, D-18).
func TestServiceGateRefusedEditStopsAtTheScanAndRemovesThePull(t *testing.T) {
	t.Parallel()
	gate := refusingGate(stackops.CodeVulnBlocked, editNewImage, "api")
	f, e := gatedServiceEnvOf(t, gate, nil, engineHolding([]string{editNewImage}, editableService(nil)))
	pulledOn(gate, e, editNewImage)
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })

	jobID := waitServiceJob(t, f, op.apply("svc-api", body))

	ans := wantServiceJob(t, op, jobID, jobs.JobPartial)
	scan := ans.item("scan")
	if scan == nil || scan.State != jobs.ItemFailed || scan.Code != stackops.CodeVulnBlocked {
		t.Fatalf("scan item = %+v, want failed with vuln_blocked", scan)
	}
	want := map[string]string{
		"outcome": stackops.GateRefused, "image": pinnedRef(editNewImage), "blocking": "true", "overrideAllowed": "true", "automatic": "false",
		"scanPulledRemoved": "1",
	}
	for k, v := range want {
		if scan.Result[k] != v {
			t.Errorf("scan result[%s] = %q, want %q (result %v)", k, scan.Result[k], v, scan.Result)
		}
	}
	if !strings.Contains(scan.Result["keys"], "sha256:k1") {
		t.Errorf("scan result keys = %q, want the refused keys", scan.Result["keys"])
	}
	if it := ans.item("service"); it == nil || it.State != jobs.ItemSkipped || it.Code != stackops.CodeNotRun {
		t.Errorf("service item = %+v, want skipped, not_run", it)
	}
	if ups := f.fake.ServiceUpdates(); len(ups) != 0 {
		t.Errorf("service updates = %+v, want none", ups)
	}
	wantNothingWritten(t, f)
	if got := imageDeletes(f); len(got) != 1 || strings.Contains(got[0], "force") {
		t.Errorf("image deletes = %v, want the pulled name removed once, without force", got)
	}
	if _, held := f.stackLocks.Held(e.ID); held {
		t.Error("the environment's lock is still held after the job")
	}
	rows := f.serviceAudits(t)
	if len(rows) != 1 || rows[0].Action != audit.ActionServiceUpdated || rows[0].Result != "failure" || rows[0].Reason != stackops.CodeVulnBlocked || rows[0].TargetID != "svc-api" {
		t.Fatalf("audit rows = %+v, want one service.updated failure, vuln_blocked", rows)
	}
	noSecrets(t, "the job", mustJSON(t, ans))
}

// A create the gate cannot verify ends the same way with vuln_unverified, and the staged secret was never created.
func TestServiceGateRefusedCreateIsUnverifiedAndMakesNoStagedObject(t *testing.T) {
	t.Parallel()
	gate := refusingGate(stackops.CodeVulnUnverified, chatImageRef, "chat")
	f, e := gatedServiceEnvOf(t, gate, nil, engineHolding([]string{chatImageRef}, editableService(nil)))
	pulledOn(gate, e, chatImageRef)
	admin := f.caller(t, e, "envadmin-1", "admin")

	rec := admin.create(chatBody(t, func(spec map[string]any) {
		refsStaged(spec)
		containerSpecOf(spec)["Image"] = chatImageRef
	}, stagedObjects()))
	jobID := waitServiceJob(t, f, rec)

	ans := wantServiceJob(t, admin, jobID, jobs.JobPartial)
	if scan := ans.item("scan"); scan == nil || scan.State != jobs.ItemFailed || scan.Code != stackops.CodeVulnUnverified || scan.Result["scanPulledRemoved"] != "1" {
		t.Fatalf("scan item = %+v, want failed with vuln_unverified and the pull removed", scan)
	}
	if it := ans.item("service"); it == nil || it.State != jobs.ItemSkipped {
		t.Errorf("service item = %+v, want skipped", it)
	}
	wantNothingWritten(t, f)
	rows := f.serviceAudits(t)
	if len(rows) != 1 || rows[0].Action != audit.ActionServiceCreated || rows[0].Result != "failure" || rows[0].Reason != stackops.CodeVulnUnverified {
		t.Fatalf("audit rows = %+v, want one service.created failure, vuln_unverified", rows)
	}
	noStagedValue(t, "the job", string(mustJSON(t, ans)))
	noStagedValue(t, "the audit log", f.allAuditDetails(t))
	if _, held := f.stackLocks.Held(e.ID); held {
		t.Error("the environment's lock is still held after the job")
	}
}

// With blocking off a warned verdict lets the edit go on: the scan item is done with outcome warned and the image is kept,
// because the service uses it (D-07, D-26).
func TestServiceGateWarnedEditGoesOnAndKeepsTheImage(t *testing.T) {
	t.Parallel()
	gate := refusingGate(stackops.CodeVulnBlocked, editNewImage, "api")
	gate.Verdict.Outcome, gate.Verdict.Code, gate.Verdict.Blocking = stackops.GateWarned, "", false
	f, e := gatedServiceEnvOf(t, gate, nil, engineHolding([]string{editNewImage}, editableService(nil)))
	pulledOn(gate, e, editNewImage)
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })

	jobID := waitServiceJob(t, f, op.apply("svc-api", body))

	ans := wantServiceJob(t, op, jobID, jobs.JobDone)
	if scan := ans.item("scan"); scan == nil || scan.State != jobs.ItemDone || scan.Result["outcome"] != stackops.GateWarned {
		t.Errorf("scan item = %+v, want done with outcome warned", scan)
	}
	if ups := f.fake.ServiceUpdates(); len(ups) != 1 {
		t.Errorf("service updates = %d, want the edit written", len(ups))
	}
	if got := imageDeletes(f); len(got) != 0 {
		t.Errorf("image deletes = %v, want none: the written service uses the image", got)
	}
}

// cancelServiceJob is POST .../service-jobs/{jobId}/cancel as the caller.
func (c *roleCaller) cancelServiceJob(jobID string) *httptest.ResponseRecorder {
	return c.do(http.MethodPost, "service-jobs/"+jobID+"/cancel", "")
}

// blockAtJudge makes the gate wait inside Judge until release is called, and closes reached when it is asked. The test frees it
// again when it ends, so a failed test never leaves the job waiting.
func blockAtJudge(t *testing.T, gate *stackopstest.FakeScanGate) (reached <-chan struct{}, release func()) {
	t.Helper()
	at, free := make(chan struct{}), make(chan struct{})
	var once, onceAt sync.Once
	gate.OnJudge = func(stackops.GateRequest) {
		onceAt.Do(func() { close(at) })
		<-free
	}
	release = func() { once.Do(func() { close(free) }) }
	t.Cleanup(release)
	return at, release
}

// awaitJudge waits until the job is inside the gate.
func awaitJudge(t *testing.T, reached <-chan struct{}) {
	t.Helper()
	select {
	case <-reached:
	case <-testsupport.Context(t).Done():
		t.Fatal("the job never reached the gate")
	}
}

// A person who cancels the job while the gate scans stops the scan: nothing is written, the pull is removed, the scan item ends
// cancelled, and one audit row says so (D-09, D-18, GATE-06).
func TestServiceGateCancelStopsTheScanAndRemovesThePull(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	gate.Verdict.Outcome = stackops.GateCancelled
	f, e := gatedServiceEnvOf(t, gate, nil, engineHolding([]string{editNewImage}, editableService(nil)))
	pulledOn(gate, e, editNewImage)
	reached, release := blockAtJudge(t, gate)
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })

	jobID := jobIDOf(t, op.apply("svc-api", body))
	awaitJudge(t, reached)
	rec := op.cancelServiceJob(jobID)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), jobID) {
		t.Fatalf("cancel: %d %s, want 202 with the jobId", rec.Code, rec.Body)
	}
	release()
	if _, err := f.jobHub.Wait(testsupport.Context(t), jobID); err != nil {
		t.Fatal(err)
	}

	ans := wantServiceJob(t, op, jobID, jobs.JobPartial)
	if scan := ans.item("scan"); scan == nil || scan.State != jobs.ItemCancelled || scan.Code != jobs.CodeCancelled || scan.Result["scanPulledRemoved"] != "1" ||
		scan.Message != "Cancelled while the image was being checked. Nothing was changed." {
		t.Errorf("scan item = %+v, want cancelled with cancelled, the person's sentence and the pull removed", scan)
	}
	if it := ans.item("service"); it == nil || it.State != jobs.ItemSkipped || it.Code != stackops.CodeNotRun {
		t.Errorf("service item = %+v, want skipped, not_run", it)
	}
	wantNothingWritten(t, f)
	if got := imageDeletes(f); len(got) != 1 || strings.Contains(got[0], "force") {
		t.Errorf("image deletes = %v, want the pulled name removed once, without force", got)
	}
	if rows := f.serviceAudits(t); len(rows) != 1 || rows[0].Action != audit.ActionServiceUpdated || rows[0].Result != "failure" || rows[0].Reason != jobs.CodeCancelled {
		t.Errorf("audit rows = %+v, want one service.updated failure, cancelled", rows)
	}
	if _, held := f.stackLocks.Held(e.ID); held {
		t.Error("the environment's lock is still held after the job")
	}
	// A second cancel of the ended job is the 409 of every job route.
	if rec := op.cancelServiceJob(jobID); rec.Code != http.StatusConflict || problemType(t, rec) != "job_finished" {
		t.Errorf("second cancel: %d %s, want 409 job_finished", rec.Code, rec.Body)
	}
}

// Who may cancel a service job: the person who started it, or anyone holding services.control on the environment, as for the
// job's GET (D-09, T-35-56). Anyone else, and a job of another environment, gets the 404 of a job that is gone, and the job
// runs on.
func TestServiceGateWhoMayCancelAServiceJob(t *testing.T) {
	t.Parallel()
	rows := []struct {
		name, user, role string
		want             int
	}{
		{"the person who started it", "operator-1", "operator", http.StatusAccepted},
		{"another holder of services.control", "operator-2", "operator", http.StatusAccepted},
		{"a viewer who did not start it", "viewer-1", "viewer", http.StatusNotFound},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			gate := stackopstest.NewFakeScanGate()
			if row.want == http.StatusAccepted {
				gate.Verdict.Outcome = stackops.GateCancelled
			}
			f, e := gatedServiceEnvOf(t, gate, nil, engineHolding([]string{editNewImage}, editableService(nil)))
			reached, release := blockAtJudge(t, gate)
			starter := f.caller(t, e, "operator-1", "operator")
			_, body := starter.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })
			jobID := jobIDOf(t, starter.apply("svc-api", body))
			awaitJudge(t, reached)

			actor := starter
			if row.user != "operator-1" {
				actor = f.caller(t, e, row.user, row.role)
			}
			rec := actor.cancelServiceJob(jobID)
			if rec.Code != row.want {
				t.Fatalf("cancel: %d %s, want %d", rec.Code, rec.Body, row.want)
			}
			if row.want == http.StatusNotFound {
				if problemType(t, rec) != "service_job_not_found" {
					t.Errorf("cancel: %s, want service_job_not_found", rec.Body)
				}
				if job, ok := f.jobHub.Get(jobID); !ok || job.State != jobs.JobRunning {
					t.Errorf("job = %+v, want it running on after a refused cancel", job)
				}
			}
			release()
			if _, err := f.jobHub.Wait(testsupport.Context(t), jobID); err != nil {
				t.Fatal(err)
			}
			want := jobs.JobPartial
			if row.want == http.StatusNotFound {
				want = jobs.JobDone
			}
			wantServiceJob(t, starter, jobID, want)
		})
	}

	t.Run("a job of another environment", func(t *testing.T) {
		t.Parallel()
		f, e := gatedServiceEnvOf(t, stackopstest.NewFakeScanGate(), nil, swarmManagerEngine(editableService(nil)))
		starter := f.caller(t, e, "operator-1", "operator")
		free := make(chan struct{})
		t.Cleanup(func() { close(free) })
		other, err := f.jobHub.Start(jobs.Spec{Kind: "service_write", EnvID: "env-elsewhere", Owner: "user:operator-1"},
			func(_ context.Context, _ *jobs.Reporter) { <-free })
		if err != nil {
			t.Fatal(err)
		}
		if rec := starter.cancelServiceJob(other.ID); rec.Code != http.StatusNotFound || problemType(t, rec) != "service_job_not_found" {
			t.Errorf("cancel: %d %s, want 404 service_job_not_found", rec.Code, rec.Body)
		}
		if job, ok := f.jobHub.Get(other.ID); !ok || job.State != jobs.JobRunning {
			t.Errorf("job = %+v, want it running on", job)
		}
		if rec := starter.cancelServiceJob("no-such-job"); rec.Code != http.StatusNotFound || problemType(t, rec) != "service_job_not_found" {
			t.Errorf("cancel of a job that is gone: %d %s, want 404 service_job_not_found", rec.Code, rec.Body)
		}
	})
}

// problemError is one entry of a problem's errors.
type problemError struct {
	Location string `json:"location"`
	Message  string `json:"message"`
}

// A write Docker rejects after the gate let it go on ends the service item failed with the problem the synchronous route
// answers, the staged objects removed and said so, the gate's pull removed, and one audit row with the code (D-17, D-18).
func TestServiceGateWriteThatFailsAfterTheScanReportsTheProblemAndRemovesThePull(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	cfg := engineHolding([]string{chatImageRef}, editableService(nil))
	cfg.ServiceCreateError = "the manager refuses this spec"
	f, e := gatedServiceEnvOf(t, gate, nil, cfg)
	pulledOn(gate, e, chatImageRef)
	admin := f.caller(t, e, "envadmin-1", "admin")

	rec := admin.create(chatBody(t, func(spec map[string]any) {
		refsStaged(spec)
		containerSpecOf(spec)["Image"] = chatImageRef
	}, stagedObjects()))
	jobID := waitServiceJob(t, f, rec)

	jobRec := admin.serviceJob(jobID)
	noStagedValue(t, "the GET body", jobRec.Body.String())
	var ans struct {
		serviceJobAnswer
		Problem *struct {
			Status int            `json:"status"`
			Type   string         `json:"type"`
			Detail string         `json:"detail"`
			Errors []problemError `json:"errors"`
		} `json:"problem"`
	}
	if err := json.Unmarshal(jobRec.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	if ans.State != jobs.JobPartial {
		t.Fatalf("job = %+v, want partial: the image and scan steps ended done", ans.serviceJobAnswer)
	}
	if it := ans.item("scan"); it == nil || it.State != jobs.ItemDone || it.Result["outcome"] != "passed" {
		t.Errorf("scan item = %+v, want done, passed", it)
	}
	svc := ans.item("service")
	if svc == nil || svc.State != jobs.ItemFailed || svc.Code != "spec_rejected" {
		t.Fatalf("service item = %+v, want failed with spec_rejected", svc)
	}
	if svc.Result["scanPulledRemoved"] != "1" {
		t.Errorf("service result = %v, want scanPulledRemoved=1 (the scan item had ended)", svc.Result)
	}
	if ans.Problem == nil || ans.Problem.Status != http.StatusUnprocessableEntity || ans.Problem.Type != "spec_rejected" ||
		!strings.HasPrefix(ans.Problem.Detail, "Couldn't create chat. Docker rejected these settings: ") ||
		!strings.HasSuffix(ans.Problem.Detail, " The 3 objects created for this change were removed.") {
		t.Fatalf("problem = %+v, want what the synchronous create answers", ans.Problem)
	}
	got := map[string]bool{}
	for _, er := range ans.Problem.Errors {
		got[er.Location+" "+er.Message] = true
	}
	for _, want := range []string{"removed network:front", "removed secret:db-pass", "removed config:app.conf"} {
		if !got[want] {
			t.Errorf("problem errors = %v, want %q", ans.Problem.Errors, want)
		}
	}
	if reason := slices.IndexFunc(ans.Problem.Errors, func(er problemError) bool { return er.Location == "reason" }); reason < 0 ||
		!strings.Contains(ans.Problem.Errors[reason].Message, "the manager refuses this spec") {
		t.Errorf("problem errors = %v, want the reason on its own", ans.Problem.Errors)
	}
	if got := imageDeletes(f); len(got) != 1 || strings.Contains(got[0], "force") {
		t.Errorf("image deletes = %v, want the gate's pull removed once, without force", got)
	}
	if rows := f.serviceAudits(t); len(rows) != 1 || rows[0].Action != audit.ActionServiceCreated || rows[0].Reason != "spec_rejected" || rows[0].Details["objects"] != "3" {
		t.Errorf("audit rows = %+v, want one service.created failure, spec_rejected", rows)
	}
	noStagedValue(t, "the audit log", f.allAuditDetails(t))
	if _, held := f.stackLocks.Held(e.ID); held {
		t.Error("the environment's lock is still held after the job")
	}
}

// Gap 1, D-14, D-15, D-16 (plan 35-27): a refused service create or edit is sent again with a reasoned override.

// withVulnOverride adds the vulnOverride member to the body of a service create or apply.
func withVulnOverride(t *testing.T, body, override string) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	m["vulnOverride"] = json.RawMessage(override)
	return string(mustJSON(t, m))
}

// overridingGate is a gate that checks the environment, blocks and allows overrides, and refuses editNewImage's api service
// with the key overrideKey until a test lets it go.
func overridingGate(ref, service string) *stackopstest.FakeScanGate {
	gate := refusingGate(stackops.CodeVulnBlocked, ref, service)
	gate.Verdict.Keys = []string{overrideKey}
	gate.PolicyAnswer.Blocking, gate.PolicyAnswer.OverrideAllowed = true, true
	return gate
}

// A person who may override sends the refused edit again with a reason and the refused key: the gate is asked with the
// trimmed reason and the key as sent, and an overridden verdict lets the write go on.
func TestServiceGateEditOverrideReachesTheGate(t *testing.T) {
	t.Parallel()
	gate := overridingGate(editNewImage, "api")
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	who := f.overrideCaller(t, e, "overrider-1")
	_, body := who.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })

	first := waitServiceJob(t, f, who.apply("svc-api", body))
	wantServiceJob(t, who, first, jobs.JobPartial)
	if ups := f.fake.ServiceUpdates(); len(ups) != 0 {
		t.Fatalf("service updates = %+v after the refusal, want none", ups)
	}

	gate.Verdict.Outcome, gate.Verdict.Code = stackops.GateOverridden, ""
	rec := who.apply("svc-api", withVulnOverride(t, body, overrideJSON("  fix is upstream  ", overrideKey)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("apply with an override: %d %s", rec.Code, rec.Body)
	}
	jobID := waitServiceJob(t, f, rec)

	ans := wantServiceJob(t, who, jobID, jobs.JobDone)
	if scan := ans.item("scan"); scan == nil || scan.State != jobs.ItemDone || scan.Result["outcome"] != stackops.GateOverridden {
		t.Errorf("scan item = %+v, want done with outcome overridden", scan)
	}
	if ups := f.fake.ServiceUpdates(); len(ups) != 1 || ups[0].Spec.TaskTemplate.ContainerSpec.Image != pinnedRef(editNewImage) {
		t.Errorf("service updates = %+v, want one that carries the judged reference", ups)
	}
	reqs := gate.Requests()
	if len(reqs) != 2 {
		t.Fatalf("gate requests = %d, want 2", len(reqs))
	}
	if reqs[0].Override != nil {
		t.Errorf("first request override = %+v, want none", reqs[0].Override)
	}
	last := reqs[len(reqs)-1]
	if o := last.Override; o == nil || o.Reason != "fix is upstream" || len(o.Keys) != 1 || o.Keys[0] != overrideKey {
		t.Errorf("last request override = %+v, want the trimmed reason and the key as sent", last.Override)
	}
	if last.Automatic {
		t.Error("last request is automatic, want a person's write")
	}
	if _, held := f.stackLocks.Held(e.ID); held {
		t.Error("the environment's lock is still held after the job")
	}
}

// The reason is the gate's to audit and nobody else's: it is in no answer, job, result or service audit row (D-15).
func TestServiceGateOverrideReasonIsKeptOnlyByTheGate(t *testing.T) {
	t.Parallel()
	const reason = "reason-canary-7731 the fix ships next week"
	gate := overridingGate(editNewImage, "api")
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	who := f.overrideCaller(t, e, "overrider-1")
	_, body := who.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })
	withReason := withVulnOverride(t, body, overrideJSON(reason, overrideKey))

	var seen []string
	// Once with the gate still refusing (the override does not cover it) and once with it let go.
	for _, outcome := range []string{stackops.GateRefused, stackops.GateOverridden} {
		gate.Verdict.Outcome = outcome
		rec := who.apply("svc-api", withReason)
		seen = append(seen, "apply answer: "+rec.Body.String())
		id := waitServiceJob(t, f, rec)
		job, ok := f.jobHub.Get(id)
		if !ok {
			t.Fatalf("job %s is gone", id)
		}
		seen = append(seen, "job: "+string(mustJSON(t, job)), "GET: "+who.serviceJob(id).Body.String())
		if outcome == stackops.GateOverridden && job.State != jobs.JobDone {
			t.Fatalf("job = %+v, want done", job)
		}
	}
	seen = append(seen, f.allAuditDetails(t)...)
	for _, row := range f.serviceAudits(t) {
		seen = append(seen, string(mustJSON(t, row)))
	}
	if len(f.serviceAudits(t)) != 2 {
		t.Errorf("service audit rows = %d, want one per attempt", len(f.serviceAudits(t)))
	}
	for _, s := range seen {
		if strings.Contains(s, "reason-canary-7731") {
			t.Errorf("the override's reason is kept outside the gate: %s", s)
		}
	}
	if last := gate.Requests()[1]; last.Override == nil || last.Override.Reason != reason {
		t.Errorf("the gate was given %+v, want the reason", last.Override)
	}
}

// overrideRefusal is one override the API can never honour, with the answer it is refused with.
type overrideRefusal struct {
	name string
	// caller is "operator" (no vulns.override), "override" (an Operator who holds it) or "admin".
	caller string
	// allowed is the environment's effective override_allowed; noGate wires no gate at all.
	allowed, noGate bool
	override        string
	status          int
	code            string
}

func overrideRefusals(caller string) []overrideRefusal {
	keys201 := make([]string, 201)
	for i := range keys201 {
		keys201[i] = overrideKey
	}
	return []overrideRefusal{
		{"without the permission", "operator", true, false, overrideJSON("accepted", overrideKey), http.StatusForbidden, "vuln_override_forbidden"},
		{"overrides off for the environment", caller, false, false, overrideJSON("accepted", overrideKey), http.StatusConflict, "vuln_override_not_allowed"},
		{"no gate wired", caller, true, true, overrideJSON("accepted", overrideKey), http.StatusConflict, "vuln_override_not_allowed"},
		{"a reason of only spaces", caller, true, false, overrideJSON("   ", overrideKey), http.StatusUnprocessableEntity, "vuln_override_reason"},
		{"a reason of 501 characters", caller, true, false, overrideJSON(strings.Repeat("x", 501), overrideKey), http.StatusUnprocessableEntity, "vuln_override_reason"},
		{"no keys", caller, true, false, `{"reason":"accepted","keys":[]}`, http.StatusUnprocessableEntity, "vuln_override_keys"},
		{"keys left out", caller, true, false, `{"reason":"accepted"}`, http.StatusUnprocessableEntity, "vuln_override_keys"},
		{"201 keys", caller, true, false, overrideJSON("accepted", keys201...), http.StatusUnprocessableEntity, "vuln_override_keys"},
		{"a key that does not parse", caller, true, false, overrideJSON("accepted", "not-a-key"), http.StatusUnprocessableEntity, "vuln_override_keys"},
		{"wrong in every way", "operator", false, false, overrideJSON("   ", "not-a-key"), http.StatusForbidden, "vuln_override_forbidden"},
	}
}

// overrideRefusalFix is a checked environment for one refusal case, and the callers of it.
func (tc overrideRefusal) fix(t *testing.T) (f *envFix, gate *stackopstest.FakeScanGate, who *roleCaller) {
	t.Helper()
	if !tc.noGate {
		gate = overridingGate(editNewImage, "api")
		gate.PolicyAnswer.OverrideAllowed = tc.allowed
	}
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	switch tc.caller {
	case "operator":
		who = f.caller(t, e, "operator-1", "operator")
	case "override":
		who = f.overrideCaller(t, e, "overrider-1")
	default:
		who = f.caller(t, e, "envadmin-1", "admin")
	}
	return f, gate, who
}

// wantRefusedBeforeWork fails unless rec is the refusal and nothing was read, judged, made or started.
func (tc overrideRefusal) wantRefusedBeforeWork(t *testing.T, f *envFix, gate *stackopstest.FakeScanGate, who *roleCaller, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != tc.status || problemType(t, rec) != tc.code {
		t.Fatalf("write: %d %s, want %d %s", rec.Code, rec.Body, tc.status, tc.code)
	}
	if gate != nil && gate.Judged() != 0 {
		t.Errorf("the gate was asked %d times, want none", gate.Judged())
	}
	if w := f.fake.Writes(); len(w) != 0 {
		t.Errorf("the engine was written to with %v, want nothing", w)
	}
	if n := len(f.fake.ServiceUpdates()) + len(f.fake.ServiceCreates()); n != 0 {
		t.Errorf("services written = %d, want none", n)
	}
	if started := f.jobHub.List(func(jobs.Job) bool { return true }); len(started) != 0 {
		t.Errorf("jobs = %+v, want none started", started)
	}
	if rows := f.serviceAudits(t); len(rows) != 0 {
		t.Errorf("service audit rows = %+v, want none", rows)
	}
	if _, held := f.stackLocks.Held(who.e.ID); held {
		t.Error("the environment's lock is held, want it free")
	}
}

// An override the API can never honour is refused by an edit before anything is read, staged, judged, written or started,
// in the order forbidden, not allowed, reason, keys (D-15).
func TestServiceGateApplyOverrideRefusedBeforeWork(t *testing.T) {
	t.Parallel()
	for _, tc := range overrideRefusals("override") {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, gate, who := tc.fix(t)
			_, body := who.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })

			rec := who.apply("svc-api", withVulnOverride(t, body, tc.override))

			tc.wantRefusedBeforeWork(t, f, gate, who, rec)
		})
	}
}

// The same refusals for a create, where an Admin holds vulns.override by role, so 403 is not reachable by role. No object is
// staged and no service made.
func TestServiceGateCreateOverrideRefusedBeforeWork(t *testing.T) {
	t.Parallel()
	for _, tc := range overrideRefusals("admin") {
		if tc.status == http.StatusForbidden {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, gate, who := tc.fix(t)
			body := chatBody(t, func(spec map[string]any) { refsStaged(spec) }, stagedObjects())

			rec := who.create(withVulnOverride(t, body, tc.override))

			tc.wantRefusedBeforeWork(t, f, gate, who, rec)
		})
	}
}

// A create the gate refused is sent again with a valid override: the gate is asked with it and an overridden verdict lets
// the create go on.
func TestServiceGateCreateOverrideReachesTheGate(t *testing.T) {
	t.Parallel()
	gate := overridingGate(chatImageRef, "chat")
	gate.Verdict.Code = stackops.CodeVulnUnverified
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	admin := f.caller(t, e, "envadmin-1", "admin")
	body := chatBody(t, nil, nil)

	wantServiceJob(t, admin, waitServiceJob(t, f, admin.create(body)), jobs.JobPartial)
	if n := len(f.fake.ServiceCreates()); n != 0 {
		t.Fatalf("service creates = %d after the refusal, want none", n)
	}

	gate.Verdict.Outcome, gate.Verdict.Code = stackops.GateOverridden, ""
	rec := admin.create(withVulnOverride(t, body, overrideJSON(" accepted for now ", overrideKey)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create with an override: %d %s", rec.Code, rec.Body)
	}
	jobID := waitServiceJob(t, f, rec)

	wantServiceJob(t, admin, jobID, jobs.JobDone)
	if creates := f.fake.ServiceCreates(); len(creates) != 1 || creates[0].Spec.TaskTemplate.ContainerSpec.Image != pinnedRef(chatImageRef) {
		t.Errorf("service creates = %+v, want one that carries the judged reference", creates)
	}
	reqs := gate.Requests()
	if len(reqs) != 2 {
		t.Fatalf("gate requests = %d, want 2", len(reqs))
	}
	if o := reqs[1].Override; o == nil || o.Reason != "accepted for now" || len(o.Keys) != 1 || o.Keys[0] != overrideKey || reqs[1].Automatic {
		t.Errorf("last request = %+v, want the trimmed reason and the key, from a person", reqs[1])
	}
	if o := reqs[0].Override; o != nil {
		t.Errorf("first request override = %+v, want none", o)
	}
	for _, row := range f.serviceAudits(t) {
		if strings.Contains(string(mustJSON(t, row)), "accepted for now") {
			t.Errorf("service audit row %+v holds the reason", row)
		}
	}
}

// A gated write holds the environment's lock as a service write naming the service, so whoever is refused meanwhile is told
// the service is being changed, not that an image update runs.
func TestServiceGateJobHoldsTheLockAsAServiceWrite(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	var held stackops.Holder
	var ok bool
	gate.OnJudge = func(stackops.GateRequest) { held, ok = f.stackLocks.Held(e.ID) }
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })

	jobID := waitServiceJob(t, f, op.apply("svc-api", body))

	if !ok || held.Kind != stackops.HolderKindServiceWrite || held.Workload != "api" || held.JobID != jobID {
		t.Errorf("holder during the scan = %+v (held %v), want kind %s, workload api, job %s", held, ok, stackops.HolderKindServiceWrite, jobID)
	}
}

// CR-01 of the gap review: a job of a service write is read by its starter and by every other holder of services.control. Docker's
// words, the warnings and the problem's detail are for the starter only; another reader gets the states, codes and sentences.
func TestServiceGateOtherReadersOfAJobSeeNoDockerText(t *testing.T) {
	t.Parallel()
	const dockerText = "the manager refuses this spec"
	const warning = "a warning with the text of the spec"

	t.Run("a failed write", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		cfg := engineHolding([]string{chatImageRef}, editableService(nil))
		cfg.ServiceCreateError = dockerText
		f, e := gatedServiceEnvOf(t, gate, nil, cfg)
		pulledOn(gate, e, chatImageRef)
		admin := f.caller(t, e, "envadmin-1", "admin")
		other := f.caller(t, e, "operator-2", "operator")

		jobID := waitServiceJob(t, f, admin.create(chatBody(t, func(spec map[string]any) {
			refsStaged(spec)
			containerSpecOf(spec)["Image"] = chatImageRef
		}, stagedObjects())))

		own := admin.serviceJob(jobID)
		if own.Code != http.StatusOK || !strings.Contains(own.Body.String(), dockerText) {
			t.Fatalf("the starter's GET: %d %s, want the problem with Docker's words", own.Code, own.Body)
		}
		rec := other.serviceJob(jobID)
		if rec.Code != http.StatusOK {
			t.Fatalf("the other reader's GET: %d %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), dockerText) || strings.Contains(rec.Body.String(), "Docker rejected") {
			t.Errorf("the other reader's GET = %s, want no text of Docker's", rec.Body)
		}
		var ans struct {
			serviceJobAnswer
			Problem json.RawMessage `json:"problem"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
			t.Fatal(err)
		}
		if len(ans.Problem) != 0 {
			t.Errorf("problem = %s, want it left out for a reader who did not start the job", ans.Problem)
		}
		svc := ans.item("service")
		if svc == nil || svc.State != jobs.ItemFailed || svc.Code != "spec_rejected" {
			t.Fatalf("service item = %+v, want failed with spec_rejected: the states and codes stay", svc)
		}
		for _, it := range ans.Items {
			for _, k := range []string{"problem", "body"} {
				if _, ok := it.Result[k]; ok {
					t.Errorf("item %s result has %q, want it left out for a reader who did not start the job", it.ID, k)
				}
			}
		}
		if svc.Result["scanPulledRemoved"] != "1" {
			t.Errorf("service result = %v, want the gate's own keys kept", svc.Result)
		}
	})

	t.Run("a finished write", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		cfg := engineHolding([]string{chatImageRef}, editableService(nil))
		cfg.ServiceCreateWarnings = []string{warning}
		f, e := gatedServiceEnvOf(t, gate, nil, cfg)
		admin := f.caller(t, e, "envadmin-1", "admin")
		other := f.caller(t, e, "operator-2", "operator")

		jobID := waitServiceJob(t, f, admin.create(chatBody(t, func(spec map[string]any) { containerSpecOf(spec)["Image"] = chatImageRef }, nil)))

		if own := admin.serviceJob(jobID); !strings.Contains(own.Body.String(), warning) {
			t.Fatalf("the starter's GET = %s, want the warning", own.Body)
		}
		rec := other.serviceJob(jobID)
		if rec.Code != http.StatusOK {
			t.Fatalf("the other reader's GET: %d %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), warning) {
			t.Errorf("the other reader's GET = %s, want no warning", rec.Body)
		}
		var ans serviceJobAnswer
		if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
			t.Fatal(err)
		}
		if ans.State != jobs.JobDone || ans.Result == nil || ans.Result.Name != "chat" {
			t.Errorf("job = %+v, want it done with the result's name: only the warnings are kept back", ans)
		}
	})
}

// WR-02 of the gap review: a cancel of a job whose scan is over is refused, because nothing it could stop is left.
func TestServiceGateCancelAfterTheScanIs409AndTheWriteGoesOn(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	atWrite, free := make(chan struct{}), make(chan struct{})
	var once, onceFree sync.Once
	release := func() { onceFree.Do(func() { close(free) }) }
	cfg := engineHolding([]string{editNewImage}, editableService(nil))
	cfg.OnWrite = func(w string) {
		if strings.HasPrefix(w, "POST /services/") {
			once.Do(func() { close(atWrite) })
			<-free
		}
	}
	f, e := gatedServiceEnvOf(t, gate, nil, cfg)
	// After the environment, so it runs before the fake daemon is stopped: the daemon waits for the held write.
	t.Cleanup(release)
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })

	jobID := jobIDOf(t, op.apply("svc-api", body))
	select {
	case <-atWrite:
	case <-testsupport.Context(t).Done():
		t.Fatal("the job never reached the write")
	}

	rec := op.cancelServiceJob(jobID)
	if rec.Code != http.StatusConflict || problemType(t, rec) != "job_past_scan" {
		t.Fatalf("cancel: %d %s, want 409 job_past_scan", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "The check is over and the change is being made, so it can't be stopped now.") {
		t.Errorf("cancel answer = %s, want the sentence of the refusal", rec.Body)
	}
	release()
	if _, err := f.jobHub.Wait(testsupport.Context(t), jobID); err != nil {
		t.Fatal(err)
	}
	wantServiceJob(t, op, jobID, jobs.JobDone)
	if ups := f.fake.ServiceUpdates(); len(ups) != 1 {
		t.Errorf("service updates = %d, want the edit written once", len(ups))
	}
}

// flipGate is a gate whose environment stops being checked while a job of a service write runs: the job reads the policy a
// second time, and by then a person has cancelled it and the environment is no longer gated.
type flipGate struct {
	*stackopstest.FakeScanGate
	hub *jobs.Hub
}

func (g *flipGate) Policy(ctx context.Context, envID string) stackops.GatePolicy {
	running := g.hub.List(func(j jobs.Job) bool { return j.Kind == "service_write" && j.State == jobs.JobRunning })
	if len(running) == 0 {
		return g.FakeScanGate.Policy(ctx, envID)
	}
	for _, j := range running {
		_ = g.hub.Cancel(j.ID)
	}
	return stackops.GatePolicy{Skip: stackops.SkipScanningOff}
}

// A job that was cancelled and then finds the environment is not checked any more stops too: the skip path of the scan step
// honours the cancel as the checked path does.
func TestServiceGateCancelledJobStopsOnTheSkipPath(t *testing.T) {
	t.Parallel()
	base := stackopstest.NewFakeScanGate()
	gate := &flipGate{FakeScanGate: base}
	f, e := gatedServiceEnvTuned(t, nil, func(f *envFix) {
		f.scanGate = gate
		gate.hub = f.jobHub
	}, editableService(nil))
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })

	jobID := waitServiceJob(t, f, op.apply("svc-api", body))

	ans := wantServiceJob(t, op, jobID, jobs.JobPartial)
	if scan := ans.item("scan"); scan == nil || scan.State != jobs.ItemCancelled || scan.Code != jobs.CodeCancelled ||
		scan.Message != "Cancelled while the image was being checked. Nothing was changed." {
		t.Errorf("scan item = %+v, want cancelled with cancelled and the person's sentence", scan)
	}
	if ups := f.fake.ServiceUpdates(); len(ups) != 0 {
		t.Errorf("service updates = %+v, want none: the job was cancelled", ups)
	}
}

// WR-03 of the gap review: the audit row of a cancelled job names who cancelled it when that is not the person who started it.
func TestServiceGateCancelledByIsAuditedWhenItIsNotTheStarter(t *testing.T) {
	t.Parallel()
	for _, row := range []struct{ name, canceller, want string }{
		{"another operator", "operator-2", "operator-2"},
		{"the starter", "operator-1", ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			gate := stackopstest.NewFakeScanGate()
			gate.Verdict.Outcome = stackops.GateCancelled
			f, e := gatedServiceEnvOf(t, gate, nil, engineHolding([]string{editNewImage}, editableService(nil)))
			reached, release := blockAtJudge(t, gate)
			starter := f.caller(t, e, "operator-1", "operator")
			canceller := starter
			if row.canceller != "operator-1" {
				canceller = f.caller(t, e, row.canceller, "operator")
			}
			_, body := starter.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })
			jobID := jobIDOf(t, starter.apply("svc-api", body))
			awaitJudge(t, reached)

			if rec := canceller.cancelServiceJob(jobID); rec.Code != http.StatusAccepted {
				t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
			}
			release()
			if _, err := f.jobHub.Wait(testsupport.Context(t), jobID); err != nil {
				t.Fatal(err)
			}

			rows := f.serviceAudits(t)
			if len(rows) != 1 || rows[0].Reason != jobs.CodeCancelled {
				t.Fatalf("audit rows = %+v, want one cancelled failure", rows)
			}
			got, has := rows[0].Details["cancelledBy"]
			if got != row.want || has != (row.want != "") {
				t.Errorf("details = %v, want cancelledBy %q", rows[0].Details, row.want)
			}
		})
	}
}

// IN-01 of the gap review: a panic in the job (here, in the gate) still removes what the gate pulled, writes the audit row and
// frees the lock, as every other ending does; the server does not go down with it.
func TestServiceGateAPanicInTheJobRemovesThePullAndAudits(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	gate.OnJudge = func(req stackops.GateRequest) {
		if pulled, err := req.Pull(testsupport.Context(t), e.ID, req.Images[0].Ref); err != nil || !pulled {
			t.Errorf("pull = %v, %v, want the image pulled: the node lacked it", pulled, err)
		}
		panic("the gate broke")
	}
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })

	jobID := waitServiceJob(t, f, op.apply("svc-api", body))

	ans := wantServiceJob(t, op, jobID, jobs.JobPartial)
	if scan := ans.item("scan"); scan == nil || scan.State != jobs.ItemFailed {
		t.Errorf("scan item = %+v, want failed", scan)
	}
	if it := ans.item("service"); it == nil || it.State != jobs.ItemSkipped {
		t.Errorf("service item = %+v, want skipped", it)
	}
	if got := imageDeletes(f); len(got) != 1 || strings.Contains(got[0], "force") {
		t.Errorf("image deletes = %v, want the pulled name removed once, without force", got)
	}
	if ups := f.fake.ServiceUpdates(); len(ups) != 0 {
		t.Errorf("service updates = %+v, want none", ups)
	}
	if rows := f.serviceAudits(t); len(rows) != 1 || rows[0].Action != audit.ActionServiceUpdated || rows[0].Result != "failure" {
		t.Errorf("audit rows = %+v, want one service.updated failure", rows)
	}
	if _, held := f.stackLocks.Held(e.ID); held {
		t.Error("the environment's lock is still held after the job")
	}
}

// WR-06 of the gap review: the lock a stack's page shows while a service write, an image update or an ingress change holds the
// environment names the workload when there is one, and no stack, so the page can word it without a link to a stack that is not
// there.
func TestLockBodyOfAHolderThatIsNotAStack(t *testing.T) {
	t.Parallel()
	for _, h := range []struct {
		kind, workload, want string
	}{
		{stackops.HolderKindServiceWrite, "api", "api"},
		{stackops.HolderKindImageUpdate, "web", "web"},
		{stackops.HolderKindIngress, "", ""},
	} {
		t.Run(h.kind, func(t *testing.T) {
			t.Parallel()
			f, e := stackEnv(t, nil)
			admin := f.caller(t, e, "envadmin-1", "admin")
			viewer := f.caller(t, e, "viewer-1", "viewer")
			alpha := newStack(t, admin, "alpha")
			release, _, ok := f.stackLocks.TryAcquire(e.ID, stackops.Holder{Kind: h.kind, Workload: h.workload, JobID: "job-7", By: "ada"})
			if !ok {
				t.Fatal("the lock was not free")
			}
			t.Cleanup(release)

			rec := viewer.do(http.MethodGet, "stacks/"+alpha.ID, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("get stack: %d %s", rec.Code, rec.Body)
			}
			lock := answerOf[struct {
				Lock *struct {
					lockAnswer
					Workload string `json:"workload"`
				} `json:"lock"`
			}](t, rec).Lock
			if lock == nil || lock.Kind != h.kind || lock.StackID != "" || lock.StackName != "" || lock.Workload != h.want || lock.JobID != "job-7" {
				t.Fatalf("lock = %+v, want kind %s, no stack and workload %q", lock, h.kind, h.want)
			}
		})
	}
	t.Run("a stack operation names no workload", func(t *testing.T) {
		t.Parallel()
		f, e := stackEnv(t, nil)
		admin := f.caller(t, e, "envadmin-1", "admin")
		alpha := newStack(t, admin, "alpha")
		release, _, ok := f.stackLocks.TryAcquire(e.ID, stackops.Holder{StackID: alpha.ID, StackName: "alpha", Kind: "deploy", JobID: "j", By: "ada"})
		if !ok {
			t.Fatal("the lock was not free")
		}
		t.Cleanup(release)
		if raw := admin.do(http.MethodGet, "stacks/"+alpha.ID, "").Body.String(); strings.Contains(raw, "workload") {
			t.Errorf("a deploy's lock body names a workload: %s", raw)
		}
	})
}
