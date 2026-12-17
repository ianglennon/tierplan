// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// lockedBuffer is a log destination that the server's goroutines and the test share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestBearerSecretNeverLeaks: a token's secret leaves the server exactly once, in the response that
// created it. It is in no other response, no audit row and no log line, and the only column of
// api_tokens that holds anything derived from it is the hash (and the hint, which is a mask)
// (TOK-02, D-05, D-06, D-14, AM-03). The logger is a plain JSON handler with no redaction, so the
// test checks that the server never logs the value, not that a mask hides it.
func TestBearerSecretNeverLeaks(t *testing.T) {
	logs := &lockedBuffer{}
	s := newBearerServer(t, nil, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	admin := s.ids[servertest.ArchetypeInstanceAdmin]
	// The administrator's password is known, so the write create and rotation below can re-enter it.
	s.setPassword(servertest.ArchetypeInstanceAdmin, switchPassword)
	cookie, csrf := servertest.SessionFor(t, s.srv, admin)

	// every response but the create responses, as the wire carries them: status line, headers, body.
	var seen []string
	note := func(rec *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		var h strings.Builder
		for k, v := range rec.Header() {
			fmt.Fprintf(&h, "%s: %s\n", k, strings.Join(v, ", "))
		}
		seen = append(seen, fmt.Sprintf("%d\n%s\n%s", rec.Code, h.String(), rec.Body))
		return rec
	}

	// create makes a token through the route and returns its ID and its one appearance of the secret.
	create := func(name, expiresAt string) (id, secret string) {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q}`, name)
		if expiresAt != "" {
			body = fmt.Sprintf(`{"name":%q,"expiresAt":%q}`, name, expiresAt)
		}
		rec := s.call(bearerCall{Method: http.MethodPost, Path: "/api/me/tokens", Body: body, Cookie: cookie, CSRF: csrf})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %q = %d, want 201; body %s", name, rec.Code, rec.Body)
		}
		var out struct {
			Token struct {
				ID string `json:"id"`
			} `json:"token"`
			Secret string `json:"secret"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Secret == "" || out.Token.ID == "" {
			t.Fatalf("create %q: no secret in the response (err %v)", name, err)
		}
		if got := strings.Count(rec.Body.String(), out.Secret); got != 1 {
			t.Fatalf("the create response holds the secret %d times, want once", got)
		}
		return out.Token.ID, out.Secret
	}
	want := func(rec *httptest.ResponseRecorder, code int, what string) {
		t.Helper()
		if note(rec); rec.Code != code {
			t.Fatalf("%s = %d, want %d; body %s", what, rec.Code, code, rec.Body)
		}
	}
	const path = "/api/fleet/summary"

	// First token: used, used in the query string, revoked, then used again.
	id1, secret1 := create("leak-one", "")
	want(s.call(bearerCall{Path: path, Token: secret1}), http.StatusOK, "a valid token")
	want(s.call(bearerCall{Path: "/api/me", Token: secret1}), http.StatusOK, "a valid token on /api/me")
	want(s.call(bearerCall{Path: path + "?access_token=" + secret1}), http.StatusBadRequest, "a token in the query string")
	want(s.call(bearerCall{Path: path, Token: secret1, Cookie: cookie}), http.StatusOK, "a token with a cookie")

	// An exhausted address: ten failures use the budget, then even the real token is told to wait.
	const addr = "[2001:db8:99::1]:40000"
	for range 10 {
		other, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		want(s.call(bearerCall{Path: path, Token: other, Addr: addr}), http.StatusUnauthorized, "an unknown token")
	}
	want(s.call(bearerCall{Path: path, Token: secret1, Addr: addr}), http.StatusTooManyRequests, "a real token from an exhausted address")

	want(s.call(bearerCall{Method: http.MethodDelete, Path: "/api/me/tokens/" + id1, Cookie: cookie, CSRF: csrf}), http.StatusNoContent, "revoking the first token")
	want(s.call(bearerCall{Path: path, Token: secret1}), http.StatusUnauthorized, "a revoked token")

	// Second token: used, then expired.
	// The create route judges "in the future" by the real clock and the bearer by the injected one,
	// so the expiry is an hour from the real now and the injected clock then moves to an hour past it. The
	// injected clock starts on a fixed date, so a fixed step would stop reaching the expiry as the real
	// date moves on.
	expAt := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	exp := expAt.Format(time.RFC3339)
	id2, secret2 := create("leak-two", exp)
	want(s.call(bearerCall{Path: path, Token: secret2}), http.StatusOK, "the second token")
	s.clk.advance(expAt.Add(time.Hour).Sub(s.clk.now()))
	want(s.call(bearerCall{Path: path, Token: secret2}), http.StatusUnauthorized, "an expired token")

	// Third token: a read-write one, created with the owner's password after a wrong one, then rotated with
	// an overlap and listed (plan 41-17, D-12, Pitfall 13). The create and rotate responses carry their own
	// secret once; the passwords, right and wrong, are in no response, audit row or log line at all.
	const wrongPassword = "not the password of the administrator"
	passwords := []string{switchPassword, wrongPassword}
	var ownResponses []struct{ where, text, own string }
	own := func(where string, rec *httptest.ResponseRecorder, secret string) {
		var h strings.Builder
		for k, v := range rec.Header() {
			fmt.Fprintf(&h, "%s: %s\n", k, strings.Join(v, ", "))
		}
		ownResponses = append(ownResponses, struct{ where, text, own string }{where, fmt.Sprintf("%d\n%s\n%s", rec.Code, h.String(), rec.Body), secret})
	}
	want(s.call(bearerCall{Method: http.MethodPost, Path: "/api/me/tokens", Cookie: cookie, CSRF: csrf,
		Body: fmt.Sprintf(`{"name":"leak-three","mode":"write","currentPassword":%q}`, wrongPassword)}), http.StatusUnprocessableEntity, "a write create with a wrong password")
	rec3 := s.call(bearerCall{Method: http.MethodPost, Path: "/api/me/tokens", Cookie: cookie, CSRF: csrf,
		Body: fmt.Sprintf(`{"name":"leak-three","mode":"write","currentPassword":%q}`, switchPassword)})
	var created3 struct {
		Token struct {
			ID string `json:"id"`
		} `json:"token"`
		Secret string `json:"secret"`
	}
	if rec3.Code != http.StatusCreated || json.Unmarshal(rec3.Body.Bytes(), &created3) != nil || created3.Secret == "" {
		t.Fatalf("write create = %d, want 201 with a secret; body %s", rec3.Code, rec3.Body)
	}
	id3, secret3 := created3.Token.ID, created3.Secret
	if got := strings.Count(rec3.Body.String(), secret3); got != 1 {
		t.Fatalf("the write create response holds the secret %d times, want once", got)
	}
	own("the write create response", rec3, secret3)
	want(s.call(bearerCall{Path: path, Token: secret3}), http.StatusOK, "the write token")

	rec4 := s.call(bearerCall{Method: http.MethodPost, Path: "/api/me/tokens/" + id3 + "/rotate", Cookie: cookie, CSRF: csrf,
		Body: fmt.Sprintf(`{"expiresAt":null,"currentPassword":%q}`, switchPassword)})
	var rotated struct {
		Secret string `json:"secret"`
	}
	if rec4.Code != http.StatusOK || json.Unmarshal(rec4.Body.Bytes(), &rotated) != nil || rotated.Secret == "" {
		t.Fatalf("rotate = %d, want 200 with a secret; body %s", rec4.Code, rec4.Body)
	}
	secret4 := rotated.Secret
	if got := strings.Count(rec4.Body.String(), secret4); got != 1 || strings.Contains(rec4.Body.String(), secret3) {
		t.Fatalf("the rotate response holds the new secret %d times or the old one, want the new once and not the old; body %s", got, rec4.Body)
	}
	own("the rotate response", rec4, secret4)
	want(s.call(bearerCall{Path: path, Token: secret4}), http.StatusOK, "the rotated secret")
	want(s.call(bearerCall{Path: path, Token: secret3}), http.StatusOK, "the previous secret during its overlap")

	// The owner's list, after the rotation, then everything pending is written.
	want(s.call(bearerCall{Path: "/api/me/tokens", Cookie: cookie}), http.StatusOK, "the owner's token list")
	s.flushUsage()
	if err := s.srv.Refusals().Flush(t.Context()); err != nil {
		t.Fatal(err)
	}

	// The rows the paths above had to write exist, so the scan below reads them.
	for _, action := range []string{"token.created", "token.used", "token.revoked", "token.expired", "token.rotated"} {
		if len(s.auditRows(action)) == 0 {
			t.Fatalf("no %s audit row was written, so the scan would prove nothing about it", action)
		}
	}

	type secretForm struct{ name, value string }
	var forms []secretForm
	for _, sec := range []string{secret1, secret2, secret3, secret4} {
		hash := auth.HashToken(sec)
		forms = append(forms,
			secretForm{"the secret", sec},
			secretForm{"the hash in hex", hex.EncodeToString(hash)},
			secretForm{"the hash in base64", base64.StdEncoding.EncodeToString(hash)},
			secretForm{"the hash in base64url", base64.RawURLEncoding.EncodeToString(hash)},
		)
	}
	for _, pw := range passwords {
		forms = append(forms, secretForm{"a submitted password", pw})
	}
	// assertAbsentExcept is assertAbsent for a text that may hold one secret, the one it was answered with.
	assertAbsentExcept := func(where, text, allowed string) {
		t.Helper()
		lower := strings.ToLower(text)
		for _, f := range forms {
			if f.value == allowed {
				continue
			}
			if strings.Contains(text, f.value) || strings.Contains(lower, strings.ToLower(f.value)) {
				t.Errorf("%s holds %s", where, f.name)
			}
		}
	}
	assertAbsent := func(where, text string) {
		t.Helper()
		assertAbsentExcept(where, text, "")
	}

	// 1. no response but the create responses, and those hold only their own secret.
	for i, r := range seen {
		assertAbsent(fmt.Sprintf("response %d", i), r)
	}
	for _, r := range ownResponses {
		assertAbsentExcept(r.where, r.text, r.own)
	}

	// 2. the audit table, every column of every row.
	assertAbsent("the audit log", s.dumpTable("audit_log"))

	// 3. the server's log.
	assertAbsent("the server's log", logs.String())

	// 4. api_tokens: only the hash (and, after a rotation, the previous hash) is derived from the secret,
	// and each is the hash.
	assertAbsent("api_tokens outside its hash columns", s.dumpTableExcept("api_tokens", "hash", "prev_hash"))
	var prevHash []byte
	if err := s.srv.Store().Read.QueryRow(`SELECT prev_hash FROM api_tokens WHERE id = ?`, id3).Scan(&prevHash); err != nil || !bytes.Equal(prevHash, auth.HashToken(secret3)) {
		t.Errorf("token %s: prev_hash is not the hash of the secret it replaced (err %v)", id3, err)
	}
	for _, c := range []struct{ id, secret string }{{id1, secret1}, {id2, secret2}, {id3, secret4}} {
		var hash []byte
		var hint string
		if err := s.srv.Store().Read.QueryRow(`SELECT hash, hint FROM api_tokens WHERE id = ?`, c.id).Scan(&hash, &hint); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(hash, auth.HashToken(c.secret)) {
			t.Errorf("token %s: the hash column is not the hash of its secret", c.id)
		}
		if hint == c.secret || len(hint) >= len(c.secret) || !strings.HasSuffix(c.secret, hint[len(hint)-4:]) {
			t.Errorf("token %s: the hint %q is not a short mask of its secret", c.id, hint)
		}
	}
}

// dumpTable returns every column of every row of a table as one text: each value as text and, for
// a value that may be bytes, in hex too.
func (s *bearerServer) dumpTable(table string) string {
	s.t.Helper()
	return s.dumpTableExcept(table)
}

// dumpTableExcept is dumpTable without the named columns.
func (s *bearerServer) dumpTableExcept(table string, skip ...string) string {
	s.t.Helper()
	cols, err := s.srv.Store().Read.Query(fmt.Sprintf(`SELECT name FROM pragma_table_info(%q)`, table))
	if err != nil {
		s.t.Fatal(err)
	}
	var parts []string
next:
	for cols.Next() {
		var name string
		if err := cols.Scan(&name); err != nil {
			s.t.Fatal(err)
		}
		for _, k := range skip {
			if k == name {
				continue next
			}
		}
		parts = append(parts, fmt.Sprintf(`COALESCE(CAST(%[1]q AS TEXT), '') || '|' || COALESCE(hex(%[1]q), '')`, name))
	}
	if err := cols.Close(); err != nil {
		s.t.Fatal(err)
	}
	if len(parts) == 0 {
		s.t.Fatalf("table %s has no columns to scan", table)
	}
	rows, err := s.srv.Store().Read.Query(fmt.Sprintf(`SELECT %s FROM %q`, strings.Join(parts, " || '|' || "), table))
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out strings.Builder
	var n int
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			s.t.Fatal(err)
		}
		out.WriteString(line)
		out.WriteByte('\n')
		n++
	}
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	if n == 0 {
		s.t.Fatalf("table %s is empty, so a scan of it proves nothing", table)
	}
	return out.String()
}
