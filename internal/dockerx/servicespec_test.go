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
