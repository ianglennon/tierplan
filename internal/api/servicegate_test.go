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
		ID     string            `json:"id"`
		State  string            `json:"state"`
		Code   string            `json:"code"`
		Result map[string]string `json:"result"`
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
	ID     string            `json:"id"`
	State  string            `json:"state"`
	Code   string            `json:"code"`
	Result map[string]string `json:"result"`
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

// waitServiceJob answers a gated write's 202 and waits for its job to end.
func waitServiceJob(t *testing.T, f *envFix, rec *httptest.ResponseRecorder) string {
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
	if _, err := f.jobHub.Wait(testsupport.Context(t), got.JobID); err != nil {
		t.Fatal(err)
	}
	return got.JobID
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
