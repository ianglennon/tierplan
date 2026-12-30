// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The log of the version that failed, GET /api/settings/self-update/log (Phase 52, D-41). Every value in these logs is
// made up, and a failure names what leaked and never prints the log.

const logPath = "/api/settings/self-update/log"

// logFix is the routes on an exchange folder of their own, and an instance admin who is signed in.
type logFix struct {
	*authFixture
	dir    string
	folder *exchange.Folder
	cookie string
	csrf   string
}

func newLogFix(t *testing.T) *logFix {
	t.Helper()
	f := &logFix{authFixture: newAuthFixture(t, config.Config{}), dir: t.TempDir()}
	f.folder = exchange.Open(f.dir)
	f.updateFiles = f.folder
	f.h = f.build(t)
	f.cookie, f.csrf = f.signIn(t, "admin", false)
	return f
}

// ended writes the result of the update up-1 with the outcome o.
func (f *logFix) ended(t *testing.T, o selfupdatewire.Outcome) {
	t.Helper()
	if err := f.folder.WriteResult(updateResult("up-1", o)); err != nil {
		t.Fatal(err)
	}
}

func (f *logFix) write(t *testing.T, text string) {
	t.Helper()
	if err := f.folder.WriteFailedLog([]byte(text)); err != nil {
		t.Fatal(err)
	}
}

// inPlace puts what make makes where failed.log is.
func (f *logFix) inPlace(t *testing.T, make func(path string) error) {
	t.Helper()
	path := f.folder.Path(selfupdatewire.FailedLogFile)
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := make(path); err != nil {
		t.Fatal(err)
	}
}

type logAnswer struct {
	code      int
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

func (f *logFix) log(t *testing.T) logAnswer {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: logPath, cookie: f.cookie})
	a := logAnswer{code: rec.Code}
	if rec.Code == http.StatusOK {
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
			t.Fatalf("decode the log: %v", err)
		}
	}
	return a
}

func (f *logFix) wantNone(t *testing.T, when string) {
	t.Helper()
	if a := f.log(t); a.code != http.StatusNotFound {
		t.Errorf("%s: %d with %d bytes, want 404", when, a.code, len(a.Text))
	}
}

func TestUpdateLog(t *testing.T) {
	t.Parallel()
	const text = "first line\ncanary-52-log second line\n"

	t.Run("there only after an update that did not work", func(t *testing.T) {
		t.Parallel()
		f := newLogFix(t)
		f.wantNone(t, "with nothing")
		f.write(t, text)
		f.wantNone(t, "with a log and no result")
		for _, o := range []selfupdatewire.Outcome{selfupdatewire.OutcomeRolledBack, selfupdatewire.OutcomeFailed} {
			f.ended(t, o)
			if a := f.log(t); a.code != http.StatusOK || a.Text != text || a.Truncated {
				t.Errorf("after %s: %d, the text is as written: %v, truncated %v", o, a.code, a.Text == text, a.Truncated)
			}
		}
		f.ended(t, selfupdatewire.OutcomeUpdated)
		f.wantNone(t, "after an update that worked")

		f.ended(t, selfupdatewire.OutcomeRolledBack)
		f.write(t, "")
		f.wantNone(t, "with an empty log")
		f.write(t, "\n\n")
		f.wantNone(t, "with a log of empty lines")
		f.inPlace(t, func(string) error { return nil })
		f.wantNone(t, "with no log")
	})

	// C-IN-01: as every other read of a log, and only a read that gave the text.
	t.Run("a read that gave the log is audited, and no other", func(t *testing.T) {
		t.Parallel()
		f := newLogFix(t)
		f.wantNone(t, "with nothing")
		f.ended(t, selfupdatewire.OutcomeRolledBack)
		f.wantNone(t, "with no log")
		if rows := f.audits(t, "logs.viewed"); len(rows) != 0 {
			t.Fatalf("a log that was not given is recorded: %+v", rows)
		}
		f.write(t, text)
		if a := f.log(t); a.code != http.StatusOK {
			t.Fatalf("the log: %d", a.code)
		}
		rows := f.audits(t, "logs.viewed")
		if len(rows) != 1 || rows[0].TargetID != "v0.5.1" || rows[0].Result != "success" || rows[0].ActorType != "user" || rows[0].ActorID == "" {
			t.Fatalf("the rows of one read: %+v", rows)
		}
		var targetType, details string
		if err := f.st.Read.QueryRow(`SELECT target_type, details FROM audit_log WHERE action = 'logs.viewed'`).Scan(&targetType, &details); err != nil {
			t.Fatal(err)
		}
		if targetType != "tierplan" || !strings.Contains(details, `"update_id":"up-1"`) || !strings.Contains(details, `"outcome":"rolled_back"`) {
			t.Errorf("the row is about %q with %s", targetType, details)
		}
		if strings.Contains(details, "canary-52-log") {
			t.Error("the row holds a line of the log")
		}
	})

	t.Run("not while the next update runs", func(t *testing.T) {
		t.Parallel()
		f := newLogFix(t)
		f.ended(t, selfupdatewire.OutcomeRolledBack)
		f.write(t, text)
		if err := f.folder.WritePlan(selfupdatewire.Plan{UpdateID: "up-2"}); err != nil {
			t.Fatal(err)
		}
		f.wantNone(t, "with a plan of the next update")
		if err := f.folder.WritePlan(selfupdatewire.Plan{UpdateID: "up-1"}); err != nil {
			t.Fatal(err)
		}
		if a := f.log(t); a.code != http.StatusOK {
			t.Errorf("with the plan of the update that ended: %d, want 200", a.code)
		}
		f.updateStarter = &pendingUpdate{}
		f.h = f.build(t)
		f.wantNone(t, "on the old server, before it closes for the next update")
	})

	t.Run("a result that cannot be read is not no log", func(t *testing.T) {
		t.Parallel()
		f := newLogFix(t)
		f.write(t, text)
		f.ended(t, selfupdatewire.OutcomeRolledBack)
		if err := os.WriteFile(f.folder.Path(selfupdatewire.ResultFile), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if a := f.log(t); a.code != http.StatusInternalServerError {
			t.Errorf("%d, want 500", a.code)
		}
	})

	t.Run("an instance admin's session and nobody else", func(t *testing.T) {
		t.Parallel()
		f := newLogFix(t)
		f.ended(t, selfupdatewire.OutcomeRolledBack)
		f.write(t, text)
		f.addEnvironmentRow(t, "env-a")
		for name, req := range map[string]authReq{
			"no session":           {},
			"a viewer":             {cookie: f.asRoleOn(t, "log-viewer", "env-a", "viewer").cookie},
			"an operator":          {cookie: f.asRoleOn(t, "log-operator", "env-a", "operator").cookie},
			"an environment admin": {cookie: f.asRoleOn(t, "log-envadmin", "env-a", "admin").cookie},
		} {
			req.method, req.path = http.MethodGet, logPath
			rec := f.call(t, req)
			want := http.StatusForbidden
			if req.cookie == "" {
				want = http.StatusUnauthorized
			}
			if rec.Code != want || strings.Contains(rec.Body.String(), "canary-52-log") {
				t.Errorf("%s: %d, want %d", name, rec.Code, want)
			}
		}
		for _, mode := range []string{"read", "write"} {
			_, secret := mintModeToken(t, f.authFixture, "admin", mode)
			rec := f.bearerDo(t, secret, http.MethodGet, logPath, "")
			if rec.Code != http.StatusForbidden || problemType(t, rec) != "token_not_permitted" || strings.Contains(rec.Body.String(), "canary-52-log") {
				t.Errorf("an admin's %s token: %d, want 403 token_not_permitted", mode, rec.Code)
			}
		}
	})

	t.Run("a server with nothing to read it from", func(t *testing.T) {
		t.Parallel()
		f := newLogFix(t)
		f.updateFiles = nil
		f.h = f.build(t)
		rec := f.call(t, authReq{method: http.MethodGet, path: logPath, cookie: f.cookie})
		if rec.Code != http.StatusConflict || problemType(t, rec) != "self_update_unavailable" {
			t.Errorf("%d, want 409 self_update_unavailable", rec.Code)
		}
	})
}

// numbered is n lines of width bytes each, the last one ending in "the end".
func numbered(n, width int) string {
	var b strings.Builder
	for i := range n {
		line := "line " + strings.Repeat("x", max(width-6, 0))
		if i == n-1 {
			line = "the end"
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// The answer is at most 200 lines and 64 KiB whatever is in the folder, and it is never another file's content.
func TestUpdateLogIsBounded(t *testing.T) {
	t.Parallel()
	const limit = 64 << 10

	f := newLogFix(t)
	f.ended(t, selfupdatewire.OutcomeRolledBack)
	for _, c := range []struct {
		name      string
		text      string
		lines     int
		truncated bool
	}{
		{"a few lines", numbered(3, 10), 3, false},
		{"one line fewer than the helper keeps", numbered(199, 10), 199, false},
		{"as many as the helper keeps, so there may have been more", numbered(200, 10), 200, true},
		{"more lines", numbered(1000, 10), 200, true},
		{"long lines", numbered(100, 2000), 0, true},
		{"as full as the helper fills it", numbered(60, 1000), 60, true},
		{"one line that is larger than the answer", strings.Repeat("y", 3*limit) + "\nthe end\n", 0, true},
		{"lines that grow when masked", strings.Repeat("password=abcd\n", 150) + strings.Repeat(strings.Repeat("token=abcd ", 100)+"\n", 49) + "the end\n", 0, true},
	} {
		f.write(t, c.text)
		a := f.log(t)
		lines := strings.Count(a.Text, "\n")
		if a.code != http.StatusOK || len(a.Text) > limit || lines > 200 || a.Truncated != c.truncated ||
			!strings.HasSuffix(a.Text, "the end\n") || (c.lines > 0 && lines != c.lines) {
			t.Errorf("%s: %d, %d bytes, %d lines, truncated %v; want at most %d bytes and truncated %v", c.name, a.code, len(a.Text), lines, a.Truncated, limit, c.truncated)
		}
	}

	f.write(t, strings.Repeat("z\n", 5<<20))
	f.wantNone(t, "a file of 10 MB")

	other := filepath.Join(t.TempDir(), "another")
	if err := os.WriteFile(other, []byte("canary-52-other-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, make := range map[string]func(string) error{
		"a link to another file": func(path string) error { return os.Symlink(other, path) },
		"a link to the result":   func(path string) error { return os.Symlink(selfupdatewire.ResultFile, path) },
		"a link to nothing":      func(path string) error { return os.Symlink(other+".gone", path) },
		"another name of a file": func(path string) error { return os.Link(other, path) },
		"a directory":            func(path string) error { return os.Mkdir(path, 0o700) },
		// A read that waited for a writer would hang here.
		"a pipe": func(path string) error { return syscall.Mkfifo(path, 0o600) },
	} {
		f.inPlace(t, make)
		rec := f.call(t, authReq{method: http.MethodGet, path: logPath, cookie: f.cookie})
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "canary-52-other-file") || strings.Contains(rec.Body.String(), "up-1") {
			t.Errorf("%s: %d, want 404 and nothing of another file", name, rec.Code)
		}
	}
}

// The helper masks the log when it saves it. The server masks it again on the way out, for a line that got in anyway.
func TestUpdateLogIsMaskedAgain(t *testing.T) {
	t.Parallel()
	f := newLogFix(t)
	f.ended(t, selfupdatewire.OutcomeRolledBack)
	secrets := map[string]string{
		"an API token":            "tpu_" + strings.Repeat("Ab3", 8),
		"a password pair":         "canarypass52pair",
		"a URL's password":        "canarypass52url",
		"an Authorization header": "canarybearer52header",
	}
	f.write(t, "start\n"+
		"key "+secrets["an API token"]+" used\n"+
		"DB_PASSWORD="+secrets["a password pair"]+"\n"+
		"dial postgres://app:"+secrets["a URL's password"]+"@db/x\n"+
		"Authorization: Bearer "+secrets["an Authorization header"]+"\n"+
		"\x1b[31mred\x1b[0m end\n")
	a := f.log(t)
	if a.code != http.StatusOK || strings.Count(a.Text, "<hidden>") != 4 || !strings.HasPrefix(a.Text, "start\n") || !strings.HasSuffix(a.Text, "red end\n") {
		t.Errorf("%d, %d values hidden, want 4 and the rest as it was", a.code, strings.Count(a.Text, "<hidden>"))
	}
	for what, secret := range secrets {
		if strings.Contains(a.Text, secret) {
			t.Errorf("%s is in the answer", what)
		}
	}
}

// last.hasLog says whether the log route has something to give.
func TestSelfUpdateLastHasLog(t *testing.T) {
	t.Parallel()
	f := newLogFix(t)
	hasLog := func() bool {
		t.Helper()
		rec := f.call(t, authReq{method: http.MethodGet, path: "/api/settings/self-update", cookie: f.cookie})
		var body struct {
			Last *struct {
				HasLog bool `json:"hasLog"`
			} `json:"last"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Last == nil {
			t.Fatalf("the state: %d %s", rec.Code, rec.Body)
		}
		return body.Last.HasLog
	}
	// Each time it is what the log route does.
	want := func(when string, there bool) {
		t.Helper()
		if got, a := hasLog(), f.log(t); got != there || (a.code == http.StatusOK) != there {
			t.Errorf("%s: hasLog %v and the log route %d, want %v", when, got, a.code, there)
		}
	}
	f.ended(t, selfupdatewire.OutcomeRolledBack)
	want("without a file", false)
	f.write(t, "a line\n")
	want("with a log", true)
	f.ended(t, selfupdatewire.OutcomeUpdated)
	want("after an update that worked", false)
	f.ended(t, selfupdatewire.OutcomeFailed)
	want("after a failure", true)
	f.write(t, strings.Repeat("z\n", 1<<20))
	want("with a file that is too large to be read", false)
	f.inPlace(t, func(path string) error { return os.Symlink(selfupdatewire.ResultFile, path) })
	want("with a link", false)
	f.write(t, "a line\n")
	if err := f.folder.WritePlan(selfupdatewire.Plan{UpdateID: "up-2"}); err != nil {
		t.Fatal(err)
	}
	want("while the next update runs", false)
}

// last is the state route's account of how the last update ended, as it is on the wire.
func (f *logFix) last(t *testing.T) map[string]any {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/settings/self-update", cookie: f.cookie})
	var body struct {
		Last map[string]any `json:"last"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Last == nil {
		t.Fatalf("the state: %d %s", rec.Code, rec.Body)
	}
	return body.Last
}

// What the state route tells of an update of a swarm service (Phase 53).
func TestLastOfAService(t *testing.T) {
	t.Parallel()
	const snapshot = "preupdate-v0.5.0-20270102T100000Z.db"
	for _, c := range []struct {
		name    string
		outcome selfupdatewire.Outcome
		change  func(*selfupdatewire.Result)
		service bool
		snap    string
		left    bool
	}{
		{"a result of Phase 52", selfupdatewire.OutcomeFailed, func(*selfupdatewire.Result) {}, false, "", false},
		{"a container", selfupdatewire.OutcomeRolledBack, func(r *selfupdatewire.Result) { r.DataRestored = true }, false, "", false},
		{
			"a service that was rolled back without its update settings", selfupdatewire.OutcomeRolledBack,
			func(r *selfupdatewire.Result) { r.Service, r.DataRestored, r.SettingsNotRestored = true, true, true }, true, "", true,
		},
		{
			"failed with the data not put back", selfupdatewire.OutcomeFailed,
			func(r *selfupdatewire.Result) { r.Service, r.Snapshot = true, snapshot }, true, snapshot, false,
		},
		{
			"a snapshot with a path", selfupdatewire.OutcomeFailed,
			func(r *selfupdatewire.Result) { r.Snapshot = "../../etc/" + snapshot }, false, snapshot, false,
		},
		{"a snapshot that is no name", selfupdatewire.OutcomeFailed, func(r *selfupdatewire.Result) { r.Snapshot = "a/.." }, false, "", false},
		{
			"failed with the data put back", selfupdatewire.OutcomeFailed,
			func(r *selfupdatewire.Result) { r.DataRestored, r.Snapshot = true, snapshot }, false, "", false,
		},
		{
			"failed with nothing changed", selfupdatewire.OutcomeFailed,
			func(r *selfupdatewire.Result) { r.NothingChanged, r.Snapshot = true, snapshot }, false, "", false,
		},
		{"rolled back", selfupdatewire.OutcomeRolledBack, func(r *selfupdatewire.Result) { r.Snapshot = snapshot }, false, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newLogFix(t)
			res := updateResult("up-1", c.outcome)
			c.change(&res)
			if err := f.folder.WriteResult(res); err != nil {
				t.Fatal(err)
			}
			last := f.last(t)
			want := map[string]any{"service": c.service, "snapshot": c.snap, "settingsNotRestored": c.left}
			for field, value := range want {
				if got, there := last[field]; !there || got != value {
					t.Errorf("%s = %v (there: %v), want %v", field, got, there, value)
				}
			}
		})
	}
}

// What swarm said of the task that failed comes with the log, to an instance admin alone (T-53-44).
func TestUpdateLogTaskError(t *testing.T) {
	t.Parallel()
	const said = "canary-53-task: starting container failed: password=canary-53-secret"
	ended := func(t *testing.T, f *logFix, o selfupdatewire.Outcome, taskError string) {
		t.Helper()
		res := updateResult("up-1", o)
		res.Service, res.TaskError = true, taskError
		if err := f.folder.WriteResult(res); err != nil {
			t.Fatal(err)
		}
	}
	read := func(t *testing.T, f *logFix) (int, string, string) {
		t.Helper()
		rec := f.call(t, authReq{method: http.MethodGet, path: logPath, cookie: f.cookie})
		var body struct {
			Text      string  `json:"text"`
			TaskError *string `json:"taskError"`
		}
		if rec.Code != http.StatusOK {
			return rec.Code, "", ""
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.TaskError == nil {
			t.Fatalf("the answer has no taskError: %v", err)
		}
		return rec.Code, body.Text, *body.TaskError
	}

	t.Run("beside a log and without one, masked again", func(t *testing.T) {
		t.Parallel()
		f := newLogFix(t)
		ended(t, f, selfupdatewire.OutcomeRolledBack, said)
		for _, log := range []string{"", "a line\n"} {
			if log != "" {
				f.write(t, log)
			}
			code, text, taskError := read(t, f)
			if code != http.StatusOK || text != log || !strings.HasPrefix(taskError, "canary-53-task") {
				t.Errorf("with the log %q: %d, text %q", log, code, text)
			}
			if strings.Contains(taskError, "canary-53-secret") || !strings.Contains(taskError, "<hidden>") {
				t.Errorf("with the log %q: the error is not masked", log)
			}
			if f.last(t)["hasLog"] != true {
				t.Errorf("with the log %q: hasLog is not true", log)
			}
		}
		var details string
		if err := f.st.Read.QueryRow(`SELECT group_concat(details) FROM audit_log WHERE action = 'logs.viewed'`).Scan(&details); err != nil {
			t.Fatal(err)
		}
		if len(f.audits(t, "logs.viewed")) != 2 || strings.Contains(details, "canary-53") {
			t.Errorf("the audit rows of two reads: %s", details)
		}
	})

	t.Run("at most 1 KiB", func(t *testing.T) {
		t.Parallel()
		f := newLogFix(t)
		for name, long := range map[string]string{
			"one line": "x" + strings.Repeat("é", 2000), "many lines": strings.Repeat("token=ab\n", 500),
		} {
			ended(t, f, selfupdatewire.OutcomeFailed, long)
			_, _, taskError := read(t, f)
			if len(taskError) > 1024 || len(taskError) < 1000 || !utf8.ValidString(taskError) || strings.Contains(taskError, "�") {
				t.Errorf("%s: %d bytes", name, len(taskError))
			}
		}
	})

	t.Run("none after an update that worked", func(t *testing.T) {
		t.Parallel()
		f := newLogFix(t)
		ended(t, f, selfupdatewire.OutcomeUpdated, said)
		if code, _, _ := read(t, f); code != http.StatusNotFound || f.last(t)["hasLog"] != false {
			t.Errorf("%d", code)
		}
	})

	t.Run("an instance admin and nobody else", func(t *testing.T) {
		t.Parallel()
		f := newLogFix(t)
		ended(t, f, selfupdatewire.OutcomeRolledBack, said)
		f.addEnvironmentRow(t, "env-a")
		cookie := f.asRoleOn(t, "task-envadmin", "env-a", "admin").cookie
		rec := f.call(t, authReq{method: http.MethodGet, path: logPath, cookie: cookie})
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "canary-53") {
			t.Errorf("an environment admin: %d", rec.Code)
		}
		// The state route, which more people can read, holds none of it.
		state := f.call(t, authReq{method: http.MethodGet, path: "/api/settings/self-update", cookie: f.cookie})
		if strings.Contains(state.Body.String(), "canary-53") {
			t.Error("the state holds what swarm said of the task")
		}
	})
}
