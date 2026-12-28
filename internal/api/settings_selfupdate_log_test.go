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
