// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/config"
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
	nextCheck  time.Time
	views      map[string][]tunnel.AgentDB
}

func newVulnDBFix(t *testing.T) *vulnDBFix {
	t.Helper()
	f := newAuthFixture(t, config.Config{})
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
	if got := codeEnum(t, schema, "RefusalCode"); !slices.Equal(got, agent) {
		t.Errorf("VulnDBMirrorSchema.RefusalCode enum = %v, want the 18 dbwire codes %v", got, agent)
	}
}
