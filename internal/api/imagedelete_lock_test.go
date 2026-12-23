// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/wire"
)

// A bulk delete of unused images and every other operation on an environment exclude each other (plan 48-07, CLEAN-02,
// D-10). No test waits on time: a delete is stopped inside its first write and let go by the test.

// writeGate stops the first write cfg's daemon receives until letGo is called: inside is closed as that write arrives.
// The daemon must be made or reconfigured with cfg after this.
func writeGate(t *testing.T, cfg *dockertest.FakeConfig) (inside <-chan struct{}, letGo func()) {
	t.Helper()
	arrived, open := make(chan struct{}), make(chan struct{})
	var once sync.Once
	cfg.OnWrite = func(string) {
		once.Do(func() {
			close(arrived)
			<-open
		})
	}
	letGo = sync.OnceFunc(func() { close(open) })
	// A test that fails while the write is held must not leave the daemon waiting on it.
	t.Cleanup(letGo)
	return arrived, letGo
}

// startDelete sends a delete in the background and returns once the gate holds its first write. The answer arrives on
// the channel returned, after the gate is opened.
func startDelete(t *testing.T, inside <-chan struct{}, send func() *httptest.ResponseRecorder) <-chan *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- send() }()
	select {
	case <-inside:
	case rec := <-done:
		t.Fatalf("the delete ended without a write: %d %s", rec.Code, rec.Body)
	}
	return done
}

func lockFree(t *testing.T, f *envFix, envID string) {
	t.Helper()
	if h, held := f.stackLocks.Held(envID); held {
		t.Fatalf("the lock is still held by %+v", h)
	}
}

func holdLock(t *testing.T, f *envFix, envID string, h stackops.Holder) (release func()) {
	t.Helper()
	release, _, ok := f.stackLocks.TryAcquire(envID, h)
	if !ok {
		t.Fatal("the lock is not free")
	}
	t.Cleanup(release)
	return release
}

func nodeReads(paths []string) []string {
	return slices.DeleteFunc(slices.Clone(paths), func(p string) bool {
		return !strings.Contains(p, "/images/") && !strings.Contains(p, "/containers/")
	})
}

func problemFields(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	var out []string
	for _, er := range problemOf(t, rec).Errors {
		out = append(out, er.Location+"="+er.Message)
	}
	return out
}

func TestUnusedDeleteRefusedWhileTheEnvironmentIsHeld(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 1, 1, 8, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		h    stackops.Holder
		// says is the sentence up to the environment's name, and after is what follows it.
		says, after string
	}{
		{"a deploy", stackops.Holder{Kind: "deploy", StackID: "stk-1", StackName: "shop", By: "ada"},
			"Another stack operation is running on ", ": shop"},
		{"a janitor run", stackops.Holder{Kind: stackops.HolderKindJanitor, RunID: "run-1", By: "ada"},
			"The janitor is cleaning ", ""},
		{"an image update", stackops.Holder{Kind: stackops.HolderKindImageUpdate, Workload: "web", JobID: "job-1", By: "ada"},
			"An image update of web is running on ", ""},
		{"a service change", stackops.Holder{Kind: stackops.HolderKindServiceWrite, Workload: "web", JobID: "job-1", By: "ada"},
			"Service web is being changed on ", ""},
		{"ingress", stackops.Holder{Kind: stackops.HolderKindIngress, Workload: "ingress", JobID: "job-1", By: "ada"},
			"TierPlan is changing ingress on ", ""},
		{"another delete of unused images", stackops.Holder{Kind: stackops.HolderKindImageDelete, By: "ada"},
			"Unused images are being deleted on ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, e := unusedEnv(t, unusedEngine())
			post := f.imageDeleter(t, e, "ops", "operator")
			h := tc.h
			h.Started = started
			holdLock(t, f, e.ID, h)

			before := len(f.fake.Requests())
			rec := post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree, unDangA))
			if rec.Code != http.StatusConflict || problemType(t, rec) != "operation_locked" {
				t.Fatalf("status = %d: %s, want 409 operation_locked", rec.Code, rec.Body)
			}
			want := tc.says + e.Name + tc.after + ", started 2026-01-01T08:30:00Z. Try again when it finishes."
			if got := problemOf(t, rec).Detail; got != want {
				t.Errorf("detail = %q, want %q", got, want)
			}
			if read := nodeReads(f.fake.Requests()[before:]); len(read) != 0 {
				t.Errorf("the refused request read from the node: %v", read)
			}
			if w, rows := f.fake.Writes(), f.imageAudits(t); len(w) != 0 || len(rows) != 0 {
				t.Errorf("writes = %v, audit rows = %+v, want none", w, rows)
			}
			if held, ok := f.stackLocks.Held(e.ID); !ok || held != h {
				t.Errorf("held = %+v %v, want the first holder's still", held, ok)
			}
		})
	}
}

// While a delete runs the lock names it, and a deploy asked for then is refused and told what is running.
func TestUnusedDeleteHoldsTheLock(t *testing.T) {
	t.Parallel()
	// A standalone host, on the fixture that can make and deploy stacks.
	f, e := stackEnvCfg(t, func(c *dockertest.FakeConfig) { *c = unusedEngine() }, func(*envFix) {})
	post := f.imageDeleter(t, e, "ops", "operator")
	admin := f.caller(t, e, "envadmin-1", "admin")
	cfg := tagged(f, unusedEngine(), 2*time.Hour)
	inside, letGo := writeGate(t, &cfg)
	f.fake.Reconfigure(cfg)

	startedAt := f.clk.now()
	done := startDelete(t, inside, func() *httptest.ResponseRecorder { return post("remove", removeUnusedJSON("", e.ID, unFree)) })

	want := stackops.Holder{Kind: stackops.HolderKindImageDelete, By: "ops", Started: startedAt}
	if h, held := f.stackLocks.Held(e.ID); !held || h != want {
		t.Fatalf("holder during the delete = %+v %v, want %+v", h, held, want)
	}
	// The stack is made now, after the delete read the stacks, so it holds nothing back.
	alpha := newStack(t, admin, "alpha")
	rec := admin.deploy(alpha.ID, `{"draftVersion":1}`)
	if rec.Code != http.StatusConflict || problemType(t, rec) != "operation_locked" {
		t.Fatalf("a deploy during the delete: %d %s, want 409 operation_locked", rec.Code, rec.Body)
	}
	if got, want := problemOf(t, rec).Detail, "Unused images are being deleted on "+e.Name+", started 2026-01-01T00:00:00Z. Try again when it finishes."; got != want {
		t.Errorf("detail = %q, want %q", got, want)
	}

	letGo()
	if r := removedBody(t, <-done, 1).Results[0]; r.Result != "done" {
		t.Fatalf("result = %+v, want done", r)
	}
	lockFree(t, f, e.ID)
}

// The lock is freed however the request ends. The paths that need a server put together by hand, a panic and a server
// with no lock, are in imagedelete_lock_internal_test.go.
func TestUnusedDeleteFreesTheLock(t *testing.T) {
	t.Parallel()
	t.Run("after it deleted", func(t *testing.T) {
		t.Parallel()
		f, e := unusedEnv(t, unusedEngine())
		post := f.imageDeleter(t, e, "ops", "operator")
		if r := removedBody(t, post("remove", removeUnusedJSON("", e.ID, unFree)), 1).Results[0]; r.Result != "done" {
			t.Fatalf("result = %+v, want done", r)
		}
		lockFree(t, f, e.ID)
	})
	t.Run("after the environment could not be read", func(t *testing.T) {
		t.Parallel()
		f, e := unusedEnv(t, unusedEngine())
		post := f.imageDeleter(t, e, "ops", "operator")
		cfg := tagged(f, unusedEngine(), 2*time.Hour)
		cfg.FailRead = func(path string) string {
			if path == "/images/json" {
				return "the image list is down"
			}
			return ""
		}
		f.fake.Reconfigure(cfg)
		rec := post("remove", removeUnusedJSON("", e.ID, unFree))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d: %s, want 503", rec.Code, rec.Body)
		}
		if w := f.fake.Writes(); len(w) != 0 {
			t.Errorf("writes = %v, want none", w)
		}
		lockFree(t, f, e.ID)
	})
	t.Run("after the client went away during a delete", func(t *testing.T) {
		t.Parallel()
		f, e := unusedEnv(t, unusedEngine())
		f.addUser(t, "ops", false)
		f.addEnvRole(t, "ops", e.ID, "operator")
		awaitOnline(t, f.mon, e.ID)
		cookie, csrf := f.signIn(t, "ops", false)

		ctx, goAway := context.WithCancel(context.Background())
		t.Cleanup(goAway)
		cfg := tagged(f, unusedEngine(), 2*time.Hour)
		inside, letGo := writeGate(t, &cfg)
		f.fake.Reconfigure(cfg)
		done := startDelete(t, inside, func() *httptest.ResponseRecorder {
			return f.call(t, authReq{
				method: http.MethodPost, path: "/api/env/" + e.ID + "/images/remove", cookie: cookie, csrf: csrf,
				body: removeUnusedJSON(unusedBulk, e.ID, unFree, unDangA), ctx: ctx,
			})
		})
		// The engine has not answered the write: the request ends only because its client left.
		goAway()
		<-done
		lockFree(t, f, e.ID)
		letGo()
	})
}

// Each environment has its own lock: two deletes run at the same time in two environments, and never in one.
func TestUnusedDeletesOfTwoEnvironments(t *testing.T) {
	t.Parallel()
	localFake := dockertest.NewFake(t, unusedEngine())
	f := newAgentFixHost(t, "unix://"+localFake.SocketPath())
	local := f.add(t)

	edgeCfg := tagged(f.envFix, unusedEngine(), 2*time.Hour)
	edgeCfg.Hostname = "edge-1"
	env := f.srv.NewEnvironment(t, "Edge")
	agent := f.connect(t, env, edgeCfg, &wire.Facts{EngineID: "ENG:edge-1", Hostname: "edge-1", EngineReachable: true, EngineVersion: "29.1.0"})
	f.whenState(t, env.ID, "online")

	f.addUser(t, "ops", false)
	f.addEnvRole(t, "ops", local.ID, "operator")
	f.addEnvRole(t, "ops", env.ID, "operator")
	awaitOnline(t, f.mon, local.ID)
	cookie, csrf := f.signIn(t, "ops", false)
	remove := func(envID, nodeID, imageID string) *httptest.ResponseRecorder {
		return f.call(t, authReq{
			method: http.MethodPost, path: "/api/env/" + envID + "/images/remove", cookie: cookie, csrf: csrf,
			body: removeUnusedJSON("", nodeID, imageID),
		})
	}

	cfg := tagged(f.envFix, unusedEngine(), 2*time.Hour)
	inside, letGo := writeGate(t, &cfg)
	localFake.Reconfigure(cfg)
	done := startDelete(t, inside, func() *httptest.ResponseRecorder { return remove(local.ID, local.ID, unFree) })

	// The other environment's delete runs from start to end while the first is still in its write.
	if r := removedBody(t, remove(env.ID, agent.id, unFree), 1).Results[0]; r.Result != "done" {
		t.Fatalf("the other environment's delete = %+v, want done", r)
	}
	if names := deletedNames(agent.fake); len(names) == 0 {
		t.Fatal("the other environment's engine was asked to delete nothing")
	}
	lockFree(t, f.envFix, env.ID)
	// A second delete in the first environment is refused, not queued.
	rec := remove(local.ID, local.ID, unDangA)
	if rec.Code != http.StatusConflict || problemType(t, rec) != "operation_locked" {
		t.Fatalf("a second delete of the environment: %d %s, want 409 operation_locked", rec.Code, rec.Body)
	}

	letGo()
	if r := removedBody(t, <-done, 1).Results[0]; r.Result != "done" {
		t.Fatalf("the first delete = %+v, want done", r)
	}
	if names := deletedNames(localFake); slices.Contains(names, unDangA) {
		t.Errorf("deletes = %v, want nothing of the refused request", names)
	}
	lockFree(t, f.envFix, local.ID)
}

// TestOperationLockedByImageDelete: a deploy refused because a delete of unused images holds the environment's lock is
// told so, in the sentence and in the fields the pages read, with no stack, job or workload named.
func TestOperationLockedByImageDelete(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	operator := f.caller(t, e, "operator-1", "operator")
	alpha := newStack(t, admin, "alpha")
	h := stackops.Holder{Kind: stackops.HolderKindImageDelete, By: "ada", Started: time.Date(2026, 1, 1, 8, 30, 0, 0, time.UTC)}
	holdLock(t, f, e.ID, h)

	writes := len(f.fake.Writes())
	rec := operator.deploy(alpha.ID, `{"draftVersion":1}`)
	if rec.Code != http.StatusConflict || problemType(t, rec) != "operation_locked" {
		t.Fatalf("a deploy during a delete: %d %s, want 409 operation_locked", rec.Code, rec.Body)
	}
	want := "Unused images are being deleted on " + e.Name + ", started 2026-01-01T08:30:00Z. Try again when it finishes."
	if got := problemOf(t, rec).Detail; got != want {
		t.Errorf("detail = %q, want %q", got, want)
	}
	if got, want := problemFields(t, rec), []string{"kind=image_delete", "started=2026-01-01T08:30:00Z"}; !slices.Equal(got, want) {
		t.Errorf("errors = %v, want %v and no empty stack", got, want)
	}
	if got := len(f.fake.Writes()); got != writes {
		t.Errorf("the refused deploy wrote %d times", got-writes)
	}
	// The stack's page reads the holder from the stack itself.
	detail := admin.do(http.MethodGet, "stacks/"+alpha.ID, "")
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `"lock":{"stackId":"","stackName":"","jobId":"","kind":"image_delete"`) {
		t.Errorf("the stack: %d %s, want the lock of kind image_delete", detail.Code, detail.Body)
	}
	// The Busy badge and the update confirm name it by the updates package's kind.
	if updates.HolderImageDelete != "image_delete" {
		t.Errorf("HolderImageDelete = %q, want image_delete: it is what the API enum and the badge name", updates.HolderImageDelete)
	}
	if got := updates.HolderKind(h); got != updates.HolderImageDelete {
		t.Errorf("HolderKind of a delete = %q, want image_delete", got)
	}
}

// Only scope unused takes the lock: the other removes work while it is held and do not hold it while they run.
func TestOtherImageRemovesTakeNoLock(t *testing.T) {
	t.Parallel()
	// each is one remove of its own image or container, so that all can run against one engine.
	each := func(envID string) []struct{ name, path, body string } {
		return []struct{ name, path, body string }{
			{"scope dangling", "images/remove", fmt.Sprintf(`{"scope":"dangling","targets":[{"nodeId":%q,"imageId":%q}]}`, envID, unDangA)},
			{"no scope, in a bulk", "images/remove", fmt.Sprintf(`{"bulkId":%q,"targets":[{"nodeId":%q,"imageId":%q}]}`, unusedBulk, envID, unDangB)},
			{"an untag", "images/untag", untagJSON(unFree, "app:2", envID)},
			{"a container remove", "containers/remove", removeJSON(false, false, [2]string{envID, "c-old"})},
			{"a single remove of the image", "images/remove", fmt.Sprintf(`{"targets":[{"nodeId":%q,"imageId":%q}]}`, envID, unUsed)},
		}
	}
	for _, held := range []bool{true, false} {
		t.Run(fmt.Sprintf("held=%v", held), func(t *testing.T) {
			t.Parallel()
			f, e := unusedEnv(t, unusedEngine())
			// An Operator may not remove containers with their volumes, but may remove a stopped one.
			post := f.caller(t, e, "ops", "operator")
			other := stackops.Holder{Kind: stackops.HolderKindImageDelete, By: "ada", Started: f.clk.now()}
			if held {
				holdLock(t, f, e.ID, other)
			}
			cfg := tagged(f, unusedEngine(), 2*time.Hour)
			var mu sync.Mutex
			var during []stackops.Holder
			cfg.OnWrite = func(string) {
				h, _ := f.stackLocks.Held(e.ID)
				mu.Lock()
				defer mu.Unlock()
				during = append(during, h)
			}
			f.fake.Reconfigure(cfg)

			for _, r := range each(e.ID) {
				rec := post.do(http.MethodPost, r.path, r.body)
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"result":"done"`) {
					t.Fatalf("%s: %d %s, want it done", r.name, rec.Code, rec.Body)
				}
			}
			want := stackops.Holder{}
			if held {
				want = other
			}
			mu.Lock()
			defer mu.Unlock()
			if len(during) < len(each(e.ID)) {
				t.Fatalf("%d writes seen, want one for each remove at least", len(during))
			}
			for _, h := range during {
				if h != want {
					t.Errorf("holder during a write = %+v, want %+v", h, want)
				}
			}
		})
	}
}
