// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// startAgain starts a server on a data directory that serveOn has already been run on, and signs that run's admin in. It
// is how a test of the job record starts TierPlan a second time: serveOn makes its admin on every call.
func startAgain(t *testing.T, dir string) *served {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	return startOn(t, dir, context.Background(), ctx, cancel)
}

// startSignalled is startAgain with one context for building the server and for running it, as main has its signal context:
// cancelling it is how the process is told to stop.
func startSignalled(t *testing.T, dir string) (*served, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	return startOn(t, dir, ctx, ctx, cancel), ctx
}

func startOn(t *testing.T, dir string, build, run context.Context, cancel context.CancelFunc) *served {
	t.Helper()
	t.Cleanup(cancel)
	cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": dir})
	srv, err := Build(build, cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &served{t: t, srv: srv, base: httpsBase(ln.Addr().String()), client: trustedClient(t, cfg), done: make(chan error, 1), cancel: cancel}
	go func() { s.done <- srv.run(run, ln) }()
	t.Cleanup(func() {
		cancel()
		_ = s.wait()
		_ = srv.Close()
	})
	s.cookie, s.csrf = s.login("oldadmin")
	return s
}

// shutDown stops a served server and closes it, so the data directory is free for the next start.
func (s *served) shutDown() {
	s.t.Helper()
	s.cancel()
	_ = s.wait()
	_ = s.srv.Close()
}

// execSQL runs one statement on the server's database.
func (s *served) execSQL(query string, args ...any) {
	s.t.Helper()
	if _, err := s.srv.Store().Write.Exec(query, args...); err != nil {
		s.t.Fatalf("%s: %v", query, err)
	}
}

// seedMember makes a user who can sign in with the admin's password, holding the role on the environment, or no role
// anywhere when role is empty.
func (s *served) seedMember(name, role, envID string) {
	s.t.Helper()
	if err := s.srv.Store().Q.InsertUser(context.Background(), sqlc.InsertUserParams{
		ID: "id-" + name, Username: name, PasswordHash: adminHash(s.t), CreatedAt: 1, UpdatedAt: 1, PasswordChangedAt: 1,
	}); err != nil {
		s.t.Fatal(err)
	}
	if role != "" {
		s.execSQL(`INSERT INTO role_assignments (id, principal_type, principal_id, role_id, env_id, created_at) VALUES (?, 'user', ?, ?, ?, 1)`,
			"ra-"+name, "id-"+name, role, envID)
	}
}

// endedJob starts a job on the server's hub and waits for it to end.
func (s *served) endedJob(spec jobs.Spec, run func(context.Context, *jobs.Reporter)) jobs.Job {
	s.t.Helper()
	job, err := s.srv.jobs.Start(spec, run)
	if err != nil {
		s.t.Fatalf("start a %s job: %v", spec.Kind, err)
	}
	ended, err := s.srv.jobs.Wait(testsupport.Context(s.t), job.ID)
	if err != nil {
		s.t.Fatalf("wait for the %s job: %v", spec.Kind, err)
	}
	return ended
}

// readJob is GET /api/jobs/{id} with the session cookie.
func (s *served) readJob(id string, cookie *http.Cookie) (int, []byte) {
	s.t.Helper()
	code, body, _ := s.raw(http.MethodGet, "/api/jobs/"+id, "", cookie, "", nil)
	return code, body
}

// readJobAnswer is the part of the unified route's body these tests read.
type readJobAnswer struct {
	State      string `json:"state"`
	CreatedAt  string `json:"createdAt"`
	FinishedAt string `json:"finishedAt"`
	Items      []struct {
		ID     string            `json:"id"`
		State  string            `json:"state"`
		Code   string            `json:"code"`
		Result map[string]string `json:"result"`
	} `json:"items"`
}

func decodeJob(t *testing.T, code int, body []byte) readJobAnswer {
	t.Helper()
	var a readJobAnswer
	if code != http.StatusOK || json.Unmarshal(body, &a) != nil {
		t.Fatalf("read the job: %d %s, want 200", code, body)
	}
	return a
}

// A job that ended on one run of the server answers the same on the next one, with its result, and under the same rules
// of who may see it and what of it (JOB-01, D-01, D-02).
func TestJobSurvivesARestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() + "/data"
	first := serveOn(t, dir)
	first.execSQL(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-j', 'agent', 'Jobs env', '', 1, 1, 1)`)
	first.seedMember("viewer", "viewer", "env-j")
	first.seedMember("outsider", "", "")

	job := first.endedJob(jobs.Spec{
		Kind: "service_write", EnvID: "env-j", Owner: "user:id-oldadmin",
		Meta:  map[string]string{"request": "not-for-the-database"},
		Items: []jobs.ItemSpec{{ID: "i1", Label: "web", Kind: "service"}},
	}, func(_ context.Context, r *jobs.Reporter) {
		r.Finish("i1", jobs.ItemDone, "", "", map[string]string{"serviceId": "svc-1", "problem": `{"status":409}`, "body": `{"id":"svc-1"}`})
	})
	empty := first.endedJob(jobs.Spec{Kind: "pull", EnvID: "env-j", Owner: "user:id-oldadmin"}, func(context.Context, *jobs.Reporter) {})

	code, before := first.readJob(job.ID, first.cookie)
	decodeJob(t, code, before)
	code, emptyBefore := first.readJob(empty.ID, first.cookie)
	decodeJob(t, code, emptyBefore)
	first.shutDown()

	second := startAgain(t, dir)
	code, after := second.readJob(job.ID, second.cookie)
	got := decodeJob(t, code, after)
	if string(after) != string(before) {
		t.Errorf("after the restart the job reads\n%s\nwant\n%s", after, before)
	}
	if got.State != jobs.JobDone || got.CreatedAt == "" || got.FinishedAt == "" {
		t.Errorf("state %q, createdAt %q, finishedAt %q, want done with both times", got.State, got.CreatedAt, got.FinishedAt)
	}
	if len(got.Items) != 1 || got.Items[0].State != jobs.ItemDone || got.Items[0].Result["serviceId"] != "svc-1" {
		t.Errorf("items = %+v, want one done item with its result", got.Items)
	}
	code, emptyAfter := second.readJob(empty.ID, second.cookie)
	decodeJob(t, code, emptyAfter)
	if string(emptyAfter) != string(emptyBefore) || !strings.Contains(string(emptyAfter), `"items":[]`) {
		t.Errorf("the job without items reads\n%s\nwant\n%s with an empty list", emptyAfter, emptyBefore)
	}

	outsider, _ := second.login("outsider")
	code, body := second.readJob(job.ID, outsider)
	if code != http.StatusNotFound || !strings.Contains(string(body), "job_not_found") {
		t.Errorf("a user with no role on the environment: %d %s, want 404 job_not_found", code, body)
	}
	viewer, _ := second.login("viewer")
	code, body = second.readJob(job.ID, viewer)
	seen := decodeJob(t, code, body)
	var keys []string
	for k := range seen.Items[0].Result {
		keys = append(keys, k)
	}
	if !slices.Equal(keys, []string{"serviceId"}) {
		t.Errorf("a reader who did not start the service change reads the result keys %v, want serviceId only", keys)
	}
}

// What was running when the process died reads interrupted on the next start, and takes none of its owner's slots (D-06,
// D-07). The rows are written through the job store on a closed server's database, so no hub ever ended them: that is
// what a crash leaves behind.
func TestJobRunningAtACrashReadsInterrupted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir() + "/data"
	first := serveOn(t, dir)
	first.execSQL(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-j', 'agent', 'Jobs env', '', 1, 1, 1)`)
	first.shutDown()

	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	record := jobstore.New(st, nil, slog.New(slog.DiscardHandler))
	const owner = "user:id-oldadmin"
	var crashed []string
	for i := range jobs.DefaultMaxRunningPerUser {
		id := fmt.Sprintf("crashed-%d", i)
		crashed = append(crashed, id)
		if err := record.Started(ctx, jobs.Job{
			ID: id, Kind: "pull", EnvID: "env-j", Owner: owner, State: jobs.JobRunning, CreatedAt: time.Now(),
			Items: []jobs.Item{{ID: "n1", Label: "node one", State: jobs.ItemWaiting}, {ID: "n2", Label: "node two", State: jobs.ItemWaiting}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	second := startAgain(t, dir)
	for _, id := range crashed {
		code, body := second.readJob(id, second.cookie)
		got := decodeJob(t, code, body)
		if got.State != jobs.JobInterrupted || got.FinishedAt == "" || len(got.Items) != 2 {
			t.Errorf("%s: %s, want interrupted with an end and both items", id, body)
			continue
		}
		for _, it := range got.Items {
			if it.State != jobs.ItemFailed || it.Code != jobs.CodeInterrupted {
				t.Errorf("%s: item %s is %q %q, want failed interrupted", id, it.ID, it.State, it.Code)
			}
		}
		if !strings.Contains(string(body), "How far it got is not known.") {
			t.Errorf("%s: no item says how far it got is not known: %s", id, body)
		}
	}

	// Caps are counted from the hub, so every slot is free: five start, and only the sixth is refused.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	parked := func(ctx context.Context, _ *jobs.Reporter) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	spec := jobs.Spec{Kind: "pull", EnvID: "env-j", Owner: owner, Items: []jobs.ItemSpec{{ID: "n1", Label: "node one"}}}
	for i := range jobs.DefaultMaxRunningPerUser {
		if _, err := second.srv.jobs.Start(spec, parked); err != nil {
			t.Fatalf("start %d after the crash: %v", i+1, err)
		}
	}
	if _, err := second.srv.jobs.Start(spec, parked); !errors.Is(err, jobs.ErrTooMany) {
		t.Errorf("the sixth start = %v, want ErrTooMany", err)
	}
}

// The token's cap is counted from the hub like the owner's (D-07): three rows of one token that were running when the
// process died take none of its slots on the next start.
func TestJobRunningAtACrashLeavesTheTokenItsSlots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir() + "/data"
	first := serveOn(t, dir)
	first.execSQL(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-j', 'agent', 'Jobs env', '', 1, 1, 1)`)
	first.shutDown()

	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	record := jobstore.New(st, nil, slog.New(slog.DiscardHandler))
	const owner, tokenID = "user:id-oldadmin", "tok-1"
	for i := range jobs.DefaultMaxRunningPerToken {
		if err := record.Started(ctx, jobs.Job{
			ID: fmt.Sprintf("crashed-%d", i), Kind: "pull", EnvID: "env-j", Owner: owner, TokenID: tokenID,
			State: jobs.JobRunning, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	second := startAgain(t, dir)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	parked := func(ctx context.Context, _ *jobs.Reporter) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	asToken := jobs.WithRequest(ctx, &jobs.Request{TokenID: tokenID})
	spec := jobs.Spec{Kind: "pull", EnvID: "env-j", Owner: owner, Items: []jobs.ItemSpec{{ID: "n1", Label: "node one"}}}
	for i := range jobs.DefaultMaxRunningPerToken {
		if _, err := second.srv.jobs.StartFor(asToken, spec, parked); err != nil {
			t.Fatalf("start %d of the token after the crash: %v", i+1, err)
		}
	}
	if _, err := second.srv.jobs.StartFor(asToken, spec, parked); !errors.Is(err, jobs.ErrTooManyForToken) {
		t.Errorf("the fourth start of the token = %v, want ErrTooManyForToken", err)
	}
}

// A stop signal cuts off what is running, and the next start reads it as interrupted with what had finished left as it was
// (D-06, D-43). One job here is ended by its manager, which ends on the signal context before anything closes the job hub,
// as the certificate managers do; the other runs until the hub closes it.
func TestJobRunningAtACleanStopReadsInterrupted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() + "/data"
	first := serveOn(t, dir)
	first.execSQL(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-j', 'agent', 'Jobs env', '', 1, 1, 1)`)
	first.shutDown()

	server, signal := startSignalled(t, dir)
	spec := jobs.Spec{
		Kind: "pull", EnvID: "env-j", Owner: "user:id-oldadmin",
		Items: []jobs.ItemSpec{{ID: "n1", Label: "node one"}, {ID: "n2", Label: "node two"}},
	}
	// park finishes the first item and runs the second until the given channel closes.
	park := func(until func(context.Context) <-chan struct{}) (jobs.Job, <-chan struct{}) {
		ready := make(chan struct{})
		job, err := server.srv.jobs.Start(spec, func(ctx context.Context, r *jobs.Reporter) {
			r.Finish("n1", jobs.ItemDone, "", "", map[string]string{"digest": "sha256:1"})
			r.Update("n2", func(it *jobs.Item) { it.State = jobs.ItemRunning })
			close(ready)
			select {
			case <-until(ctx):
				r.Finish("n2", jobs.ItemCancelled, jobs.CodeCancelled, "Cancelled.", nil)
			case <-ctx.Done():
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		return job, ready
	}
	byManager, managerReady := park(func(context.Context) <-chan struct{} { return signal.Done() })
	byClose, closeReady := park(func(context.Context) <-chan struct{} { return nil })
	testsupport.Await(t, "the run a manager ends", managerReady)
	testsupport.Await(t, "the run the hub ends", closeReady)

	server.cancel()
	// The first job has ended before the server closes its hub: only the signal says that the server is stopping.
	ended, err := server.srv.jobs.Wait(testsupport.Context(t), byManager.ID)
	if err != nil || ended.State != jobs.JobInterrupted {
		t.Errorf("the job a manager ended on the signal = %q (%v), want interrupted", ended.State, err)
	}
	server.shutDown()

	next := startAgain(t, dir)
	for name, job := range map[string]jobs.Job{"ended by its manager": byManager, "ended by Close": byClose} {
		code, body := next.readJob(job.ID, next.cookie)
		got := decodeJob(t, code, body)
		if got.State != jobs.JobInterrupted || got.FinishedAt == "" || len(got.Items) != 2 {
			t.Errorf("%s: %s, want interrupted with an end and both items", name, body)
			continue
		}
		if it := got.Items[0]; it.State != jobs.ItemDone || it.Result["digest"] != "sha256:1" {
			t.Errorf("%s: the finished item reads %+v, want done with its result", name, it)
		}
		if it := got.Items[1]; it.State != jobs.ItemFailed || it.Code != jobs.CodeInterrupted {
			t.Errorf("%s: the running item reads %q %q, want failed interrupted", name, it.State, it.Code)
		}
	}
}

// A start purges what is older than the record keeps, before anything is served (D-04): a job that ended eight days ago is
// no longer there, and one that ended six days ago still is.
func TestOldJobIsGoneAfterAStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir() + "/data"
	first := serveOn(t, dir)
	first.execSQL(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-j', 'agent', 'Jobs env', '', 1, 1, 1)`)
	first.shutDown()

	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	record := jobstore.New(st, nil, slog.New(slog.DiscardHandler))
	for id, days := range map[string]int{"eight-days": 8, "six-days": 6} {
		at := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
		if err := record.Started(ctx, jobs.Job{
			ID: id, Kind: "pull", EnvID: "env-j", Owner: "user:id-oldadmin", State: jobs.JobDone, CreatedAt: at, FinishedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	second := startAgain(t, dir)
	code, body := second.readJob("eight-days", second.cookie)
	if code != http.StatusNotFound || !strings.Contains(string(body), "job_not_found") {
		t.Errorf("a job that ended eight days ago: %d %s, want 404 job_not_found", code, body)
	}
	code, body = second.readJob("six-days", second.cookie)
	decodeJob(t, code, body)
}
