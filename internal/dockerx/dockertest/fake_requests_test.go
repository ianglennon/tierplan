// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest_test

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// The fake records each request with its method, so a test can hold a reader to the reads it may make, and it can
// refuse a read as a socket proxy does.
func TestRequestLines(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Containers: []dockertest.FakeContainer{{ID: "c1", Names: []string{"/c1"}, State: "running"}},
		DenyRead:   func(path string) bool { return path == "/containers/denied/json" },
	})
	cli := &http.Client{Transport: &http.Transport{DialContext: fake.DialContext}}
	t.Cleanup(cli.CloseIdleConnections)
	do := func(method, path string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://docker"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(b)
	}

	do(http.MethodHead, "/_ping")
	do(http.MethodGet, "/v1.47/containers/c1/json")
	do(http.MethodHead, "/v1.47/containers/c1/json")
	do(http.MethodPost, "/v1.47/containers/c1/stop?t=1")
	code, body := do(http.MethodGet, "/v1.47/containers/denied/json")
	if code != http.StatusForbidden || !strings.Contains(body, `"message"`) {
		t.Errorf("a denied read answered %d %s, want 403 with a message", code, body)
	}

	want := []string{
		"HEAD /_ping", "GET /containers/c1/json", "HEAD /containers/c1/json", "POST /containers/c1/stop",
		"GET /containers/denied/json",
	}
	got := fake.RequestLines()
	if !slices.Equal(got, want) {
		t.Fatalf("RequestLines = %q, want %q", got, want)
	}
	got[0] = "changed"
	if again := fake.RequestLines(); again[0] != want[0] {
		t.Error("RequestLines hands out the fake's own slice")
	}
	// Requests keeps the paths as the daemon saw them.
	if !slices.Contains(fake.Requests(), "/v1.47/containers/c1/json") {
		t.Errorf("Requests = %q, want the paths with their version", fake.Requests())
	}
}
