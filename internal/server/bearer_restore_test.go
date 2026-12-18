// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/vault"
)

// bearerRestorePass is the passphrase of the backup the restore test below takes.
const bearerRestorePass = "restore passphrase 123"

// TestBearerTokensAreRefusedAfterARestore: a restore never brings an API token back. Two tokens work on
// the server that takes a backup; one is revoked after the backup was taken. The backup is restored over
// the same data directory, and the server that starts on it answers 401 invalid_token for both: the
// live one because its row is gone, the revoked one because it is not brought back live (TOK-09, D-01).
// This pins the outcome an operator sees, not the restore's own delete: backup.Export already leaves
// both token tables out, so the staged database holds no token rows with or without that delete. The
// tests in internal/backup/restore_test.go (TestRestoreDropsTokenRows and
// TestRestoreThatCannotCommitLeavesTheLiveTokensAlone) are what pin it (D-02). The restored server is
// usable at once: a token made after the restore works.
func TestBearerTokensAreRefusedAfterARestore(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir() + "/data"
	vars := map[string]string{"TIERPLAN_DATA_DIR": dataDir}

	// An explicit TIERPLAN_DATA_DIR wins over the harness default, so the directory is this test's own.
	a := newBearerServer(t, vars, nil)
	const owner = servertest.ArchetypeViewerAll
	liveRaw, _ := a.mint(owner, "restore-live", nil)
	revokedRaw, revokedID := a.mint(owner, "restore-revoked", nil)
	for name, raw := range map[string]string{"restore-live": liveRaw, "restore-revoked": revokedRaw} {
		if rec := a.call(bearerCall{Path: "/api/me", Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("before the backup, token %s answered %d, want 200; body %s", name, rec.Code, rec.Body)
		}
	}

	var file bytes.Buffer
	if _, err := backup.Export(ctx, a.srv.Store(), a.srv.Vault(), dataDir, &file, []byte(bearerRestorePass),
		backup.ExportOptions{AppVersion: "v0.4.0", InstanceName: "A"}); err != nil {
		t.Fatalf("Export: %v", err)
	}

	// Revoked after the backup was taken: the backup cannot know it, and the restore must not undo it.
	cookie, csrf := servertest.SessionFor(t, a.srv, a.ids[owner])
	if rec := a.call(bearerCall{Method: http.MethodDelete, Path: "/api/me/tokens/" + revokedID, Cookie: cookie, CSRF: csrf}); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke answered %d, want 204; body %s", rec.Code, rec.Body)
	}
	if rec := a.call(bearerCall{Path: "/api/me", Token: revokedRaw}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("the revoked token answered %d before the restore, want 401", rec.Code)
	}
	ids := a.ids
	clk := a.clk
	if err := a.srv.Close(); err != nil {
		t.Fatalf("close the first server: %v", err)
	}

	schema, err := store.TargetSchema()
	if err != nil {
		t.Fatal(err)
	}
	target, err := vault.LoadOrCreate("", dataDir, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	staged, err := backup.Stage(ctx, bytes.NewReader(file.Bytes()), []byte(bearerRestorePass), dataDir, schema)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	defer staged.Discard()
	if err := staged.Prepare(ctx, target, backup.PrepareOptions{Source: "cli", AppVersion: "v0.4.0"}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, err := staged.Swap(ctx, dataDir, clk.now()); err != nil {
		t.Fatalf("Swap: %v", err)
	}

	// The same token clock, unmoved: neither refusal below can be an expiry.
	at := clk.now()
	b := buildBearerServer(t, vars, nil, clk)
	b.ids = ids

	var tokens, envs int
	rd := b.srv.Store().Read
	if err := rd.QueryRow(`SELECT (SELECT COUNT(*) FROM api_tokens), (SELECT COUNT(*) FROM api_token_envs)`).Scan(&tokens, &envs); err != nil {
		t.Fatal(err)
	}
	if tokens != 0 || envs != 0 {
		t.Fatalf("the restored server holds %d tokens and %d token environments, want none", tokens, envs)
	}

	for name, raw := range map[string]string{"restore-live": liveRaw, "restore-revoked": revokedRaw} {
		before := b.refusalRow()
		rec := b.call(bearerCall{Path: "/api/me", Token: raw})
		status, challenge, body := wire(rec)
		if status != http.StatusUnauthorized || challenge != wantChallenge {
			t.Fatalf("after the restore, token %s answered %d with WWW-Authenticate %q, want 401 and %q", name, status, challenge, wantChallenge)
		}
		if got := problemTypeOf(body); got != "invalid_token" {
			t.Fatalf("after the restore, token %s answered problem type %q, want invalid_token", name, got)
		}
		after := b.refusalRow()
		if after.count != before.count+1 || after.reason != auth.ReasonUnknownToken {
			t.Fatalf("after the restore, token %s left %d new refusal rows with reason %q, want one with %q",
				name, after.count-before.count, after.reason, auth.ReasonUnknownToken)
		}
	}

	// The restored server is usable at once: the admin signs in and makes a token, and it works.
	adminCookie, adminCSRF := servertest.SessionFor(t, b.srv, ids[servertest.ArchetypeInstanceAdmin])
	rec := b.call(bearerCall{Method: http.MethodPost, Path: "/api/me/tokens", Cookie: adminCookie, CSRF: adminCSRF, Body: `{"name":"after-restore"}`})
	if rec.Code != http.StatusCreated {
		t.Fatalf("a token made after the restore: status = %d, want 201; body %s", rec.Code, rec.Body)
	}
	var created struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Secret == "" {
		t.Fatalf("the create response holds no secret (err %v)", err)
	}
	if rec := b.call(bearerCall{Path: "/api/me", Token: created.Secret}); rec.Code != http.StatusOK {
		t.Fatalf("the token made after the restore answered %d, want 200; body %s", rec.Code, rec.Body)
	}
	if got := clk.now(); !got.Equal(at) {
		t.Fatalf("the token clock moved from %s to %s during the test", at, got)
	}
}
