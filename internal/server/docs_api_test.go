// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests hold docs/api.md to the code. The page is for someone with a script, so its one complete
// example is run here against a stand-in server, and every number, route and code the page quotes is looked
// up in the code or in openapi.json. The tests are named TestDocs* because they read docs/ (see
// docs/testing.md, "Changes that touch only documentation").

const (
	apiDocName   = "api.md"
	apiExampleID = "<!-- api-example: deploy -->"
	// apiTestToken is made up for the test. It has no token's shape.
	apiTestToken = "made-up-credential-for-the-docs-test" //nolint:gosec // G101: a made-up string, not a credential
)

// apiExample is the script after the marker comment: the first fenced block that follows it, without the fences.
func apiExample(doc, marker string) (string, bool) {
	_, after, ok := strings.Cut(doc, marker)
	if !ok {
		return "", false
	}
	var out []string
	in := false
	for _, line := range strings.Split(after, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if in {
				return strings.Join(out, "\n") + "\n", true
			}
			in = true
			continue
		}
		if in {
			out = append(out, line)
		}
	}
	return "", false
}

// apiStep is one answer of the stand-in server.
type apiStep struct {
	status     int
	retryAfter string
	body       string
}

// apiFake is a stand-in for TierPlan with the three routes the example calls. start and wait are answered in
// order and the last one repeats.
type apiFake struct {
	prefix string // the base path TierPlan would be served under
	draft  apiStep
	start  []apiStep
	wait   []apiStep

	mu         sync.Mutex
	nStart     int
	nWait      int
	seen       []string // "METHOD path" of each request
	complaints []string // a request the example should never have made
}

func (f *apiFake) next(steps []apiStep, n *int) apiStep {
	s := steps[min(*n, len(steps)-1)]
	*n++
	return s
}

func (f *apiFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, r.Method+" "+r.URL.Path)
	if got := r.Header.Get("Authorization"); got != "Bearer "+apiTestToken {
		f.complaints = append(f.complaints, "a request without the bearer header: "+r.Method+" "+r.URL.Path)
	}
	if strings.Contains(r.URL.RawQuery, apiTestToken) || strings.Contains(r.URL.Path, apiTestToken) {
		f.complaints = append(f.complaints, "the token is in the URL of "+r.Method+" "+r.URL.Path)
	}
	var step apiStep
	switch {
	case r.Method == http.MethodGet && r.URL.Path == f.prefix+"/api/env/e1/stacks/s1/draft":
		step = f.draft
	case r.Method == http.MethodPost && r.URL.Path == f.prefix+"/api/env/e1/stacks/s1/deploys":
		var in struct {
			DraftVersion int `json:"draftVersion"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.DraftVersion != 3 {
			f.complaints = append(f.complaints, fmt.Sprintf("the deploy named draft version %d (error %v), the draft is at 3", in.DraftVersion, err))
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			f.complaints = append(f.complaints, "the deploy was sent as "+ct)
		}
		step = f.next(f.start, &f.nStart)
	case r.Method == http.MethodGet && r.URL.Path == f.prefix+"/api/jobs/j1":
		if r.URL.Query().Get("wait") != "true" {
			f.complaints = append(f.complaints, "the status was asked for without wait=true")
		}
		step = f.next(f.wait, &f.nWait)
	default:
		f.complaints = append(f.complaints, "a request to a route the example does not use: "+r.Method+" "+r.URL.Path)
		step = apiStep{status: http.StatusTeapot, body: `{}`}
	}
	if step.retryAfter != "" {
		w.Header().Set("Retry-After", step.retryAfter)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(step.status)
	_, _ = w.Write([]byte(step.body))
}

const (
	apiDraftBody  = `{"version":3,"isDraft":true}`
	apiJobStarted = `{"jobId":"j1","revision":4,"statusUrl":"%s/api/jobs/j1"}`
	apiJobDone    = `{"id":"j1","kind":"stack.deploy","envId":"e1","state":"done","items":[{"id":"web","label":"web","state":"done"}]}`
	apiJobFailed  = `{"id":"j1","kind":"stack.deploy","envId":"e1","state":"failed","items":[{"id":"web","label":"web","state":"failed","code":"image_not_found","message":"the image nginx:nope was not found"}]}`
	apiJobRunning = `{"id":"j1","kind":"stack.deploy","envId":"e1","state":"running","items":[]}`
	apiProblem    = `{"type":"%s","title":"x","status":%d,"detail":"%s"}`
)

// TestDocsAPIJobExample runs the deploy example of docs/api.md with bash, curl and jq against a stand-in TLS
// server. A stub sleep first on PATH records how long the script asked to wait, so the test takes no time and
// shows that each Retry-After was honoured. bash, curl and jq are what the CI runners' other scripts use; a
// missing one is a failure, not a skip.
func TestDocsAPIJobExample(t *testing.T) {
	for _, tool := range []string{"bash", "curl", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("this test runs the example of docs/api.md and needs %s: %v", tool, err)
		}
	}
	script, ok := apiExample(docText(t, apiDocName), apiExampleID)
	if !ok {
		t.Fatalf("docs/%s has no example under %q", apiDocName, apiExampleID)
	}

	type testCase struct {
		name       string
		prefix     string
		draft      apiStep
		start      []apiStep
		wait       []apiStep
		unset      string // a variable to leave out
		wantExit   func(code int) bool
		wantStderr []string
		wantStdout []string
		wantSleeps []string
		wantSeen   []string
	}
	startOK := func(prefix string) apiStep {
		return apiStep{status: 202, retryAfter: "2", body: fmt.Sprintf(apiJobStarted, prefix)}
	}
	zero := func(c int) bool { return c == 0 }
	one := func(c int) bool { return c == 1 }
	two := func(c int) bool { return c == 2 }
	draftOK := apiStep{status: 200, body: apiDraftBody}
	cases := []testCase{
		{
			name: "done after a 429, a 202 and a 503", draft: draftOK,
			start: []apiStep{
				{status: 429, retryAfter: "7", body: fmt.Sprintf(apiProblem, "too_many_deploys", 429, "5 jobs are running")},
				startOK(""),
			},
			wait: []apiStep{
				{status: 202, retryAfter: "3", body: apiJobRunning},
				{status: 503, retryAfter: "5", body: fmt.Sprintf(apiProblem, "jobs_unavailable", 503, "not now")},
				{status: 200, body: apiJobDone},
			},
			wantExit:   zero,
			wantStdout: []string{"deploy j1 started", "deploy j1 ended: done"},
			wantSleeps: []string{"7", "3", "5"},
			wantSeen: []string{
				"GET /api/env/e1/stacks/s1/draft", "POST /api/env/e1/stacks/s1/deploys", "POST /api/env/e1/stacks/s1/deploys",
				"GET /api/jobs/j1", "GET /api/jobs/j1", "GET /api/jobs/j1",
			},
		},
		{
			name: "a final state failed", draft: draftOK,
			start:      []apiStep{startOK("")},
			wait:       []apiStep{{status: 200, body: apiJobFailed}},
			wantExit:   one,
			wantStdout: []string{"deploy j1 ended: failed"},
			wantStderr: []string{"image_not_found", "the image nginx:nope was not found"},
			wantSeen:   []string{"GET /api/env/e1/stacks/s1/draft", "POST /api/env/e1/stacks/s1/deploys", "GET /api/jobs/j1"},
		},
		{
			name: "404 on the wait", draft: draftOK,
			start:      []apiStep{startOK("")},
			wait:       []apiStep{{status: 404, body: fmt.Sprintf(apiProblem, "job_not_found", 404, "gone")}},
			wantExit:   one,
			wantStderr: []string{"job j1"},
			wantSeen:   []string{"GET /api/env/e1/stacks/s1/draft", "POST /api/env/e1/stacks/s1/deploys", "GET /api/jobs/j1"},
		},
		{
			name: "409 operation_locked on the start", draft: draftOK,
			start:      []apiStep{{status: 409, body: fmt.Sprintf(apiProblem, "operation_locked", 409, "another operation holds the environment")}},
			wantExit:   one,
			wantStderr: []string{"operation_locked", "another operation holds the environment"},
			wantSeen:   []string{"GET /api/env/e1/stacks/s1/draft", "POST /api/env/e1/stacks/s1/deploys"},
		},
		{
			name: "a base path", prefix: "/tierplan", draft: draftOK,
			start:      []apiStep{startOK("/tierplan")},
			wait:       []apiStep{{status: 200, body: apiJobDone}},
			wantExit:   zero,
			wantStdout: []string{"deploy j1 ended: done"},
			wantSeen: []string{
				"GET /tierplan/api/env/e1/stacks/s1/draft", "POST /tierplan/api/env/e1/stacks/s1/deploys", "GET /tierplan/api/jobs/j1",
			},
		},
		{
			name: "a stack with no saved draft", draft: apiStep{status: 200, body: `{"version":0,"isDraft":false}`},
			wantExit:   one,
			wantStderr: []string{"no saved draft"},
			wantSeen:   []string{"GET /api/env/e1/stacks/s1/draft"},
		},
		{
			name: "a variable that is not set", unset: "STACK_ID",
			wantExit:   two,
			wantStderr: []string{"STACK_ID is not set"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &apiFake{prefix: tc.prefix, draft: tc.draft, start: tc.start, wait: tc.wait}
			srv := httptest.NewTLSServer(fake)
			defer srv.Close()

			dir := t.TempDir()
			certFile := filepath.Join(dir, "server.crt")
			certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
			if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
				t.Fatal(err)
			}
			binDir := filepath.Join(dir, "bin")
			if err := os.Mkdir(binDir, 0o700); err != nil {
				t.Fatal(err)
			}
			sleepLog := filepath.Join(dir, "sleeps")
			stub := "#!/bin/sh\necho \"$1\" >> \"$SLEEP_LOG\"\n"
			if err := os.WriteFile(filepath.Join(binDir, "sleep"), []byte(stub), 0o700); err != nil { //nolint:gosec // a test stub that must be executable
				t.Fatal(err)
			}
			scriptFile := filepath.Join(dir, "deploy.sh")
			if err := os.WriteFile(scriptFile, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}

			env := []string{
				"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"HOME=" + dir, "TMPDIR=" + dir,
				"SLEEP_LOG=" + sleepLog,
				"CURL_CA_BUNDLE=" + certFile,
				"TIERPLAN_URL=" + srv.URL + tc.prefix,
				"TIERPLAN_TOKEN=" + apiTestToken,
				"ENV_ID=e1", "STACK_ID=s1",
			}
			if tc.unset != "" {
				var kept []string
				for _, e := range env {
					if !strings.HasPrefix(e, tc.unset+"=") {
						kept = append(kept, e)
					}
				}
				env = kept
			}

			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, "bash", scriptFile) //nolint:gosec // G204: the script is the page's example, written to a temporary file
			cmd.Env = env
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			code := 0
			if err := cmd.Run(); err != nil {
				ee, isExit := err.(*exec.ExitError)
				if !isExit {
					t.Fatalf("the script did not run: %v", err)
				}
				code = ee.ExitCode()
			}
			report := fmt.Sprintf("exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())

			if !tc.wantExit(code) {
				t.Errorf("unexpected exit code\n%s", report)
			}
			for _, w := range tc.wantStdout {
				if !strings.Contains(stdout.String(), w) {
					t.Errorf("standard output lacks %q\n%s", w, report)
				}
			}
			for _, w := range tc.wantStderr {
				if !strings.Contains(stderr.String(), w) {
					t.Errorf("standard error lacks %q\n%s", w, report)
				}
			}
			if strings.Contains(stdout.String()+stderr.String(), apiTestToken) {
				t.Errorf("the script printed the token")
			}

			fake.mu.Lock()
			defer fake.mu.Unlock()
			for _, c := range fake.complaints {
				t.Errorf("%s", c)
			}
			if tc.wantSeen != nil && strings.Join(fake.seen, "\n") != strings.Join(tc.wantSeen, "\n") {
				t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(fake.seen, "\n"), strings.Join(tc.wantSeen, "\n"))
			}
			if tc.wantSeen == nil && len(fake.seen) != 0 {
				t.Errorf("no request was expected, got %v", fake.seen)
			}
			var sleeps []string
			if b, err := os.ReadFile(sleepLog); err == nil { //nolint:gosec // G304: a file of this test's own temporary folder
				sleeps = strings.Fields(string(b))
			}
			if strings.Join(sleeps, ",") != strings.Join(tc.wantSleeps, ",") {
				t.Errorf("the script waited %v, want %v (the Retry-After of each answer)\n%s", sleeps, tc.wantSleeps, report)
			}
			for _, s := range sleeps {
				if _, err := strconv.Atoi(s); err != nil {
					t.Errorf("sleep was asked for %q", s)
				}
			}
		})
	}
}
