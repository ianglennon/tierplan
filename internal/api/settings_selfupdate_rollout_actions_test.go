// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// The three decisions about a halted rollout: Try again, Skip and continue, End (Phase 54, FLEET-02, FLEET-03; D-15,
// D-34, D-49, D-50). No API token can take one of them, and a held server refuses them; internal/server tests both.

const (
	rolloutRetryPath = rolloutPath + "/retry"
	rolloutSkipPath  = rolloutPath + "/skip"
	rolloutEndPath   = rolloutPath + "/end"

	// wrongRolloutPassword is nobody's, and must be found nowhere afterwards.
	wrongRolloutPassword = "canary-54-32-wrong-password" //nolint:gosec // nobody's password, looked for in the logs
)

// rolloutActions are the three routes, with their audit action and whether they name a row.
var rolloutActions = []struct {
	name, path, action string
	row                bool
}{
	{"try again", rolloutRetryPath, "rollout.retried", true},
	{"skip and continue", rolloutSkipPath, "rollout.skipped", true},
	{"end", rolloutEndPath, "rollout.ended", false},
}

// rolloutActionFix is the routes over a halted rollout with one done and one failed proxy, and an admin who is signed in.
type rolloutActionFix struct {
	*authFixture
	cookie, csrf string
	woken        atomic.Int32
}

func newRolloutActionFix(t *testing.T) *rolloutActionFix {
	t.Helper()
	f := &rolloutActionFix{authFixture: newAuthFixture(t, config.Config{})}
	f.rolloutWake = func() { f.woken.Add(1) }
	f.h = f.build(t)
	f.cookie, f.csrf = f.signIn(t, "admin", false)
	proxy := func(id, node string, state rollout.RowState, reason rollout.Reason) rollout.Row {
		return rollout.Row{
			ID: id, EnvID: "env-a", EnvName: "Alpha", Kind: rollout.KindProxy, NodeID: node, NodeName: node,
			State: state, Reason: reason, FromVersion: "v0.5.0", ToVersion: "v0.5.1",
		}
	}
	f.seedRollout(t, rollout.Run{
		ID: "run-1", UpdateID: "up-1", ActorID: "id-admin", ActorName: "admin", FromVersion: "v0.5.0", ToVersion: "v0.5.1",
		State: rollout.RunHalted, CreatedAt: rolloutStarted, HaltedAt: rolloutStarted.Add(time.Minute),
		UpdatedAt: rolloutStarted.Add(time.Minute),
	},
		proxy("r1", "one", rollout.StateDone, ""),
		proxy("r2", "two", rollout.StateFailed, rollout.ReasonNotReady),
	)
	return f
}

// send posts body to path as the admin.
func (f *rolloutActionFix) send(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{
		method: http.MethodPost, path: path, body: body, cookie: f.cookie, csrf: f.csrf,
		headers: map[string]string{"User-Agent": "rollout-test"},
	})
}

// stored is the run's state, who ended it, and each row's state and reason.
func (f *rolloutActionFix) stored(t *testing.T) string {
	t.Helper()
	v, err := rollout.NewStore(f.st).Current(context.Background())
	if err != nil || v == nil {
		t.Fatalf("read the rollout: %v %v", v, err)
	}
	out := []string{strings.TrimSpace(string(v.Run.State) + " " + v.Run.EndedBy)}
	for _, r := range v.Rows {
		out = append(out, strings.TrimSpace(r.ID+" "+string(r.State)+" "+string(r.Reason)))
	}
	return strings.Join(out, ", ")
}

const haltedRollout = "halted, r1 done, r2 failed not_ready"

// entries are the audit rows of action, each as its target type, target, result and reason, without the empty ones.
func (f *rolloutActionFix) entries(t *testing.T, action string) []string {
	t.Helper()
	var out []string
	for _, r := range f.ingressAudit(t, action) {
		out = append(out, strings.Join(strings.Fields(r.TargetType+" "+r.TargetID+" "+r.Result+" "+r.Reason), " "))
	}
	return out
}

func rolloutBodyOf(members map[string]string) string {
	b, _ := json.Marshal(members)
	return string(b)
}

// rightBody is the body that decides about the failed part of run-1, or ends the run.
func rightBody(row bool) map[string]string {
	m := map[string]string{"runId": "run-1", "currentPassword": goodPassword}
	if row {
		m["rowId"] = "r2"
	}
	return m
}

// A request names a run, for two of the three a row, and the password: never an image, a version, a host, a command or an
// environment (D-15, D-49).
func TestRolloutActionBodies(t *testing.T) {
	t.Parallel()
	f := newRolloutActionFix(t)

	refused := func(what, path, body, location string) {
		t.Helper()
		rec := f.send(t, path, body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s, want 422", what, rec.Code, rec.Body)
			return
		}
		if location != "" {
			p := decodeProblem(t, rec)
			if len(p.Errors) != 1 || p.Errors[0].Location != location {
				t.Errorf("%s: %s, want the one error at %s", what, rec.Body, location)
			}
		}
		if strings.Contains(rec.Body.String(), goodPassword) || strings.Contains(rec.Body.String(), strings.Repeat("p", 1025)) {
			t.Errorf("%s: the refusal holds the password: %s", what, rec.Body)
		}
	}

	for _, a := range rolloutActions {
		right := rightBody(a.row)
		with := func(name, value string) string {
			m := maps.Clone(right)
			m[name] = value
			return rolloutBodyOf(m)
		}
		for _, extra := range []string{"image", "version", "toVersion", "host", "node", "command", "environmentId", "kind", "force"} {
			refused(a.name+" with "+extra, a.path, with(extra, "x"), "")
		}
		if !a.row {
			refused(a.name+" with a row", a.path, with("rowId", "r2"), "")
		}
		for member := range right {
			m := maps.Clone(right)
			delete(m, member)
			refused(a.name+" without "+member, a.path, rolloutBodyOf(m), "")
		}
		refused(a.name+" with an empty password", a.path, with("currentPassword", ""), "body.currentPassword")
		refused(a.name+" with a password that is too long", a.path, with("currentPassword", strings.Repeat("p", 1025)), "body.currentPassword")
		refused(a.name+" with a run ID that is too long", a.path, with("runId", strings.Repeat("r", 65)), "body.runId")
		if a.row {
			refused(a.name+" with a row ID that is too long", a.path, with("rowId", strings.Repeat("r", 65)), "body.rowId")
		}
	}
	if got := f.stored(t); got != haltedRollout {
		t.Errorf("after the refused bodies the rollout is %q, want %q", got, haltedRollout)
	}

	// The body with these members and no other is read: the run it names is not there.
	for _, a := range rolloutActions {
		m := rightBody(a.row)
		m["runId"] = "run-0"
		if rec := f.send(t, a.path, rolloutBodyOf(m)); rec.Code != http.StatusConflict {
			t.Errorf("%s: %d %s, want 409: the body is the whole of what the route takes", a.name, rec.Code, rec.Body)
		}
	}
	if got := f.woken.Load(); got != 0 {
		t.Errorf("woken %d times by requests that changed nothing", got)
	}
}

// Each decision needs the permission and the password, is taken once, and every try is audited, a refused one too (D-15,
// D-34).
func TestRolloutActions(t *testing.T) {
	t.Parallel()
	const movedOn = "tierplan v0.5.1 failure rollout_moved_on"
	after := map[string]string{
		"rollout.retried": "running, r1 done, r2 queued",
		"rollout.skipped": "running, r1 done, r2 skipped after_failure",
		"rollout.ended":   "ended admin, r1 done, r2 failed not_ready",
	}
	for _, a := range rolloutActions {
		t.Run(a.name, func(t *testing.T) {
			t.Parallel()
			f := newRolloutActionFix(t)
			right := rolloutBodyOf(rightBody(a.row))
			with := func(name, value string) string {
				m := rightBody(a.row)
				m[name] = value
				return rolloutBodyOf(m)
			}

			// Without a session, and with one that may not: nothing is asked and nothing is told.
			rec := f.call(t, authReq{method: http.MethodPost, path: a.path, body: right})
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("without a session: %d %s, want 401", rec.Code, rec.Body)
			}
			f.addUser(t, "bob", false)
			bob, bobCSRF := f.signIn(t, "bob", false)
			rec = f.call(t, authReq{method: http.MethodPost, path: a.path, body: right, cookie: bob, csrf: bobCSRF})
			if rec.Code != http.StatusForbidden {
				t.Errorf("without the permission: %d %s, want 403", rec.Code, rec.Body)
			}
			if got := f.entries(t, a.action); len(got) != 0 {
				t.Errorf("entries of a request that never reached the route: %q", got)
			}

			var want []string
			// The wrong password is told before anything is said of the run.
			for _, body := range []string{with("currentPassword", wrongRolloutPassword), func() string {
				m := rightBody(a.row)
				m["currentPassword"], m["runId"] = wrongRolloutPassword, "run-0"
				return rolloutBodyOf(m)
			}()} {
				rec = f.send(t, a.path, body)
				p := decodeProblem(t, rec)
				if rec.Code != http.StatusUnprocessableEntity || len(p.Errors) != 1 || p.Errors[0].Location != "body.currentPassword" ||
					p.Errors[0].Message != "current_password_incorrect" {
					t.Errorf("the wrong password: %d %s, want 422 current_password_incorrect", rec.Code, rec.Body)
				}
				want = append(want, "user id-admin failure current_password_incorrect")
			}

			// What comes too late: another run, and a row that is not a failed one of the run.
			late := []struct{ what, body, entry string }{
				{"another run", with("runId", "run-0"), "tierplan failure rollout_moved_on"},
			}
			if a.row {
				late = append(late,
					struct{ what, body, entry string }{"a row that is done", with("rowId", "r1"), movedOn},
					struct{ what, body, entry string }{"a row that is not there", with("rowId", "r9"), movedOn})
			}
			expectMovedOn := func(what, body, entry string) {
				t.Helper()
				rec := f.send(t, a.path, body)
				if rec.Code != http.StatusConflict || problemType(t, rec) != "rollout_moved_on" {
					t.Errorf("%s: %d %s, want 409 rollout_moved_on", what, rec.Code, rec.Body)
				}
				want = append(want, entry)
			}
			for _, c := range late {
				expectMovedOn(c.what, c.body, c.entry)
			}
			if got := f.stored(t); got != haltedRollout {
				t.Fatalf("after the refusals the rollout is %q, want %q", got, haltedRollout)
			}

			rec = f.send(t, a.path, right)
			if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
				t.Fatalf("the decision: %d %s, want 204 with no body", rec.Code, rec.Body)
			}
			want = append(want, "tierplan v0.5.1 success")
			if got := f.stored(t); got != after[a.action] {
				t.Errorf("the rollout is %q, want %q", got, after[a.action])
			}
			// The same again: the run is not halted any more.
			expectMovedOn("a run that is not halted", right, movedOn)
			if got := f.stored(t); got != after[a.action] {
				t.Errorf("a second decision left %q, want %q", got, after[a.action])
			}

			if got := f.entries(t, a.action); !slices.Equal(got, want) {
				t.Errorf("entries %q, want %q", got, want)
			}
			for _, e := range f.audits(t, a.action) {
				if e.ActorID != "id-admin" || e.IP == "" || e.UserAgent != "rollout-test" {
					t.Errorf("an entry does not say who and from where: %+v", e)
				}
			}
			if text := f.everyAuditText(t) + f.logs.String(); strings.Contains(text, wrongRolloutPassword) || strings.Contains(text, goodPassword) {
				t.Error("a password is in the audit log or the server's log")
			}
		})
	}

	// The tries at the password are counted together with those of the start of an update.
	t.Run("one budget with the start", func(t *testing.T) {
		t.Parallel()
		f := newRolloutActionFix(t)
		starter := &fakeUpdateStarter{}
		f.updateStarter = starter
		f.pwLimiter = auth.NewIPLimiter(time.Minute, 5, 10*time.Minute, f.clk.now)
		f.h = f.build(t)

		for range 3 {
			if rec := f.send(t, selfUpdateStartPath, selfUpdateStartBody(wrongRolloutPassword, "update-abc")); rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("a wrong start: %d %s, want 422", rec.Code, rec.Body)
			}
		}
		m := rightBody(true)
		m["currentPassword"] = wrongRolloutPassword
		for range 2 {
			if rec := f.send(t, rolloutRetryPath, rolloutBodyOf(m)); rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("a wrong try again: %d %s, want 422", rec.Code, rec.Body)
			}
		}
		for _, a := range rolloutActions {
			rec := f.send(t, a.path, rolloutBodyOf(rightBody(a.row)))
			if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "rate_limited" {
				t.Errorf("%s after five wrong tries: %d %s, want 429 rate_limited", a.name, rec.Code, rec.Body)
			}
			if got := f.entries(t, a.action); len(got) == 0 || got[len(got)-1] != "user id-admin denied rate_limited" {
				t.Errorf("%s: entries %q, want the last one denied rate_limited", a.name, got)
			}
		}
		if got := f.stored(t); got != haltedRollout {
			t.Errorf("the rollout is %q, want %q", got, haltedRollout)
		}
		// The budget fills again with the clock.
		f.clk.t = f.clk.t.Add(time.Minute)
		if rec := f.send(t, rolloutEndPath, rolloutBodyOf(rightBody(false))); rec.Code != http.StatusNoContent {
			t.Errorf("a minute later: %d %s, want 204", rec.Code, rec.Body)
		}
	})

	// A decision that cannot be written is a plain 500: the cause is in the log only, and the try is recorded.
	t.Run("a write that fails", func(t *testing.T) {
		t.Parallel()
		f := newRolloutActionFix(t)
		if _, err := f.st.Write.Exec(`CREATE TRIGGER refuse BEFORE UPDATE ON rollout_runs
			BEGIN SELECT RAISE(ABORT, 'canary-54-32-cause'); END`); err != nil {
			t.Fatal(err)
		}
		rec := f.send(t, rolloutEndPath, rolloutBodyOf(rightBody(false)))
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "canary-54-32-cause") {
			t.Errorf("%d %s, want a plain 500", rec.Code, rec.Body)
		}
		if !strings.Contains(f.logs.String(), "canary-54-32-cause") {
			t.Error("the cause is not in the log")
		}
		if got, want := f.entries(t, "rollout.ended"), []string{"tierplan v0.5.1 failure internal_error"}; !slices.Equal(got, want) {
			t.Errorf("entries %q, want %q", got, want)
		}
		if got := f.stored(t); got != haltedRollout {
			t.Errorf("the rollout is %q, want %q", got, haltedRollout)
		}
	})
}

// A decision wakes what carries the rollout on, once, and a refused one does not.
func TestRolloutActionWakes(t *testing.T) {
	t.Parallel()
	for _, a := range rolloutActions {
		t.Run(a.name, func(t *testing.T) {
			t.Parallel()
			f := newRolloutActionFix(t)
			m := rightBody(a.row)
			m["currentPassword"] = wrongRolloutPassword
			f.send(t, a.path, rolloutBodyOf(m))
			m = rightBody(a.row)
			m["runId"] = "run-0"
			f.send(t, a.path, rolloutBodyOf(m))
			if got := f.woken.Load(); got != 0 {
				t.Fatalf("woken %d times by refused requests", got)
			}
			if rec := f.send(t, a.path, rolloutBodyOf(rightBody(a.row))); rec.Code != http.StatusNoContent {
				t.Fatalf("the decision: %d %s, want 204", rec.Code, rec.Body)
			}
			if got := f.woken.Load(); got != 1 {
				t.Errorf("woken %d times after the 204, want once", got)
			}
		})
	}
}
