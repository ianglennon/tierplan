// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const purgeDay = 24 * time.Hour

// off is a point in time as an offset from the purge's now; nil in a case means the column is NULL.
func off(d time.Duration) *time.Duration { return &d }

func nullAt(now time.Time, d *time.Duration) sql.NullInt64 {
	if d == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: now.Add(*d).UnixNano(), Valid: true}
}

// purgeCase is one token row: when it was revoked and when it expires, relative to now.
type purgeCase struct {
	name    string
	revoked *time.Duration
	expires *time.Duration
	// prevUntil, when set, makes it a rotated token whose previous secret works until then.
	prevUntil *time.Duration
	removed   bool
}

// seedPurgeCase inserts the case's row with exactly the columns it needs.
func (f *loginFixture) seedPurgeCase(t *testing.T, c purgeCase, now time.Time) {
	t.Helper()
	p := sqlc.InsertAPITokenParams{
		ID: c.name, OwnerID: "id-admin", Name: c.name, Hash: []byte("hash-" + c.name), Hint: "hint",
		Mode: "read", EnvScope: "all", CreatedAt: now.Add(-400 * purgeDay).UnixNano(), CreatedBy: "id-admin",
		ExpiresAt: nullAt(now, c.expires),
	}
	if err := f.st.Q.InsertAPIToken(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if r := nullAt(now, c.revoked); r.Valid {
		if _, err := f.st.Write.Exec(`UPDATE api_tokens SET revoked_at = ?, revoked_by = 'id-admin' WHERE id = ?`, r.Int64, c.name); err != nil {
			t.Fatal(err)
		}
	}
	if u := nullAt(now, c.prevUntil); u.Valid {
		if _, err := f.st.Write.Exec(`UPDATE api_tokens SET prev_hash = ?, prev_hint = 'old', prev_expires_at = ? WHERE id = ?`,
			[]byte("prev-"+c.name), u.Int64, c.name); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *loginFixture) tokenIDs(t *testing.T) []string {
	t.Helper()
	rows, err := f.st.Read.Query(`SELECT id FROM api_tokens ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func (f *loginFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestPurgeAPITokens: exactly the rows that have been dead for 90 days go, and nothing that could still be used
// (D-11, AM-07, T-44-21).
func TestPurgeAPITokens(t *testing.T) {
	f := newLoginFixture(t)
	f.addUser(t, "admin")
	now := f.clk.now()
	const ninety = 90 * purgeDay

	cases := []purgeCase{
		// "90 days after" includes the instant itself: exactly 90 days is removed, one nanosecond younger is kept.
		{name: "revoked-exactly-90d", revoked: off(-ninety), removed: true},
		{name: "revoked-90d-minus-1ns", revoked: off(-ninety + 1), removed: false},
		// AM-07: nobody revoked it, so it could be rotated back to life while its row exists; it goes at 90 days.
		{name: "expired-exactly-90d", expires: off(-ninety), removed: true},
		{name: "expired-90d-minus-1ns", expires: off(-ninety + 1), removed: false},
		// Whichever came first decides: the expiry 100 days ago, a revoke only yesterday.
		{name: "expired-100d-revoked-yesterday", expires: off(-100 * purgeDay), revoked: off(-purgeDay), removed: true},
		{name: "revoked-100d-expiry-in-future", revoked: off(-100 * purgeDay), expires: off(purgeDay), removed: true},
		{name: "revoked-91d", revoked: off(-91 * purgeDay), removed: true},
		// Every live shape stays.
		{name: "no-expiry-400d-old-never-used"},
		{name: "expires-tomorrow", expires: off(purgeDay)},
		{name: "rotated-previous-still-valid", prevUntil: off(time.Hour)},
		{name: "expired-yesterday", expires: off(-purgeDay)},
		{name: "revoked-yesterday", revoked: off(-purgeDay)},
	}
	var wantKept []string
	wantRemoved := int64(0)
	for _, c := range cases {
		f.seedPurgeCase(t, c, now)
		if c.removed {
			wantRemoved++
		} else {
			wantKept = append(wantKept, c.name)
		}
	}
	sort.Strings(wantKept)

	// Two environments on a removed token and on a kept one.
	for _, id := range []string{"env-1", "env-2"} {
		if _, err := f.st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES (?, 'agent', ?, '', 1, 1, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
		for _, tok := range []string{"revoked-91d", "no-expiry-400d-old-never-used"} {
			if err := f.st.Q.InsertAPITokenEnv(context.Background(), sqlc.InsertAPITokenEnvParams{TokenID: tok, EnvID: id}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Some history in the audit log, as a refused use of an expired token leaves (token.expired).
	if _, err := f.bearer().Authenticate(request(false, "Bearer tpu_unknown"), "tpu_unknown"); err == nil {
		t.Fatal("an unknown token was accepted")
	}
	if err := f.aud.Record(context.Background(), audit.Entry{
		Actor: audit.SystemAPITokens, Action: audit.ActionTokenExpired, TargetType: audit.TargetTypeAPIToken,
		TargetID: "expired-exactly-90d", Result: audit.ResultDenied,
	}); err != nil {
		t.Fatal(err)
	}
	auditBefore := f.count(t, `SELECT count(*) FROM audit_log`)
	if auditBefore == 0 {
		t.Fatal("the fixture left no audit rows to compare")
	}

	n, err := auth.PurgeAPITokens(context.Background(), f.st, now)
	if err != nil {
		t.Fatal(err)
	}
	if n != wantRemoved {
		t.Fatalf("removed %d token rows, want %d (environment rows are not counted)", n, wantRemoved)
	}
	if got := f.tokenIDs(t); !reflect.DeepEqual(got, wantKept) {
		t.Fatalf("kept tokens\n got %v\nwant %v", got, wantKept)
	}
	if orphans := f.count(t, `SELECT count(*) FROM api_token_envs WHERE token_id NOT IN (SELECT id FROM api_tokens)`); orphans != 0 {
		t.Fatalf("%d environment rows left without their token", orphans)
	}
	if kept := f.count(t, `SELECT count(*) FROM api_token_envs WHERE token_id = 'no-expiry-400d-old-never-used'`); kept != 2 {
		t.Fatalf("the live token kept %d environment rows, want 2", kept)
	}
	if after := f.count(t, `SELECT count(*) FROM audit_log`); after != auditBefore {
		t.Fatalf("audit_log held %d rows before the purge and %d after (T-44-22)", auditBefore, after)
	}

	again, err := auth.PurgeAPITokens(context.Background(), f.st, now)
	if err != nil || again != 0 {
		t.Fatalf("a second purge = %d, %v; want 0, nil", again, err)
	}
}

// TestPurgeAPITokensRefusesAPurgedSecretAsUnknown: AM-07, a token that expired more than 90 days ago and was removed
// is refused like one that never existed, so it cannot be rotated back to life.
func TestPurgeAPITokensRefusesAPurgedSecretAsUnknown(t *testing.T) {
	f := newLoginFixture(t)
	id := f.addUser(t, "admin")
	now := f.clk.now()
	raw := f.addToken(t, "tok-old", id, auth.PrefixPersonal, now.Add(-91*purgeDay))
	live := f.addToken(t, "tok-live", id, auth.PrefixPersonal, time.Time{})

	var ref *httpx.AuthRefusal
	if _, err := f.bearer().Authenticate(request(false, "Bearer "+raw), raw); !errors.As(err, &ref) || ref.Reason != auth.ReasonTokenExpired {
		t.Fatalf("before the purge: err = %v, want the expired refusal", err)
	}
	if n, err := auth.PurgeAPITokens(context.Background(), f.st, now); err != nil || n != 1 {
		t.Fatalf("PurgeAPITokens = %d, %v; want 1, nil", n, err)
	}
	if _, err := f.bearer().Authenticate(request(false, "Bearer "+raw), raw); !errors.As(err, &ref) || ref.Reason != auth.ReasonUnknownToken {
		t.Fatalf("after the purge: err = %v, want the unknown-token refusal", err)
	}
	if p, err := f.bearer().Authenticate(request(false, "Bearer "+live), live); err != nil || p == nil {
		t.Fatalf("the live token after the purge = %+v, %v", p, err)
	}
}

// lockedBuffer is a log sink the cleanup goroutine writes and the test reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// captureLog routes the default logger to a buffer for the test.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// runOneSweep runs the cleanup loop for its first sweep inside the bubble and stops it.
func runOneSweep(t *testing.T, f *loginFixture) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		auth.RunSessionCleanup(ctx, f.st, testIdle, f.clk.now)
		close(done)
	}()
	synctest.Wait()
	cancel()
	testsupport.Await(t, "RunSessionCleanup to return after its context was cancelled", done)
}

// TestRunSessionCleanupLogsThePurgeWithoutNamingAToken: the count is logged when above zero, and the line holds no
// token name, owner or ID (T-44-21, the log rules).
func TestRunSessionCleanupLogsThePurgeWithoutNamingAToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLog(t)
		f := newLoginFixture(t)
		f.addUser(t, "secretowner")
		f.addToken(t, "tokid-9f3a", "id-secretowner", auth.PrefixPersonal, time.Time{})
		if _, err := f.st.Write.Exec(`UPDATE api_tokens SET name = 'my-secret-label', revoked_at = ? WHERE id = 'tokid-9f3a'`,
			f.clk.now().Add(-91*purgeDay).UnixNano()); err != nil {
			t.Fatal(err)
		}
		runOneSweep(t, f)

		out := logs.String()
		if !strings.Contains(out, `"msg":"expired API tokens removed"`) || !strings.Contains(out, `"count":1`) {
			t.Fatalf("no purge count in the log:\n%s", out)
		}
		for _, secret := range []string{"tokid-9f3a", "my-secret-label", "secretowner", "id-secretowner"} {
			if strings.Contains(out, secret) {
				t.Fatalf("the log names %q:\n%s", secret, out)
			}
		}
	})

	t.Run("nothing to remove logs nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := captureLog(t)
			f := newLoginFixture(t)
			f.addUser(t, "admin")
			runOneSweep(t, f)
			if out := logs.String(); strings.Contains(out, "API tokens removed") {
				t.Fatalf("a purge of zero was logged:\n%s", out)
			}
		})
	})
}

// TestRunSessionCleanupStepsAreIndependent: a failing purge does not stop the session sweep, and a failing session
// sweep does not stop the purge.
func TestRunSessionCleanupStepsAreIndependent(t *testing.T) {
	t.Run("a failing purge leaves the session sweep", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := captureLog(t)
			f := newLoginFixture(t)
			f.addUser(t, "admin")
			stale := f.mustLogin(t, "admin", false)
			f.clk.advance(testIdle + time.Minute)
			if _, err := f.st.Write.Exec(`ALTER TABLE api_tokens RENAME TO api_tokens_gone`); err != nil {
				t.Fatal(err)
			}
			runOneSweep(t, f)
			if _, ok := f.sessionRow(t, stale.IDHash); ok {
				t.Fatal("the idle session survived a failing purge")
			}
			if out := logs.String(); !strings.Contains(out, `"msg":"API token cleanup failed"`) {
				t.Fatalf("the failed purge was not logged:\n%s", out)
			}
		})
	})
	t.Run("a failing session sweep leaves the purge", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := captureLog(t)
			f := newLoginFixture(t)
			f.addUser(t, "admin")
			f.addToken(t, "tok-dead", "id-admin", auth.PrefixPersonal, time.Time{})
			if _, err := f.st.Write.Exec(`UPDATE api_tokens SET revoked_at = ? WHERE id = 'tok-dead'`,
				f.clk.now().Add(-91*purgeDay).UnixNano()); err != nil {
				t.Fatal(err)
			}
			if _, err := f.st.Write.Exec(`ALTER TABLE sessions RENAME TO sessions_gone`); err != nil {
				t.Fatal(err)
			}
			runOneSweep(t, f)
			if ids := f.tokenIDs(t); len(ids) != 0 {
				t.Fatalf("the dead token survived a failing session sweep: %v", ids)
			}
			if out := logs.String(); !strings.Contains(out, `"msg":"session cleanup failed"`) {
				t.Fatalf("the failed sweep was not logged:\n%s", out)
			}
		})
	})
}
