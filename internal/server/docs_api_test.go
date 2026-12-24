// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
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

// apiStep is one answer of the stand-in server. A step with drop set reads the request and closes the
// connection without answering.
type apiStep struct {
	status     int
	retryAfter string
	body       string
	drop       bool
}

// apiFake is a stand-in for TierPlan with the two routes the example calls: the draft, and the start that
// is sent again until the deploy has ended. start is answered in order and the last one repeats. Like
// TierPlan it takes a repeat only when it is the request the key was first used for, so another key, other
// bytes or other parameters are complaints.
type apiFake struct {
	prefix string // the base path TierPlan would be served under
	draft  apiStep
	start  []apiStep

	mu         sync.Mutex
	nStart     int
	key, body  string   // of the first start
	seen       []string // "METHOD path" of each request
	complaints []string // a request the example should never have made
}

func (f *apiFake) next(steps []apiStep, n *int) apiStep {
	s := steps[min(*n, len(steps)-1)]
	*n++
	return s
}

// checkStart complains about a start that is not the one request the example may send.
func (f *apiFake) checkStart(r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	var in struct {
		DraftVersion int `json:"draftVersion"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil || in.DraftVersion != 3 {
		f.complaints = append(f.complaints, fmt.Sprintf("the deploy named draft version %d (error %v), the draft is at 3", in.DraftVersion, err))
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		f.complaints = append(f.complaints, "the deploy was sent as "+ct)
	}
	if q := r.URL.Query(); q.Get("wait") != "true" || q.Get("timeout") != "30" {
		f.complaints = append(f.complaints, "the deploy was not sent with wait=true and timeout=30: "+r.URL.RawQuery)
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 || keys[0] == "" {
		f.complaints = append(f.complaints, fmt.Sprintf("a start with %d Idempotency-Key headers", len(keys)))
		return
	}
	if f.key == "" {
		f.key, f.body = keys[0], string(raw)
		return
	}
	if keys[0] != f.key {
		f.complaints = append(f.complaints, "a repeat with another key, which would start a second deploy")
	}
	if string(raw) != f.body {
		f.complaints = append(f.complaints, "a repeat with other bytes: "+string(raw))
	}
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
		f.checkStart(r)
		step = f.next(f.start, &f.nStart)
	default:
		f.complaints = append(f.complaints, "a request to a route the example does not use: "+r.Method+" "+r.URL.Path)
		step = apiStep{status: http.StatusTeapot, body: `{}`}
	}
	if step.drop {
		panic(http.ErrAbortHandler) // the server closes the connection and logs nothing
	}
	if step.retryAfter != "" {
		w.Header().Set("Retry-After", step.retryAfter)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(step.status)
	_, _ = w.Write([]byte(step.body))
}

const (
	apiDraftBody = `{"version":3,"isDraft":true}`
	// The 202 of a start, and the 200 of one that saw its deploy end, which holds the job.
	apiJobStarted = `{"jobId":"j1","revision":4,"statusUrl":"/api/jobs/j1"}`
	apiJobEnded   = `{"jobId":"j1","revision":4,"statusUrl":"/api/jobs/j1","job":%s}`
	apiJobDone    = `{"id":"j1","kind":"stack.deploy","envId":"e1","state":"done","items":[{"id":"web","label":"web","state":"done"}]}`
	apiJobFailed  = `{"id":"j1","kind":"stack.deploy","envId":"e1","state":"failed","items":[{"id":"web","label":"web","state":"failed","code":"image_not_found","message":"the image nginx:nope was not found"}]}`
	apiJobCutOff  = `{"id":"j1","kind":"stack.deploy","envId":"e1","state":"interrupted","items":[{"id":"web","label":"web","state":"failed","code":"interrupted","message":"TierPlan stopped before this job had ended."}]}`
	apiProblem    = `{"type":"%s","title":"x","status":%d,"detail":"%s"}`
	apiConflict   = `{"type":"job_running","title":"Conflict","status":409,"detail":"the job still runs","jobId":"j1","statusUrl":"/api/jobs/j1"}`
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
		unset      string // a variable to leave out
		deployKey  string // DEPLOY_KEY, left out when empty
		wantExit   int
		wantStderr []string
		wantStdout []string
		wantSleeps []string
		wantStarts int // how often the start was sent
	}
	draftOK := apiStep{status: 200, body: apiDraftBody}
	started := apiStep{status: 202, retryAfter: "3", body: apiJobStarted}
	running := apiStep{status: 409, retryAfter: "2", body: apiConflict}
	ended := func(job string) apiStep { return apiStep{status: 200, body: fmt.Sprintf(apiJobEnded, job)} }
	problem := func(status int, retryAfter, code, detail string) apiStep {
		return apiStep{status: status, retryAfter: retryAfter, body: fmt.Sprintf(apiProblem, code, status, detail)}
	}
	capped := problem(429, "7", "too_many_deploys", "5 jobs are running")
	unavailable := problem(503, "5", "jobs_unavailable", "not now")
	drop := apiStep{drop: true}
	// refusedAtOnce is a case for an answer the script must not send again.
	refusedAtOnce := func(status int, code, detail string) testCase {
		return testCase{
			name: fmt.Sprintf("%d %s ends the script at once", status, code), draft: draftOK,
			start: []apiStep{problem(status, "", code, detail)}, wantExit: 1,
			wantStderr: []string{"the deploy was refused", fmt.Sprintf("HTTP %d", status), code, detail},
			wantStarts: 1,
		}
	}
	cases := []testCase{
		{
			name: "done at once", draft: draftOK, start: []apiStep{ended(apiJobDone)},
			wantStdout: []string{"deploy j1 ended: done"}, wantStarts: 1,
		},
		{
			name: "done after a 429, a 202, a 409 job_running and a 503", draft: draftOK,
			start:      []apiStep{capped, started, running, unavailable, ended(apiJobDone)},
			wantStdout: []string{"deploy j1 is running", "deploy j1 ended: done"},
			wantSleeps: []string{"7", "3", "2", "5"}, wantStarts: 5,
		},
		{
			name: "a final state failed", draft: draftOK, start: []apiStep{ended(apiJobFailed)}, wantExit: 1,
			wantStdout: []string{"deploy j1 ended: failed"},
			wantStderr: []string{"web: failed", "image_not_found", "the image nginx:nope was not found"}, wantStarts: 1,
		},
		{
			name: "a final state interrupted", draft: draftOK, start: []apiStep{started, ended(apiJobCutOff)}, wantExit: 1,
			wantStdout: []string{"deploy j1 ended: interrupted"},
			wantStderr: []string{"web: failed interrupted"},
			wantSleeps: []string{"3"}, wantStarts: 2,
		},
		{
			name: "the connection drops on the first try", draft: draftOK, start: []apiStep{drop, ended(apiJobDone)},
			wantStdout: []string{"deploy j1 ended: done"},
			wantSleeps: []string{"2"}, wantStarts: 2,
		},
		{
			// A reverse proxy answers for a TierPlan it cannot reach, with a page that is not JSON.
			name: "a proxy that cannot reach TierPlan", draft: draftOK,
			start: []apiStep{
				{status: 502, body: "<html>bad gateway</html>"}, {status: 504, body: "<html>timeout</html>"}, ended(apiJobDone),
			},
			wantStdout: []string{"deploy j1 ended: done"},
			wantSleeps: []string{"2", "2"}, wantStarts: 3,
		},
		refusedAtOnce(409, "operation_locked", "another operation holds the environment"),
		refusedAtOnce(422, "idempotency_key_mismatch", "this key was used for another request"),
		refusedAtOnce(403, "token_read_only", "this token may only read"),
		{
			name: "a refusal while the deploy runs", draft: draftOK,
			start:    []apiStep{started, problem(401, "", "invalid_token", "the token is not valid")},
			wantExit: 1, wantStderr: []string{"HTTP 401", "invalid_token", "deploy j1 may still be running"},
			wantSleeps: []string{"3"}, wantStarts: 2,
		},
		{
			name: "a 429 that does not end", draft: draftOK, start: []apiStep{capped}, wantExit: 1,
			wantStderr: []string{"gave up", "HTTP 429", "may still be running", "DEPLOY_KEY=my-key"}, deployKey: "my-key",
			wantSleeps: slices.Repeat([]string{"7"}, 19), wantStarts: 20,
		},
		{
			// One answer of 202 starts the count again, so the script gives up after 20 in a row and not 20 in all.
			name: "a 503 that does not end", draft: draftOK, start: []apiStep{unavailable, started, unavailable},
			wantExit: 1, wantStderr: []string{"gave up", "HTTP 503", "may still be running"},
			wantSleeps: append([]string{"5", "3"}, slices.Repeat([]string{"5"}, 19)...), wantStarts: 22,
		},
		{
			name: "no answer at all, without end", draft: draftOK, start: []apiStep{drop}, wantExit: 1,
			wantStderr: []string{"gave up", "may still be running"},
			wantSleeps: slices.Repeat([]string{"2"}, 19), wantStarts: 20,
		},
		{
			name: "a key of the caller's own", deployKey: "ci-run-42", draft: draftOK,
			start: []apiStep{started, ended(apiJobDone)}, wantStdout: []string{"deploy j1 ended: done"},
			wantSleeps: []string{"3"}, wantStarts: 2,
		},
		{
			name: "a base path", prefix: "/tierplan", draft: draftOK, start: []apiStep{ended(apiJobDone)},
			wantStdout: []string{"deploy j1 ended: done"}, wantStarts: 1,
		},
		{
			name: "a stack with no saved draft", draft: apiStep{status: 200, body: `{"version":0,"isDraft":false}`},
			wantExit: 1, wantStderr: []string{"no saved draft"},
		},
		{
			name: "a variable that is not set", unset: "STACK_ID",
			wantExit: 2, wantStderr: []string{"STACK_ID is not set"},
		},
	}

	madeKey := regexp.MustCompile(`^deploy-[0-9a-f]{32}$`)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &apiFake{prefix: tc.prefix, draft: tc.draft, start: tc.start}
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
			if tc.deployKey != "" {
				env = append(env, "DEPLOY_KEY="+tc.deployKey)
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

			if code != tc.wantExit {
				t.Errorf("want exit %d\n%s", tc.wantExit, report)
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
			var want []string
			if tc.unset == "" {
				want = append(want, "GET "+tc.prefix+"/api/env/e1/stacks/s1/draft")
				want = append(want, slices.Repeat([]string{"POST " + tc.prefix + "/api/env/e1/stacks/s1/deploys"}, tc.wantStarts)...)
			}
			if strings.Join(fake.seen, "\n") != strings.Join(want, "\n") {
				t.Errorf("requests:\n%s\nwant:\n%s\n%s", strings.Join(fake.seen, "\n"), strings.Join(want, "\n"), report)
			}
			switch {
			case tc.wantStarts == 0:
			case tc.deployKey != "":
				if fake.key != tc.deployKey {
					t.Errorf("the key was %q, want DEPLOY_KEY %q", fake.key, tc.deployKey)
				}
			case !madeKey.MatchString(fake.key):
				t.Errorf("the made key is %q, want one of 32 random hex digits", fake.key)
			}
			// The key is said as soon as it is chosen, so that a run cut off by hand or by a CI system can be followed.
			if tc.wantStarts > 0 && !strings.HasPrefix(stderr.String(), "DEPLOY_KEY="+fake.key+"\n") {
				t.Errorf("standard error does not begin with the key\n%s", report)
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

// apiLimitsSection and apiRotateSection are the sections whose numbers the tests below hold to the code.
const (
	apiLimitsSection = "Limits"
	apiNarrowSection = "Narrow a token to some environments"
	apiDeploySection = "Start a deploy and wait for it"
)

// apiLimitRows is a phrase row for each number docs/api.md quotes. The numbers come from the constants of
// the code and from the bounds of the job route's timeout parameter in openapi.json, and the words around
// them are the page's own. The "about 12 containers" and the 60-second proxy are an estimate and not a limit
// of the code, so the page says "about" and no row looks for them.
func apiLimitRows(t *testing.T) []guidePhrase {
	t.Helper()
	timeout, ok := openAPIDoc(t).operation(t, "/api/jobs/{jobId}", "get").param("timeout")
	if !ok || timeout.Schema.Minimum == nil || timeout.Schema.Maximum == nil {
		t.Fatal("GET /api/jobs/{jobId} has no timeout parameter with a minimum and a maximum")
	}
	def, _ := timeout.Schema.Default.(float64)
	return []guidePhrase{
		{apiLimitsSection, fmt.Sprintf("%d failed attempts", bearerFailBurst)},
		{apiLimitsSection, "then one more every " + guideWords(bearerFailEvery)},
		{apiLimitsSection, fmt.Sprintf("At most %d jobs running at once", jobs.DefaultMaxRunningPerUser)},
		{apiLimitsSection, fmt.Sprintf("At most %d of them for one API token", jobs.DefaultMaxRunningPerToken)},
		// An Idempotency-Key's time is said twice too: among the limits and beside the script.
		{apiLimitsSection, "known for " + guideWords(jobstore.KeyLifetime) + " from its first use"},
		{apiDeploySection, "for " + guideWords(jobstore.KeyLifetime) + " from its first use"},
		{apiLimitsSection, fmt.Sprintf("At most %d waits at once", api.DefaultMaxWaits)},
		{apiLimitsSection, fmt.Sprintf("From %d to %d seconds", int(*timeout.Schema.Minimum), int(*timeout.Schema.Maximum))},
		{apiLimitsSection, fmt.Sprintf("%d by default", int(def))},
		{apiLimitsSection, "kept " + jobKeptPhrase(jobstore.Retention)},
		{apiLimitsSection, jobCountPhrase(jobstore.MaxEnded)},
		{apiLimitsSection, jobFloorPhrase(jobstore.MinRetention)},
		{apiLimitsSection, fmt.Sprintf("above %d KiB", jobstore.MaxItemsBytes>>10)},
		{apiLimitsSection, "once the job has left memory, " + guideWords(jobs.DefaultRetention) + " after it ends"},
		// What a 404 on a job means is said twice: among the limits and beside the deploy script.
		{apiLimitsSection, "ended more than " + accessDays(jobstore.Retention) + " ago"},
		{apiDeploySection, "ended more than " + accessDays(jobstore.Retention) + " ago"},
		{apiDeploySection, "beyond the newest " + jobCount(jobstore.MaxEnded)},
		{apiDeploySection, jobFloorPhrase(jobstore.MinRetention)},
		{apiLimitsSection, fmt.Sprintf("At most %d live tokens", access.MaxLiveTokens)},
		{apiNarrowSection, "The old secret still works for " + guideWords(access.TokenRotationOverlap)},
		{apiLimitsSection, "`" + config.EnvAPITokens + "`"},
		{apiLimitsSection, "`" + config.EnvAPITokenWrites + "`"},
	}
}

// TestDocsAPILimits: every number in the limits section is the constant of the code, and the page names the
// variables the code reads (D-20). Each row is changed in a copy of the page and must be seen.
func TestDocsAPILimits(t *testing.T) {
	doc := docText(t, apiDocName)
	rows := apiLimitRows(t)

	t.Run("real", func(t *testing.T) {
		for _, p := range checkGuidePhrases(doc, rows) {
			t.Error(p)
		}
	})
	t.Run("missing section", func(t *testing.T) {
		if got := checkGuidePhrases("# nothing", rows); len(got) == 0 {
			t.Fatal("a page without the limits section was accepted")
		}
	})
	guidePhrasesBite(t, doc, rows)

	// The variable of the trusted proxies is read by a table in internal/config that exports no name for it, so
	// the source is searched for it. The page must say it exactly as the code reads it.
	t.Run("trusted proxies variable", func(t *testing.T) {
		const name = "TIERPLAN_TRUSTED_PROXIES"
		src, err := os.ReadFile("../config/config.go")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), `"`+name+`"`) {
			t.Fatalf("internal/config no longer reads %s: change the page and this test", name)
		}
		if got := checkGuidePhrases(doc, []guidePhrase{{apiLimitsSection, "`" + name + "`"}}); len(got) != 0 {
			t.Error(got[0])
		}
	})
}

var (
	apiPathRe      = regexp.MustCompile(`/api/[A-Za-z0-9_{}$/.\-]*`)
	apiVarRe       = regexp.MustCompile(`\$\{?[A-Za-z_][A-Za-z0-9_]*\}?`)
	apiBraceRe     = regexp.MustCompile(`\{[^}]*\}`)
	apiSpanRe      = regexp.MustCompile("`([^`\n]+)`")
	apiClaimRe     = regexp.MustCompile("(?m)^\\|\\s*`(GET|POST|PUT|PATCH|DELETE) (/api/[^`\\s]+)`\\s*\\|\\s*([^|]+?)\\s*\\|")
	apiCallRe      = regexp.MustCompile(`(?m)^\s*call (GET|POST|PUT|PATCH|DELETE) "[^"]*?(/api/[^"?]*)`)
	apiBearerRe    = regexp.MustCompile(`Bearer\s*(\S*)`)
	apiBearerArgRe = regexp.MustCompile(`(?:-H|--header)[ =]*["']?Authorization: Bearer`)
	apiTokenRe     = regexp.MustCompile(`\btp[us]_[A-Za-z0-9]{20,}`)
	apiClassWords  = map[string]string{"read-only": "read", "read and write": "write"}
)

// apiNormPath turns a path of the page or of openapi.json into one shape: a trailing dot or slash is
// dropped, and a shell variable ($ENV_ID) or a template ({envId}) becomes {}.
func apiNormPath(p string) string {
	p = strings.TrimRight(p, "./-")
	p = apiVarRe.ReplaceAllString(p, "{}")
	return apiBraceRe.ReplaceAllString(p, "{}")
}

// apiCodeRegions are the fenced blocks and the code spans of the page: the places where it names a route.
func apiCodeRegions(doc string) (fenced, spans []string) {
	var block []string
	var prose []string
	in := false
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if in {
				fenced = append(fenced, strings.Join(block, "\n"))
				block = nil
			}
			in = !in
			continue
		}
		if in {
			block = append(block, line)
		} else {
			prose = append(prose, line)
		}
	}
	for _, m := range apiSpanRe.FindAllStringSubmatch(strings.Join(prose, "\n"), -1) {
		spans = append(spans, m[1])
	}
	return fenced, spans
}

// checkAPIRoutes reports every route the page names that is not a path of openapi.json or token-routes.md,
// every route the page says needs a read-only or a read and write token whose x-tierplan-token says another
// word, and every route an example calls that the page's table of token classes does not list.
func checkAPIRoutes(doc string, ops oaDocument, tokenRoutes string) []string {
	known := map[string]bool{}
	for p := range ops.Paths {
		known[apiNormPath(p)] = true
	}
	for _, p := range apiPathRe.FindAllString(tokenRoutes, -1) {
		known[apiNormPath(p)] = true
	}
	byRoute := map[string]oaOperation{}
	for p, byMethod := range ops.Paths {
		for m, op := range byMethod {
			byRoute[strings.ToUpper(m)+" "+apiNormPath(p)] = op
		}
	}

	var bad []string
	fenced, spans := apiCodeRegions(doc)
	for _, region := range append(append([]string(nil), fenced...), spans...) {
		for _, p := range apiPathRe.FindAllString(region, -1) {
			if !known[apiNormPath(p)] {
				bad = append(bad, fmt.Sprintf("the page names %s, which is not a path of openapi.json or token-routes.md", p))
			}
		}
	}

	claimed := map[string]bool{}
	for _, line := range strings.Split(doc, "\n") {
		m := apiClaimRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		want, isClass := apiClassWords[m[3]]
		if !isClass {
			continue
		}
		key := m[1] + " " + apiNormPath(m[2])
		claimed[key] = true
		op, ok := byRoute[key]
		switch {
		case !ok:
			bad = append(bad, fmt.Sprintf("the page says %s %s needs a %s token, and openapi.json has no such operation", m[1], m[2], m[3]))
		case op.TokenClass != want:
			bad = append(bad, fmt.Sprintf("the page says %s %s needs a %s token, and openapi.json says x-tierplan-token %q", m[1], m[2], m[3], op.TokenClass))
		}
	}

	// A route an example calls must be in that table, so its class is stated where it is used.
	for _, region := range fenced {
		for _, m := range apiCallRe.FindAllStringSubmatch(region, -1) {
			if key := m[1] + " " + apiNormPath(m[2]); !claimed[key] {
				bad = append(bad, fmt.Sprintf("an example calls %s, and the page's table does not say which token it needs", key))
			}
		}
		// A curl command with no -X is a GET.
		if strings.Contains(region, "curl") && !apiCallRe.MatchString(region) {
			for _, p := range apiPathRe.FindAllString(region, -1) {
				if key := "GET " + apiNormPath(p); !claimed[key] {
					bad = append(bad, fmt.Sprintf("a curl example calls %s, and the page's table does not say which token it needs", key))
				}
			}
		}
	}
	for _, span := range spans {
		if !strings.Contains(span, "curl") {
			continue
		}
		for _, p := range apiPathRe.FindAllString(span, -1) {
			if key := "GET " + apiNormPath(p); !claimed[key] {
				bad = append(bad, fmt.Sprintf("a curl example calls %s, and the page's table does not say which token it needs", key))
			}
		}
	}
	sort.Strings(bad)
	return bad
}

// TestDocsAPIRoutes: every route in an example exists in openapi.json, with the token class the page says.
func TestDocsAPIRoutes(t *testing.T) {
	doc := docText(t, apiDocName)
	ops := openAPIDoc(t)
	tokenRoutes := docText(t, "token-routes.md")

	t.Run("real", func(t *testing.T) {
		for _, p := range checkAPIRoutes(doc, ops, tokenRoutes) {
			t.Error(p)
		}
		if len(apiClaimRe.FindAllString(doc, -1)) < 5 {
			t.Error("the page's table of token classes has fewer than the five routes the examples use")
		}
	})

	t.Run("known-bad", func(t *testing.T) {
		const claim = "| `POST /api/env/{envId}/stacks/{stackId}/deploys` | read and write |"
		if !strings.Contains(doc, claim) {
			t.Fatalf("the page's table lacks %q", claim)
		}
		cases := map[string]string{
			"a read token said for a write route": strings.Replace(doc, claim, "| `POST /api/env/{envId}/stacks/{stackId}/deploys` | read-only |", 1),
			"a route that does not exist":         doc + "\nSee `GET /api/nothing/here` too.\n",
			"a path that does not exist":          doc + "\nSee `/api/env/{envId}/not-a-route`.\n",
			"a claim for a route that is not":     strings.Replace(doc, claim, claim+"\n| `GET /api/not-a-route` | read-only |", 1),
			"a route the table does not list":     strings.Replace(doc, claim, "", 1),
		}
		for name, bad := range cases {
			t.Run(name, func(t *testing.T) {
				if got := checkAPIRoutes(bad, ops, tokenRoutes); len(got) == 0 {
					t.Fatal("the change was not noticed")
				}
			})
		}
	})
}

// checkAPINoToken reports text that looks like a token, and a Bearer in a code block that is followed by
// something other than a variable.
func checkAPINoToken(doc string) []string {
	var bad []string
	for _, m := range apiTokenRe.FindAllString(doc, -1) {
		bad = append(bad, fmt.Sprintf("the page holds text of the shape of a token: %.8s...", m))
	}
	fenced, spans := apiCodeRegions(doc)
	for _, region := range append(append([]string(nil), fenced...), spans...) {
		if apiBearerArgRe.MatchString(region) {
			bad = append(bad, "an example puts the token on curl's command line, where the process list shows it")
		}
		for _, m := range apiBearerRe.FindAllStringSubmatch(region, -1) {
			if m[1] != "" && !strings.HasPrefix(m[1], "$") {
				bad = append(bad, fmt.Sprintf("a Bearer in a code block is followed by %q and not by a variable", m[1]))
			}
		}
	}
	return bad
}

// TestDocsAPIShowsNoToken: no page shows a token, or a command with a token written into it.
func TestDocsAPIShowsNoToken(t *testing.T) {
	doc := docText(t, apiDocName)
	if bad := checkAPINoToken(doc); len(bad) != 0 {
		t.Fatalf("docs/%s shows a token:\n%s", apiDocName, strings.Join(bad, "\n"))
	}
	if !strings.Contains(doc, "Bearer $TIERPLAN_TOKEN") {
		t.Fatal("the page has no example with Bearer $TIERPLAN_TOKEN, so the check above looked at nothing")
	}
	cases := map[string]string{
		"a personal token":        doc + "\n`tpu_" + strings.Repeat("a1", 12) + "`\n",
		"a service token":         doc + "\n```bash\necho tps_" + strings.Repeat("Z9", 15) + "\n```\n",
		"a bearer with a value":   doc + "\n```bash\ncurl -H 'Authorization: Bearer abc123' x\n```\n",
		"a bearer as an argument": doc + "\n```bash\ncurl -H \"Authorization: Bearer $TIERPLAN_TOKEN\" x\n```\n",
		"a bearer in a span":      doc + "\nSend `Authorization: Bearer abc123`.\n",
	}
	for name, bad := range cases {
		t.Run("known-bad/"+name, func(t *testing.T) {
			if got := checkAPINoToken(bad); len(got) == 0 {
				t.Fatal("the change was not noticed")
			}
		})
	}
}

// apiSections are the second-level headings of docs/api.md in the order D-15 gives: the first call, what a
// token can do, narrowing, jobs, errors, limits, what a token can never do, service accounts, the reference.
var apiSections = []string{
	"Five minutes to a first call",
	"Read-only or read and write",
	"Narrow a token to some environments",
	"Start a deploy and wait for it",
	"Errors by code",
	"Limits",
	"What a token can never do",
	"Service accounts",
	"The API reference",
}

// apiHeadings are the "## " headings of the page outside code fences, in order.
func apiHeadings(doc string) []string {
	var out []string
	fenced := false
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
		}
		if !fenced && strings.HasPrefix(line, "## ") {
			out = append(out, strings.TrimSpace(strings.TrimPrefix(line, "## ")))
		}
	}
	return out
}

// checkAPISections reports a heading that is missing, one that is extra and one that stands out of order.
func checkAPISections(doc string) []string {
	got := apiHeadings(doc)
	var bad []string
	pos := map[string]int{}
	for i, h := range got {
		pos[h] = i
	}
	last := -1
	for _, want := range apiSections {
		i, ok := pos[want]
		switch {
		case !ok:
			bad = append(bad, fmt.Sprintf("the page has no section %q", want))
		case i < last:
			bad = append(bad, fmt.Sprintf("the section %q stands before one that must come first", want))
		default:
			last = i
		}
	}
	if len(got) != len(apiSections) {
		bad = append(bad, fmt.Sprintf("the page has %d sections, want %d: %q", len(got), len(apiSections), got))
	}
	return bad
}

// TestDocsAPISections: the page has its nine sections and they stand in the order of D-15. A page with the
// jobs before the narrowing, a missing section and an extra one are each tried and must be seen.
func TestDocsAPISections(t *testing.T) {
	doc := docText(t, apiDocName)
	for _, p := range checkAPISections(doc) {
		t.Error(p)
	}

	moved := func() string {
		narrow := guideSection(doc, "Narrow a token to some environments")
		jobs := guideSection(doc, "Start a deploy and wait for it")
		if narrow == "" || jobs == "" {
			t.Fatal("the page lacks the narrowing or the jobs section")
		}
		return strings.Replace(strings.Replace(doc, narrow, "@@N@@", 1), jobs, narrow, 1)
	}
	swapped := strings.Replace(moved(), "@@N@@", guideSection(doc, "Start a deploy and wait for it"), 1)
	cases := map[string]string{
		"jobs before narrowing":   swapped,
		"a section missing":       strings.Replace(doc, "## Limits\n", "### Limits\n", 1),
		"an extra section":        doc + "\n## One more\n",
		"a section renamed":       strings.Replace(doc, "## The API reference", "## The reference", 1),
		"a heading in a fence":    strings.Replace(doc, "## Errors by code", "```\n## Errors by code\n```", 1),
		"errors after the limits": strings.Replace(strings.Replace(doc, "## Errors by code", "## @@E@@", 1), "## Limits", "## Errors by code", 1),
	}
	for name, bad := range cases {
		t.Run("known-bad/"+name, func(t *testing.T) {
			if got := checkAPISections(bad); len(got) == 0 {
				t.Fatal("the change was not noticed")
			}
		})
	}
}
