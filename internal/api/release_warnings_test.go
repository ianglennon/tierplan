// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/vulndb"
)

// The release_available item of GET /api/warnings (Phase 50, D-21, D-43, REL-04, REL-05).

// releaseReadFailed is what the server logs when the notice cannot be read.
const releaseReadFailed = "warnings: read the release notice"

// rawWarnings reads GET /api/warnings as u and returns the items as raw JSON objects, so a test can see which keys
// are absent.
func (f *ingressFix) rawWarnings(t *testing.T, u credentialUser) []map[string]any {
	t.Helper()
	rec := f.credCall(t, u, http.MethodGet, "/api/warnings", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/warnings: %d %s", rec.Code, rec.Body)
	}
	var w struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &w); err != nil {
		t.Fatalf("decode the warnings: %v", err)
	}
	return w.Items
}

// warningIDs are the IDs of items, in order.
func warningIDs(items []api.WarningBody) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

func TestReleaseWarning(t *testing.T) {
	t.Parallel()
	f := newIngressFix(t)
	// Another item in the list, so that there is something to be after and something to keep.
	f.scanningInUse = func() bool { return true }
	f.vulnDBStates = func(context.Context) ([]vulndb.State, error) { return nil, nil }
	notice := func(context.Context) (string, error) { return "v0.6.0", nil }
	f.releaseNotice = notice
	others := func() []string {
		f.releaseNotice = nil
		defer func() { f.releaseNotice = notice }()
		return warningIDs(f.warningItems(t, f.admin))
	}()
	if !slices.Contains(others, "vuln_db_stale") || slices.Contains(others, "release_available") {
		t.Fatalf("with no notice the items are %v, want the vulnerability DB one and no release", others)
	}

	t.Run("an instance admin is told, last in the list", func(t *testing.T) {
		items := f.warningItems(t, f.admin)
		if got, want := warningIDs(items), append(slices.Clone(others), "release_available"); !slices.Equal(got, want) {
			t.Fatalf("the items are %v, want %v", got, want)
		}
		last := items[len(items)-1]
		if last.Release == nil || last.Release.Version != "v0.6.0" {
			t.Errorf("the item is %+v, want the release v0.6.0", last)
		}
	})

	t.Run("the item is the version alone, and no other item has a release", func(t *testing.T) {
		for _, it := range f.rawWarnings(t, f.admin) {
			body, has := it["release"]
			if it["id"] != "release_available" {
				if has {
					t.Errorf("the %v item has a release key: %v", it["id"], it)
				}
				continue
			}
			release, ok := body.(map[string]any)
			if !ok || len(release) != 1 || release["version"] != "v0.6.0" || len(it) != 2 {
				t.Errorf("the item is %v, want an id and a release with its version only", it)
			}
		}
	})

	t.Run("nobody else is told", func(t *testing.T) {
		second := f.addUser(t, "admin2", true)
		cookie, csrf := f.signIn(t, "admin2", false)
		disabled := credentialUser{cookie, csrf}
		if got := warningIDs(f.warningItems(t, disabled)); !slices.Contains(got, "release_available") {
			t.Fatalf("the second admin, still enabled, reads %v", got)
		}
		if err := f.access.DisableUser(context.Background(), tokenActor("admin"), second); err != nil {
			t.Fatalf("disable the second admin: %v", err)
		}
		for name, u := range map[string]credentialUser{
			"viewer":            f.asRoleOn(t, "release-viewer", f.envA, "viewer"),
			"operator":          f.operatorA,
			"environment admin": f.adminA,
			"disabled admin":    disabled,
		} {
			rec := f.credCall(t, u, http.MethodGet, "/api/warnings", "")
			if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "v0.6.0") {
				t.Errorf("%s: %d %s, want a refusal that names no release", name, rec.Code, rec.Body)
			}
		}
	})

	t.Run("an API token cannot call the route", func(t *testing.T) {
		for _, mode := range []string{"read", "write"} {
			_, secret := mintModeToken(t, f.authFixture, "admin", mode)
			rec := f.bearerDo(t, secret, http.MethodGet, "/api/warnings", "")
			if rec.Code != http.StatusForbidden || problemType(t, rec) != "token_not_permitted" || strings.Contains(rec.Body.String(), "v0.6.0") {
				t.Errorf("an admin's %s token: %d %s, want 403 token_not_permitted", mode, rec.Code, rec.Body)
			}
		}
	})

	t.Run("no notice is no item", func(t *testing.T) {
		f.releaseNotice = func(context.Context) (string, error) { return "", nil }
		if got := warningIDs(f.warningItems(t, f.admin)); !slices.Equal(got, others) {
			t.Errorf("the items are %v, want %v", got, others)
		}
	})

	t.Run("a notice that cannot be read is logged once and takes nothing else away", func(t *testing.T) {
		f.releaseNotice = func(context.Context) (string, error) { return "v0.6.0", errors.New("database is locked") }
		before := strings.Count(f.logs.String(), releaseReadFailed)
		if got := warningIDs(f.warningItems(t, f.admin)); !slices.Equal(got, others) {
			t.Errorf("the items are %v, want %v", got, others)
		}
		if n := strings.Count(f.logs.String(), releaseReadFailed) - before; n != 1 {
			t.Errorf("the failed read was logged %d times, want once", n)
		}
	})
}
