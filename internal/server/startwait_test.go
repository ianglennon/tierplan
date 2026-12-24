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
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A start that waits holds a POST open for up to 50 seconds, longer than the server's read timeout of 30. The read timeout
// bounds reading the request, so it must not cut the wait (plan 49-08). The server here is production's with a short read
// timeout, over TLS and HTTP/2.
func TestAStartWaitOutlivesTheReadTimeout(t *testing.T) {
	// Long enough for a TLS handshake on a loaded runner, which the read timeout bounds too.
	const readTimeout = 2 * time.Second

	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	fake := dockertest.NewFake(t, dockertest.FakeConfig{Hostname: "node-1", PullHold: gate})
	t.Cleanup(release)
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
	ctx := testsupport.Context(t)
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

	// /clock reads its body, which the test never sends: it is answered when the server's read timeout cuts that read.
	mux := http.NewServeMux()
	mux.Handle("/", srv.Handler())
	mux.HandleFunc("/clock", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			w.WriteHeader(http.StatusRequestTimeout)
		}
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := newHTTPServer(mux, nil, readTimeout)
	served := make(chan error, 1)
	go func() { served <- hs.Serve(newSniffListener(ln, srv.https, nil)) }()
	tr := &http.Transport{TLSClientConfig: trustedTLSConfig(t, cfg), ForceAttemptHTTP2: true}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		_ = hs.Close()
		<-served
	})
	client := &http.Client{Transport: tr}
	base := httpsBase(ln.Addr().String())

	var cookie *http.Cookie
	var csrf string
	type reply struct {
		status  int
		proto   int
		cookies []*http.Cookie
		body    []byte
		err     error
	}
	// call sends one request as the signed-in admin. It does not fail the test itself, so a goroutine may use it.
	call := func(method, path, body string) reply {
		req, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			return reply{err: err}
		}
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
			req.Header.Set("X-CSRF-Token", csrf)
		}
		resp, err := client.Do(req)
		if err != nil {
			return reply{err: err}
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		return reply{status: resp.StatusCode, proto: resp.ProtoMajor, cookies: resp.Cookies(), body: b, err: err}
	}

	signedIn := call(http.MethodPost, "/api/auth/login", `{"username":"admin","password":"`+password+`"}`)
	var login struct {
		CSRFToken string `json:"csrfToken"`
	}
	if signedIn.err != nil || signedIn.status != http.StatusOK || len(signedIn.cookies) != 1 || json.Unmarshal(signedIn.body, &login) != nil {
		t.Fatalf("login: %d %s (%v)", signedIn.status, signedIn.body, signedIn.err)
	}
	cookie, csrf = signedIn.cookies[0], login.CSRFToken

	added := call(http.MethodPost, "/api/environments", `{"kind":"local"}`)
	var env struct {
		ID string `json:"id"`
	}
	if added.err != nil || added.status/100 != 2 || json.Unmarshal(added.body, &env) != nil || env.ID == "" {
		t.Fatalf("POST /api/environments: %d %s (%v)", added.status, added.body, added.err)
	}
	// testsupport: external, the server's monitor probes the engine on its own goroutine and signals nothing here
	testsupport.WaitFor(t, "the engine to be reachable", func() bool {
		r := call(http.MethodGet, "/api/env/"+env.ID+"/images/pull-targets", "")
		return r.err == nil && r.status == http.StatusOK && strings.Contains(string(r.body), `"reachable":true`)
	})

	got := make(chan reply, 1)
	go func() {
		got <- call(http.MethodPost, "/api/env/"+env.ID+"/images/pull?wait=true&timeout=50", `{"ref":"busybox:1.36.1"}`)
	}()
	// testsupport: external, the handler opens the wait on the server's own goroutine and signals nothing
	testsupport.WaitFor(t, "the wait to be open", func() bool { return srv.jobWaits.Held() == 1 })

	// The server's own read timeout is the clock: the start has been held for longer than it once this is answered.
	unsent, never := io.Pipe()
	t.Cleanup(func() { _ = never.Close() })
	clock, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/clock", unsent)
	if err != nil {
		t.Fatal(err)
	}
	cut, err := client.Do(clock)
	if err != nil {
		t.Fatal(err)
	}
	_ = cut.Body.Close()
	if cut.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("the clock request answered %d, want 408 from the read timeout", cut.StatusCode)
	}
	select {
	case a := <-got:
		t.Fatalf("the start answered before its job ended: %+v %s", a.err, a.body)
	default:
	}

	release()
	a := testsupport.Await(t, "the waiting start's answer", got)
	if a.err != nil {
		t.Fatalf("the waiting start: %v", a.err)
	}
	var ended struct {
		Job struct {
			State string `json:"state"`
		} `json:"job"`
	}
	if a.status != http.StatusOK || json.Unmarshal(a.body, &ended) != nil || ended.Job.State != "done" {
		t.Fatalf("the waiting start = %d %s, want 200 with the job done", a.status, a.body)
	}
	if a.proto != 2 {
		t.Errorf("served over HTTP/%d, want HTTP/2", a.proto)
	}
}
