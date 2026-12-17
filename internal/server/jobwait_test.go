// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A wait on a job holds its request open for up to 50 seconds. A stop releases it at once with the job as it stands, so serve
// returns without waiting out its shutdown budget, and the stop does not cancel the job (Phase 43, D-16, D-28, T-43-24).
func TestServeReleasesAJobWaitOnShutdown(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{Hostname: "node-1"})
	cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data", "DOCKER_HOST": "unix://" + fake.SocketPath()})
	srv, err := Build(context.Background(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	const password = "correct horse battery"
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tx, err := srv.Store().Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixNano()
	if err := srv.Store().Q.WithTx(tx).InsertUser(ctx, sqlc.InsertUserParams{
		ID: "u1", Username: "admin", PasswordHash: hash, CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := rbac.GrantInstanceAdminTx(ctx, tx, srv.Store().Q, "u1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// A job of the signed-in user that runs until its own context ends. A session owner needs no environment (D-23).
	job, err := srv.jobs.Start(jobs.Spec{Kind: "pull", EnvID: "env-1", Owner: "user:u1", Items: []jobs.ItemSpec{{ID: "i1", Label: "one"}}},
		func(ctx context.Context, rep *jobs.Reporter) {
			<-ctx.Done()
			rep.Finish("i1", jobs.ItemDone, "", "", nil)
		})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := httpsBase(ln.Addr().String())
	sctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- srv.serve(sctx, ln) }()
	client := trustedClient(t, cfg)

	loginReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/auth/login", strings.NewReader(`{"username":"admin","password":"`+password+`"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := client.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	defer loginResp.Body.Close()
	loginStatus, loginCookies := loginResp.StatusCode, loginResp.Cookies()
	if loginStatus != http.StatusOK || len(loginCookies) != 1 {
		t.Fatalf("login = %d", loginStatus)
	}

	type answer struct {
		status   int
		location string
		body     []byte
		err      error
	}
	got := make(chan answer, 1)
	go func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/jobs/"+job.ID+"?wait=true&timeout=50", nil)
		req.AddCookie(loginCookies[0])
		resp, err := client.Do(req)
		if err != nil {
			got <- answer{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		got <- answer{status: resp.StatusCode, location: resp.Header.Get("Location"), body: b, err: err}
	}()
	// testsupport: external, the handler opens the wait on the server's own goroutine and signals nothing
	testsupport.WaitFor(t, "the wait to be open", func() bool { return srv.jobWaits.Held() == 1 })

	stop()
	select {
	case err := <-done:
		// A shutdown that had to wait out shutdownTimeout for the open wait returns "graceful shutdown: context deadline exceeded".
		if err != nil {
			t.Fatalf("serve returned %v with a wait open, want a clean shutdown that did not wait for the wait", err)
		}
	case <-time.After(testsupport.Deadline):
		t.Fatal("serve did not return with a wait open")
	}

	a := testsupport.Await(t, "the answer of the released wait", got)
	if a.err != nil {
		t.Fatalf("the released wait: %v", a.err)
	}
	var body struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(a.body, &body); err != nil {
		t.Fatalf("decode %s: %v", a.body, err)
	}
	if a.status != http.StatusAccepted || a.location != "/api/jobs/"+job.ID || body.ID != job.ID || body.State != "running" {
		t.Fatalf("the released wait = %d (Location %q) %s, want 202 with /api/jobs/%s and the job running", a.status, a.location, a.body, job.ID)
	}
	// The stop released the wait and nothing else: the job runs until the server's Close.
	if j, ok := srv.jobs.Get(job.ID); !ok || j.State != jobs.JobRunning {
		t.Errorf("after the stop the job is %+v (found %v), want running", j, ok)
	}
}
