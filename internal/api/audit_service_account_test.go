// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
)

// The audit log marks an entry made by a service account (Phase 42, D-15, D-22):
// a request made with its token is audited as the account (Phase 40 D-14), and
// the badge follows. The flag is read from users.kind in the same query as the
// entry, so the tests name a service account like a person and a person like a
// bot.

type auditServiceItems struct {
	Items []struct {
		Actor        string `json:"actor"`
		ActorType    string `json:"actorType"`
		ActorService bool   `json:"actorService"`
		ActorDeleted bool   `json:"actorDeleted"`
	} `json:"items"`
}

type auditServiceActor struct {
	Name    string `json:"name"`
	Deleted bool   `json:"deleted"`
	Service bool   `json:"service"`
}

// logAs appends an entry of the given actor type and ID, at base.
func (f *auditFix) logAs(t *testing.T, at time.Time, typ audit.ActorType, id, name, action string) {
	t.Helper()
	w := audit.NewWriter(f.st, f.v, slog.New(slog.DiscardHandler), func() time.Time { return at })
	err := w.Record(context.Background(), audit.Entry{
		Actor:  audit.Actor{Type: typ, ID: id, Name: name},
		Action: action, TargetType: "session", TargetID: "s-1",
		Result: audit.ResultSuccess, IP: "198.51.100.7", UserAgent: "ua",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAuditMarksServiceAccountActors(t *testing.T) {
	t.Parallel()
	f := newAuditFix(t)
	f.addServiceAccount(t, "alice-ci", "nightly deploys")
	f.addUser(t, "ci-bot", false)
	at := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)
	f.logAs(t, at, audit.ActorUser, "id-alice-ci", "alice-ci", "stack.deployed")
	f.logAs(t, at, audit.ActorUser, "id-ci-bot", "ci-bot", "stack.deployed")
	f.logAs(t, at, audit.ActorSystem, "", "system", "stack.deployed")
	f.logAs(t, at, audit.ActorAnonymous, "", "anonymous", "stack.deployed")

	read := func() map[string][2]bool {
		t.Helper()
		rec := f.get(t, "/api/audit?action=stack.deployed", f.cookie)
		if rec.code != http.StatusOK {
			t.Fatalf("GET /api/audit: %d %s", rec.code, rec.body)
		}
		var got auditServiceItems
		if err := json.Unmarshal([]byte(rec.body), &got); err != nil {
			t.Fatal(err)
		}
		out := map[string][2]bool{}
		for _, it := range got.Items {
			out[it.Actor] = [2]bool{it.ActorService, it.ActorDeleted}
		}
		return out
	}
	got := read()
	want := map[string][2]bool{"alice-ci": {true, false}, "ci-bot": {false, false}, "system": {false, false}, "anonymous": {false, false}}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s: (actorService, actorDeleted) = %v, want %v; all = %v", name, got[name], w, got)
		}
	}

	rec := f.get(t, "/api/audit/actors", f.cookie)
	var actors []auditServiceActor
	if rec.code != http.StatusOK || json.Unmarshal([]byte(rec.body), &actors) != nil {
		t.Fatalf("GET /api/audit/actors: %d %s", rec.code, rec.body)
	}
	svc := map[string]bool{}
	for _, a := range actors {
		svc[a.Name] = a.Service
	}
	if !svc["alice-ci"] || svc["ci-bot"] {
		t.Errorf("actors service flags = %v, want alice-ci true and ci-bot false", svc)
	}

	// The entry still reads actorService once the account is deleted, with actorDeleted beside it.
	if _, err := f.st.Write.Exec(`UPDATE users SET deleted_at = 5 WHERE id = 'id-alice-ci'`); err != nil {
		t.Fatal(err)
	}
	if got := read()["alice-ci"]; got != [2]bool{true, true} {
		t.Errorf("deleted service account: (actorService, actorDeleted) = %v, want [true true]", got)
	}
	rec = f.get(t, "/api/audit/actors", f.cookie)
	actors = nil
	if json.Unmarshal([]byte(rec.body), &actors) != nil {
		t.Fatalf("actors: %s", rec.body)
	}
	for _, a := range actors {
		if a.Name == "alice-ci" && (!a.Service || !a.Deleted) {
			t.Errorf("actor alice-ci after delete = %+v, want service and deleted", a)
		}
	}
}
