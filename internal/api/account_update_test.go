// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The update_outcome item of GET /api/warnings and its dismissal (Phase 52, SELF-09; D-40, D-63, D-71).

const (
	dismissPath = "/api/settings/self-update/dismiss"
	// logCanary stands for a secret in the log of the version that failed.
	logCanary = "canary-52-24-log-text"
)

var updateFinishedAt = time.Date(2027, 1, 2, 10, 4, 0, 0, time.UTC)

// updateRecords is what the server writes an update's outcome with, on the fixture's database.
func (f *authFixture) updateRecords(t *testing.T) outcome.Deps {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	return outcome.Deps{
		Store: f.st, Audit: f.aud, Jobs: jobstore.New(f.st, f.clk.now, log), Folder: exchange.Open(t.TempDir()),
		Now: f.clk.now, Log: log,
	}
}

// updateResult is the result of an update from v0.5.0 to v0.5.1 that alice started.
func updateResult(id string, o selfupdatewire.Outcome) selfupdatewire.Result {
	res := selfupdatewire.Result{
		V: selfupdatewire.Version, UpdateID: id, Outcome: o, By: selfupdatewire.PartyHelper,
		From:  selfupdatewire.Release{Version: "v0.5.0"},
		To:    selfupdatewire.Release{Version: "v0.5.1"},
		JobID: "job-" + id, Actor: selfupdatewire.Actor{ID: "u-1", Name: "alice"},
		StartedAt: updateFinishedAt.Add(-4 * time.Minute), FinishedAt: updateFinishedAt,
	}
	if o != selfupdatewire.OutcomeUpdated {
		res.Step, res.Reason = selfupdatewire.StepObserving, selfupdatewire.ReasonExited
	}
	return res
}

func deliver(t *testing.T, d outcome.Deps, res selfupdatewire.Result) {
	t.Helper()
	if err := outcome.Deliver(context.Background(), d, res); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
}

// updateEntry is the update_outcome item that u is listed, as raw JSON, and nil when there is none.
func (f *authFixture) updateEntry(t *testing.T, cookie string) map[string]any {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/warnings", cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/warnings: %d %s", rec.Code, rec.Body)
	}
	var w struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &w); err != nil {
		t.Fatalf("decode the warnings: %v", err)
	}
	var found []map[string]any
	for _, it := range w.Items {
		if it["id"] == "update_outcome" {
			found = append(found, it)
		}
	}
	if len(found) > 1 {
		t.Fatalf("there are %d update items: %v", len(found), found)
	}
	if len(found) == 0 {
		return nil
	}
	return found[0]
}

// listedUpdate is the update ID of the entry that the admin is listed, or empty.
func (f *authFixture) listedUpdate(t *testing.T, cookie string) string {
	t.Helper()
	it := f.updateEntry(t, cookie)
	if it == nil {
		return ""
	}
	body, _ := it["update"].(map[string]any)
	id, _ := body["updateId"].(string)
	return id
}

func TestBellTellsTheOutcome(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		result func() selfupdatewire.Result
		want   map[string]any
	}{
		{"updated", func() selfupdatewire.Result { return updateResult("up-1", selfupdatewire.OutcomeUpdated) },
			map[string]any{"outcome": "updated", "nothingChanged": false, "dataRestored": false, "startedBy": "alice"}},
		{"rolled back", func() selfupdatewire.Result {
			r := updateResult("up-1", selfupdatewire.OutcomeRolledBack)
			r.DataRestored = true
			return r
		}, map[string]any{"outcome": "rolled_back", "nothingChanged": false, "dataRestored": true, "startedBy": "alice"}},
		{"nothing changed, by nobody known", func() selfupdatewire.Result {
			r := updateResult("up-1", selfupdatewire.OutcomeFailed)
			r.NothingChanged, r.Actor = true, selfupdatewire.Actor{}
			return r
		}, map[string]any{"outcome": "failed", "nothingChanged": true, "dataRestored": false, "startedBy": nil}},
		{"failed", func() selfupdatewire.Result { return updateResult("up-1", selfupdatewire.OutcomeFailed) },
			map[string]any{"outcome": "failed", "nothingChanged": false, "dataRestored": false, "startedBy": "alice"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, config.Config{})
			cookie, _ := f.signIn(t, "admin", false)
			if it := f.updateEntry(t, cookie); it != nil {
				t.Fatalf("before any update: %v", it)
			}
			deliver(t, f.updateRecords(t), tc.result())
			want := tc.want
			want["updateId"], want["from"], want["to"], want["finishedAt"] = "up-1", "v0.5.0", "v0.5.1", "2027-01-02T10:04:00Z"
			it := f.updateEntry(t, cookie)
			if len(it) != 2 || !reflect.DeepEqual(it["update"], want) {
				t.Errorf("the item is %v, want id and update %v", it, want)
			}
		})
	}

	t.Run("before the release, which stays last", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, _ := f.signIn(t, "admin", false)
		f.releaseNotice = func(context.Context) (string, error) { return "v0.6.0", nil }
		deliver(t, f.updateRecords(t), updateResult("up-1", selfupdatewire.OutcomeUpdated))
		_, w := f.warnings(t, cookie)
		var ids []string
		for _, it := range w.Items {
			ids = append(ids, it.ID)
		}
		if !slices.Equal(ids, []string{"update_outcome", "release_available"}) {
			t.Errorf("the items are %v", ids)
		}
	})

	t.Run("nobody but an instance admin's session", func(t *testing.T) {
		t.Parallel()
		f := newIngressFix(t)
		deliver(t, f.updateRecords(t), updateResult("up-1", selfupdatewire.OutcomeRolledBack))
		if got := warningIDs(f.warningItems(t, f.admin)); !slices.Contains(got, "update_outcome") {
			t.Fatalf("the instance admin reads %v", got)
		}
		for name, u := range map[string]credentialUser{
			"viewer":            f.asRoleOn(t, "update-viewer", f.envA, "viewer"),
			"operator":          f.operatorA,
			"environment admin": f.adminA,
		} {
			rec := f.credCall(t, u, http.MethodGet, "/api/warnings", "")
			if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "up-1") {
				t.Errorf("%s: %d %s, want a refusal that tells nothing of the update", name, rec.Code, rec.Body)
			}
		}
		for _, mode := range []string{"read", "write"} {
			_, secret := mintModeToken(t, f.authFixture, "admin", mode)
			rec := f.bearerDo(t, secret, http.MethodGet, "/api/warnings", "")
			if rec.Code != http.StatusForbidden || problemType(t, rec) != "token_not_permitted" || strings.Contains(rec.Body.String(), "up-1") {
				t.Errorf("an admin's %s token: %d %s, want 403 token_not_permitted", mode, rec.Code, rec.Body)
			}
		}
	})
}

// acknowledgements are the audit rows of dismissals, as "actor target-type target".
func (f *authFixture) acknowledgements(t *testing.T) []string {
	t.Helper()
	rows, err := f.st.Read.Query(`SELECT actor_id, target_type, target_id FROM audit_log WHERE action = 'warning.acknowledged' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var actor, kind, target string
		if err := rows.Scan(&actor, &kind, &target); err != nil {
			t.Fatal(err)
		}
		out = append(out, actor+" "+kind+" "+target)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBellDismiss(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	f.addUser(t, "admin2", true)
	cookie2, _ := f.signIn(t, "admin2", false)
	f.addUser(t, "nobody", false)
	nobody, nobodyCSRF := f.signIn(t, "nobody", false)
	records := f.updateRecords(t)
	dismiss := func(body string) (int, string) {
		t.Helper()
		rec := f.call(t, authReq{method: http.MethodPost, path: dismissPath, cookie: cookie, csrf: csrf, body: body})
		if rec.Code == http.StatusNoContent {
			return rec.Code, ""
		}
		return rec.Code, problemType(t, rec)
	}
	if code, typ := dismiss(`{"updateId":"up-1","outcome":"rolled_back"}`); code != http.StatusConflict || typ != "update_outcome_changed" {
		t.Errorf("with no outcome: %d %q, want 409 update_outcome_changed", code, typ)
	}

	deliver(t, records, updateResult("up-1", selfupdatewire.OutcomeRolledBack))
	for _, body := range []string{`{"updateId":"up-0","outcome":"rolled_back"}`, `{"updateId":"","outcome":"rolled_back"}`, `{}`} {
		if code, typ := dismiss(body); code != http.StatusConflict || typ != "update_outcome_changed" {
			t.Errorf("%s: %d %q, want 409 update_outcome_changed", body, code, typ)
		}
	}
	_, token := mintModeToken(t, f, "admin", "write")
	for name, req := range map[string]authReq{
		"no session":       {},
		"no CSRF token":    {cookie: cookie},
		"not an admin":     {cookie: nobody, csrf: nobodyCSRF},
		"an admin's token": {headers: map[string]string{"Authorization": "Bearer " + token}},
	} {
		req.method, req.path, req.body = http.MethodPost, dismissPath, `{"updateId":"up-1","outcome":"rolled_back"}`
		if rec := f.call(t, req); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s, want a refusal", name, rec.Code, rec.Body)
		}
	}
	if got := f.listedUpdate(t, cookie); got != "up-1" {
		t.Fatalf("after the refusals the entry is %q, want up-1", got)
	}
	if got := f.acknowledgements(t); len(got) != 0 {
		t.Errorf("a refused dismissal was audited: %v", got)
	}

	if code, typ := dismiss(`{"updateId":"up-1","outcome":"rolled_back"}`); code != http.StatusNoContent {
		t.Fatalf("dismiss: %d %q, want 204", code, typ)
	}
	for name, c := range map[string]string{"the one who dismissed": cookie, "another admin": cookie2} {
		if got := f.listedUpdate(t, c); got != "" {
			t.Errorf("%s is still listed %s", name, got)
		}
	}
	if got := f.acknowledgements(t); !slices.Equal(got, []string{"id-admin update_outcome up-1"}) {
		t.Errorf("audit = %v", got)
	}
	if code, typ := dismiss(`{"updateId":"up-1","outcome":"rolled_back"}`); code != http.StatusNoContent {
		t.Errorf("a second dismissal: %d %q, want 204", code, typ)
	}

	// It stays dismissed across a restart.
	f.h = f.build(t)
	if got := f.listedUpdate(t, cookie); got != "" {
		t.Errorf("after a restart %s is listed", got)
	}

	// A page that still shows the old entry does not take the newer one away.
	deliver(t, records, updateResult("up-2", selfupdatewire.OutcomeFailed))
	if code, typ := dismiss(`{"updateId":"up-1","outcome":"rolled_back"}`); code != http.StatusConflict || typ != "update_outcome_changed" {
		t.Errorf("the old ID: %d %q, want 409", code, typ)
	}
	if got := f.listedUpdate(t, cookie); got != "up-2" {
		t.Errorf("the entry is %q, want up-2", got)
	}
}

// One update can have two outcomes: a rollback whose old server then does not pass its watch is failed afterwards. A
// page that still shows the first one does not put the second away (C-WR-01).
func TestBellDismissNamesTheOutcome(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	records := f.updateRecords(t)
	dismiss := func(body string) (int, string) {
		t.Helper()
		rec := f.call(t, authReq{method: http.MethodPost, path: dismissPath, cookie: cookie, csrf: csrf, body: body})
		if rec.Code == http.StatusNoContent {
			return rec.Code, ""
		}
		return rec.Code, problemType(t, rec)
	}
	deliver(t, records, updateResult("up-1", selfupdatewire.OutcomeRolledBack))
	deliver(t, records, updateResult("up-1", selfupdatewire.OutcomeFailed))
	for _, body := range []string{`{"updateId":"up-1"}`, `{"updateId":"up-1","outcome":"rolled_back"}`} {
		if code, typ := dismiss(body); code != http.StatusConflict || typ != "update_outcome_changed" {
			t.Errorf("%s: %d %q, want 409 update_outcome_changed", body, code, typ)
		}
	}
	it := f.updateEntry(t, cookie)
	if body, _ := it["update"].(map[string]any); body["outcome"] != "failed" {
		t.Fatalf("the entry is %v, want the failure still listed", it)
	}
	if code, typ := dismiss(`{"updateId":"up-1","outcome":"failed"}`); code != http.StatusNoContent {
		t.Fatalf("the outcome that is listed: %d %q, want 204", code, typ)
	}
	if got := f.listedUpdate(t, cookie); got != "" {
		t.Errorf("after its dismissal %s is listed", got)
	}
	var details string
	if err := f.st.Read.QueryRow(`SELECT details FROM audit_log WHERE action = 'warning.acknowledged'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(details, `"outcome":"failed"`) {
		t.Errorf("the row of the dismissal says %s, want the outcome", details)
	}
}

func TestBellNewOutcomeShowsAgain(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	records := f.updateRecords(t)
	dismiss := func(id, out string) {
		t.Helper()
		rec := f.call(t, authReq{method: http.MethodPost, path: dismissPath, cookie: cookie, csrf: csrf, body: `{"updateId":"` + id + `","outcome":"` + out + `"}`})
		if rec.Code != http.StatusNoContent {
			t.Fatalf("dismiss %s: %d %s", id, rec.Code, rec.Body)
		}
	}
	deliver(t, records, updateResult("up-1", selfupdatewire.OutcomeUpdated))
	dismiss("up-1", "updated")
	deliver(t, records, updateResult("up-2", selfupdatewire.OutcomeRolledBack))
	if got := f.listedUpdate(t, cookie); got != "up-2" {
		t.Fatalf("the next update's entry is %q, want up-2", got)
	}

	// The helper's second word about the same update, after its rollback was dismissed.
	dismiss("up-2", "rolled_back")
	deliver(t, records, updateResult("up-2", selfupdatewire.OutcomeFailed))
	it := f.updateEntry(t, cookie)
	if body, _ := it["update"].(map[string]any); body["outcome"] != "failed" {
		t.Errorf("after the second outcome the entry is %v", it)
	}
}

func TestBellHidesTheOldOneDuringAnUpdate(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, _ := f.signIn(t, "admin", false)
	records := f.updateRecords(t)
	deliver(t, records, updateResult("up-1", selfupdatewire.OutcomeRolledBack))
	next := updateResult("up-2", selfupdatewire.OutcomeUpdated)
	if err := outcome.Begin(context.Background(), records, outcome.Start{
		UpdateID: next.UpdateID, JobID: next.JobID, Actor: next.Actor, From: next.From, To: next.To, StartedAt: next.StartedAt,
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.listedUpdate(t, cookie); got != "" {
		t.Errorf("while the next update runs %s is listed", got)
	}
	deliver(t, records, next)
	if got := f.listedUpdate(t, cookie); got != "up-2" {
		t.Errorf("after it the entry is %q, want up-2", got)
	}
}

// Neither the bell nor the audit log nor the job holds text of the log of the version that failed, nor any other free
// text of the files of an update (D-40).
func TestUpdateEntryHoldsNoLogText(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, _ := f.signIn(t, "admin", false)
	records := f.updateRecords(t)
	if err := records.Folder.WriteFailedLog([]byte(logCanary + "\n")); err != nil {
		t.Fatal(err)
	}
	res := updateResult("up-1", selfupdatewire.OutcomeRolledBack)
	res.Reason, res.Step = selfupdatewire.Reason(logCanary), selfupdatewire.Step(logCanary)
	if err := records.Folder.WriteResult(res); err != nil {
		t.Fatal(err)
	}
	deliver(t, records, res)

	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/warnings", cookie: cookie})
	if !strings.Contains(rec.Body.String(), "update_outcome") || strings.Contains(rec.Body.String(), logCanary) {
		t.Errorf("the bell: %s", rec.Body)
	}
	var rows, found int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*), COALESCE(SUM(instr(details || COALESCE(reason, '') || COALESCE(target_id, ''), ?) > 0), 0) FROM audit_log`,
		logCanary).Scan(&rows, &found); err != nil || rows == 0 || found != 0 {
		t.Errorf("the audit log: %d of %d rows hold the text, %v", found, rows, err)
	}
	job, there, err := records.Jobs.Get(context.Background(), res.JobID)
	if err != nil || !there {
		t.Fatalf("the job: %v %v", there, err)
	}
	if raw, err := json.Marshal(job); err != nil || strings.Contains(string(raw), logCanary) {
		t.Errorf("the job: %s %v", raw, err)
	}
	var meta int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM app_meta WHERE instr(value, ?) > 0`, logCanary).Scan(&meta); err != nil || meta != 0 {
		t.Errorf("%d rows of app_meta hold the text, %v", meta, err)
	}
}
