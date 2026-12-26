// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// refusedForUpdate fails the test unless rec is the answer to a restore while an update is unfinished.
func refusedForUpdate(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	var p struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("answer %d %s: %v", rec.Code, rec.Body, err)
	}
	const detail = "TierPlan is being updated, or an update was interrupted. Start TierPlan once and let it finish, then run this again."
	if rec.Code != http.StatusConflict || p.Type != "update_unfinished" || p.Detail != detail {
		t.Fatalf("apply = %d %s, want 409 update_unfinished with %q", rec.Code, rec.Body, detail)
	}
}

// Both restores of the web UI refuse while an update is unfinished, before anything is opened or staged (D-25).
func TestRestoreRefusesAnUnfinishedUpdate(t *testing.T) {
	t.Parallel()
	// The wrong passphrase is answered like the right one: the upload is not opened.
	passphrases := []string{restorePass, "not the passphrase"}
	unfinished := selfupdatewire.Plan{UpdateID: "u1"}

	t.Run("settings", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.inst.Apply("Home lab", "")
		hub := f.restoreJobs(t)
		cookie, csrf := f.signIn(t, "admin", false)
		id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))
		apply := func(passphrase string) *httptest.ResponseRecorder {
			return f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": passphrase, "confirm": "Home lab"})
		}
		folder := exchange.Open(f.dataInfo.Path)
		if err := folder.WritePlan(unfinished); err != nil {
			t.Fatal(err)
		}

		for _, passphrase := range passphrases {
			refusedForUpdate(t, apply(passphrase))
		}
		if len(f.restore.swaps) != 0 {
			t.Errorf("restarts requested = %d, want none", len(f.restore.swaps))
		}
		if started := hub.List(nil); len(started) != 0 {
			t.Errorf("a refused restore started a job: %+v", started)
		}
		if f.restore.applying.Load() {
			t.Error("a refused restore is still applying")
		}
		noTrace(t, f.dataInfo.Path, true)

		// The update has ended: the same upload is restored.
		if _, err := folder.WriteFirstResult(selfupdatewire.Result{UpdateID: "u1", Outcome: selfupdatewire.OutcomeUpdated}); err != nil {
			t.Fatal(err)
		}
		if rec := apply(restorePass); rec.Code != http.StatusAccepted {
			t.Fatalf("apply after the update = %d %s, want 202", rec.Code, rec.Body)
		}
	})

	t.Run("setup wizard", func(t *testing.T) {
		t.Parallel()
		w := newWizardFixture(t)
		id := uploadedID(t, w.upload(t, w.token, makeBackup(t, "Old lab", "oldadmin", "")))
		if err := exchange.Open(w.dataDir).WritePlan(unfinished); err != nil {
			t.Fatal(err)
		}

		for _, passphrase := range passphrases {
			refusedForUpdate(t, w.call(t, "apply", map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": passphrase}))
		}
		if len(w.restore.swaps) != 0 {
			t.Errorf("restarts requested = %d, want none", len(w.restore.swaps))
		}
		noTrace(t, w.dataDir, true)
	})
}
