// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	selfUpdateStartPath = "/api/settings/self-update/start"
	// ownPassword is the password of the admin signInAdmin makes.
	ownPassword = "correct horse battery"
	// wrongPassword is nobody's.
	wrongPassword = "not the password at all"
)

// passwordClock replaces the clock the password budget is counted by.
func passwordClock(now func() time.Time) Option {
	return func(o *buildOptions) { o.passwordClock = now }
}

// caller is what a request is sent with.
type caller struct {
	cookie              *http.Cookie
	csrf, origin, token string
}

// answer is what came back, read to its end.
type answer struct {
	code   int
	header http.Header
	body   []byte
}

// problem is the type and the field errors of a refusal.
func (a answer) problem(t *testing.T) (string, []string) {
	t.Helper()
	var p struct {
		Type   string `json:"type"`
		Errors []struct {
			Location string `json:"location"`
			Message  string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(a.body, &p); err != nil {
		t.Fatalf("not a problem: %v: %d %s", err, a.code, a.body)
	}
	var fields []string
	for _, e := range p.Errors {
		fields = append(fields, e.Location+" "+e.Message)
	}
	return p.Type, fields
}

// send makes one request as who and reads the whole of the answer.
func send(t *testing.T, client *http.Client, method, url string, who caller, body string) answer {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	check(t, err)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if who.cookie != nil {
		req.AddCookie(who.cookie)
	}
	if who.csrf != "" {
		req.Header.Set("X-CSRF-Token", who.csrf)
	}
	if who.origin != "" {
		req.Header.Set("Origin", who.origin)
	}
	if who.token != "" {
		req.Header.Set("Authorization", "Bearer "+who.token)
	}
	resp, err := client.Do(req)
	check(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: the answer was cut off: %v", method, url, err)
	}
	return answer{code: resp.StatusCode, header: resp.Header, body: b}
}

func (u *updatable) admin() caller { return caller{cookie: u.cookie, csrf: u.csrf} }

// confirmation is what the readiness answer gives out for the release on offer.
func (u *updatable) confirmation() string {
	u.t.Helper()
	target, err := u.srv.releases.Target(u.t.Context())
	check(u.t, err)
	return driver.Confirmation(target)
}

// startAs sends a start with password and confirmation to the server of u.ts.
func (u *updatable) startAs(who caller, password, confirmation string) answer {
	u.t.Helper()
	body, err := json.Marshal(map[string]string{"currentPassword": password, "confirmation": confirmation})
	check(u.t, err)
	return send(u.t, u.ts.Client(), http.MethodPost, u.ts.URL+selfUpdateStartPath, who, string(body))
}

// routeRow is what one row of an update says of itself.
type routeRow struct{ actor, targetType, target, result, reason string }

// routeRows are the rows update.started, in order.
func routeRows(t *testing.T, srv *Server) []routeRow {
	t.Helper()
	rows, err := srv.Store().Read.Query(`SELECT actor_id, target_type, COALESCE(target_id, ''), result, COALESCE(reason, '')
		FROM audit_log WHERE action = ? ORDER BY seq`, audit.ActionUpdateStarted)
	check(t, err)
	defer func() { _ = rows.Close() }()
	var out []routeRow
	for rows.Next() {
		var r routeRow
		check(t, rows.Scan(&r.actor, &r.targetType, &r.target, &r.result, &r.reason))
		out = append(out, r)
	}
	check(t, rows.Err())
	return out
}

// untouched says that no update was started: no file, no job, no helper and nothing held.
func (u *updatable) untouched() {
	u.t.Helper()
	if files := folderBytes(u.t, u.dir); len(files) != 0 {
		u.t.Errorf("there are files of an update: %v", files)
	}
	var jobs int
	check(u.t, u.srv.Store().Read.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&jobs))
	if jobs != 0 {
		u.t.Errorf("%d jobs are on record, want none", jobs)
	}
	if n := len(u.fake.ContainerCreates()); n != 0 {
		u.t.Errorf("%d containers were created", n)
	}
	if u.srv.hold.Held() {
		u.t.Error("changes are held")
	}
}

// person makes a user with a role on environment env and signs them in.
func (u *updatable) person(name string, role rbac.Role, env string) caller {
	u.t.Helper()
	q := u.srv.Store().Q
	now := time.Now().UnixNano()
	check(u.t, q.InsertUser(u.t.Context(), sqlc.InsertUserParams{
		ID: "id-" + name, Username: name, PasswordHash: adminHash(u.t), CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}))
	_, err := u.srv.Store().Write.ExecContext(u.t.Context(),
		`INSERT INTO role_assignments (id, principal_type, principal_id, role_id, env_id, created_at) VALUES (?, 'user', ?, ?, ?, 1)`,
		"ra-"+name, "id-"+name, role.ID(), env)
	check(u.t, err)
	login := send(u.t, u.ts.Client(), http.MethodPost, u.ts.URL+"/api/auth/login", caller{},
		`{"username":"`+name+`","password":"`+ownPassword+`"}`)
	var in struct {
		CSRFToken string `json:"csrfToken"`
	}
	check(u.t, json.Unmarshal(login.body, &in))
	cookies := (&http.Response{Header: login.header}).Cookies()
	if login.code != http.StatusOK || len(cookies) != 1 || in.CSRFToken == "" {
		u.t.Fatalf("sign in as %s: %d %s", name, login.code, login.body)
	}
	return caller{cookie: cookies[0], csrf: in.CSRFToken}
}

// apiToken stores a token of owner for all environments.
func (u *updatable) apiToken(owner, prefix, mode, name string) caller {
	u.t.Helper()
	raw, err := auth.NewToken(prefix, rand.Reader)
	check(u.t, err)
	now := time.Now().UnixNano()
	check(u.t, u.srv.Store().Q.InsertAPIToken(u.t.Context(), sqlc.InsertAPITokenParams{
		ID: uuid.Must(uuid.NewV7()).String(), OwnerID: owner, Name: name, Hash: auth.HashToken(raw),
		Hint: auth.TokenHint(raw), Mode: mode, EnvScope: "all", CreatedAt: now, CreatedBy: "u1",
	}))
	return caller{token: raw}
}

// Only a signed-in instance admin starts an update, from the server's own page: every other caller is refused by the
// policy, before the password is looked at (D-01, success criterion 1).
func TestStartRoutePermissions(t *testing.T) {
	u := newUpdatable(t)
	ctx := t.Context()
	now := time.Now().UnixNano()
	_, err := u.srv.Store().Write.ExecContext(ctx,
		`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-a', 'agent', 'env a', '', 1, 1, 1)`)
	check(t, err)
	check(t, u.srv.Store().Q.InsertServiceAccount(ctx, sqlc.InsertServiceAccountParams{
		ID: "sa1", Username: "bot", CreatedBy: "u1", CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}))
	envAdmin := u.person("envadmin", rbac.RoleAdmin, "env-a")
	viewer := u.person("viewer", rbac.RoleViewer, "env-a")
	read := u.apiToken("u1", auth.PrefixPersonal, "read", "read")
	write := u.apiToken("u1", auth.PrefixPersonal, "write", "write")
	bot := u.apiToken("sa1", auth.PrefixService, "write", "bot")
	admin := u.admin()
	confirmation := u.confirmation()

	// Each token works on a route that takes tokens, so that the refusal below is this route's.
	for name, who := range map[string]caller{"read": read, "write": write, "service account": bot} {
		if a := send(t, u.ts.Client(), http.MethodGet, u.ts.URL+"/api/environments", who, ""); a.code != http.StatusOK {
			t.Fatalf("the %s token on GET /api/environments: %d %s", name, a.code, a.body)
		}
	}

	for _, c := range []struct {
		name string
		who  caller
		code int
		typ  string
	}{
		{"no session", caller{}, http.StatusUnauthorized, ""},
		{"an environment admin", envAdmin, http.StatusForbidden, ""},
		{"a viewer", viewer, http.StatusForbidden, ""},
		{"a read token of an instance admin", read, http.StatusForbidden, "token_not_permitted"},
		{"a write token of an instance admin", write, http.StatusForbidden, "token_not_permitted"},
		{"a service account's token", bot, http.StatusForbidden, "token_not_permitted"},
		{"an admin without the CSRF token", caller{cookie: admin.cookie}, http.StatusForbidden, "csrf_failed"},
		{"an admin with another CSRF token", caller{cookie: admin.cookie, csrf: envAdmin.csrf}, http.StatusForbidden, "csrf_failed"},
		{"an admin from another origin", caller{cookie: admin.cookie, csrf: admin.csrf, origin: "https://other.example"},
			http.StatusForbidden, "origin_mismatch"},
	} {
		a := u.startAs(c.who, wrongPassword, confirmation)
		if typ, fields := a.problem(t); a.code != c.code || typ != c.typ || len(fields) != 0 {
			t.Errorf("%s: %d %s, want %d with type %q", c.name, a.code, a.body, c.code, c.typ)
		}
	}
	if rows := routeRows(t, u.srv); len(rows) != 0 {
		t.Errorf("a refused caller's password was looked at: %+v", rows)
	}

	// The admin reaches the check of the password.
	a := u.startAs(admin, wrongPassword, confirmation)
	if typ, _ := a.problem(t); a.code != http.StatusUnprocessableEntity || typ != "validation_failed" {
		t.Errorf("an instance admin: %d %s, want the password to be asked about", a.code, a.body)
	}
	u.untouched()
}

// The password is asked for again, through the budget that every password question shares (D-02).
func TestStartRoutePassword(t *testing.T) {
	frozen := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	u := newUpdatable(t, passwordClock(func() time.Time { return frozen }))
	confirmation := u.confirmation()

	for i, password := range []string{"", wrongPassword, wrongPassword, wrongPassword, wrongPassword} {
		a := u.startAs(u.admin(), password, confirmation)
		typ, fields := a.problem(t)
		if a.code != http.StatusUnprocessableEntity || typ != "validation_failed" ||
			strings.Join(fields, ",") != "body.currentPassword current_password_incorrect" {
			t.Fatalf("try %d: %d %s, want 422 current_password_incorrect", i+1, a.code, a.body)
		}
	}

	// The sixth is not checked at all, so the right password starts nothing either.
	a := u.startAs(u.admin(), ownPassword, confirmation)
	var limited struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	}
	check(t, json.Unmarshal(a.body, &limited))
	if a.code != http.StatusTooManyRequests || limited.Type != "rate_limited" || limited.Detail == "" || a.header.Get("Retry-After") != "" {
		t.Errorf("the sixth try: %d %q %s, want 429 rate_limited with a detail and no Retry-After", a.code, a.header.Get("Retry-After"), a.body)
	}
	// It is the budget of the password change and of the write tokens.
	if code, body := u.post(u.ts, "/api/me/password",
		`{"currentPassword":"`+ownPassword+`","newPassword":"another long passphrase"}`); code != http.StatusTooManyRequests {
		t.Errorf("the password change after it: %d %s, want 429", code, body)
	}

	wrong := routeRow{actor: "u1", targetType: "user", target: "u1", result: "failure", reason: "current_password_incorrect"}
	denied := routeRow{actor: "u1", targetType: "user", target: "u1", result: "denied", reason: "rate_limited"}
	want := []routeRow{wrong, wrong, wrong, wrong, wrong, denied}
	if got := routeRows(t, u.srv); !slices.Equal(got, want) {
		t.Errorf("rows %+v, want %+v", got, want)
	}
	u.untouched()
}

// An instance admin with their password starts the update the page showed, and gets the whole answer although the
// server closes. The next start is told that an update runs (D-05, D-54).
func TestStartRouteAccepted(t *testing.T) {
	u := newUpdatable(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	go func() { u.ran <- u.srv.run(u.ctx, ln) }()
	testsupport.Await(t, "the server to listen", u.srv.Listening())
	client := trustedClient(t, u.srv.cfg)
	url := httpsBase(ln.Addr().String()) + selfUpdateStartPath
	confirmation := u.confirmation()

	// Another value than the one of the offer starts nothing.
	stale := send(t, client, http.MethodPost, url, u.admin(), `{"currentPassword":"`+ownPassword+`","confirmation":"update-stale"}`)
	if typ, _ := stale.problem(t); stale.code != http.StatusConflict || typ != "offer_changed" {
		t.Fatalf("a stale confirmation: %d %s, want 409 offer_changed", stale.code, stale.body)
	}
	want := []routeRow{{actor: "u1", targetType: audit.TargetTypeTierPlan, target: "v0.4.0", result: "failure", reason: "offer_changed"}}
	if got := routeRows(t, u.srv); !slices.Equal(got, want) {
		t.Errorf("rows %+v, want %+v", got, want)
	}
	u.untouched()

	a := send(t, client, http.MethodPost, url, u.admin(), `{"currentPassword":"`+ownPassword+`","confirmation":"`+confirmation+`"}`)
	if a.code != http.StatusAccepted {
		t.Fatalf("the start: %d %s, want 202", a.code, a.body)
	}
	var started struct {
		UpdateID  string `json:"updateId"`
		JobID     string `json:"jobId"`
		StatusURL string `json:"statusUrl"`
		GiveUp    int    `json:"giveUpAfterSeconds"`
	}
	check(t, json.Unmarshal(a.body, &started))
	if started.UpdateID == "" || started.JobID == "" || started.StatusURL != "/api/jobs/"+started.JobID || started.GiveUp <= 0 {
		t.Errorf("the start = %s", a.body)
	}
	if a.header.Get("Location") != started.StatusURL || a.header.Get("Retry-After") == "" || a.header.Get("Cache-Control") != "no-store" {
		t.Errorf("headers %v", a.header)
	}
	u.closed()

	// Changes are held from here on, and the database is closed: the next start is refused before anything reads it.
	again := u.startAs(u.admin(), ownPassword, confirmation)
	if typ, _ := again.problem(t); again.code != http.StatusServiceUnavailable || typ != "updating" ||
		again.header.Get("Retry-After") == "" || again.header.Get("X-TierPlan-Updating") != "1" {
		t.Errorf("a second start: %d %v %s, want 503 updating", again.code, again.header, again.body)
	}
}

// The password goes to the check and nowhere else: not to the log, the audit log, an answer, the files of the update or
// the helper (T-52-65).
func TestStartRoutePasswordStaysOut(t *testing.T) {
	const canary = "canary-52-password-7Qm"
	logs := &lockedBuffer{}
	clock := acmetest.NewClock(updateStartedAt)
	u := newUpdatableLogged(t, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})), updateClock(clock)).run()
	hash, err := auth.HashPassword(canary)
	check(t, err)
	_, err = u.srv.Store().Write.ExecContext(t.Context(), `UPDATE users SET password_hash = ? WHERE id = 'u1'`, hash)
	check(t, err)
	confirmation := u.confirmation()

	answers := []answer{
		u.startAs(u.admin(), canary+"-wrong", confirmation),
		u.startAs(u.admin(), canary, "update-stale"),
		u.startAs(u.admin(), canary, confirmation),
	}
	for i, code := range []int{http.StatusUnprocessableEntity, http.StatusConflict, http.StatusAccepted} {
		if answers[i].code != code {
			t.Fatalf("answer %d: %d %s, want %d", i, answers[i].code, answers[i].body, code)
		}
		if bytes.Contains(answers[i].body, []byte(canary)) {
			t.Errorf("answer %d holds the password", i)
		}
	}

	// The update goes on to its files: the snapshot, the plan and the helper.
	req := u.closed()
	stubExec(t, func() error { return nil })
	ended := make(chan error, 1)
	go func() { ended <- Restart(u.ctx, RestartExec, req) }()
	clock.AwaitTimer(t, time.Second)
	u.stop()
	check(t, testsupport.Await(t, "the process to end", ended))

	// The database with its audit log, the snapshot and every file of the update are under the data directory.
	read := 0
	check(t, filepath.WalkDir(u.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		raw, err := os.ReadFile(path) //nolint:gosec // a file of the test's own data directory
		if err != nil {
			return err
		}
		read++
		if bytes.Contains(raw, []byte(canary)) {
			t.Errorf("%s holds the password", path)
		}
		return nil
	}))
	if files := folderBytes(t, u.dir); files["plan.json"] == "" || len(u.snapshots()) != 1 || read < 3 {
		t.Errorf("the update made no files to look at: %d read, %v", read, files)
	}
	helper, err := json.Marshal(u.fake.ContainerCreates())
	check(t, err)
	if len(u.fake.ContainerCreates()) != 1 || bytes.Contains(helper, []byte(canary)) {
		t.Errorf("the helper: %s", helper)
	}
	if !strings.Contains(logs.String(), "an update of TierPlan begins") {
		t.Error("the log was not captured")
	}
	if strings.Contains(logs.String(), canary) {
		t.Error("the log holds the password")
	}
}

// recordedServer is a server whose own container answers its inspect as the recorded one of name did, with the data
// directory of the test in place of the recorded one. A recording of a swarm has its service, with one replica pinned
// to its manager, and both nodes. change may alter the document or the engine before the server reads them.
func recordedServer(t *testing.T, name string, change func(*container.InspectResponse, *dockertest.FakeConfig)) (*httptest.Server, *http.Cookie) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "selfupdate", "testdata", name)) //nolint:gosec // G304: a recording of this repository
	check(t, err)
	var doc container.InspectResponse
	check(t, json.Unmarshal(raw, &doc))
	dir := dataDir(t)
	cfg := dockertest.FakeConfig{Hostname: "node-1", Version: "29.1.0"}
	for i := range doc.Mounts {
		if doc.Mounts[i].Destination == "/data" {
			doc.Mounts[i].Destination = dir
		}
		if doc.Mounts[i].Name != "" {
			cfg.Volumes = append(cfg.Volumes, dockertest.FakeVolume{Name: doc.Mounts[i].Name, Driver: "local"})
		}
	}
	if id := doc.Config.Labels["com.docker.swarm.service.id"]; id != "" {
		const manager, worker = "gxi0n6rfp7cfif5ng6jt9efqa", "t3kd346h4klqg4fnqgi3cfj84"
		cfg.SwarmState, cfg.SwarmControl, cfg.SwarmNodeID = "active", true, manager
		if doc.Config.Labels["com.docker.swarm.node.id"] == worker {
			cfg.Hostname, cfg.SwarmControl, cfg.SwarmNodeID = "node-2", false, worker
		} else {
			cfg.ServiceRows = []dockertest.FakeService{{
				ID: id, Name: doc.Config.Labels["com.docker.swarm.service.name"], Replicas: 1, Desired: 1,
				Constraints: []string{"node.hostname == node-1"},
			}}
			cfg.NodeRows = []dockertest.FakeNode{
				{ID: manager, Hostname: "node-1", Role: "manager"},
				{ID: worker, Hostname: "node-2", Role: "worker"},
			}
		}
	}
	if change != nil {
		change(&doc, &cfg)
	}
	cfg.Containers = []dockertest.FakeContainer{{
		ID: doc.ID, Names: []string{doc.Name}, Image: doc.Config.Image, State: "running",
		Inspect: dockertest.FakeInspect{Document: &doc},
	}}
	fake := dockertest.NewFake(t, cfg)
	srv, err := Build(t.Context(), testConfig(t, engineEnv(dir, fake)), slog.New(slog.DiscardHandler),
		append([]Option{WithSelfContainerID(doc.ID)}, noSchedules()...)...)
	check(t, err)
	ts := httptest.NewTLSServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close()
	})
	cookie, _ := signInAdmin(t, srv, ts)
	return ts, cookie
}

// selfUpdateNow is the answer of the state route.
type selfUpdateNow struct {
	Button     string         `json:"button"`
	InProgress map[string]any `json:"inProgress"`
	Last       map[string]any `json:"last"`
}

func stateOf(t *testing.T, ts *httptest.Server, cookie *http.Cookie) selfUpdateNow {
	t.Helper()
	a := send(t, ts.Client(), http.MethodGet, ts.URL+selfUpdatePath, caller{cookie: cookie}, "")
	var got selfUpdateNow
	if a.code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", selfUpdatePath, a.code, a.body)
	}
	check(t, json.Unmarshal(a.body, &got))
	return got
}

// The server says whether there is a button, so that the page reads no shape and no verdict for itself (D-06, D-09).
func TestSelfUpdateButton(t *testing.T) {
	for _, c := range []struct {
		name, recording, want string
		change                func(*container.InspectResponse, *dockertest.FakeConfig)
	}{
		{"docker run", "docker-run.json", "show", nil},
		{"compose", "compose.json", "show", nil},
		{"a swarm service", "swarm-service.json", "show", nil},
		{"a swarm stack", "swarm-stack.json", "show", nil},
		{"a swarm worker, which cannot be updated", "swarm-worker.json", "hidden", nil},
		{"data that is not mounted", "docker-run.json", "hidden", func(doc *container.InspectResponse, _ *dockertest.FakeConfig) {
			doc.Mounts = nil
		}},
		{"data on a network volume", "swarm-stack.json", "hidden", func(_ *container.InspectResponse, cfg *dockertest.FakeConfig) {
			for i := range cfg.Volumes {
				cfg.Volumes[i].Options = map[string]string{"type": "nfs", "o": "addr=192.0.2.9,rw", "device": ":/export"}
			}
		}},
		{"a container that cannot be read", "docker-run.json", "hidden", func(_ *container.InspectResponse, cfg *dockertest.FakeConfig) {
			cfg.FailRead = func(path string) string {
				if strings.HasPrefix(path, "/containers") {
					return "the daemon is unwell"
				}
				return ""
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ts, cookie := recordedServer(t, c.recording, c.change)
			if got := stateOf(t, ts, cookie); got.Button != c.want || got.InProgress != nil || got.Last != nil {
				t.Errorf("state = %+v, want button %s and nothing else", got, c.want)
			}
		})
	}
}

// What runs is told from the start of an update to its end: by the old server before it closes, from the plan's file by
// whichever server answers while there is no result, and not after that.
func TestSelfUpdateInProgress(t *testing.T) {
	t.Run("on the old server before it closes", func(t *testing.T) {
		u := newUpdatable(t)
		if got := stateOf(t, u.ts, u.cookie); got.InProgress != nil || got.Button != "show" {
			t.Fatalf("before the start: %+v", got)
		}
		a := u.startAs(u.admin(), ownPassword, u.confirmation())
		var started struct {
			UpdateID string `json:"updateId"`
		}
		check(t, json.Unmarshal(a.body, &started))
		if a.code != http.StatusAccepted {
			t.Fatalf("the start: %d %s", a.code, a.body)
		}
		if _, there, err := u.folder.ReadPlan(); there || err != nil {
			t.Fatalf("plan.json %v %v before the server has closed", there, err)
		}
		got := stateOf(t, u.ts, u.cookie)
		if got.Button != "hidden" || got.InProgress["updateId"] != started.UpdateID || got.InProgress["from"] != "v0.3.0" ||
			got.InProgress["to"] != "v0.4.0" || got.InProgress["startedBy"] != "admin" || got.InProgress["startedAt"] == "" {
			t.Errorf("after the start: %+v", got)
		}
	})

	t.Run("from the files", func(t *testing.T) {
		srv, ts, admin := installServer(t, slog.New(slog.DiscardHandler))
		f := exchange.Open(srv.DataDir().Path)
		plan := probationPlan()
		check(t, f.WritePlan(plan))
		want := map[string]any{
			"updateId": probationID, "from": "v0.5.0", "to": "v0.5.1", "startedAt": "2027-01-02T10:00:00Z", "startedBy": "admin",
		}
		if got := stateOf(t, ts, admin); !reflect.DeepEqual(got.InProgress, want) || got.Button != "hidden" || got.Last != nil {
			t.Errorf("a plan without a result: %+v", got)
		}
		// Held, as the new server is until the update has ended.
		srv.hold.Begin()
		if got := stateOf(t, ts, admin); !reflect.DeepEqual(got.InProgress, want) {
			t.Errorf("while held: %+v", got)
		}
		srv.hold.Lift()

		// A result of an earlier update does not end this one.
		res := selfupdatewire.Result{
			UpdateID: "0199b7c2-1111-7000-8000-00000000ffff", Outcome: selfupdatewire.OutcomeUpdated,
			By: selfupdatewire.PartyHelper, Step: selfupdatewire.StepUpdated, From: plan.From, To: plan.To, Actor: plan.Actor,
		}
		check(t, f.WriteResult(res))
		if got := stateOf(t, ts, admin); !reflect.DeepEqual(got.InProgress, want) || got.Last == nil {
			t.Errorf("with an earlier result: %+v", got)
		}
		res.UpdateID = probationID
		check(t, f.WriteResult(res))
		if got := stateOf(t, ts, admin); got.InProgress != nil || got.Last["updateId"] != probationID {
			t.Errorf("with its result: %+v", got)
		}

		// A person that the plan does not name is nobody, not an empty name.
		plan.UpdateID, plan.Actor = "0199b7c2-1111-7000-8000-00000000eeee", selfupdatewire.Actor{}
		check(t, f.WritePlan(plan))
		if got := stateOf(t, ts, admin); got.InProgress["updateId"] != plan.UpdateID || got.InProgress["startedBy"] != nil {
			t.Errorf("a plan without a person: %+v", got)
		} else if _, there := got.InProgress["startedBy"]; !there {
			t.Error("startedBy is left out")
		}

		// What cannot be read is never "no update".
		check(t, os.WriteFile(f.Path(selfupdatewire.PlanFile), []byte(`{`), 0o600))
		if a := send(t, ts.Client(), http.MethodGet, ts.URL+selfUpdatePath, caller{cookie: admin}, ""); a.code != http.StatusInternalServerError {
			t.Errorf("a plan that cannot be read: %d %s, want 500", a.code, a.body)
		}
	})
}

// Every outcome is told with everything the page needs, and nothing that the file does not know is made up (D-42, D-74).
func TestSelfUpdateLast(t *testing.T) {
	srv, ts, admin := installServer(t, slog.New(slog.DiscardHandler))
	f := exchange.Open(srv.DataDir().Path)
	started, finished := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC), time.Date(2027, 1, 2, 10, 2, 0, 0, time.UTC)
	code := 3
	base := selfupdatewire.Result{
		UpdateID: probationID, By: selfupdatewire.PartyHelper, From: probationPlan().From, To: probationPlan().To,
		StartedAt: started, FinishedAt: finished,
	}
	for _, c := range []struct {
		name   string
		change func(*selfupdatewire.Result)
		want   map[string]any
	}{
		{"updated", func(r *selfupdatewire.Result) {
			r.Outcome, r.Step, r.Actor = selfupdatewire.OutcomeUpdated, selfupdatewire.StepUpdated, probationPlan().Actor
		}, map[string]any{"outcome": "updated", "reason": "", "startedBy": "admin", "nothingChanged": false, "dataRestored": false, "exitCode": nil}},
		{"rolled back", func(r *selfupdatewire.Result) {
			r.Outcome, r.Reason, r.DataRestored, r.ExitCode = selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited, true, &code
			r.Actor = probationPlan().Actor
		}, map[string]any{"outcome": "rolled_back", "reason": "exited", "startedBy": "admin", "nothingChanged": false, "dataRestored": true, "exitCode": float64(3)}},
		{"a state that changed, of which nothing is known", func(r *selfupdatewire.Result) {
			r.Outcome, r.Reason, r.By = selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStateChanged, selfupdatewire.PartyServer
		}, map[string]any{"outcome": "failed", "reason": "state_changed", "startedBy": nil, "nothingChanged": false, "dataRestored": false, "exitCode": nil}},
	} {
		res := base
		c.change(&res)
		check(t, f.WriteResult(res))
		for k, v := range map[string]any{
			"updateId": probationID, "from": "v0.5.0", "to": "v0.5.1",
			"startedAt": "2027-01-02T10:00:00Z", "finishedAt": "2027-01-02T10:02:00Z", "hasLog": false,
			"service": false, "snapshot": "", "settingsNotRestored": false,
		} {
			c.want[k] = v
		}
		if got := stateOf(t, ts, admin); !reflect.DeepEqual(got.Last, c.want) || got.InProgress != nil {
			t.Errorf("%s: last = %v, want %v", c.name, got.Last, c.want)
		}
	}
}

// readinessNow is what the page starts an update with.
type readinessNow struct {
	Confirmation *string `json:"confirmation"`
	NoTarget     string  `json:"noTarget"`
	Target       *struct {
		Version    string          `json:"version"`
		Image      string          `json:"image"`
		RolledBack json.RawMessage `json:"rolledBack"`
	} `json:"target"`
}

// confirmed is the confirmation of the answer.
func (r readinessNow) confirmed() string { return *r.Confirmation }

func (u *updatable) readiness() readinessNow {
	u.t.Helper()
	a := send(u.t, u.ts.Client(), http.MethodGet, u.ts.URL+readinessPath, u.admin(), "")
	var got readinessNow
	if a.code != http.StatusOK {
		u.t.Fatalf("GET %s: %d %s", readinessPath, a.code, a.body)
	}
	check(u.t, json.Unmarshal(a.body, &got))
	if got.Confirmation == nil {
		u.t.Fatalf("GET %s has no confirmation: %s", readinessPath, a.body)
	}
	return got
}

// The readiness answer gives out the value the start is confirmed with, for the release it names (D-02, D-05).
func TestReadinessConfirmation(t *testing.T) {
	u := newUpdatable(t)
	digest := releasetest.Refs()[release.ServerRepository]["0.4.0"]
	first := u.readiness()
	if first.Target == nil || first.Target.Version != "v0.4.0" || first.Target.Image != release.ServerRepository+":0.4.0@"+digest {
		t.Fatalf("target = %+v", first.Target)
	}
	if *first.Confirmation == "" || *first.Confirmation != u.confirmation() || u.readiness().confirmed() != *first.Confirmation {
		t.Errorf("confirmation = %q", *first.Confirmation)
	}
	if string(first.Target.RolledBack) != "null" {
		t.Errorf("rolledBack = %s, want null", first.Target.RolledBack)
	}

	at := time.Date(2027, 1, 1, 9, 30, 0, 0, time.UTC)
	rolledBack := func(version string, reason selfupdatewire.Reason) string {
		t.Helper()
		check(t, u.folder.WriteRolledBack(selfupdatewire.RolledBack{UpdateID: probationID, Versions: []selfupdatewire.RolledBackVersion{
			{Version: version, Digest: digest, At: at, Reason: reason},
		}}))
		return string(u.readiness().Target.RolledBack)
	}
	for _, c := range []struct {
		version string
		reason  selfupdatewire.Reason
		want    string
	}{
		{"v0.4.0", selfupdatewire.ReasonUnhealthy, `{"at":"2027-01-01T09:30:00Z","reason":"unhealthy"}`},
		{"v0.4.0", "of_a_later_version", `{"at":"2027-01-01T09:30:00Z","reason":"unknown"}`},
		{"v0.3.9", selfupdatewire.ReasonUnhealthy, `null`},
	} {
		if got := rolledBack(c.version, c.reason); got != c.want {
			t.Errorf("rolled-back.json with %s %s: rolledBack = %s, want %s", c.version, c.reason, got, c.want)
		}
	}
	// A list that cannot be read takes no answer away: it is a warning on the page, not a check.
	check(t, os.WriteFile(u.folder.Path(selfupdatewire.RolledBackFile), []byte(`{`), 0o600))
	if got := u.readiness(); string(got.Target.RolledBack) != "null" || got.confirmed() != *first.Confirmation {
		t.Errorf("an unreadable list: %+v", got.Target)
	}
	check(t, os.Remove(u.folder.Path(selfupdatewire.RolledBackFile)))

	// Another digest under the same version is another offer: the value of the old one starts nothing.
	other := "sha256:" + strings.Repeat("5", 64)
	_, err := u.srv.Store().Write.ExecContext(t.Context(), `UPDATE release_versions SET server_digest = ? WHERE version = 'v0.4.0'`, other)
	check(t, err)
	changed := u.readiness()
	if changed.confirmed() == *first.Confirmation || changed.Target.Image != release.ServerRepository+":0.4.0@"+other {
		t.Errorf("after the digest changed: %+v", changed.Target)
	}
	a := u.startAs(u.admin(), ownPassword, *first.Confirmation)
	if typ, _ := a.problem(t); a.code != http.StatusConflict || typ != "offer_changed" {
		t.Errorf("the old value: %d %s, want 409 offer_changed", a.code, a.body)
	}
	_, err = u.srv.Store().Write.ExecContext(t.Context(), `UPDATE release_versions SET server_digest = ? WHERE version = 'v0.4.0'`, digest)
	check(t, err)

	// The start takes what the answer gave.
	if a := u.startAs(u.admin(), ownPassword, u.readiness().confirmed()); a.code != http.StatusAccepted {
		t.Errorf("the start with the value of the answer: %d %s", a.code, a.body)
	}

	t.Run("with nothing on offer", func(t *testing.T) {
		_, ts, admin := installServer(t, slog.New(slog.DiscardHandler))
		a := send(t, ts.Client(), http.MethodGet, ts.URL+readinessPath, caller{cookie: admin}, "")
		var got readinessNow
		check(t, json.Unmarshal(a.body, &got))
		if a.code != http.StatusOK || got.Target != nil || got.Confirmation == nil || *got.Confirmation != "" {
			t.Errorf("GET %s: %d %s, want no target and an empty confirmation", readinessPath, a.code, a.body)
		}
	})
}

// A page that waits for an update reads the state from a server that holds every change. The readiness checks ask the
// engine to create something, so a held server does not make them.
func TestSelfUpdateStateWhileHeld(t *testing.T) {
	srv, ts, admin := installServer(t, slog.New(slog.DiscardHandler))
	check(t, exchange.Open(srv.DataDir().Path).WritePlan(probationPlan()))
	srv.hold.Begin()
	t.Cleanup(srv.hold.Lift)

	a := send(t, ts.Client(), http.MethodGet, ts.URL+selfUpdatePath, caller{cookie: admin}, "")
	var got selfUpdateNow
	check(t, json.Unmarshal(a.body, &got))
	if a.code != http.StatusOK || a.header.Get(httpx.UpdatingHeader) != "1" || got.InProgress["updateId"] != probationID || got.Button != "hidden" {
		t.Errorf("the state: %d %v %s", a.code, a.header, a.body)
	}
	a = send(t, ts.Client(), http.MethodGet, ts.URL+readinessPath, caller{cookie: admin}, "")
	if typ, _ := a.problem(t); a.code != http.StatusServiceUnavailable || typ != httpx.ProblemUpdating {
		t.Errorf("the readiness: %d %s, want 503 updating", a.code, a.body)
	}
}

// While changes are held the log is read like anything else, and a dismissal is refused like any change (D-12, D-63).
func TestSelfUpdateNoticeWhileHeld(t *testing.T) {
	srv, ts, admin := installServer(t, slog.New(slog.DiscardHandler))
	f := exchange.Open(srv.DataDir().Path)
	plan := probationPlan()
	check(t, f.WritePlan(plan))
	check(t, f.WriteResult(selfupdatewire.Result{
		UpdateID: plan.UpdateID, Outcome: selfupdatewire.OutcomeRolledBack, By: selfupdatewire.PartyHelper, From: plan.From, To: plan.To,
	}))
	check(t, f.WriteFailedLog([]byte("a line\n")))
	srv.hold.Begin()
	t.Cleanup(srv.hold.Lift)

	a := send(t, ts.Client(), http.MethodGet, ts.URL+selfUpdatePath+"/log", caller{cookie: admin}, "")
	if a.code != http.StatusOK || a.header.Get(httpx.UpdatingHeader) != "1" {
		t.Errorf("the log: %d %v", a.code, a.header)
	}
	a = send(t, ts.Client(), http.MethodPost, ts.URL+selfUpdatePath+"/dismiss", caller{cookie: admin}, `{"updateId":"`+plan.UpdateID+`","outcome":"rolled_back"}`)
	if typ, _ := a.problem(t); a.code != http.StatusServiceUnavailable || typ != httpx.ProblemUpdating {
		t.Errorf("the dismissal: %d %s, want 503 updating", a.code, a.body)
	}
}
