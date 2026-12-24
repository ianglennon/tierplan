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
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A start's Idempotency-Key over what happens to the server between two requests: a clean stop, a crash and an offline
// rotation of the master key (plan 49-13, JOB-03: D-17, D-36, D-45). The start is a pull on a local environment whose
// engine is a fake; every server here is given that engine as its Docker host, so none looks for a real one.

// keyedHost is a data directory with a local environment on a fake engine, served and started again.
type keyedHost struct {
	t      *testing.T
	dir    string
	engine *dockertest.Fake
	env    string
	// reached gets one value for each pull the engine is asked for, as it arrives.
	reached <-chan struct{}
}

// newKeyedHost starts the first server on a new data directory and adds the engine as its environment. A pull of the
// engine is held until release, which the end of the test calls too.
func newKeyedHost(t *testing.T) (h *keyedHost, first *served, release func()) {
	t.Helper()
	gate := make(chan struct{})
	release = sync.OnceFunc(func() { close(gate) })
	reached := make(chan struct{}, 4) // more than the pulls of any test here
	h = &keyedHost{t: t, dir: t.TempDir() + "/data", reached: reached, engine: dockertest.NewFake(t, dockertest.FakeConfig{Hostname: "node-1", PullHold: gate,
		OnWrite: func(write string) {
			if strings.HasPrefix(write, "POST /images/create") {
				select {
				case reached <- struct{}{}:
				default:
				}
			}
		}})}
	// Registered after the engine's own cleanup, so it runs before it.
	t.Cleanup(release)
	first = h.serve(true)
	added, err := first.srv.Environments().AddLocal(testsupport.Context(t), audit.SystemCLI, "", false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	h.env = added.ID
	if st, err := first.srv.monitor.AwaitStatus(testsupport.Context(t), h.env, func(st envs.Status) bool { return st.State == envs.StateOnline }); err != nil {
		t.Fatalf("the environment never came online: %+v: %v", st, err)
	}
	return h, first, release
}

// serve builds a server on the directory, runs it and signs the admin in. The first one makes the admin.
func (h *keyedHost) serve(first bool) *served {
	t := h.t
	t.Helper()
	cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": h.dir, "DOCKER_HOST": "unix://" + h.engine.SocketPath()})
	srv, err := Build(context.Background(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if first {
		seedAdmin(t, srv, "oldadmin")
		srv.Instance().Apply("Home lab", "")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &served{t: t, srv: srv, base: httpsBase(ln.Addr().String()), client: trustedClient(t, cfg), done: make(chan error, 1), cancel: cancel}
	go func() { s.done <- srv.run(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		_ = s.wait()
		_ = srv.Close()
	})
	s.cookie, s.csrf = s.login("oldadmin")
	return s
}

// pulls is how many pulls the engine was asked for, by every server together.
func (h *keyedHost) pulls() int {
	n := 0
	for _, w := range h.engine.Writes() {
		if strings.HasPrefix(w, "POST /images/create") {
			n++
		}
	}
	return n
}

type keyedAnswer struct {
	status   int
	replayed bool
	raw      []byte
	JobID    string `json:"jobId"`
	Ref      string `json:"ref"`
	Job      *struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"job"`
}

// pull sends the one pull of these tests with its key.
func (h *keyedHost) pull(s *served) keyedAnswer {
	t := h.t
	t.Helper()
	req, err := http.NewRequestWithContext(testsupport.Context(t), http.MethodPost, s.base+"/api/env/"+h.env+"/images/pull", strings.NewReader(`{"ref":"busybox:1.36.1"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", s.csrf)
	req.Header.Set("Idempotency-Key", "nightly-pull")
	req.AddCookie(s.cookie)
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	a := keyedAnswer{status: resp.StatusCode, replayed: resp.Header.Get("Idempotency-Replayed") == "true", raw: body}
	if err := json.Unmarshal(body, &a); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return a
}

// started sends the pull and requires that it started a job.
func (h *keyedHost) started(s *served) keyedAnswer {
	t := h.t
	t.Helper()
	a := h.pull(s)
	if a.status != http.StatusAccepted || a.replayed || a.JobID == "" {
		t.Fatalf("the start: %d replayed=%v %s, want a 202 of its own", a.status, a.replayed, a.raw)
	}
	return a
}

// assertInterrupted requires the replayed 200 for the job, interrupted.
func assertInterrupted(t *testing.T, a keyedAnswer, id string) {
	t.Helper()
	if a.status != http.StatusOK || !a.replayed || a.JobID != id || a.Job == nil || a.Job.ID != id || a.Job.State != jobs.JobInterrupted {
		t.Fatalf("the repeat: %d replayed=%v %s, want a replayed 200 for %s, interrupted", a.status, a.replayed, a.raw, id)
	}
}

// A clean stop cuts the job off. The same request then answers for that job and starts nothing (D-17).
func TestIdempotencyAfterARestart(t *testing.T) {
	t.Parallel()
	h, first, _ := newKeyedHost(t)
	was := h.started(first)
	testsupport.Await(t, "the pull to reach the engine", h.reached)
	first.shutDown()

	second := h.serve(false)
	got := h.pull(second)
	assertInterrupted(t, got, was.JobID)
	if got.Ref != was.Ref {
		t.Errorf("ref = %q after the restart, want the first answer's %q", got.Ref, was.Ref)
	}
	if n := h.pulls(); n != 1 {
		t.Errorf("the engine was asked %d times, want once", n)
	}
}

// A crash leaves the job's row running and the key with it, with the first answer or without. Either way the same request
// answers for that job, interrupted, and starts nothing (D-19, D-36).
func TestIdempotencyAfterACrash(t *testing.T) {
	t.Parallel()
	for _, answered := range []bool{true, false} {
		name := "before the answer was recorded"
		if answered {
			name = "after the answer was recorded"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, first, _ := newKeyedHost(t)
			was := h.started(first)
			testsupport.Await(t, "the pull to reach the engine", h.reached)
			var items string
			if err := first.srv.Store().Read.QueryRow(`SELECT items FROM jobs WHERE id = ?`, was.JobID).Scan(&items); err != nil {
				t.Fatal(err)
			}
			first.shutDown()

			// What the crash leaves is the row as the start wrote it, which the clean stop has since ended.
			st, err := store.Open(testsupport.Context(t), h.dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Write.Exec(`UPDATE jobs SET state = 'running', finished_at = NULL, items = ? WHERE id = ?`, items, was.JobID); err != nil {
				t.Fatal(err)
			}
			if !answered {
				if _, err := st.Write.Exec(`UPDATE idempotency_keys SET answer = NULL`); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}

			second := h.serve(false)
			got := h.pull(second)
			assertInterrupted(t, got, was.JobID)
			want := ""
			if answered {
				want = was.Ref
			}
			if got.Ref != want {
				t.Errorf("ref = %q, want %q", got.Ref, want)
			}
			if n := h.pulls(); n != 1 {
				t.Errorf("the engine was asked %d times, want once", n)
			}
		})
	}
}

// The master key is rotated with the server stopped. Keys recorded before it are unknown afterwards, so the same request
// is a first one (D-45).
func TestIdempotencyAfterAKeyRotation(t *testing.T) {
	t.Parallel()
	h, first, release := newKeyedHost(t)
	release()
	was := h.started(first)
	if _, err := first.srv.jobs.Wait(testsupport.Context(t), was.JobID); err != nil {
		t.Fatal(err)
	}
	if got := h.pull(first); got.status != http.StatusOK || !got.replayed {
		t.Fatalf("before the rotation: %d %s, want a replayed 200", got.status, got.raw)
	}
	first.shutDown()

	// As `tierplan key rotate` does it, on the stopped directory.
	ctx := testsupport.Context(t)
	v, err := vault.Load("", h.dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, h.dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backup.RotateKey(ctx, st, h.dir, v, audit.SystemCLI); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	second := h.serve(false)
	if st, err := second.srv.monitor.AwaitStatus(testsupport.Context(t), h.env, func(st envs.Status) bool { return st.State == envs.StateOnline }); err != nil {
		t.Fatalf("the environment never came online: %+v: %v", st, err)
	}
	again := h.started(second)
	if again.JobID == was.JobID {
		t.Errorf("the start after the rotation answered the old job %s", was.JobID)
	}
	if _, err := second.srv.jobs.Wait(testsupport.Context(t), again.JobID); err != nil {
		t.Fatal(err)
	}
	if n := h.pulls(); n != 2 {
		t.Errorf("the engine was asked %d times, want twice", n)
	}
	// The new start's key is remembered under the new master key.
	if got := h.pull(second); got.status != http.StatusOK || !got.replayed || got.JobID != again.JobID {
		t.Errorf("repeated after the rotation: %d %s, want a replayed 200 for %s", got.status, got.raw, again.JobID)
	}
}
