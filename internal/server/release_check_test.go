// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	releasesPath     = "/api/settings/releases"
	releaseCheckPath = "/api/settings/releases/check"
	releaseNotesPath = "/api/settings/releases/notes"
)

// releaseRig is a server with an admin signed in whose release check reads the offline registry and
// judges signatures against the frozen trusted root.
type releaseRig struct {
	*servertest.Server
	registry *releasetest.Registry
	rounds   chan release.Outcome
}

// newReleaseRig starts the server as version, with no scheduler: a round is made when it is asked
// for. seams adds to what the check is given.
func newReleaseRig(t *testing.T, version string, seams ...func(*server.ReleaseCheckOptions)) *releaseRig {
	t.Helper()
	return startReleaseRig(t, servertest.Options{Host: "127.0.0.1", Version: version}, seams...)
}

// startReleaseRig starts the server that options describes, with a check of the rig's own.
func startReleaseRig(t *testing.T, options servertest.Options, seams ...func(*server.ReleaseCheckOptions)) *releaseRig {
	t.Helper()
	r := &releaseRig{registry: releasetest.NewRegistry(), rounds: make(chan release.Outcome, 8)}
	o := server.ReleaseCheckOptions{
		Transport:    r.registry,
		EmbeddedRoot: releasetest.TrustedRoot(),
		Ended:        func(out release.Outcome) { r.rounds <- out },
	}
	for _, seam := range seams {
		seam(&o)
	}
	options.Release = &o
	r.Server = servertest.Start(t, options)
	return r
}

// newSteppedReleaseRig is a v0.3.0 rig on a clock the test sets, for a test that asks for more than
// one check: a second one is started no sooner than a minute after the first.
func newSteppedReleaseRig(t *testing.T) (*releaseRig, *setClock) {
	t.Helper()
	clock := &setClock{}
	clock.set(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	return newReleaseRig(t, "v0.3.0", func(o *server.ReleaseCheckOptions) { o.Clock = clock }), clock
}

// releaseState is the body of the state route.
type releaseState struct {
	Enabled           bool   `json:"enabled"`
	StoredEnabled     bool   `json:"storedEnabled"`
	Locked            bool   `json:"locked"`
	LockVar           string `json:"lockVar"`
	Running           string `json:"running"`
	UnavailableReason string `json:"unavailableReason"`
	Offer             *struct {
		Version string `json:"version"`
	} `json:"offer"`
	Skip *struct {
		Version  string `json:"version"`
		UserName string `json:"userName"`
		At       string `json:"at"`
	} `json:"skip"`
	Blocked *struct {
		Version string `json:"version"`
		Reason  string `json:"reason"`
	} `json:"blocked"`
	LastCheckAt   string `json:"lastCheckAt"`
	LastOkAt      string `json:"lastOkAt"`
	LastErrorCode string `json:"lastErrorCode"`
	Checking      bool   `json:"checking"`
}

func (r *releaseRig) state(t *testing.T) releaseState {
	t.Helper()
	code, body := r.Do(http.MethodGet, releasesPath, nil)
	var s releaseState
	if code != http.StatusOK || json.Unmarshal(body, &s) != nil {
		t.Fatalf("GET %s: %d %s", releasesPath, code, body)
	}
	return s
}

// check asks for a check and waits for its round to end.
func (r *releaseRig) check(t *testing.T) release.Outcome {
	t.Helper()
	if code, body := r.Do(http.MethodPost, releaseCheckPath, nil); code != http.StatusAccepted {
		t.Fatalf("POST %s: %d %s", releaseCheckPath, code, body)
	}
	return testsupport.Await(t, "the release check to end", r.rounds)
}

// beforeStored is how many of the requests so far a round waits for before it stores what it found:
// all of them but those for release notes, which follow.
func (r *releaseRig) beforeStored() int {
	n := 0
	for _, req := range r.registry.Requests() {
		if req.Host != "api.github.com" {
			n++
		}
	}
	return n
}

// releaseTables is every column of every row of the two tables of the release check, as text, so that
// two readings are equal only when nothing was written between them.
func (r *releaseRig) releaseTables(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	for _, query := range []string{
		`SELECT * FROM release_check_state ORDER BY id`,
		`SELECT * FROM release_versions ORDER BY version`,
	} {
		out.WriteString(query + "\n")
		dumpRows(t, r.Core().Store().Read, query, &out)
	}
	return out.String()
}

func dumpRows(t *testing.T, db *sql.DB, query string, out *strings.Builder) {
	t.Helper()
	rows, err := db.QueryContext(testsupport.Context(t), query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			t.Fatal(err)
		}
		for i, column := range columns {
			fmt.Fprintf(out, "%s=%#v ", column, values[i])
		}
		out.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// TestReleaseCheckEndToEnd walks the whole path of a check once: a v0.3.0 server is asked for one,
// reads the registry, verifies the four images of v0.4.0, stores what it found and then says that
// v0.4.0 is available.
func TestReleaseCheckEndToEnd(t *testing.T) {
	clock := &setClock{}
	checked := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock.set(checked)
	r := newReleaseRig(t, "v0.3.0", func(o *server.ReleaseCheckOptions) { o.Clock = clock })

	before := r.state(t)
	if before.Running != "v0.3.0" || before.UnavailableReason != "" || before.Offer != nil ||
		before.LastCheckAt != "" || before.LastOkAt != "" || before.LastErrorCode != "" || before.Checking {
		t.Fatalf("state before any check: %+v", before)
	}
	if sent := r.registry.Requests(); len(sent) != 0 {
		t.Fatalf("%d requests were made before anyone asked for a check", len(sent))
	}

	if out := r.check(t); out.Err != nil || out.Cancelled || out.Offer != "v0.4.0" {
		t.Fatalf("round: %+v", out)
	}
	after := r.state(t)
	if after.Offer == nil || after.Offer.Version != "v0.4.0" {
		t.Fatalf("no offer of v0.4.0 after the check: %+v", after)
	}
	if after.LastCheckAt == "" || after.LastOkAt != after.LastCheckAt || after.LastErrorCode != "" || after.Checking {
		t.Fatalf("state after a successful check: %+v", after)
	}

	// What is stored: the digests that were verified, which are those of the four indexes (D-13).
	db := r.Core().Store().Read
	var version, status, serverDigest, agentDigest, ingressDigest, keepalivedDigest string
	var verifiedAt int64
	if err := db.QueryRowContext(testsupport.Context(t), `SELECT version, status, server_digest, agent_digest, ingress_digest, keepalived_digest, verified_at
		FROM release_versions`).Scan(&version, &status, &serverDigest, &agentDigest, &ingressDigest, &keepalivedDigest, &verifiedAt); err != nil {
		t.Fatalf("read release_versions: %v", err)
	}
	if version != "v0.4.0" || status != "verified" || verifiedAt != checked.UnixNano() {
		t.Errorf("release_versions: %s %s verified at %d, want v0.4.0 verified at %d", version, status, verifiedAt, checked.UnixNano())
	}
	refs := releasetest.Refs()
	for _, c := range []struct{ repository, got string }{
		{release.ServerRepository, serverDigest},
		{release.AgentRepository, agentDigest},
		{release.IngressRepository, ingressDigest},
		{release.KeepalivedRepository, keepalivedDigest},
	} {
		if want := refs[c.repository]["0.4.0"]; want == "" || c.got != want {
			t.Errorf("the stored digest of %s is %q, want %q", c.repository, c.got, want)
		}
	}
	var lastCheck, lastOK int64
	var code, offered string
	var rows int
	if err := db.QueryRowContext(testsupport.Context(t), `SELECT last_check_at, last_ok_at, last_error_code, offered_version,
		(SELECT COUNT(*) FROM release_versions) FROM release_check_state`).Scan(&lastCheck, &lastOK, &code, &offered, &rows); err != nil {
		t.Fatalf("read release_check_state: %v", err)
	}
	if lastCheck != checked.UnixNano() || lastOK != checked.UnixNano() || code != "" || offered != "v0.4.0" || rows != 1 {
		t.Errorf("release_check_state: checked %d, ok %d, code %q, offer %q, with %d version rows; want both %d, no code, v0.4.0 and 1",
			lastCheck, lastOK, code, offered, rows, checked.UnixNano())
	}

	var repositories []string
	for _, image := range release.Images {
		repositories = append(repositories, strings.TrimPrefix(image.Repository, "ghcr.io/"))
	}
	var paths []string
	for _, req := range r.registry.Requests() {
		if ua := req.Header.Get("User-Agent"); ua != "tierplan/v0.3.0" {
			t.Errorf("%s %s%s: User-Agent %q", req.Method, req.Host, req.Path, ua)
		}
		if ref := req.Header.Get("Referer"); ref != "" {
			t.Errorf("%s %s%s: Referer %q", req.Method, req.Host, req.Path, ref)
		}
		switch {
		case req.Host == "pkg-containers.githubusercontent.com":
		// The trusted root is asked of sigstore's mirror; the registry has none, so the server takes
		// the one the test gave it.
		case req.Host == "tuf-repo-cdn.sigstore.dev":
		// The notes of the release on offer, which GitHub does not know here.
		case req.Host == "api.github.com" && req.Path == "/repos/ianglennon/tierplan/releases/tags/v0.4.0":
		case req.Host == "ghcr.io" && req.Path == "/token":
		case req.Host == "ghcr.io" && slices.ContainsFunc(repositories, func(name string) bool {
			return strings.HasPrefix(req.Path, "/v2/"+name+"/")
		}):
			paths = append(paths, req.Path)
		default:
			t.Errorf("a request outside the four repositories: %s %s%s", req.Method, req.Host, req.Path)
		}
	}
	// The referrers of each verified index were read, under its fallback tag.
	for _, image := range release.Images {
		index := refs[image.Repository]["0.4.0"]
		want := "/v2/" + strings.TrimPrefix(image.Repository, "ghcr.io/") + "/manifests/" + strings.Replace(index, ":", "-", 1)
		if !slices.Contains(paths, want) {
			t.Errorf("the bundles of %s were not asked for: no request for %s", image.Component, want)
		}
	}
}

// releaseNotes is the body of the notes route.
type releaseNotes struct {
	Releases []struct {
		Version string `json:"version"`
		Body    string `json:"body"`
		Missing bool   `json:"missing"`
	} `json:"releases"`
	OlderOmitted bool `json:"olderOmitted"`
}

func (r *releaseRig) notes(t *testing.T) releaseNotes {
	t.Helper()
	code, body := r.Do(http.MethodGet, releaseNotesPath, nil)
	var n releaseNotes
	if code != http.StatusOK || json.Unmarshal(body, &n) != nil {
		t.Fatalf("GET %s: %d %s", releaseNotesPath, code, body)
	}
	return n
}

// TestReleaseNotesOnServer: a check brings the notes to the server, which tells them on their own
// route and nowhere else: neither the state nor a warning holds any of their text. Once the offered
// release runs, there is nothing left to tell, without a request (REL-04).
func TestReleaseNotesOnServer(t *testing.T) {
	const marker = "MARKER-of-the-notes"
	r := newReleaseRig(t, "v0.3.0")
	r.registry.Notes("v0.4.0", http.StatusOK, marker)
	if out := r.check(t); out.Offer != "v0.4.0" || out.Err != nil {
		t.Fatalf("round: %+v", out)
	}
	n := r.notes(t)
	if len(n.Releases) != 1 || n.Releases[0].Version != "v0.4.0" || n.Releases[0].Body != marker || n.Releases[0].Missing || n.OlderOmitted {
		t.Fatalf("notes: %+v", n)
	}
	for _, path := range []string{"/api/warnings", releasesPath} {
		if code, body := r.Do(http.MethodGet, path, nil); code != http.StatusOK || strings.Contains(string(body), marker) {
			t.Errorf("GET %s: %d, holds the text of the notes: %s", path, code, body)
		}
	}

	sent := len(r.registry.Requests())
	for _, version := range []string{"v0.4.0", "v0.4.1"} {
		r.Restart(version)
		if n := r.notes(t); len(n.Releases) != 0 {
			t.Errorf("notes as %s: %+v, want none", version, n)
		}
	}
	if got := len(r.registry.Requests()); got != sent {
		t.Errorf("%d requests were made after the restarts, want none", got-sent)
	}
}

// refusedUnavailable wants 409 release_check_unavailable.
func refusedUnavailable(t *testing.T, code int, body []byte) {
	t.Helper()
	if code != http.StatusConflict || problemTypeOf(body) != "release_check_unavailable" {
		t.Fatalf("status %d %s, want 409 release_check_unavailable", code, body)
	}
}

// TestReleaseCheckOnOtherBuilds: a build that is no release of this source contacts nothing and
// says which of the two it is (D-01).
func TestReleaseCheckOnOtherBuilds(t *testing.T) {
	for _, tc := range []struct {
		name, version, source, reason string
	}{
		{"a development build", "dev", "", "not_release"},
		// What an edge build reports. It sorts below v0.4.0, so without the rule it would be
		// offered v0.4.0.
		{"an edge build", "v0.4.0-snapshot-ef9ac287", "", "not_release"},
		{"a build of another source", "v0.3.0", "https://github.com/someone/tierplan", "other_source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.source != "" {
				// Registered before the server's own cleanup, so it runs after the server has stopped.
				upstream := buildinfo.SourceURL
				buildinfo.SourceURL = tc.source
				t.Cleanup(func() { buildinfo.SourceURL = upstream })
			}
			r := newReleaseRig(t, tc.version)
			if s := r.state(t); s.UnavailableReason != tc.reason || s.Offer != nil || s.Checking {
				t.Fatalf("state: %+v, want unavailableReason %s", s, tc.reason)
			}
			code, body := r.Do(http.MethodPost, releaseCheckPath, nil)
			refusedUnavailable(t, code, body)
			if sent := r.registry.Requests(); len(sent) != 0 {
				t.Fatalf("%d requests were made, the first to %s%s", len(sent), sent[0].Host, sent[0].Path)
			}
		})
	}
}

// TestReleaseCheckNeedsAllFourImages: with any one of the four images not published, or not signed,
// nothing is offered (D-11, D-12).
func TestReleaseCheckNeedsAllFourImages(t *testing.T) {
	for _, image := range release.Images {
		// An image with no referrers under its fallback tag is an unsigned one.
		referrers := strings.Replace(releasetest.Refs()[image.Repository]["0.4.0"], ":", "-", 1)
		for name, tag := range map[string]string{"missing": "0.4.0", "unsigned": referrers} {
			reason := map[string]string{"missing": "incomplete", "unsigned": "unverified"}[name]
			t.Run(image.Component+" "+name, func(t *testing.T) {
				r := newReleaseRig(t, "v0.3.0")
				r.registry.Omit(image.Repository, tag)
				if out := r.check(t); out.Offer != "" || out.Err != nil || out.Cancelled {
					t.Fatalf("round: %+v, want no offer and no error", out)
				}
				if s := r.state(t); s.Offer != nil || s.LastErrorCode != "" || s.LastOkAt == "" {
					t.Fatalf("state: %+v, want a successful check with no offer", s)
				}
				if s := r.state(t); s.Blocked == nil || s.Blocked.Version != "v0.4.0" || s.Blocked.Reason != reason {
					t.Fatalf("blocked: %+v, want v0.4.0 %s", s.Blocked, reason)
				}
			})
		}
	}
}

// caller is who a request is made as: a session, or an API token.
type caller struct {
	cookie *http.Cookie
	csrf   string
	token  string
}

func (r *releaseRig) as(t *testing.T, c caller, method, path, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(testsupport.Context(t), method, r.URL+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cookie != nil {
		req.AddCookie(c.cookie)
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := r.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, out
}

// TestReleaseCheckPermissions: reading needs settings.read, the switch and Check now need
// settings.write, which only an instance admin holds, and no API token reaches any of them (D-25).
func TestReleaseCheckPermissions(t *testing.T) {
	r := newReleaseRig(t, "v0.3.0")
	ids := servertest.SeedArchetypes(t, r.Core().Store(), envA, envB)
	session := func(a servertest.Archetype) caller {
		cookie, csrf := servertest.SessionFor(t, r.Core(), ids[a])
		return caller{cookie: cookie, csrf: csrf}
	}

	const skipPath = releasesPath + "/skip"
	want := map[string]rbac.Perm{
		"GET " + releasesPath:      rbac.PermSettingsRead,
		"GET " + releaseNotesPath:  rbac.PermSettingsRead,
		"POST " + releaseCheckPath: rbac.PermSettingsWrite,
		"PUT " + releasesPath:      rbac.PermSettingsWrite,
		"PUT " + skipPath:          rbac.PermSettingsWrite,
		"DELETE " + skipPath:       rbac.PermSettingsWrite,
	}
	// The switch is sent off, so that a PUT that got through would show.
	routes := [][2]string{
		{http.MethodGet, releasesPath}, {http.MethodGet, releaseNotesPath},
		{http.MethodPost, releaseCheckPath}, {http.MethodPut, releasesPath},
		{http.MethodPut, skipPath}, {http.MethodDelete, skipPath},
	}
	bodyOf := func(method, path string) string {
		switch {
		case method != http.MethodPut:
			return ""
		case path == skipPath:
			return `{"version":"v0.4.0"}`
		}
		return `{"enabled":false}`
	}
	for _, rec := range server.NewRouter(server.RouterDeps{}).Routes() {
		if perm, ok := want[rec.Method+" "+rec.Path]; ok {
			if rec.Req.Perm != perm || rec.Req.Scope != rbac.ScopeGlobal {
				t.Errorf("%s %s needs %+v, want %s", rec.Method, rec.Path, rec.Req, perm)
			}
			delete(want, rec.Method+" "+rec.Path)
		}
	}
	if len(want) != 0 {
		t.Fatalf("not registered: %v", want)
	}

	for _, a := range []servertest.Archetype{
		servertest.ArchetypeEnvAdminA, servertest.ArchetypeOperatorA, servertest.ArchetypeViewerAll, servertest.ArchetypeNoGrant,
	} {
		c := session(a)
		for _, route := range routes {
			if code, body := r.as(t, c, route[0], route[1], bodyOf(route[0], route[1])); code != http.StatusForbidden {
				t.Errorf("%s: %s %s: %d %s, want 403", a, route[0], route[1], code, body)
			}
		}
	}

	code, body := r.Do(http.MethodPost, "/api/me/tokens", map[string]any{"name": "release", "mode": "read", "envScope": "all"})
	var created struct {
		Secret string `json:"secret"`
	}
	if code != http.StatusCreated || json.Unmarshal(body, &created) != nil || created.Secret == "" {
		t.Fatalf("create a token: status %d", code) // the body holds the secret
	}
	for _, route := range routes {
		code, body := r.as(t, caller{token: created.Secret}, route[0], route[1], bodyOf(route[0], route[1]))
		if code != http.StatusForbidden || problemTypeOf(body) != rbac.TokenNotPermitted {
			t.Errorf("an API token: %s %s: %d %s, want 403 %s", route[0], route[1], code, body, rbac.TokenNotPermitted)
		}
	}
	if sent := r.registry.Requests(); len(sent) != 0 {
		t.Fatalf("a refused caller made the server send %d requests", len(sent))
	}
	if st := r.state(t); !st.Enabled || !st.StoredEnabled {
		t.Fatalf("a refused caller turned the check off: %+v", st)
	}

	admin := session(servertest.ArchetypeInstanceAdmin)
	if code, body := r.as(t, admin, http.MethodGet, releasesPath, ""); code != http.StatusOK {
		t.Fatalf("the instance admin reads the state: %d %s", code, body)
	}
	if code, body := r.as(t, admin, http.MethodPost, releaseCheckPath, ""); code != http.StatusAccepted {
		t.Fatalf("the instance admin checks: %d %s", code, body)
	}
	testsupport.Await(t, "the release check to end", r.rounds)
}

// roundsSent is how many rounds have read the tags at the registry: each does so once, signed in.
func (r *releaseRig) roundsSent() int {
	n := 0
	for _, req := range r.registry.Requests() {
		if strings.HasSuffix(req.Path, "/tags/list") && req.Header.Get("Authorization") != "" {
			n++
		}
	}
	return n
}

// TestReleaseCheckJoinsARunningRound: Check now during a round starts no other.
func TestReleaseCheckJoinsARunningRound(t *testing.T) {
	r, clock := newSteppedReleaseRig(t)
	arrived, release := r.registry.Hold(0)
	defer release()
	for range 2 {
		if code, body := r.Do(http.MethodPost, releaseCheckPath, nil); code != http.StatusAccepted {
			t.Fatalf("POST %s: %d %s", releaseCheckPath, code, body)
		}
		testsupport.Await(t, "a request of the round", arrived)
		if s := r.state(t); !s.Checking {
			t.Fatalf("state during a round: %+v", s)
		}
	}
	release()
	testsupport.Await(t, "the release check to end", r.rounds)

	// Rounds are made one after another, so when a second one has ended, a round that the second
	// Check now had asked for would have run before it.
	clock.add(time.Minute)
	r.check(t)
	if n := r.roundsSent(); n != 2 || len(r.rounds) != 0 {
		t.Fatalf("%d rounds reached the registry and %d are unread, want the first and the one asked for after it", n, len(r.rounds))
	}
}

// setClock is a clock the test sets. Nothing waits on it.
type setClock struct{ now atomic.Pointer[time.Time] }

func (c *setClock) set(t time.Time)                      { c.now.Store(&t) }
func (c *setClock) add(d time.Duration)                  { c.set(c.Now().Add(d)) }
func (c *setClock) Now() time.Time                       { return *c.now.Load() }
func (c *setClock) After(time.Duration) <-chan time.Time { return nil }

// TestReleaseCheckTurnedOff: a round that is under way when the check is turned off sends nothing
// more and is not a failed check: what the last one found stays as it was (D-20).
func TestReleaseCheckTurnedOff(t *testing.T) {
	const (
		stays  = iota // the check is turned off and stays off
		blinks        // it is off for one request and on again
	)
	for _, tc := range []struct {
		name string
		kind int
		// last holds the last request of the round in place of the first: nothing is left to refuse.
		last bool
	}{
		{"at its first request", stays, false},
		{"at its last request", stays, true},
		{"for a moment", blinks, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var off, blink atomic.Bool
			clock := &setClock{}
			start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			clock.set(start)
			r := newReleaseRig(t, "v0.3.0", func(o *server.ReleaseCheckOptions) {
				o.Clock = clock
				o.Enabled = func() bool { return !off.Load() && !blink.CompareAndSwap(true, false) }
			})
			r.check(t)
			first := r.beforeStored()
			// A second one, which finds the digests stored: the round that is cut off below is one of
			// those.
			clock.add(time.Minute)
			r.check(t)
			before := r.state(t)
			if before.Offer == nil || before.LastCheckAt == "" {
				t.Fatalf("the first check found nothing: %+v", before)
			}
			round := r.beforeStored() - first
			clock.set(start.Add(time.Hour))

			skip := 0
			if tc.last {
				skip = round - 1
			}
			arrived, release := r.registry.Hold(skip)
			defer release()
			if code, body := r.Do(http.MethodPost, releaseCheckPath, nil); code != http.StatusAccepted {
				t.Fatalf("POST %s: %d %s", releaseCheckPath, code, body)
			}
			testsupport.Await(t, "the held request", arrived)
			held := len(r.registry.Requests())
			if tc.kind == blinks {
				blink.Store(true)
			} else {
				off.Store(true)
			}
			release()
			out := testsupport.Await(t, "the release check to end", r.rounds)
			if !out.Cancelled || out.Code != "" {
				t.Fatalf("round: %+v, want it cancelled", out)
			}
			if sent := len(r.registry.Requests()); tc.kind == stays && sent != held {
				t.Errorf("%d requests were sent after the check was turned off", sent-held)
			}
			off.Store(false)
			after := r.state(t)
			if after.Offer == nil || after.Offer.Version != before.Offer.Version || after.LastCheckAt != before.LastCheckAt ||
				after.LastOkAt != before.LastOkAt || after.LastErrorCode != before.LastErrorCode || after.Checking {
				t.Fatalf("state after the cancelled round: %+v, want it as before: %+v", after, before)
			}
		})
	}
}

// TestServertestReachesNoReleaseHost: a server of servertest that was given nothing for its release
// check cannot reach a release host even with the check switched on, whatever version it reports
// (D-04).
func TestServertestReachesNoReleaseHost(t *testing.T) {
	// The default has the check off, so it is unset here: the transport is what is left to refuse.
	s := servertest.Start(t, servertest.Options{Host: "127.0.0.1", Version: "v0.3.0", Env: map[string]string{config.EnvReleaseCheck: ""}})
	if code, body := s.Do(http.MethodPost, releaseCheckPath, nil); code != http.StatusAccepted {
		t.Fatalf("POST %s: %d %s", releaseCheckPath, code, body)
	}
	out := testsupport.Await(t, "the release check to end", s.ReleaseRounds())
	if out.Err == nil || out.Offer != "" {
		t.Fatalf("round: %+v, want an error", out)
	}
	for _, want := range []string{"a test reaches no release host", "ghcr.io"} {
		if !strings.Contains(out.Err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, out.Err)
		}
	}
}

// TestReleaseOfferAcrossRestart: what a check found is in the database. A restarted server says it
// again without asking anyone, and a server that has since been upgraded to it, or past it, offers
// nothing (D-16).
func TestReleaseOfferAcrossRestart(t *testing.T) {
	r := newReleaseRig(t, "v0.3.0")
	r.check(t)
	found := r.state(t)
	if found.Offer == nil || found.Offer.Version != "v0.4.0" {
		t.Fatalf("the first check found no v0.4.0: %+v", found)
	}
	sent := len(r.registry.Requests())

	r.Restart("")
	if s := r.state(t); s.Offer == nil || s.Offer.Version != "v0.4.0" || s.LastCheckAt != found.LastCheckAt ||
		s.LastOkAt != found.LastOkAt || s.LastErrorCode != "" || s.Checking {
		t.Errorf("state after a restart: %+v, want it as before: %+v", s, found)
	}
	for _, version := range []string{"v0.4.0", "v0.4.1"} {
		r.Restart(version)
		if s := r.state(t); s.Running != version || s.Offer != nil || s.LastOkAt != found.LastOkAt {
			t.Errorf("state as %s: %+v, want no offer", version, s)
		}
	}
	// A build that does not check offers nothing either, whatever its database holds: this one sorts
	// below v0.4.0.
	r.Restart("v0.4.0-snapshot-ef9ac287")
	if s := r.state(t); s.UnavailableReason != "not_release" || s.Offer != nil || s.LastCheckAt != "" || s.LastOkAt != "" {
		t.Errorf("state of an edge build: %+v, want no offer and nothing of the last check", s)
	}
	if n := len(r.registry.Requests()); n != sent {
		t.Errorf("%d requests were made after the restarts, want none", n-sent)
	}
}

// TestReleaseCheckFailureKeepsTheOffer: a check that fails stores its time and why, and the offer
// stays, over a restart too (D-16).
func TestReleaseCheckFailureKeepsTheOffer(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, withOffer := range []bool{true, false} {
		t.Run(fmt.Sprintf("offer stored: %v", withOffer), func(t *testing.T) {
			clock := &setClock{}
			clock.set(start)
			r := newReleaseRig(t, "v0.3.0", func(o *server.ReleaseCheckOptions) { o.Clock = clock })
			var lastOK, offer string
			if withOffer {
				r.check(t)
				lastOK, offer = start.Format(time.RFC3339Nano), "v0.4.0"
			}
			versions := releaseVersions(t, r)
			clock.set(start.Add(time.Hour))
			r.registry.Fail(http.StatusInternalServerError)
			if out := r.check(t); out.Code != "registry_unreachable" || out.Err == nil || out.Cancelled || out.Offer != "" {
				t.Fatalf("round: %+v, want it failed", out)
			}

			want := func(when string) {
				t.Helper()
				s := r.state(t)
				got := ""
				if s.Offer != nil {
					got = s.Offer.Version
				}
				if got != offer || s.LastCheckAt != start.Add(time.Hour).Format(time.RFC3339Nano) ||
					s.LastOkAt != lastOK || s.LastErrorCode != "registry_unreachable" || s.Checking {
					t.Errorf("state %s: %+v, want offer %q, checked an hour after %s, ok %q and registry_unreachable",
						when, s, offer, start, lastOK)
				}
			}
			want("after the failed check")
			if now := releaseVersions(t, r); now != versions {
				t.Errorf("the failed check changed release_versions from\n%s\nto\n%s", versions, now)
			}
			r.Restart("")
			want("after a restart")
		})
	}
}

// releaseVersions is release_versions as text.
func releaseVersions(t *testing.T, r *releaseRig) string {
	t.Helper()
	var out strings.Builder
	dumpRows(t, r.Core().Store().Read, `SELECT * FROM release_versions ORDER BY version`, &out)
	return out.String()
}

// TestReleaseCheckTurnedOffStoresNothing: a round that ends because the check is off, or because the
// server stops, writes nothing: no check time, no error code, no version row (D-20).
func TestReleaseCheckTurnedOffStoresNothing(t *testing.T) {
	// The requests of one whole round, so that the last one of a round can be held: of a first one,
	// and of one that finds the digests it has stored and verifies nothing.
	whole, wholeClock := newSteppedReleaseRig(t)
	whole.check(t)
	round := whole.beforeStored()
	wholeClock.add(time.Minute)
	whole.check(t)
	repeat := whole.beforeStored() - round

	const (
		turnedOff = iota
		serverStops
	)
	for _, tc := range []struct {
		name string
		how  int
		// stored says that an earlier round has stored an offer.
		stored bool
		// held is how many requests of the round pass before the one that is held.
		held int
	}{
		{"turned off, empty database, first request", turnedOff, false, 0},
		{"turned off, empty database, last request", turnedOff, false, round - 1},
		{"turned off, offer stored, first request", turnedOff, true, 0},
		{"turned off, offer stored, last request", turnedOff, true, repeat - 1},
		{"server stops, empty database", serverStops, false, 0},
		{"server stops, offer stored", serverStops, true, repeat - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var off atomic.Bool
			clock := &setClock{}
			start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			clock.set(start)
			r := newReleaseRig(t, "v0.3.0", func(o *server.ReleaseCheckOptions) {
				o.Clock = clock
				o.Enabled = func() bool { return !off.Load() }
			})
			if tc.stored {
				r.check(t)
			}
			before := r.releaseTables(t)
			if stored := strings.Contains(before, "v0.4.0"); stored != tc.stored {
				t.Fatalf("an offer is stored: %v, want %v:\n%s", stored, tc.stored, before)
			}
			clock.set(start.Add(time.Hour))

			arrived, release := r.registry.Hold(tc.held)
			defer release()
			if code, body := r.Do(http.MethodPost, releaseCheckPath, nil); code != http.StatusAccepted {
				t.Fatalf("POST %s: %d %s", releaseCheckPath, code, body)
			}
			testsupport.Await(t, "the held request", arrived)
			if tc.how == serverStops {
				// The held request ends with its context, and the round with it.
				r.Restart("")
			} else {
				off.Store(true)
				release()
			}
			if out := testsupport.Await(t, "the release check to end", r.rounds); !out.Cancelled || out.Code != "" || out.Offer != "" {
				t.Fatalf("round: %+v, want it cancelled", out)
			}
			off.Store(false)
			if after := r.releaseTables(t); after != before {
				t.Errorf("the cancelled round wrote to the database: before\n%s\nafter\n%s", before, after)
			}
			if s := r.state(t); s.LastErrorCode != "" || s.Checking {
				t.Errorf("state once the check is on again: %+v, want no error code", s)
			}
		})
	}
}

// TestReleaseImagesAreTheOnesTheServerDeploys: a version is offered for the images an upgrade would
// deploy, so the names the check looks for are the ones the server uses (D-11). The test is here so
// that internal/release does not import the ingress code.
func TestReleaseImagesAreTheOnesTheServerDeploys(t *testing.T) {
	for _, c := range []struct{ component, checked, deployed string }{
		{release.ComponentAgent, release.AgentRepository, agents.ImageRepository},
		{release.ComponentIngress, release.IngressRepository, ingressdeploy.ImageRepository},
		{release.ComponentKeepalived, release.KeepalivedRepository, ingressdeploy.KeepalivedRepository},
	} {
		if c.checked != c.deployed {
			t.Errorf("the check looks for the %s image at %s, the server deploys %s", c.component, c.checked, c.deployed)
		}
	}
	var looked []string
	for _, image := range release.Images {
		looked = append(looked, image.Repository)
	}
	want := []string{release.ServerRepository, agents.ImageRepository, ingressdeploy.ImageRepository, ingressdeploy.KeepalivedRepository}
	if !slices.Equal(looked, want) {
		t.Errorf("the check looks for %v, want the four %v", looked, want)
	}
}
