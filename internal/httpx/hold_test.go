// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/rbac"
)

const (
	holdShellPath = "/api/env/env-on/shell-sessions/s1/ws"
	holdRefsPath  = "/api/env/env-on/git/repos/r1/refs"
	holdTreePath  = "/api/env/env-on/git/repos/r1/tree"
)

// holdRoutes adds to the fixture's router one route of every kind the gate has to know, all answered
// by h. The named reads are mounted at the paths the production router uses.
func holdRoutes(r *Router, h http.HandlerFunc) {
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		r.Guarded(m, "/api/things", rbac.Public, h)
	}
	r.Guarded(http.MethodGet, "/api/things", rbac.Public, h)
	r.Guarded(http.MethodPost, "/api/auth/login", rbac.Public, h)
	r.Guarded(http.MethodPost, "/api/auth/logout", rbac.Public, h)
	r.Guarded(http.MethodGet, "/api/version", rbac.Public, h)
	r.Guarded(http.MethodGet, "/api/events", rbac.Public, h)
	r.Exempt(http.MethodPost, "/hooks/git/{token}", h)
	r.Exempt(http.MethodGet, "/setup", h)
	r.Exempt(http.MethodGet, "/readyz", h)
	r.AgentConnect(h)
	r.IngressConnect(h)
	r.Guarded(http.MethodGet, "/api/env/{envId}/shell-sessions/{sessionId}/ws", rbac.Require(rbac.PermContainersExec), h)
	r.Guarded(http.MethodGet, "/api/env/{envId}/git/repos/{repoId}/refs", rbac.Require(rbac.PermStacksCreate), h)
	r.Guarded(http.MethodGet, "/api/env/{envId}/git/repos/{repoId}/tree", rbac.Require(rbac.PermStacksCreate), h)
}

// newHoldFixture is the fixture's router with a gate, those routes and a web UI. reached counts the
// requests that got to one of the handlers added here.
func newHoldFixture(t *testing.T) (f *fixture, h *Hold, reached *atomic.Int32) {
	t.Helper()
	h, reached = NewHold(), &atomic.Int32{}
	f = newFixture(t, func(o *Options) {
		o.Hold = h
		o.Fallback = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("spa")) })
	})
	holdRoutes(f.r, func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		_, _ = w.Write([]byte("done"))
	})
	return f, h, reached
}

// spyBody counts the reads of a request body.
type spyBody struct{ reads atomic.Int32 }

func (b *spyBody) Read([]byte) (int, error) { b.reads.Add(1); return 0, io.EOF }

func (b *spyBody) Close() error { return nil }

func wantRefused(t *testing.T, name string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("%s: status = %d, want 503; %s", name, rec.Code, rec.Body)
		return
	}
	if got := problemType(t, rec); got != "updating" {
		t.Errorf("%s: problem type = %q, want updating", name, got)
	}
	var p struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Errorf("%s: %v", name, err)
	}
	if !strings.Contains(p.Detail, "being updated") || !strings.Contains(p.Detail, "nothing was done") {
		t.Errorf("%s: detail = %q, want it to say that TierPlan is being updated and nothing was done", name, p.Detail)
	}
	if got := rec.Header().Get("Retry-After"); got != "15" {
		t.Errorf("%s: Retry-After = %q, want 15", name, got)
	}
	if got := rec.Header().Get("X-TierPlan-Updating"); got != "1" {
		t.Errorf("%s: X-TierPlan-Updating = %q, want 1", name, got)
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("%s: the refusal carries no security headers", name)
	}
}

// TestHoldRefusesChanges: while changes are held, every request that is not GET, HEAD or OPTIONS is
// refused before anything reads it or carries it out, sign-in, sign-out and git webhooks included
// (D-10, D-12).
func TestHoldRefusesChanges(t *testing.T) {
	f, h, reached := newHoldFixture(t)
	handler := f.r.Handler()
	cases := []struct{ method, path string }{
		{http.MethodPost, "/api/things"},
		{http.MethodPut, "/api/things"},
		{http.MethodPatch, "/api/things"},
		{http.MethodDelete, "/api/things"},
		{http.MethodPost, "/hooks/git/x"},
		{http.MethodPost, "/setup"},
		{http.MethodPost, "/api/auth/login"},
		{http.MethodPost, "/api/auth/logout"},
		{http.MethodPost, "/api/public"},
		{http.MethodPut, "/api/settings"},
		{http.MethodPost, "/nowhere"},
		{http.MethodTrace, "/api/things"},
	}

	// Before the hold the registered ones are carried out, so "not reached" below means something.
	for _, c := range cases[:8] {
		if c.path == "/setup" {
			continue // a GET-only page: there is no handler for a POST
		}
		before := reached.Load()
		if rec := do(handler, c.method, c.path); rec.Code != http.StatusOK || reached.Load() != before+1 {
			t.Fatalf("%s %s before the hold: status = %d, reached = %d", c.method, c.path, rec.Code, reached.Load()-before)
		}
	}

	h.Begin()
	if !h.Held() {
		t.Error("Held() = false after Begin")
	}
	before := reached.Load()
	for _, c := range cases {
		body := &spyBody{}
		rec := do(handler, c.method, c.path, as("admin-user"), header("Origin", publicOrigin),
			header("Content-Type", "application/json"), func(r *http.Request) { r.Body = body })
		wantRefused(t, c.method+" "+c.path, rec)
		if n := body.reads.Load(); n != 0 {
			t.Errorf("%s %s: the body was read %d times", c.method, c.path, n)
		}
	}
	if n := reached.Load() - before; n != 0 {
		t.Errorf("%d held requests reached a handler", n)
	}
	// The database may be thrown away: a refusal writes nothing into it.
	if got := f.audit.all(); len(got) != 0 {
		t.Errorf("a refused change wrote audit rows: %+v", got)
	}

	// A token in the URL is refused first, and that answer says that TierPlan is being updated too.
	rec := do(handler, http.MethodPost, "/api/things?t="+tokenQueryValue)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("X-TierPlan-Updating") != "1" {
		t.Errorf("token in the query while held: status = %d, header = %q", rec.Code, rec.Header().Get("X-TierPlan-Updating"))
	}
}

// TestHoldRefusesTheNamedReads: the GET requests that change something are refused like a change
// (D-12, D-67), however the path is spelled for the router.
func TestHoldRefusesTheNamedReads(t *testing.T) {
	f, h, reached := newHoldFixture(t)
	handler := f.r.Handler()
	named := []string{
		"/agent/connect", "/ingress/connect", holdShellPath, holdRefsPath, holdTreePath,
		// chi routes on the escaped path, where %2F is part of a segment and not a separator.
		"/api/env/env-on/git/repos/a%2Fb/refs",
		"/api/env/env-on/shell-sessions/a%2Fb/ws",
	}
	for _, p := range named {
		before := reached.Load()
		if rec := do(handler, http.MethodGet, p, as("admin-user")); rec.Code != http.StatusOK || reached.Load() != before+1 {
			t.Fatalf("GET %s before the hold: status = %d, reached = %d", p, rec.Code, reached.Load()-before)
		}
	}
	h.Begin()
	before := reached.Load()
	for _, p := range named {
		wantRefused(t, "GET "+p, do(handler, http.MethodGet, p, as("admin-user"), header("Upgrade", "websocket"), header("Connection", "Upgrade")))
	}
	if n := reached.Load() - before; n != 0 {
		t.Errorf("%d held reads reached a handler", n)
	}
	// Paths that only look like one of them are not held.
	for _, p := range []string{"/agent/connected", "/api/env/env-on/git/repos/r1", "/api/env/env-on/git/repos/r1/refs/more"} {
		if rec := do(handler, http.MethodGet, p, as("admin-user")); rec.Code == http.StatusServiceUnavailable {
			t.Errorf("GET %s is held, and is not one of the named reads", p)
		}
	}
}

// The list of what an update covers reaches every host, so a held server refuses it, and no Drain waits for it: an
// update's own start must not stand behind a slow host's answer. The progress of an update beside it reads the database
// alone and is served (D-31).
func TestRolloutPlanIsHeld(t *testing.T) {
	const progress, list = "/api/settings/self-update/rollout", "/api/settings/self-update/rollout/plan"
	h := NewHold()
	f := newFixture(t, func(o *Options) { o.Hold = h })
	var reached atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	answer := func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		if r.URL.Query().Has("block") {
			entered <- struct{}{}
			<-release
		}
		_, _ = w.Write([]byte("done"))
	}
	f.r.Guarded(http.MethodGet, progress, rbac.Public, http.HandlerFunc(answer))
	f.r.Guarded(http.MethodGet, list, rbac.Public, http.HandlerFunc(answer))
	handler := f.r.Handler()

	done := make(chan struct{})
	go func() {
		defer close(done)
		do(handler, http.MethodGet, list+"?block=1", as("admin-user"))
	}()
	// wall-clock: only bounds a test that would else hang.
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the list did not reach its handler")
	}
	if err := drainNow(h, 0); err != nil {
		t.Errorf("Drain with a list being made = %v, want nil: it is not waited for", err)
	}
	close(release)
	<-done

	h.Begin()
	before := reached.Load()
	wantRefused(t, "GET "+list, do(handler, http.MethodGet, list, as("admin-user")))
	if n := reached.Load() - before; n != 0 {
		t.Errorf("the held list reached its handler %d times", n)
	}
	if rec := do(handler, http.MethodGet, progress, as("admin-user")); rec.Code != http.StatusOK {
		t.Errorf("GET %s while held: status = %d, want 200", progress, rec.Code)
	}
}

// TestHoldServesReads: every other GET, HEAD and OPTIONS, the probes, the version and the web UI
// answer as they did, with the header (D-13, D-70).
func TestHoldServesReads(t *testing.T) {
	f, h, _ := newHoldFixture(t)
	handler := f.r.Handler()
	cases := []struct{ method, path string }{
		{http.MethodGet, "/api/things"},
		{http.MethodGet, "/api/public"},
		{http.MethodGet, "/api/me"},
		{http.MethodGet, "/api/audit"},
		{http.MethodGet, "/api/env/env-on/containers"},
		{http.MethodGet, "/api/events"},
		{http.MethodGet, "/api/stream"},
		{http.MethodGet, "/api/version"},
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/readyz"},
		{http.MethodGet, "/setup"},
		{http.MethodGet, "/"},
		{http.MethodGet, "/some/spa/page"},
		{http.MethodGet, "/api/nowhere"},
		{http.MethodHead, "/healthz"},
		{http.MethodHead, "/some/spa/page"},
		{http.MethodOptions, "/api/things"},
		{http.MethodOptions, "/some/spa/page"},
	}
	type answer struct {
		code int
		body string
	}
	before := make([]answer, len(cases))
	for i, c := range cases {
		rec := do(handler, c.method, c.path, as("admin-user"))
		if got := rec.Header().Get("X-TierPlan-Updating"); got != "" {
			t.Errorf("%s %s before the hold carries the header", c.method, c.path)
		}
		before[i] = answer{rec.Code, rec.Body.String()}
	}
	h.Begin()
	for i, c := range cases {
		rec := do(handler, c.method, c.path, as("admin-user"))
		if got := (answer{rec.Code, rec.Body.String()}); got != before[i] {
			t.Errorf("%s %s while held = %d %q, want %d %q", c.method, c.path, got.code, got.body, before[i].code, before[i].body)
		}
		if got := rec.Header().Get("X-TierPlan-Updating"); got != "1" {
			t.Errorf("%s %s while held: X-TierPlan-Updating = %q, want 1", c.method, c.path, got)
		}
	}
}

// TestHoldLift: after Lift everything is as before; a router without a gate and one whose gate never
// began change nothing.
func TestHoldLift(t *testing.T) {
	check := func(name string, handler http.Handler, reached *atomic.Int32) {
		t.Helper()
		for _, c := range []struct{ method, path string }{
			{http.MethodPost, "/api/things"},
			{http.MethodGet, "/api/things"},
			{http.MethodGet, "/agent/connect"},
			{http.MethodGet, holdRefsPath},
		} {
			before := reached.Load()
			rec := do(handler, c.method, c.path, as("admin-user"))
			if rec.Code != http.StatusOK || reached.Load() != before+1 {
				t.Errorf("%s: %s %s: status = %d, reached = %d", name, c.method, c.path, rec.Code, reached.Load()-before)
			}
			if got := rec.Header().Get("X-TierPlan-Updating"); got != "" {
				t.Errorf("%s: %s %s carries the header", name, c.method, c.path)
			}
		}
	}

	f, h, reached := newHoldFixture(t)
	if h.Held() {
		t.Error("a new gate is held")
	}
	check("never began", f.r.Handler(), reached)

	h.Begin()
	wantRefused(t, "while held", do(f.r.Handler(), http.MethodPost, "/api/things"))
	h.Lift()
	if h.Held() {
		t.Error("Held() = true after Lift")
	}
	check("lifted", f.r.Handler(), reached)

	var none *Hold
	if none.Held() {
		t.Error("a nil gate is held")
	}
	var bare atomic.Int32
	plain := newFixture(t, func(o *Options) { o.Fallback = http.NotFoundHandler() })
	holdRoutes(plain.r, func(w http.ResponseWriter, _ *http.Request) {
		bare.Add(1)
		_, _ = w.Write([]byte("done"))
	})
	check("no gate", plain.r.Handler(), &bare)
}

// drainNow asks Drain what it counts without waiting: its context is already cancelled.
func drainNow(h *Hold, own int) error {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return h.Drain(ctx, own)
}

// waitChannel is what a waiting Drain waits on, nil when none waits. A Drain that has woken and waits
// again waits on a new one.
func waitChannel(h *Hold) chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ended
}

// waitUntil yields until cond is true. The limit only turns a hang into a failure.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	limit := time.After(30 * time.Second)
	for !cond() {
		select {
		case <-limit:
			t.Fatalf("timed out waiting until %s", what)
		default:
			runtime.Gosched()
		}
	}
}

// TestHoldDrain: Drain returns when the last request that changes something has ended, does not count
// open shells, connections and streams, leaves out the caller's own request, and ends with the
// context's error when the time is up (D-54).
func TestHoldDrain(t *testing.T) {
	h := NewHold()
	f := newFixture(t, func(o *Options) { o.Hold = h })

	// A request with ?block waits until it is let go.
	entered := make(chan struct{})
	release := map[string]chan struct{}{}
	var wg sync.WaitGroup
	holdRoutes(f.r, func(w http.ResponseWriter, r *http.Request) {
		if id := r.URL.Query().Get("block"); id != "" {
			c := release[id]
			entered <- struct{}{}
			<-c
		}
		_, _ = w.Write([]byte("done"))
	})
	// The request that drains is one of those in flight and leaves itself out.
	own := errors.New("not run")
	f.r.Guarded(http.MethodPost, "/api/start", rbac.Public, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		h.Begin()
		own = h.Drain(r.Context(), 1)
	}))
	Register(f.r, huma.Operation{OperationID: "panics", Method: http.MethodPost, Path: "/api/panics"}, rbac.Public,
		func(context.Context, *struct{}) (*echoOut, error) { panic("boom") })
	handler := f.r.Handler()
	open := func(id, method, path string) {
		release[id] = make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			do(handler, method, path+"?block="+id, as("admin-user"))
		}()
		select {
		case <-entered:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s %s did not reach its handler", method, path)
		}
	}
	defer func() {
		for _, c := range release {
			select {
			case <-c:
			default:
				close(c)
			}
		}
		wg.Wait()
	}()

	if err := drainNow(h, 0); err != nil {
		t.Errorf("Drain with nothing in flight = %v", err)
	}

	// Long-lived ones that change nothing by being open are not counted.
	open("shell", http.MethodGet, holdShellPath)
	open("agent", http.MethodGet, "/agent/connect")
	open("ingress", http.MethodGet, "/ingress/connect")
	open("events", http.MethodGet, "/api/events")
	open("read", http.MethodGet, "/api/things")
	if err := drainNow(h, 0); err != nil {
		t.Errorf("Drain with a shell, two connections, a stream and a read open = %v, want nil", err)
	}

	// A change and a read that fetches a git mirror are.
	open("post", http.MethodPost, "/api/things")
	open("tree", http.MethodGet, holdTreePath)
	for own, want := range map[int]error{0: context.Canceled, 1: context.Canceled, 2: nil, 3: nil} {
		if err := drainNow(h, own); !errors.Is(err, want) {
			t.Errorf("Drain(own=%d) with two in flight = %v, want %v", own, err, want)
		}
	}

	// wall-clock: a context that has always been over; nothing waits.
	expired, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	if err := h.Drain(expired, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Drain past its deadline = %v, want DeadlineExceeded", err)
	}

	h.Begin()
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- h.Drain(ctx, 0) }()
	waitUntil(t, "Drain waits", func() bool { return waitChannel(h) != nil })
	first := waitChannel(h)
	close(release["post"])
	// It wakes, sees one more in flight and waits again.
	waitUntil(t, "Drain waits again or returns", func() bool {
		now := waitChannel(h)
		return (now != nil && now != first) || len(done) > 0
	})
	select {
	case err := <-done:
		t.Fatalf("Drain returned %v with a request still in flight", err)
	default:
	}
	close(release["tree"])
	if err := <-done; err != nil {
		t.Errorf("Drain = %v, want nil once the last change has ended", err)
	}

	h.Lift()
	bounded, stopBounded := context.WithTimeout(context.Background(), 30*time.Second)
	defer stopBounded()
	do(handler, http.MethodPost, "/api/start", func(r *http.Request) { *r = *r.WithContext(bounded) })
	// The shell, the connections and the other reads above are still open, and the two changes are done.
	if own != nil {
		t.Errorf("Drain from the only change in flight = %v, want nil", own)
	}

	// A handler that panics is not counted for ever.
	h.Lift()
	do(handler, http.MethodPost, "/api/panics")
	if err := drainNow(h, 0); err != nil {
		t.Errorf("Drain after a handler panicked = %v, want nil", err)
	}
}

// TestHoldBeginAtOnce: a request that arrives while Begin runs is either refused or counted by the
// Drain that follows. None slips between the two.
func TestHoldBeginAtOnce(t *testing.T) {
	const rounds, requests = 100, 32
	for round := range rounds {
		h := NewHold()
		var running, late, served atomic.Int32
		var drained atomic.Bool
		entered := make(chan struct{}, requests)
		release := make(chan struct{})
		handler := h.gate(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			running.Add(1)
			defer running.Add(-1)
			if drained.Load() {
				late.Add(1)
			}
			entered <- struct{}{}
			<-release
			served.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))

		var wg sync.WaitGroup
		var refused atomic.Int32
		for range requests {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if do(handler, http.MethodPost, "/api/things").Code == http.StatusServiceUnavailable {
					refused.Add(1)
				}
			}()
		}
		<-entered // at least one is in before the gate closes
		h.Begin()

		ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
		done := make(chan error, 1)
		go func() {
			err := h.Drain(ctx, 0)
			drained.Store(true)
			if n := running.Load(); n != 0 && err == nil {
				err = errors.New("Drain returned with requests in their handler")
			}
			done <- err
		}()
		waitUntil(t, "Drain waits or returns", func() bool { return waitChannel(h) != nil || len(done) > 0 })
		close(release)
		err := <-done
		stop()
		wg.Wait()

		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if n := late.Load(); n != 0 {
			t.Fatalf("round %d: %d requests reached the handler after Drain returned", round, n)
		}
		if got := served.Load() + refused.Load(); got != requests {
			t.Fatalf("round %d: served %d + refused %d, want %d", round, served.Load(), refused.Load(), requests)
		}
	}
}

// A read that a held server refuses says so where the API is described, as every change does in the guide.
func TestHeldReadsAreDescribedAsHeld(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	described := 0
	for _, read := range heldReads {
		get, there := doc.Paths[read.path]["get"]
		if !there {
			// A connection of an agent or a shell is not in the description of the API.
			continue
		}
		described++
		var op struct {
			Description string `json:"description"`
		}
		if err := json.Unmarshal(get, &op); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(op.Description, "503 "+ProblemUpdating) {
			t.Errorf("GET %s does not say that it answers 503 %s while changes are held", read.path, ProblemUpdating)
		}
	}
	if described < 3 {
		t.Errorf("%d held reads were looked at, want at least 3", described)
	}
}
