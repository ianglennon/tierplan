// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/proto/dbwire"
)

// The vulnerability DB routes (phase 31, D-13, D-15, D-19, D-21). The mirror's state and settings are the real
// ones, over the fixture's store; the scheduler and the tunnel hub are fakes the test sets.

type vulnDBFix struct {
	*authFixture
	states *vulndb.StateStore
	// refreshing is what the fake scheduler answers; refreshes counts the calls to Refresh.
	refreshing bool
	refreshes  int
	// onRefresh runs inside the fake Refresh, before it starts the round; refreshErr is what Refresh then answers.
	onRefresh  func()
	refreshErr error
	nextCheck  time.Time
	views      map[string][]tunnel.AgentDB
}

func newVulnDBFix(t *testing.T) *vulnDBFix {
	t.Helper()
	return attachVulnDB(t, newAuthFixture(t, config.Config{}))
}

// attachVulnDB registers the vulnerability DB routes on f, which may be a fixture with environments.
func attachVulnDB(t *testing.T, f *authFixture) *vulnDBFix {
	t.Helper()
	v := &vulnDBFix{authFixture: f, states: vulndb.NewStateStore(f.st, f.clk.now), views: map[string][]tunnel.AgentDB{}}
	f.vulndb = &api.VulnDBDeps{
		States:   v.states.List,
		Settings: func(ctx context.Context) (vulndb.Settings, error) { return vulndb.LoadSettings(ctx, f.st.RQ) },
		SaveSettings: func(ctx context.Context, tx *sql.Tx, s vulndb.Settings) error {
			return vulndb.SaveSettings(ctx, f.st.Q.WithTx(tx), s)
		},
		Upstreams: func(s vulndb.Settings) []string {
			if s.Upstream != "" {
				return []string{s.Upstream}
			}
			return vulndb.DefaultUpstreams
		},
		Refresh: func(context.Context) (bool, error) {
			if v.onRefresh != nil {
				v.onRefresh()
			}
			if v.refreshErr != nil {
				return false, v.refreshErr
			}
			v.refreshes++
			was := v.refreshing
			v.refreshing = true
			return was, nil
		},
		NextCheck:  func() (time.Time, bool) { return v.nextCheck, !v.nextCheck.IsZero() },
		Refreshing: func() bool { return v.refreshing },
		Views:      func(envID string) []tunnel.AgentDB { return slices.Clone(v.views[envID]) },
		Now:        f.clk.now,
	}
	f.h = f.build(t)
	return v
}

// statusBody is the answer of GET /api/settings/vulns/db.
type vulnDBStatusResp struct {
	Settings struct {
		IntervalMinutes int    `json:"intervalMinutes"`
		RateCeilingMiB  int    `json:"rateCeilingMiB"`
		Concurrency     int    `json:"concurrency"`
		Upstream        string `json:"upstream"`
	} `json:"settings"`
	Upstreams  []string `json:"upstreams"`
	Refreshing bool     `json:"refreshing"`
	Schemas    []struct {
		Schema              int        `json:"schema"`
		Digest              string     `json:"digest"`
		BuiltAt             *time.Time `json:"builtAt"`
		AgeSeconds          *int64     `json:"ageSeconds"`
		FetchedAt           *time.Time `json:"fetchedAt"`
		LastCheckAt         *time.Time `json:"lastCheckAt"`
		NextCheckAt         *time.Time `json:"nextCheckAt"`
		LastErrorCode       string     `json:"lastErrorCode"`
		LastErrorDetail     string     `json:"lastErrorDetail"`
		ConsecutiveFailures int        `json:"consecutiveFailures"`
		RefusalCode         string     `json:"refusalCode"`
		RefusalCount        int        `json:"refusalCount"`
	} `json:"schemas"`
}

func TestGetVulnDBStatus(t *testing.T) {
	t.Parallel()
	t.Run("never filled has no build time and no age", func(t *testing.T) {
		t.Parallel()
		v := newVulnDBFix(t)
		cookie, _ := v.signIn(t, "admin", false)
		rec := v.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/db", cookie: cookie})
		if rec.Code != http.StatusOK {
			t.Fatalf("get = %d %s", rec.Code, rec.Body)
		}
		// The keys are absent from the JSON, not 0 and not year 1.
		var raw struct {
			Schemas []map[string]json.RawMessage `json:"schemas"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if len(raw.Schemas) != 1 {
			t.Fatalf("schemas = %s, want the default schema only", rec.Body)
		}
		for _, key := range []string{"builtAt", "ageSeconds", "fetchedAt", "lastCheckAt", "nextCheckAt"} {
			if _, ok := raw.Schemas[0][key]; ok {
				t.Errorf("%s is in %s, want it absent while the mirror was never filled", key, rec.Body)
			}
		}
		var got vulnDBStatusResp
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Schemas[0].Schema != vulndb.DefaultSchema || got.Schemas[0].Digest != "" {
			t.Errorf("schema = %+v, want the default schema, unfilled", got.Schemas[0])
		}
		if !slices.Equal(got.Upstreams, vulndb.DefaultUpstreams) {
			t.Errorf("upstreams = %v, want the default list %v", got.Upstreams, vulndb.DefaultUpstreams)
		}
		if s := got.Settings; s.IntervalMinutes != int(vulndb.DefaultInterval/time.Minute) || s.Concurrency != vulndb.DefaultConcurrency || s.Upstream != "" {
			t.Errorf("settings = %+v, want the defaults", s)
		}
		if got.Refreshing {
			t.Error("refreshing = true, want false")
		}
	})

	t.Run("a filled row ages from its build time", func(t *testing.T) {
		t.Parallel()
		v := newVulnDBFix(t)
		now := v.clk.now()
		built := now.Add(-72 * time.Hour)
		fetched := now.Add(-time.Hour) // the age is the build's, never the download's
		ctx := context.Background()
		if err := v.states.Ensure(ctx, vulndb.DefaultSchema); err != nil {
			t.Fatal(err)
		}
		if err := v.states.RecordPromotion(ctx, vulndb.DefaultSchema, vulndb.Promotion{
			Digest: "sha256:" + strings.Repeat("a", 64), Size: 10, SHA256: strings.Repeat("a", 64), UnpackedSize: 20,
			BuiltAt: built, FetchedAt: fetched, CheckedAt: fetched, UpstreamRef: "ghcr.io/aquasecurity/trivy-db:2", ManifestDigest: "sha256:" + strings.Repeat("b", 64),
		}); err != nil {
			t.Fatal(err)
		}
		v.nextCheck = now.Add(6 * time.Hour)
		v.refreshing = true
		cookie, _ := v.signIn(t, "admin", false)
		rec := v.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/db", cookie: cookie})
		if rec.Code != http.StatusOK {
			t.Fatalf("get = %d %s", rec.Code, rec.Body)
		}
		var got vulnDBStatusResp
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		s := got.Schemas[0]
		if s.AgeSeconds == nil || *s.AgeSeconds != 259200 {
			t.Errorf("ageSeconds = %v, want exactly 259200 for a build 72 h old", s.AgeSeconds)
		}
		if s.BuiltAt == nil || !s.BuiltAt.Equal(built) {
			t.Errorf("builtAt = %v, want %v", s.BuiltAt, built)
		}
		if s.FetchedAt == nil || !s.FetchedAt.Equal(fetched) {
			t.Errorf("fetchedAt = %v, want %v", s.FetchedAt, fetched)
		}
		if s.NextCheckAt == nil || !s.NextCheckAt.Equal(v.nextCheck) {
			t.Errorf("nextCheckAt = %v, want %v", s.NextCheckAt, v.nextCheck)
		}
		if !got.Refreshing {
			t.Error("refreshing = false, want the scheduler's answer")
		}
	})

	t.Run("a failed check is reported with its code and detail", func(t *testing.T) {
		t.Parallel()
		v := newVulnDBFix(t)
		ctx := context.Background()
		if err := v.states.Ensure(ctx, 3); err != nil {
			t.Fatal(err)
		}
		if err := v.states.RecordFailure(ctx, 3, "ghcr.io/aquasecurity/trivy-db:3", dbwire.ErrFetchFailed, "registry said 503", v.clk.now()); err != nil {
			t.Fatal(err)
		}
		cookie, _ := v.signIn(t, "admin", false)
		rec := v.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/db", cookie: cookie})
		var got vulnDBStatusResp
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%v: %s", err, rec.Body)
		}
		if len(got.Schemas) != 2 || got.Schemas[0].Schema != vulndb.DefaultSchema || got.Schemas[1].Schema != 3 {
			t.Fatalf("schemas = %s, want 2 then 3, in ascending order", rec.Body)
		}
		if s := got.Schemas[1]; s.LastErrorCode != "fetch_failed" || s.LastErrorDetail != "registry said 503" || s.ConsecutiveFailures != 1 || s.AgeSeconds != nil {
			t.Errorf("schema 3 = %+v, want the failure, and no age for a DB never built", s)
		}
	})

	t.Run("a viewer and an environment admin are refused, a signed-out caller is not let in", func(t *testing.T) {
		t.Parallel()
		v := newVulnDBFix(t)
		v.addUser(t, "viewer", false)
		v.addEnvRole(t, "viewer", "", "viewer")
		v.addUser(t, "envadmin", false)
		v.addEnvRole(t, "envadmin", "", "admin")
		for _, user := range []string{"viewer", "envadmin"} {
			cookie, _ := v.signIn(t, user, false)
			if rec := v.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/db", cookie: cookie}); rec.Code != http.StatusForbidden {
				t.Errorf("%s: get = %d %s, want 403", user, rec.Code, rec.Body)
			}
		}
		if rec := v.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/db"}); rec.Code != http.StatusUnauthorized {
			t.Errorf("signed out: get = %d, want 401", rec.Code)
		}
	})
}

// codeEnum is the non-empty values of the enum tag of a field of t.
func codeEnum(t *testing.T, typ reflect.Type, field string) []string {
	t.Helper()
	f, ok := typ.FieldByName(field)
	if !ok {
		t.Fatalf("%s has no field %s", typ, field)
	}
	tag, ok := f.Tag.Lookup("enum")
	if !ok {
		t.Fatalf("%s.%s has no enum tag", typ, field)
	}
	vals := strings.Split(tag, ",")
	if vals[0] != "" {
		t.Errorf("%s.%s enum %q does not start with the empty value", typ, field, tag)
	}
	return vals[1:]
}

// The two code enums are frozen into openapi.json by make gen (D-15). Their tags are the one definition of each;
// this proves them against the Go lists, so a code added to dbwire without the tag, or the reverse, fails here.
func TestVulnDBCodeEnums(t *testing.T) {
	t.Parallel()
	mirror := dbwire.MirrorCodes()
	agent := []string{
		dbwire.ErrFetchFailed, dbwire.ErrDigestMismatch, dbwire.ErrTruncated, dbwire.ErrBadLayout, dbwire.ErrSizeOutOfBand,
		dbwire.ErrWrongSchema, dbwire.ErrOlderBuild, dbwire.ErrBadDBFile, dbwire.ErrSignatureInvalid, dbwire.ErrNoSpace,
		dbwire.ErrBusy, dbwire.ErrInsecureSession, dbwire.ErrInvalidOffer, dbwire.ErrScannerUnavailable,
		dbwire.ErrDisabledByHost, dbwire.ErrStopped, dbwire.ErrInstallFailed, dbwire.ErrProtocol,
	}
	if len(agent) != 18 {
		t.Fatalf("the agent code list has %d codes, want the 18 dbwire codes", len(agent))
	}
	for _, c := range agent {
		if !dbwire.ValidCode(c) {
			t.Errorf("%q is not a code dbwire.ValidCode accepts", c)
		}
	}
	if dup := slices.Compact(slices.Sorted(slices.Values(agent))); len(dup) != len(agent) {
		t.Errorf("the agent code list has a duplicate: %v", agent)
	}
	schema := reflect.TypeFor[api.VulnDBMirrorSchema]()
	if got := codeEnum(t, schema, "LastErrorCode"); !slices.Equal(got, mirror) {
		t.Errorf("VulnDBMirrorSchema.LastErrorCode enum = %v, want dbwire.MirrorCodes() %v", got, mirror)
	}
	if got := codeEnum(t, reflect.TypeFor[api.WarningVulnDBBody](), "LastErrorCode"); !slices.Equal(got, mirror) {
		t.Errorf("WarningVulnDBBody.LastErrorCode enum = %v, want dbwire.MirrorCodes() %v", got, mirror)
	}
	if got := codeEnum(t, schema, "RefusalCode"); !slices.Equal(got, agent) {
		t.Errorf("VulnDBMirrorSchema.RefusalCode enum = %v, want the 18 dbwire codes %v", got, agent)
	}
	if got := codeEnum(t, reflect.TypeFor[api.EnvVulnDBAgent](), "ErrorCode"); !slices.Equal(got, agent) {
		t.Errorf("EnvVulnDBAgent.ErrorCode enum = %v, want the 18 dbwire codes %v", got, agent)
	}
}

// as signs user in: an instance admin, or a user with role on every environment.
func (v *vulnDBFix) as(t *testing.T, user string, instanceAdmin bool, role string) (cookie, csrf string) {
	t.Helper()
	if user != "admin" {
		v.addUser(t, user, instanceAdmin)
		if role != "" {
			v.addEnvRole(t, user, "", role)
		}
	}
	return v.signIn(t, user, false)
}

func (v *vulnDBFix) patch(t *testing.T, cookie, csrf, body string) *httptest.ResponseRecorder {
	t.Helper()
	return v.call(t, authReq{method: http.MethodPatch, path: "/api/settings/vulns/db", body: body, cookie: cookie, csrf: csrf})
}

func (v *vulnDBFix) settings(t *testing.T) vulndb.Settings {
	t.Helper()
	s, err := vulndb.LoadSettings(context.Background(), v.st.RQ)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestUpdateVulnDBSettingsStoresAndAuditsEachChangedField(t *testing.T) {
	t.Parallel()
	v := newVulnDBFix(t)
	cookie, csrf := v.as(t, "admin", true, "")
	rec := v.patch(t, cookie, csrf, `{"intervalMinutes":120,"concurrency":4}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch = %d %s", rec.Code, rec.Body)
	}
	var got vulnDBStatusResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if s := got.Settings; s.IntervalMinutes != 120 || s.Concurrency != 4 || s.RateCeilingMiB != int(vulndb.DefaultCeilingMiB) {
		t.Errorf("answer settings = %+v, want 120 minutes, 4 at once and the default ceiling (only the fields sent change)", s)
	}
	if s := v.settings(t); s.Interval != 120*time.Minute || s.Concurrency != 4 || s.RateCeiling != vulndb.DefaultSettings().RateCeiling {
		t.Errorf("stored = %+v, want the two changes and the ceiling untouched", s)
	}
	rows := v.auditDetails(t, audit.ActionVulnDBSettingsUpdated)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %v, want one vulndb.settings_updated", rows)
	}
	want := map[string]string{
		"interval_minutes_from": "360", "interval_minutes_to": "120",
		"concurrency_from": strconv.Itoa(vulndb.DefaultConcurrency), "concurrency_to": "4",
	}
	for k, w := range want {
		if rows[0][k] != w {
			t.Errorf("details[%s] = %q, want %q (details %v)", k, rows[0][k], w, rows[0])
		}
	}
	if _, ok := rows[0]["rate_ceiling_mib_from"]; ok {
		t.Errorf("details %v name the ceiling, which did not change", rows[0])
	}
}

func TestUpdateVulnDBSettingsUpstreamAndBackToDefault(t *testing.T) {
	t.Parallel()
	v := newVulnDBFix(t)
	cookie, csrf := v.as(t, "admin", true, "")
	if rec := v.patch(t, cookie, csrf, `{"upstream":"registry.example.com/mirror/trivy-db"}`); rec.Code != http.StatusOK {
		t.Fatalf("set upstream = %d %s", rec.Code, rec.Body)
	}
	if got := v.settings(t).Upstream; got != "registry.example.com/mirror/trivy-db" {
		t.Errorf("upstream = %q, want the override", got)
	}
	if rec := v.patch(t, cookie, csrf, `{"upstream":""}`); rec.Code != http.StatusOK {
		t.Fatalf("clear upstream = %d %s", rec.Code, rec.Body)
	}
	if got := v.settings(t).Upstream; got != "" {
		t.Errorf("upstream = %q, want the built-in list again", got)
	}
	rows := v.auditDetails(t, audit.ActionVulnDBSettingsUpdated)
	if len(rows) != 2 || rows[1]["upstream_from"] != "registry.example.com/mirror/trivy-db" || rows[1]["upstream_to"] != "" {
		t.Errorf("audit rows = %v, want the set and the clear, each with from and to", rows)
	}
}

func TestUpdateVulnDBSettingsUnchangedIs200AndNotAudited(t *testing.T) {
	t.Parallel()
	v := newVulnDBFix(t)
	cookie, csrf := v.as(t, "admin", true, "")
	const body = `{"intervalMinutes":120,"rateCeilingMiB":4,"concurrency":3}`
	if rec := v.patch(t, cookie, csrf, body); rec.Code != http.StatusOK {
		t.Fatalf("first patch = %d %s", rec.Code, rec.Body)
	}
	for _, again := range []string{body, `{}`, `{"concurrency":3}`} {
		if rec := v.patch(t, cookie, csrf, again); rec.Code != http.StatusOK {
			t.Errorf("patch %s = %d %s, want 200", again, rec.Code, rec.Body)
		}
	}
	if rows := v.auditDetails(t, audit.ActionVulnDBSettingsUpdated); len(rows) != 1 {
		t.Errorf("audit rows = %v, want only the first change recorded", rows)
	}
}

func TestUpdateVulnDBSettingsRefusesABadValueAndStoresNothing(t *testing.T) {
	t.Parallel()
	v := newVulnDBFix(t)
	cookie, csrf := v.as(t, "admin", true, "")
	for _, body := range []string{
		`{"intervalMinutes":59}`, `{"intervalMinutes":10081}`, `{"rateCeilingMiB":0}`, `{"rateCeilingMiB":33}`,
		`{"concurrency":0}`, `{"concurrency":9}`,
		`{"upstream":"registry.example.com/mirror/trivy-db:2"}`, `{"upstream":"trivy-db"}`,
		// One bad value among good ones stores none of them.
		`{"intervalMinutes":120,"upstream":"registry.example.com/mirror/trivy-db@sha256:` + strings.Repeat("a", 64) + `"}`,
	} {
		if rec := v.patch(t, cookie, csrf, body); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("patch %s = %d %s, want 422", body, rec.Code, rec.Body)
		}
	}
	if got := v.settings(t); got != vulndb.DefaultSettings() {
		t.Errorf("settings = %+v after the refusals, want the defaults untouched", got)
	}
	if rows := v.auditDetails(t, audit.ActionVulnDBSettingsUpdated); len(rows) != 0 {
		t.Errorf("audit rows = %v, want none", rows)
	}
}

func TestUpdateVulnDBSettingsNeedsSettingsWriteAndTheCSRFToken(t *testing.T) {
	t.Parallel()
	v := newVulnDBFix(t)
	for user, role := range map[string]string{"viewer": "viewer", "envadmin": "admin"} {
		cookie, csrf := v.as(t, user, false, role)
		if rec := v.patch(t, cookie, csrf, `{"concurrency":4}`); rec.Code != http.StatusForbidden {
			t.Errorf("%s patch = %d %s, want 403", user, rec.Code, rec.Body)
		}
		if rec := v.call(t, authReq{method: http.MethodPost, path: "/api/settings/vulns/db/refresh", cookie: cookie, csrf: csrf}); rec.Code != http.StatusForbidden {
			t.Errorf("%s refresh = %d %s, want 403", user, rec.Code, rec.Body)
		}
	}
	cookie, _ := v.as(t, "admin", true, "")
	if rec := v.patch(t, cookie, "", `{"concurrency":4}`); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Errorf("patch without the CSRF token = %d %s, want it refused", rec.Code, rec.Body)
	}
	if rec := v.call(t, authReq{method: http.MethodPost, path: "/api/settings/vulns/db/refresh", cookie: cookie}); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Errorf("refresh without the CSRF token = %d %s, want it refused", rec.Code, rec.Body)
	}
	if got := v.settings(t); got != vulndb.DefaultSettings() {
		t.Errorf("settings = %+v after the refusals, want the defaults", got)
	}
	if v.refreshes != 0 {
		t.Errorf("refreshes = %d, want none for a refused request", v.refreshes)
	}
}

func TestRefreshVulnDBStartsOneRoundAndAuditsIt(t *testing.T) {
	t.Parallel()
	v := newVulnDBFix(t)
	cookie, csrf := v.as(t, "admin", true, "")
	post := func() (int, string) {
		rec := v.call(t, authReq{method: http.MethodPost, path: "/api/settings/vulns/db/refresh", cookie: cookie, csrf: csrf})
		var b struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatalf("%v: %s", err, rec.Body)
		}
		return rec.Code, b.State
	}
	// Scanning is in use nowhere: the fake scheduler has no such predicate, which is the point (D-13).
	if code, state := post(); code != http.StatusAccepted || state != "started" {
		t.Fatalf("first refresh = %d %q, want 202 started", code, state)
	}
	if code, state := post(); code != http.StatusAccepted || state != "running" {
		t.Fatalf("second refresh = %d %q, want 202 running while the round is in flight", code, state)
	}
	rows := v.auditDetails(t, audit.ActionVulnDBRefreshRequested)
	if len(rows) != 2 || rows[0]["state"] != "started" || rows[1]["state"] != "running" {
		t.Errorf("audit rows = %v, want started then running", rows)
	}
}

// The request is audited before the round starts, so a round never runs with no entry for it (A-IN-01).
func TestRefreshVulnDBAuditsBeforeTheRoundStarts(t *testing.T) {
	t.Parallel()
	v := newVulnDBFix(t)
	cookie, csrf := v.as(t, "admin", true, "")
	var auditedAtStart = -1
	v.onRefresh = func() { auditedAtStart = len(v.auditDetails(t, audit.ActionVulnDBRefreshRequested)) }
	rec := v.call(t, authReq{method: http.MethodPost, path: "/api/settings/vulns/db/refresh", cookie: cookie, csrf: csrf})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("refresh = %d %s", rec.Code, rec.Body)
	}
	if auditedAtStart != 1 {
		t.Errorf("%d refresh entries were written when the round started, want 1 (the audit comes first)", auditedAtStart)
	}
	if v.refreshes != 1 {
		t.Errorf("refreshes = %d, want 1", v.refreshes)
	}

	// A round that cannot start still leaves its entry: the admin did ask.
	v.onRefresh = nil
	v.refreshErr = errors.New("the scheduler is stopped")
	rec = v.call(t, authReq{method: http.MethodPost, path: "/api/settings/vulns/db/refresh", cookie: cookie, csrf: csrf})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("refresh with a scheduler that fails = %d %s, want 500", rec.Code, rec.Body)
	}
	if rows := v.auditDetails(t, audit.ActionVulnDBRefreshRequested); len(rows) != 2 {
		t.Errorf("audit rows = %v, want an entry for each request", rows)
	}
}

// vulnDBEnvResp is the answer of GET /api/env/{envId}/vulns/db.
type vulnDBEnvResp struct {
	Agents []struct {
		AgentID    string     `json:"agentId"`
		NodeID     string     `json:"nodeId"`
		Hostname   string     `json:"hostname"`
		DB         string     `json:"db"`
		Schema     int        `json:"schema"`
		BuiltAt    *time.Time `json:"builtAt"`
		AgeSeconds *int64     `json:"ageSeconds"`
		Level      string     `json:"level"`
		State      string     `json:"state"`
		Bytes      int64      `json:"bytes"`
		Total      int64      `json:"total"`
		ErrorCode  string     `json:"errorCode"`
		RetryAt    *time.Time `json:"retryAt"`
	} `json:"agents"`
	BuiltAt       *time.Time `json:"builtAt"`
	AgeSeconds    *int64     `json:"ageSeconds"`
	Level         string     `json:"level"`
	MirrorBuiltAt *time.Time `json:"mirrorBuiltAt"`
}

// newVulnDBEnvFix is a fixture with one agent environment, "env-a", and the routes registered.
func newVulnDBEnvFix(t *testing.T) *vulnDBFix {
	t.Helper()
	e := newEnvFix(t, dockertest.FakeConfig{})
	e.addEnvironmentRow(t, "env-a")
	return attachVulnDB(t, e.authFixture)
}

func (v *vulnDBFix) getEnv(t *testing.T, cookie, envID string) (*httptest.ResponseRecorder, vulnDBEnvResp) {
	t.Helper()
	rec := v.call(t, authReq{method: http.MethodGet, path: "/api/env/" + envID + "/vulns/db", cookie: cookie})
	var got vulnDBEnvResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("not an environment DB body: %v: %s", err, rec.Body)
		}
	}
	return rec, got
}

func TestEnvVulnDBReportsEachAgentsDBAndSyncState(t *testing.T) {
	t.Parallel()
	v := newVulnDBEnvFix(t)
	now := v.clk.now()
	built := now.Add(-48 * time.Hour)
	retry := now.Add(5 * time.Minute)
	v.views["env-a"] = []tunnel.AgentDB{
		{AgentID: "a1", EnvID: "env-a", NodeID: "n1", Hostname: "host1", DB: "present", Schema: 2, BuiltAt: built, State: tunnel.DBStateCurrent},
		{AgentID: "a2", EnvID: "env-a", NodeID: "n2", Hostname: "host2", DB: "absent", State: tunnel.DBStateSyncing, Bytes: 100, Total: 1000},
		{AgentID: "a3", EnvID: "env-a", NodeID: "n3", Hostname: "host3", DB: "absent", State: tunnel.DBStateFailed, ErrorCode: dbwire.ErrDigestMismatch},
		{AgentID: "a4", EnvID: "env-a", NodeID: "n4", Hostname: "host4", DB: "unknown", State: tunnel.DBStateRetrying, RetryAt: retry},
		{AgentID: "a5", EnvID: "env-a", NodeID: "n5", Hostname: "host5", DB: "absent", State: tunnel.DBStateQueued},
	}
	cookie, _ := v.signIn(t, "admin", false)
	rec, got := v.getEnv(t, cookie, "env-a")
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d %s", rec.Code, rec.Body)
	}
	if len(got.Agents) != 5 {
		t.Fatalf("agents = %s, want five", rec.Body)
	}
	a1, a2, a3, a4, a5 := got.Agents[0], got.Agents[1], got.Agents[2], got.Agents[3], got.Agents[4]
	if a1.DB != "present" || a1.Schema != 2 || a1.State != "current" || a1.AgeSeconds == nil || *a1.AgeSeconds != 172800 || a1.BuiltAt == nil || !a1.BuiltAt.Equal(built) || a1.Hostname != "host1" {
		t.Errorf("a1 = %+v, want present, schema 2, current, 48 h old", a1)
	}
	if a2.State != "syncing" || a2.Bytes != 100 || a2.Total != 1000 {
		t.Errorf("a2 = %+v, want syncing 100 of 1000", a2)
	}
	if a3.State != "failed" || a3.ErrorCode != "digest_mismatch" {
		t.Errorf("a3 = %+v, want failed with digest_mismatch", a3)
	}
	if a4.State != "retrying" || a4.RetryAt == nil || !a4.RetryAt.Equal(retry) || a4.DB != "unknown" {
		t.Errorf("a4 = %+v, want retrying at %v with the DB unknown", a4, retry)
	}
	if a5.State != "queued" {
		t.Errorf("a5 = %+v, want queued", a5)
	}
	for _, a := range []struct {
		name string
		has  bool
	}{{"a2", a2.BuiltAt != nil || a2.AgeSeconds != nil}, {"a3", a3.BuiltAt != nil || a3.AgeSeconds != nil}, {"a4", a4.BuiltAt != nil || a4.AgeSeconds != nil}, {"a5", a5.BuiltAt != nil || a5.AgeSeconds != nil}} {
		if a.has {
			t.Errorf("%s has a build time or an age, want none for an agent with no DB", a.name)
		}
	}
	if a2.RetryAt != nil || a1.RetryAt != nil {
		t.Error("an agent that is not retrying has a retryAt")
	}
}

func TestEnvVulnDBListsAgentsByNodeThenAgentAndTheEnvironmentAgeIsTheOldestBuild(t *testing.T) {
	t.Parallel()
	v := newVulnDBEnvFix(t)
	now := v.clk.now()
	// Handed over in an order that is not the contract's.
	v.views["env-a"] = []tunnel.AgentDB{
		{AgentID: "b", NodeID: "n2", DB: "present", Schema: 2, BuiltAt: now.Add(-24 * time.Hour), State: tunnel.DBStateCurrent},
		{AgentID: "c", NodeID: "n1", DB: "present", Schema: 2, BuiltAt: now.Add(-96 * time.Hour), State: tunnel.DBStateCurrent},
		{AgentID: "a", NodeID: "n1", DB: "absent", State: tunnel.DBStateQueued},
	}
	cookie, _ := v.signIn(t, "admin", false)
	var first []string
	for i := range 3 {
		rec, got := v.getEnv(t, cookie, "env-a")
		if rec.Code != http.StatusOK {
			t.Fatalf("get = %d %s", rec.Code, rec.Body)
		}
		var order []string
		for _, a := range got.Agents {
			order = append(order, a.AgentID)
		}
		if i == 0 {
			first = order
			if !slices.Equal(order, []string{"a", "c", "b"}) {
				t.Fatalf("order = %v, want a, c, b: by node, then agent", order)
			}
			if got.BuiltAt == nil || !got.BuiltAt.Equal(now.Add(-96*time.Hour)) || got.AgeSeconds == nil || *got.AgeSeconds != 96*3600 {
				t.Errorf("environment build = %v age %v, want the oldest, 96 h", got.BuiltAt, got.AgeSeconds)
			}
		} else if !slices.Equal(order, first) {
			t.Errorf("call %d order = %v, want %v, the same every time", i, order, first)
		}
	}
}

func TestEnvVulnDBWithNoDBAnywhereHasNoBuildTimeAndNoAge(t *testing.T) {
	t.Parallel()
	v := newVulnDBEnvFix(t)
	cookie, _ := v.signIn(t, "admin", false)
	check := func(name string) {
		t.Helper()
		rec, got := v.getEnv(t, cookie, "env-a")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: get = %d %s", name, rec.Code, rec.Body)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"builtAt", "ageSeconds", "mirrorBuiltAt"} {
			if _, ok := raw[k]; ok {
				t.Errorf("%s: %s is in %s, want it absent", name, k, rec.Body)
			}
		}
		if got.Agents == nil || string(raw["agents"]) == "null" {
			t.Errorf("%s: agents = %s, want an array", name, raw["agents"])
		}
	}
	check("no live agents")
	v.views["env-a"] = []tunnel.AgentDB{
		{AgentID: "a", NodeID: "n1", DB: "absent", State: tunnel.DBStateQueued},
		{AgentID: "b", NodeID: "n2", DB: "unknown"},
	}
	check("every agent absent or unknown")
}

func TestEnvVulnDBCarriesTheMirrorsBuildTime(t *testing.T) {
	t.Parallel()
	v := newVulnDBEnvFix(t)
	ctx := context.Background()
	built := v.clk.now().Add(-6 * time.Hour)
	if err := v.states.Ensure(ctx, vulndb.DefaultSchema); err != nil {
		t.Fatal(err)
	}
	if err := v.states.RecordPromotion(ctx, vulndb.DefaultSchema, vulndb.Promotion{
		Digest: "sha256:" + strings.Repeat("a", 64), Size: 10, SHA256: strings.Repeat("a", 64), UnpackedSize: 20,
		BuiltAt: built, FetchedAt: v.clk.now(), CheckedAt: v.clk.now(), UpstreamRef: "ghcr.io/aquasecurity/trivy-db:2", ManifestDigest: "sha256:" + strings.Repeat("b", 64),
	}); err != nil {
		t.Fatal(err)
	}
	cookie, _ := v.signIn(t, "admin", false)
	_, got := v.getEnv(t, cookie, "env-a")
	if got.MirrorBuiltAt == nil || !got.MirrorBuiltAt.Equal(built) {
		t.Errorf("mirrorBuiltAt = %v, want %v", got.MirrorBuiltAt, built)
	}
}

func TestEnvVulnDBNeedsEnvironmentsReadOnThatEnvironment(t *testing.T) {
	t.Parallel()
	v := newVulnDBEnvFix(t)
	v.addEnvironmentRow(t, "env-b")
	v.views["env-a"] = []tunnel.AgentDB{{AgentID: "a", NodeID: "n1", DB: "absent"}}
	v.addUser(t, "viewer-a", false)
	v.addEnvRole(t, "viewer-a", "env-a", "viewer")
	viewer, _ := v.signIn(t, "viewer-a", false)
	if rec, _ := v.getEnv(t, viewer, "env-a"); rec.Code != http.StatusOK {
		t.Errorf("a viewer of env-a reading env-a = %d %s, want 200", rec.Code, rec.Body)
	}
	if rec, _ := v.getEnv(t, viewer, "env-b"); rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Errorf("a viewer of env-a reading env-b = %d %s, want 403 or 404", rec.Code, rec.Body)
	}
	admin, _ := v.signIn(t, "admin", false)
	if rec, _ := v.getEnv(t, admin, "no-such-env"); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown environment = %d %s, want 404", rec.Code, rec.Body)
	}
	if rec := v.call(t, authReq{method: http.MethodGet, path: "/api/env/env-a/vulns/db"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("signed out = %d, want 401", rec.Code)
	}
}

// The transfer ceiling is applied to each transfer, so the published contract and the docs must not call it a total
// (review A-WR-01, C-WR-01). The committed contract and the agent page are the text an admin reads.
func TestVulnDBRateCeilingIsDocumentedPerTransfer(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Description string `json:"description"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for name, schema := range spec.Components.Schemas {
		p, ok := schema.Properties["rateCeilingMiB"]
		if !ok {
			continue
		}
		checked++
		if strings.Contains(p.Description, "in total") || strings.Contains(p.Description, "total transfer rate") ||
			!strings.Contains(p.Description, "per transfer") {
			t.Errorf("%s.rateCeilingMiB = %q, want it to say the ceiling is per transfer", name, p.Description)
		}
	}
	if checked != 2 {
		t.Errorf("found rateCeilingMiB in %d schemas, want 2 (the settings body and the update body)", checked)
	}

	doc, err := os.ReadFile("../../docs/agent.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"The most the server sends to all agents together", "(4 MiB a second in total by default)"} {
		if strings.Contains(string(doc), bad) {
			t.Errorf("docs/agent.md still says %q, but the ceiling applies to each transfer", bad)
		}
	}
	if !strings.Contains(string(doc), "The most the server sends to one agent.") {
		t.Error("docs/agent.md does not say the ceiling is the most sent to one agent")
	}
}

func TestEnvVulnDBLevel(t *testing.T) {
	t.Parallel()
	v := newVulnDBEnvFix(t)
	now := v.clk.now()
	cookie, _ := v.signIn(t, "admin", false)
	level := func(name string, views []tunnel.AgentDB) vulnDBEnvResp {
		t.Helper()
		v.views["env-a"] = views
		rec, got := v.getEnv(t, cookie, "env-a")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: get = %d %s", name, rec.Code, rec.Body)
		}
		return got
	}

	got := level("10 and 80 hours", []tunnel.AgentDB{
		{AgentID: "a", NodeID: "n1", DB: "present", Schema: 2, BuiltAt: now.Add(-10 * time.Hour)},
		{AgentID: "b", NodeID: "n2", DB: "present", Schema: 2, BuiltAt: now.Add(-80 * time.Hour)},
		{AgentID: "c", NodeID: "n3", DB: "absent"},
	})
	if got.Level != "stale" || len(got.Agents) != 3 || got.Agents[0].Level != "current" || got.Agents[1].Level != "stale" || got.Agents[2].Level != "none" {
		t.Errorf("level = %q agents %+v, want stale from the oldest, with current, stale and none on the agents", got.Level, got.Agents)
	}

	got = level("170 hours", []tunnel.AgentDB{
		{AgentID: "a", NodeID: "n1", DB: "present", Schema: 2, BuiltAt: now.Add(-170 * time.Hour)},
	})
	if got.Level != "escalated" || got.Agents[0].Level != "escalated" {
		t.Errorf("level = %q agents %+v, want escalated", got.Level, got.Agents)
	}

	got = level("no DB", []tunnel.AgentDB{
		{AgentID: "a", NodeID: "n1", DB: "absent"},
		{AgentID: "b", NodeID: "n2", DB: "unknown"},
	})
	if got.Level != "none" || got.Agents[0].Level != "none" || got.Agents[1].Level != "none" {
		t.Errorf("level = %q agents %+v, want none", got.Level, got.Agents)
	}

	got = level("no agents", nil)
	if got.Level != "none" {
		t.Errorf("level = %q, want none with no agents", got.Level)
	}
}
