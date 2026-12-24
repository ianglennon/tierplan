// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// put turns the check on or off and gives the answer.
func (r *releaseRig) put(t *testing.T, enabled bool) (int, []byte) {
	t.Helper()
	return r.Do(http.MethodPut, releasesPath, map[string]any{"enabled": enabled})
}

// turn turns the check on or off and wants it done.
func (r *releaseRig) turn(t *testing.T, enabled bool) releaseState {
	t.Helper()
	code, body := r.put(t, enabled)
	var s releaseState
	if code != http.StatusOK || json.Unmarshal(body, &s) != nil {
		t.Fatalf("PUT %s %v: %d %s", releasesPath, enabled, code, body)
	}
	return s
}

// checkRefused asks for a check and wants 409 of the given type.
func (r *releaseRig) checkRefused(t *testing.T, problem string) {
	t.Helper()
	code, body := r.Do(http.MethodPost, releaseCheckPath, nil)
	if code != http.StatusConflict || problemTypeOf(body) != problem {
		t.Fatalf("POST %s: %d %s, want 409 %s", releaseCheckPath, code, body, problem)
	}
}

// switchAudits is the details of every settings.updated audit entry, oldest first.
func (r *releaseRig) switchAudits(t *testing.T) []map[string]string {
	t.Helper()
	rows, err := r.Core().Store().Read.QueryContext(testsupport.Context(t),
		`SELECT details FROM audit_log WHERE action = 'settings.updated' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []map[string]string
	for rows.Next() {
		var raw string
		var details map[string]string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(raw), &details); err != nil {
			t.Fatalf("audit details %q: %v", raw, err)
		}
		out = append(out, details)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// noResult reports whether s shows nothing of any check.
func noResult(s releaseState) bool {
	return s.Offer == nil && s.LastCheckAt == "" && s.LastOkAt == "" && s.LastErrorCode == "" && !s.Checking
}

// TestReleaseSwitch: an admin turns the check off and on, each change is audited once, and the
// variable fixes the switch whichever way it is set (D-18, D-19).
func TestReleaseSwitch(t *testing.T) {
	t.Run("read, change, audit and no-op", func(t *testing.T) {
		r := newReleaseRig(t, "v0.3.0")
		if s := r.state(t); !s.Enabled || !s.StoredEnabled || s.Locked || s.LockVar != "" {
			t.Fatalf("a new server: %+v, want the check on and not locked", s)
		}
		// The value that is in force already: done, and nothing to record.
		r.turn(t, true)
		if rows := r.switchAudits(t); len(rows) != 0 {
			t.Fatalf("%d audit entries for a value that was not changed", len(rows))
		}
		if s := r.turn(t, false); s.Enabled || s.StoredEnabled {
			t.Fatalf("after turning it off: %+v", s)
		}
		r.turn(t, false)
		r.turn(t, true)
		rows := r.switchAudits(t)
		if len(rows) != 2 || rows[0]["release_check_from"] != "on" || rows[0]["release_check_to"] != "off" ||
			rows[1]["release_check_from"] != "off" || rows[1]["release_check_to"] != "on" {
			t.Fatalf("audit details: %v, want on to off and then off to on", rows)
		}
		for _, row := range rows {
			for key := range row {
				if strings.Contains(strings.ToLower(key), "token") {
					t.Errorf("audit detail key %q names a token", key)
				}
			}
		}
		if s := r.turn(t, false); s.Enabled {
			t.Fatalf("after turning it off: %+v", s)
		}
		r.Restart("")
		if s := r.state(t); s.Enabled || s.StoredEnabled {
			t.Fatalf("after a restart: %+v, want the stored choice", s)
		}
	})

	for _, value := range []string{"on", "off"} {
		t.Run("locked "+value, func(t *testing.T) {
			r := newReleaseRig(t, "v0.3.0")
			r.Setenv(config.EnvReleaseCheck, value)
			r.Restart("")
			on := value == "on"
			if s := r.state(t); s.Enabled != on || !s.StoredEnabled || !s.Locked || s.LockVar != config.EnvReleaseCheck {
				t.Fatalf("state: %+v, want locked %s with the stored value on", s, value)
			}
			for _, write := range []bool{false, true} {
				code, body := r.put(t, write)
				if code != http.StatusConflict || problemTypeOf(body) != "release_check_locked" || !strings.Contains(string(body), config.EnvReleaseCheck) {
					t.Fatalf("PUT %v while locked %s: %d %s, want 409 release_check_locked naming the variable", write, value, code, body)
				}
			}
			var stored int
			if err := r.Core().Store().Read.QueryRowContext(testsupport.Context(t),
				`SELECT COUNT(*) FROM settings WHERE key = 'release_check_enabled'`).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if rows := r.switchAudits(t); stored != 0 || len(rows) != 0 {
				t.Fatalf("a refused write stored %d rows and %d audit entries", stored, len(rows))
			}
		})
	}
}

// TestReleaseSwitchOffContactsNothing: with the check off, by the setting or by the variable, no
// route makes a request and nothing of an earlier check is shown; with it on again the stored
// result is back (D-20).
func TestReleaseSwitchOffContactsNothing(t *testing.T) {
	r, _ := newSteppedReleaseRig(t)
	r.check(t)
	found := r.state(t)
	if found.Offer == nil || found.LastCheckAt == "" || found.LastOkAt == "" {
		t.Fatalf("the first check found nothing: %+v", found)
	}
	sent := len(r.registry.Requests())
	sameAsFound := func(when string) {
		t.Helper()
		s := r.state(t)
		if !s.Enabled || s.Locked || s.Offer == nil || s.Offer.Version != found.Offer.Version ||
			s.LastCheckAt != found.LastCheckAt || s.LastOkAt != found.LastOkAt {
			t.Errorf("state %s: %+v, want the stored result: %+v", when, s, found)
		}
	}
	off := func(when string, locked, stored bool) {
		t.Helper()
		s := r.state(t)
		if s.Enabled || s.StoredEnabled != stored || s.Locked != locked || s.Running != "v0.3.0" || !noResult(s) {
			t.Errorf("state %s: %+v, want off (locked %v, stored %v) with no result", when, s, locked, stored)
		}
		r.checkRefused(t, "release_check_off")
	}

	if s := r.turn(t, false); !noResult(s) {
		t.Errorf("the answer to turning it off shows a result: %+v", s)
	}
	off("when turned off", false, false)
	r.turn(t, false)
	r.Restart("")
	off("after a restart", false, false)
	if n := len(r.registry.Requests()); n != sent {
		t.Errorf("%d requests were sent while the check was off", n-sent)
	}
	// Turning it on starts a check, which is the one thing here that asks the registry again. The
	// clock has not moved, so what it finds is what the first one found.
	r.turn(t, true)
	testsupport.Await(t, "the check that turning it on started", r.rounds)
	sent = len(r.registry.Requests())
	sameAsFound("on again")

	r.Setenv(config.EnvReleaseCheck, "off")
	r.Restart("")
	off("with the variable off", true, true)
	if code, body := r.put(t, true); code != http.StatusConflict {
		t.Errorf("PUT true while locked: %d %s", code, body)
	}
	r.Setenv(config.EnvReleaseCheck, "")
	r.Restart("")
	sameAsFound("without the variable")

	if n := len(r.registry.Requests()); n != sent {
		last := r.registry.Requests()[n-1]
		t.Errorf("%d requests were sent after the first check, the last to %s%s", n-sent, last.Host, last.Path)
	}
}

// TestReleaseSwitchOffDuringACheck: turning the check off through the route while a round is under
// way lets no further request leave and stores nothing of the round (D-20).
func TestReleaseSwitchOffDuringACheck(t *testing.T) {
	// The requests of one whole round, so that the last one of a round can be held: of one that finds
	// the digests stored, as the round below does.
	whole, wholeClock := newSteppedReleaseRig(t)
	whole.check(t)
	first := len(whole.registry.Requests())
	wholeClock.add(time.Minute)
	whole.check(t)
	round := len(whole.registry.Requests()) - first

	for name, skip := range map[string]int{"at its first request": 0, "at its last request": round - 1} {
		t.Run(name, func(t *testing.T) {
			clock := &setClock{}
			start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			clock.set(start)
			r := newReleaseRig(t, "v0.3.0", func(o *server.ReleaseCheckOptions) { o.Clock = clock })
			r.check(t)
			before, tables := r.state(t), r.releaseTables(t)
			clock.set(start.Add(time.Hour))

			arrived, release := r.registry.Hold(skip)
			defer release()
			if code, body := r.Do(http.MethodPost, releaseCheckPath, nil); code != http.StatusAccepted {
				t.Fatalf("POST %s: %d %s", releaseCheckPath, code, body)
			}
			testsupport.Await(t, "the held request", arrived)
			held := len(r.registry.Requests())
			if s := r.turn(t, false); !noResult(s) {
				t.Errorf("state while the round is held: %+v, want no result", s)
			}
			release()
			if out := testsupport.Await(t, "the release check to end", r.rounds); !out.Cancelled || out.Code != "" || out.Offer != "" {
				t.Fatalf("round: %+v, want it cancelled", out)
			}
			if sent := len(r.registry.Requests()); sent != held {
				t.Errorf("%d requests were sent after the check was turned off", sent-held)
			}
			if now := r.releaseTables(t); now != tables {
				t.Errorf("the round wrote to the database: before\n%s\nafter\n%s", tables, now)
			}
			after := r.turn(t, true)
			if after.Offer == nil || after.Offer.Version != before.Offer.Version || after.LastCheckAt != before.LastCheckAt ||
				after.LastOkAt != before.LastOkAt || after.LastErrorCode != "" || after.Checking {
				t.Errorf("state once on again: %+v, want it as before: %+v", after, before)
			}
		})
	}
}

// TestReleaseCheckIsOffInTestServers: a server of servertest has the check off and locked unless the
// test asks for it, so that no run of a test can contact a release host, whatever version the server
// reports (D-04).
func TestReleaseCheckIsOffInTestServers(t *testing.T) {
	r := &releaseRig{Server: servertest.Start(t, servertest.Options{Host: "127.0.0.1", Version: "v0.3.0"})}
	if s := r.state(t); s.Enabled || !s.Locked || s.LockVar != config.EnvReleaseCheck || s.UnavailableReason != "" {
		t.Fatalf("state: %+v, want the check of a release build off and locked", s)
	}
	r.checkRefused(t, "release_check_off")
}
