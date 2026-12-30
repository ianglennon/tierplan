// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// seenWrite is one write as the engine got it.
type seenWrite struct {
	method, path, query string
	header              http.Header
	body                string
}

// specEngine is an engine that answers a service update with status and message and keeps what it was sent. The fake
// engine decodes a spec into its own type, which would drop what this test is about.
func specEngine(t *testing.T, status int, message string) (*dockerx.Client, func() []seenWrite) {
	t.Helper()
	var mu sync.Mutex
	var seen []seenWrite
	version := regexp.MustCompile(`^/v[0-9.]+`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.52")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			_, _ = w.Write([]byte("OK"))
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		seen = append(seen, seenWrite{r.Method, version.ReplaceAllString(r.URL.Path, ""), r.URL.RawQuery, r.Header.Clone(), string(body)})
		mu.Unlock()
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
	}))
	t.Cleanup(srv.Close)
	c := newClient(t, dockertest.TCPTransport{Addr: srv.Listener.Addr().String()})
	return c, func() []seenWrite {
		mu.Lock()
		defer mu.Unlock()
		return append([]seenWrite(nil), seen...)
	}
}

// The update of the server's own service sends the spec that was read back, so what this client does not know of must
// reach the engine as it was, byte for byte, and no registry credential with it.
func TestServiceSpecUpdateSends(t *testing.T) {
	// Spaces, the order of the keys and a field that no type has: nothing of it may be rewritten.
	spec := json.RawMessage(`{ "Name":"tierplan_tierplan", "SomethingNew": {"b":2,"a":"<&>"},"TaskTemplate":{"ContainerSpec":{"Image":"x"}}}`)

	c, writes := specEngine(t, http.StatusOK, "")
	if err := c.ServiceSpecUpdate(context.Background(), "svc1", 12, spec); err != nil {
		t.Fatalf("ServiceSpecUpdate: %v", err)
	}
	seen := writes()
	if len(seen) != 1 {
		t.Fatalf("%d writes, want one", len(seen))
	}
	got := seen[0]
	if got.method != http.MethodPost || got.path != "/services/svc1/update" || got.query != "version=12" {
		t.Errorf("%s %s?%s, want POST /services/svc1/update?version=12", got.method, got.path, got.query)
	}
	if got.body != string(spec) {
		t.Errorf("body %s, want the bytes given %s", got.body, spec)
	}
	if auth := got.header.Get("X-Registry-Auth"); auth != "" {
		t.Errorf("X-Registry-Auth %q, want none", auth)
	}
	if ct := got.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type %q", ct)
	}

	for name, tc := range map[string]struct {
		status  int
		message string
		want    error
	}{
		"a stale version": {http.StatusInternalServerError, "rpc error: code = Unknown desc = update out of sequence", dockerx.ErrServiceChanged},
		"no such service": {http.StatusNotFound, "service svc1 not found", dockerx.ErrServiceNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			c, writes := specEngine(t, tc.status, tc.message)
			if err := c.ServiceSpecUpdate(context.Background(), "svc1", 12, spec); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			if n := len(writes()); n != 1 {
				t.Errorf("%d writes, want one: a refusal is not sent again", n)
			}
		})
	}
}

// envCanary stands for a value of the spec's environment, which no error may hold.
const envCanary = "canary-4f1c9a7e2b"

// canarySpec is a spec with the canary in its environment.
var canarySpec = json.RawMessage(`{"Name":"tierplan_tierplan","TaskTemplate":{"ContainerSpec":{"Image":"x","Env":["TIERPLAN_SECRET=` + envCanary + `"]}}}`)

// Each answer to the raw write of a service means one thing, which the caller tells apart without reading text (D-05,
// D-50, D-56). The messages are those of the spike record of the phase's research.
func TestServiceSpecUpdateErrors(t *testing.T) {
	const leaderless = "rpc error: code = Unknown desc = The swarm does not have a leader. It's possible that too few managers are online. Make sure more than half of the managers are online."
	const worker = "This node is not a swarm manager. Worker nodes can't be used to view or modify cluster state. Please run this command on a manager node or promote the current node to a manager."
	is := func(want error) func(error) bool { return func(err error) bool { return errors.Is(err, want) } }

	for name, tc := range map[string]struct {
		status  int
		message string
		means   []func(error) bool
		not     []func(error) bool
	}{
		"a stale version": {
			status: http.StatusInternalServerError, message: "rpc error: code = Unknown desc = update out of sequence",
			means: []func(error) bool{is(dockerx.ErrServiceChanged)},
			not:   []func(error) bool{is(dockerx.ErrNoLeader), dockerx.IsUnreachable},
		},
		"no such service": {
			status: http.StatusNotFound, message: "service svc1 not found",
			means: []func(error) bool{is(dockerx.ErrServiceNotFound), dockerx.IsNotFound},
		},
		"a request the engine calls wrong": {
			status: http.StatusBadRequest, message: "rpc error: code = InvalidArgument desc = mismatched Runtime",
			means: []func(error) bool{cerrdefs.IsInvalidArgument},
			not:   []func(error) bool{dockerx.IsUnreachable},
		},
		"a refusal by a proxy": {
			status: http.StatusForbidden, message: "forbidden",
			means: []func(error) bool{cerrdefs.IsPermissionDenied},
			not:   []func(error) bool{dockerx.IsUnreachable},
		},
		"a method that a proxy does not let through": {
			status: http.StatusMethodNotAllowed, message: "method not allowed",
			means: []func(error) bool{dockerx.IsMethodNotAllowed},
			not:   []func(error) bool{dockerx.IsUnreachable},
		},
		"a node that is no manager": {
			status: http.StatusServiceUnavailable, message: worker,
			means: []func(error) bool{is(dockerx.ErrNotManager)},
			not:   []func(error) bool{is(dockerx.ErrNoLeader)},
		},
		"a swarm without a leader": {
			status: http.StatusInternalServerError, message: leaderless,
			means: []func(error) bool{is(dockerx.ErrNoLeader), dockerx.IsQuorumLoss},
			not:   []func(error) bool{is(dockerx.ErrNotManager), is(dockerx.ErrServiceChanged)},
		},
		"a proxy that is away": {
			status: http.StatusServiceUnavailable, message: "no server is available",
			means: []func(error) bool{dockerx.IsUnreachable},
			not:   []func(error) bool{is(dockerx.ErrNotManager)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, writes := specEngine(t, tc.status, tc.message)
			err := c.ServiceSpecUpdate(context.Background(), "svc1", 12, canarySpec)
			if err == nil {
				t.Fatalf("status %d: no error", tc.status)
			}
			for i, means := range tc.means {
				if !means(err) {
					t.Errorf("status %d: meaning %d is not given by %v", tc.status, i, err)
				}
			}
			for i, not := range tc.not {
				if not(err) {
					t.Errorf("status %d: the error %v has the meaning %d that it must not have", tc.status, err, i)
				}
			}
			if text := err.Error(); !strings.Contains(text, "svc1") || strings.Contains(text, envCanary) {
				t.Errorf("status %d: the error %q does not name the service or holds the canary", tc.status, text)
			}
			if n := len(writes()); n != 1 {
				t.Errorf("status %d: %d writes, want one", tc.status, n)
			}
		})
	}

	// The message is cut, and nothing in it can move a terminal or start a line of a log.
	t.Run("a long message with control characters", func(t *testing.T) {
		c, _ := specEngine(t, http.StatusBadRequest, "bad \x1b[31m\r\nspec "+strings.Repeat("y", 1000))
		err := c.ServiceSpecUpdate(context.Background(), "svc1", 12, canarySpec)
		if err == nil {
			t.Fatal("no error")
		}
		text := err.Error()
		if strings.ContainsFunc(text, unicode.IsControl) {
			t.Errorf("control characters in %q", text)
		}
		if n := strings.Count(text, "y"); n == 0 || n > 300 {
			t.Errorf("%d characters of the message's tail, want it cut at 300 in all", n)
		}
		if !strings.Contains(text, "bad ") {
			t.Errorf("the engine's message is missing from %q", text)
		}
	})

	// Something in the engine's place may answer with a page that quotes the request, which holds the spec.
	t.Run("a page that quotes the request", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("API-Version", "1.52")
			if strings.HasSuffix(r.URL.Path, "/_ping") {
				_, _ = w.Write([]byte("OK"))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.Copy(w, r.Body)
		}))
		t.Cleanup(srv.Close)
		c := newClient(t, dockertest.TCPTransport{Addr: srv.Listener.Addr().String()})
		err := c.ServiceSpecUpdate(context.Background(), "svc1", 12, canarySpec)
		if !cerrdefs.IsPermissionDenied(err) || strings.Contains(err.Error(), envCanary) {
			t.Errorf("err = %v, want a refusal that does not quote the page", err)
		}
	})

	// No answer at all: the write may or may not have arrived.
	t.Run("a closed connection", func(t *testing.T) {
		f := dockertest.NewFake(t, dockertest.FakeConfig{WriteFault: func(string, string) dockertest.Fault { return dockertest.FaultBefore }})
		c := newClient(t, f)
		// The write is not the first request: the client has agreed on a version with the engine by then.
		if _, err := c.Probe(context.Background()); err != nil {
			t.Fatal(err)
		}
		err := c.ServiceSpecUpdate(context.Background(), "svc1", 12, canarySpec)
		if !dockerx.IsUnreachable(err) || strings.Contains(err.Error(), envCanary) {
			t.Errorf("err = %v, want the engine away", err)
		}
	})
	t.Run("an engine that is not there", func(t *testing.T) {
		f := dockertest.NewFake(t, dockertest.FakeConfig{})
		c := newClient(t, f)
		f.Stop()
		err := c.ServiceSpecUpdate(context.Background(), "svc1", 12, canarySpec)
		if !dockerx.IsUnreachable(err) {
			t.Errorf("err = %v, want the engine away", err)
		}
	})
	t.Run("an answer that does not come within the client's own limit", func(t *testing.T) {
		held := make(chan struct{})
		f := dockertest.NewFake(t, dockertest.FakeConfig{
			WriteFault: func(string, string) dockertest.Fault { return dockertest.FaultBeforeHeld(func() { <-held }) },
		})
		t.Cleanup(func() { close(held) })
		c := newClient(t, f)
		if _, err := c.Probe(context.Background()); err != nil {
			t.Fatal(err)
		}
		// wall-clock: the engine holds the answer until the test ends, so the limit passes however long it is
		dockerx.LimitServiceSpecUpdate(c, time.Second)

		err := c.ServiceSpecUpdate(context.Background(), "svc1", 12, canarySpec)

		if !dockerx.IsUnreachable(err) || !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), envCanary) {
			t.Errorf("err = %v, want the engine away", err)
		}
	})
	t.Run("a limit that ran out", func(t *testing.T) {
		c, writes := specEngine(t, http.StatusOK, "")
		// wall-clock: the deadline passed decades ago, so the context has ended before the call and nothing waits
		ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
		defer cancel()
		err := c.ServiceSpecUpdate(ctx, "svc1", 12, canarySpec)
		if !errors.Is(err, context.DeadlineExceeded) || len(writes()) != 0 {
			t.Errorf("err = %v after %d writes, want the context's error and none", err, len(writes()))
		}
	})
}

// The reads of a service and of its tasks say the same of a swarm without a leader and of a node that is no manager as
// the write does.
func TestServiceReadNoLeader(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		message string
		want    error
	}{
		"no leader": {http.StatusInternalServerError, "rpc error: code = Unknown desc = The swarm does not have a leader. It's possible that too few managers are online.", dockerx.ErrNoLeader},
		"a worker":  {http.StatusServiceUnavailable, "This node is not a swarm manager. Worker nodes can't be used to view or modify cluster state.", dockerx.ErrNotManager},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := specEngine(t, tc.status, tc.message)
			_, _, err := c.ServiceInspect(context.Background(), "svc1")
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("ServiceInspect: status %d read as %v, want %v with the engine's words", tc.status, err, tc.want)
			}
			_, err = c.Tasks(context.Background(), dockerx.TaskFilter{ServiceIDs: []string{"svc1"}})
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("Tasks: status %d read as %v, want %v with the engine's words", tc.status, err, tc.want)
			}
		})
	}
}

// A manager refuses the list of the tasks of a service it has removed, as it refuses the service itself.
func TestTasksOfARemovedService(t *testing.T) {
	f := dockertest.NewFake(t, dockertest.FakeConfig{
		SwarmState: "active", SwarmControl: true, ServiceRows: []dockertest.FakeService{{ID: "svc1", Name: "web"}},
	})
	c := newClient(t, f)
	ctx := context.Background()
	if err := c.ServiceRemove(ctx, "svc1"); err != nil {
		t.Fatal(err)
	}
	_, err := c.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{"svc1"}})
	if !dockerx.IsNotFound(err) {
		t.Errorf("Tasks of a removed service: %v, want not found", err)
	}
}
