// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const downloadPath = "/api/settings/self-update/download"

// downloadable is an updatable server whose engine does not hold the image of the release yet. Its pulls stop halfway
// until finish is called.
type downloadable struct {
	*updatable
	finish func()
}

func newDownloadable(t *testing.T) *downloadable {
	t.Helper()
	u := newUpdatable(t)
	halfway := make(chan struct{})
	d := &downloadable{updatable: u, finish: sync.OnceFunc(func() { close(halfway) })}
	t.Cleanup(d.finish)
	u.cfg.Images = slices.Clone(u.cfg.Images[:1])
	u.cfg.PullHalfway = halfway
	u.fake.Reconfigure(u.cfg)
	return d
}

// pinnedRelease is the image of the release the server offers, as the audit rows name it.
func pinnedRelease() (ref, digest string) {
	digest = releasetest.Refs()[release.ServerRepository]["0.4.0"]
	return release.ServerRepository + ":0.4.0@" + digest, digest
}

// jobNow is a job as GET /api/jobs/{jobId} answers it.
type jobNow struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	EnvID string `json:"envId"`
	State string `json:"state"`
	Items []struct {
		State   string            `json:"state"`
		Code    string            `json:"code"`
		Current int64             `json:"current"`
		Total   int64             `json:"total"`
		Unit    string            `json:"unit"`
		Result  map[string]string `json:"result"`
	} `json:"items"`
}

func (u *updatable) job(id, query string) jobNow {
	u.t.Helper()
	a := send(u.t, u.ts.Client(), http.MethodGet, u.ts.URL+"/api/jobs/"+id+query, u.admin(), "")
	var got jobNow
	if a.code != http.StatusOK {
		u.t.Fatalf("GET the job %s: %d %s", id, a.code, a.body)
	}
	check(u.t, json.Unmarshal(a.body, &got))
	if len(got.Items) != 1 {
		u.t.Fatalf("the job has %d items: %s", len(got.Items), a.body)
	}
	return got
}

// downloading sends the request that starts a download as who and returns the job's ID.
func (u *updatable) downloading(who caller) string {
	u.t.Helper()
	a := send(u.t, u.ts.Client(), http.MethodPost, u.ts.URL+downloadPath, who, "")
	var got struct {
		JobID string `json:"jobId"`
	}
	check(u.t, json.Unmarshal(a.body, &got))
	if a.code != http.StatusAccepted || got.JobID == "" {
		u.t.Fatalf("POST %s: %d %s", downloadPath, a.code, a.body)
	}
	return got.JobID
}

// pulling waits until the pull of the job reports bytes, by the events of the job.
func (u *updatable) pulling(id string) {
	u.t.Helper()
	job, events, cancel, err := u.srv.jobs.Subscribe(testsupport.Context(u.t), id, 0)
	check(u.t, err)
	defer cancel()
	if job.Items[0].Total > 0 {
		return
	}
	for ev := range events {
		if ev.Item != nil && ev.Item.Total > 0 {
			return
		}
	}
	u.t.Fatalf("the events of the job %s ended with no bytes reported", id)
}

// anotherAdmin makes a second instance admin and signs them in.
func (u *updatable) anotherAdmin(name string) caller {
	u.t.Helper()
	now := time.Now().UnixNano()
	check(u.t, u.srv.Store().Q.InsertUser(u.t.Context(), sqlc.InsertUserParams{
		ID: "id-" + name, Username: name, PasswordHash: adminHash(u.t), CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}))
	tx, err := u.srv.Store().Write.BeginTx(u.t.Context(), nil)
	check(u.t, err)
	defer func() { _ = tx.Rollback() }()
	check(u.t, rbac.GrantInstanceAdminTx(u.t.Context(), tx, u.srv.Store().Q, "id-"+name))
	check(u.t, tx.Commit())
	login := send(u.t, u.ts.Client(), http.MethodPost, u.ts.URL+"/api/auth/login", caller{},
		`{"username":"`+name+`","password":"`+ownPassword+`"}`)
	var in struct {
		CSRFToken string `json:"csrfToken"`
	}
	check(u.t, json.Unmarshal(login.body, &in))
	cookies := (&http.Response{Header: login.header}).Cookies()
	if login.code != http.StatusOK || len(cookies) != 1 {
		u.t.Fatalf("sign in as %s: %d %s", name, login.code, login.body)
	}
	return caller{cookie: cookies[0], csrf: in.CSRFToken}
}

// others are the callers that are not a signed-in instance admin: an environment's admin, a viewer and API tokens.
func (u *updatable) others() map[string]caller {
	u.t.Helper()
	now := time.Now().UnixNano()
	_, err := u.srv.Store().Write.ExecContext(u.t.Context(),
		`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-a', 'agent', 'env a', '', 1, 1, 1)`)
	check(u.t, err)
	check(u.t, u.srv.Store().Q.InsertServiceAccount(u.t.Context(), sqlc.InsertServiceAccountParams{
		ID: "sa1", Username: "bot", CreatedBy: "u1", CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}))
	return map[string]caller{
		"an environment admin":               u.person("envadmin", rbac.RoleAdmin, "env-a"),
		"a viewer":                           u.person("viewer", rbac.RoleViewer, "env-a"),
		"a read token of an instance admin":  u.apiToken("u1", auth.PrefixPersonal, "read", "read"),
		"a write token of an instance admin": u.apiToken("u1", auth.PrefixPersonal, "write", "write"),
		"a service account's token":          u.apiToken("sa1", auth.PrefixService, "write", "bot"),
	}
}

// auditRows are the rows of that action, in order.
func auditRows(t *testing.T, srv *Server, action string) []routeRow {
	t.Helper()
	rows, err := srv.Store().Read.QueryContext(context.Background(), `SELECT actor_id, target_type, COALESCE(target_id, ''), result, COALESCE(reason, '')
		FROM audit_log WHERE action = ? ORDER BY seq`, action)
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

// The job says whether the signature is checked or the image is downloaded, and how far the download is (D-07).
func TestDownloadJobTellsThePhase(t *testing.T) {
	d := newDownloadable(t)
	// The first request to the registry from here on is the download's, for the signature.
	arrived, answer := d.registry.Hold(0)
	defer answer()

	id := d.downloading(d.admin())
	testsupport.Await(t, "the registry to be asked for the signature", arrived)
	job := d.job(id, "")
	if job.Kind != "self_update_download" || job.EnvID != "" || job.State != jobs.JobRunning || job.Items[0].Result["phase"] != "signature" {
		t.Errorf("while the signature is checked: %+v", job)
	}
	if w := d.fake.Writes(); len(w) != 0 {
		t.Errorf("writes before the signature is verified: %v", w)
	}
	answer()

	d.pulling(id)
	it := d.job(id, "").Items[0]
	if it.Result["phase"] != "download" || it.Current != 1024 || it.Total != 2048 || it.Unit != "bytes" {
		t.Errorf("while the image is pulled: %+v", it)
	}
	d.finish()
	job = d.job(id, "?wait=true&timeout=50")
	if job.State != jobs.JobDone || job.Items[0].State != jobs.ItemDone || job.Items[0].Current != 2048 {
		t.Errorf("after the download: %+v", job)
	}
	ref, _ := pinnedRelease()
	want := []routeRow{{actor: "u1", targetType: "image", target: ref, result: "success"}}
	if got := auditRows(t, d.srv, audit.ActionImagePulled); !slices.Equal(got, want) {
		t.Errorf("rows %+v, want %+v", got, want)
	}
}

// The download starts like the other jobs, with the permission of the start of an update and no password, and takes no
// body: there is nothing to say (D-03, D-07).
func TestDownloadRoute(t *testing.T) {
	d := newDownloadable(t)
	others := d.others()
	admin := d.admin()

	cases := []struct {
		name string
		who  caller
		code int
		typ  string
	}{
		{"no session", caller{}, http.StatusUnauthorized, ""},
		{"an admin without the CSRF token", caller{cookie: admin.cookie}, http.StatusForbidden, "csrf_failed"},
		{"an admin from another origin", caller{cookie: admin.cookie, csrf: admin.csrf, origin: "https://other.example"},
			http.StatusForbidden, "origin_mismatch"},
	}
	for name, who := range others {
		typ := ""
		if who.token != "" {
			typ = "token_not_permitted"
		}
		cases = append(cases, struct {
			name string
			who  caller
			code int
			typ  string
		}{name, who, http.StatusForbidden, typ})
	}
	for _, c := range cases {
		a := send(t, d.ts.Client(), http.MethodPost, d.ts.URL+downloadPath, c.who, "")
		if typ, _ := a.problem(t); a.code != c.code || typ != c.typ {
			t.Errorf("%s: %d %s, want %d with type %q", c.name, a.code, a.body, c.code, c.typ)
		}
	}
	for _, body := range []string{"{}", `{"version":"v9.9.9"}`, `{"image":"evil.example/x:1"}`, " "} {
		a := send(t, d.ts.Client(), http.MethodPost, d.ts.URL+downloadPath, admin, body)
		typ, fields := a.problem(t)
		if a.code != http.StatusUnprocessableEntity || typ != "validation_failed" || !slices.Equal(fields, []string{"body not_allowed"}) {
			t.Errorf("with the body %q: %d %s, want it refused", body, a.code, a.body)
		}
	}
	if n := len(d.srv.jobs.List(nil)); n != 0 || len(d.fake.Writes()) != 0 {
		t.Fatalf("a refused request made %d jobs and the writes %v", n, d.fake.Writes())
	}

	a := send(t, d.ts.Client(), http.MethodPost, d.ts.URL+downloadPath, admin, "")
	var first struct {
		JobID     string `json:"jobId"`
		StatusURL string `json:"statusUrl"`
	}
	check(t, json.Unmarshal(a.body, &first))
	link := "/api/jobs/" + first.JobID
	if a.code != http.StatusAccepted || first.JobID == "" || first.StatusURL != link || a.header.Get("Location") != link ||
		a.header.Get("Retry-After") == "" || a.header.Get("Cache-Control") != "no-store" {
		t.Errorf("the start: %d %v %s", a.code, a.header, a.body)
	}
	d.pulling(first.JobID)
	if again := d.downloading(admin); again != first.JobID {
		t.Errorf("a second request was given %q, want the running %q", again, first.JobID)
	}
	if other := d.downloading(d.anotherAdmin("second")); other != first.JobID {
		t.Errorf("another admin was given %q, want the running %q", other, first.JobID)
	}
	d.finish()
	if job := d.job(first.JobID, "?wait=true&timeout=50"); job.State != jobs.JobDone {
		t.Errorf("the job: %+v", job)
	}
	if w := d.fake.Writes(); len(w) != 1 {
		t.Errorf("writes %v, want one pull", w)
	}

	// The row names the version and the digest, and the admin who started it.
	ref, digest := pinnedRelease()
	want := []routeRow{{actor: "u1", targetType: "image", target: ref, result: "success"}}
	if got := auditRows(t, d.srv, audit.ActionImagePulled); !slices.Equal(got, want) {
		t.Errorf("rows %+v, want %+v", got, want)
	}
	var details string
	check(t, d.srv.Store().Read.QueryRow(`SELECT details FROM audit_log WHERE action = ?`, audit.ActionImagePulled).Scan(&details))
	var got map[string]string
	check(t, json.Unmarshal([]byte(details), &got))
	if got["ref"] != ref || got["digest"] != digest || got["code"] != "pulled" || got["bulk"] != first.JobID {
		t.Errorf("details = %v", got)
	}
}

// An instance admin cancels a download, one that another admin started too, and ends no other job with this route.
func TestDownloadCancelRoute(t *testing.T) {
	d := newDownloadable(t)
	admin := d.admin()
	others := d.others()
	cancel := func(who caller, id string) answer {
		t.Helper()
		return send(t, d.ts.Client(), http.MethodPost, d.ts.URL+downloadPath+"/"+id+"/cancel", who, "")
	}
	refused := func(a answer, code int, typ string) {
		t.Helper()
		if got, _ := a.problem(t); a.code != code || got != typ {
			t.Errorf("%d %s, want %d %q", a.code, a.body, code, typ)
		}
	}

	release := make(chan struct{})
	defer close(release)
	pull, err := d.srv.jobs.Start(jobs.Spec{Kind: "pull", EnvID: "env-a", Items: []jobs.ItemSpec{{ID: "1"}}},
		func(ctx context.Context, _ *jobs.Reporter) {
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
	check(t, err)

	id := d.downloading(admin)
	d.pulling(id)
	for name, who := range others {
		if a := cancel(who, id); a.code != http.StatusForbidden {
			t.Errorf("%s: %d %s, want 403", name, a.code, a.body)
		}
	}
	refused(cancel(admin, pull.ID), http.StatusNotFound, "job_not_found")
	refused(cancel(admin, "no-such-job"), http.StatusNotFound, "job_not_found")
	if job, _ := d.srv.jobs.Get(pull.ID); job.Finished() {
		t.Fatalf("the route ended another job: %+v", job)
	}

	a := cancel(d.anotherAdmin("second"), id)
	var ended jobNow
	check(t, json.Unmarshal(a.body, &ended))
	if a.code != http.StatusOK || ended.ID != id || ended.State != jobs.JobCancelled || a.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("the cancel: %d %v %s", a.code, a.header, a.body)
	}
	refused(cancel(admin, id), http.StatusConflict, "download_finished")

	ref, _ := pinnedRelease()
	want := []routeRow{{actor: "id-second", targetType: "image", target: ref, result: "success"}}
	if got := auditRows(t, d.srv, audit.ActionImagePullCancelled); !slices.Equal(got, want) {
		t.Errorf("rows of the cancel %+v, want %+v", got, want)
	}
	want = []routeRow{{actor: "u1", targetType: "image", target: ref, result: "failure", reason: "cancelled"}}
	if got := auditRows(t, d.srv, audit.ActionImagePulled); !slices.Equal(got, want) {
		t.Errorf("rows of the download %+v, want %+v", got, want)
	}

	// The starter's own cancel needs no row of its own, and the next download works.
	id = d.downloading(admin)
	d.pulling(id)
	if a := cancel(admin, id); a.code != http.StatusOK {
		t.Fatalf("the starter's cancel: %d %s", a.code, a.body)
	}
	if got := auditRows(t, d.srv, audit.ActionImagePullCancelled); len(got) != 1 {
		t.Errorf("rows of the cancels %+v, want one", got)
	}
}

// Only a signed-in instance admin reads the job (49 D-26).
func TestDownloadJobIsInstanceOnly(t *testing.T) {
	d := newDownloadable(t)
	others := d.others()
	id := d.downloading(d.admin())
	for name, who := range others {
		a := send(t, d.ts.Client(), http.MethodGet, d.ts.URL+"/api/jobs/"+id, who, "")
		if typ, _ := a.problem(t); a.code != http.StatusNotFound || typ != "job_not_found" {
			t.Errorf("%s: %d %s, want 404 job_not_found", name, a.code, a.body)
		}
	}
	if job := d.job(id, ""); job.ID != id {
		t.Errorf("the admin's job = %+v", job)
	}
}

// The state of updates names the download of the release on offer, so that a page that is loaded again finds it.
func TestSelfUpdateStateHasTheDownload(t *testing.T) {
	d := newDownloadable(t)
	download := func() string {
		t.Helper()
		a := send(t, d.ts.Client(), http.MethodGet, d.ts.URL+selfUpdatePath, d.admin(), "")
		var got map[string]json.RawMessage
		check(t, json.Unmarshal(a.body, &got))
		if a.code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", selfUpdatePath, a.code, a.body)
		}
		return string(got["download"])
	}
	if got := download(); got != "null" {
		t.Errorf("before a download: %s, want null", got)
	}
	id := d.downloading(d.admin())
	d.pulling(id)
	if got, want := download(), `{"jobId":"`+id+`","version":"v0.4.0","state":"running"}`; got != want {
		t.Errorf("while it runs: %s, want %s", got, want)
	}
	d.finish()
	d.job(id, "?wait=true&timeout=50")
	if got, want := download(), `{"jobId":"`+id+`","version":"v0.4.0","state":"done"}`; got != want {
		t.Errorf("after it: %s, want %s", got, want)
	}
}

// A download that runs is work in progress, so no update starts while it does.
func TestReadinessCountsADownload(t *testing.T) {
	d := newDownloadable(t)
	idle := func() (state, reason string, busy []map[string]any) {
		t.Helper()
		a := send(t, d.ts.Client(), http.MethodGet, d.ts.URL+readinessPath, d.admin(), "")
		var got struct {
			Checks []struct {
				ID     string           `json:"id"`
				State  string           `json:"state"`
				Reason string           `json:"reason"`
				Busy   []map[string]any `json:"busy"`
			} `json:"checks"`
		}
		check(t, json.Unmarshal(a.body, &got))
		for _, c := range got.Checks {
			if c.ID == "idle" {
				return c.State, c.Reason, c.Busy
			}
		}
		t.Fatalf("no check idle: %d %s", a.code, a.body)
		return "", "", nil
	}
	if state, _, _ := idle(); state != "passed" {
		t.Fatalf("before the download: %s", state)
	}
	id := d.downloading(d.admin())
	d.pulling(id)
	state, reason, busy := idle()
	if state != "failed" || reason != "busy" || len(busy) != 1 || busy[0]["kind"] != "job" || busy[0]["count"] != float64(1) {
		t.Errorf("while it runs: %s %s %v, want busy with one job", state, reason, busy)
	}
	d.finish()
	d.job(id, "?wait=true&timeout=50")
	if state, _, _ := idle(); state != "passed" {
		t.Errorf("after it: %s", state)
	}
}
