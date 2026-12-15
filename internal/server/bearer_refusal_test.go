// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// refusalRow is the newest permission.denied row after the refusal coalescer was
// flushed.
type refusalRow struct {
	count     int
	reason    string
	actorType string
	details   string
	target    string
}

func (s *bearerServer) refusalRow() refusalRow {
	s.t.Helper()
	if err := s.srv.Refusals().Flush(s.t.Context()); err != nil {
		s.t.Fatal(err)
	}
	var r refusalRow
	rd := s.srv.Store().Read
	if err := rd.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'permission.denied'`).Scan(&r.count); err != nil {
		s.t.Fatal(err)
	}
	if r.count == 0 {
		return r
	}
	if err := rd.QueryRow(`SELECT reason, actor_type, details, target_id FROM audit_log
WHERE action = 'permission.denied' ORDER BY seq DESC LIMIT 1`).Scan(&r.reason, &r.actorType, &r.details, &r.target); err != nil {
		s.t.Fatal(err)
	}
	return r
}

// allAuditText is every column of every audit row as one string, for scans that
// must find no token.
func (s *bearerServer) allAuditText() string {
	s.t.Helper()
	rows, err := s.srv.Store().Read.Query(`SELECT actor_id || actor_name || action || target_id || reason || ip || user_agent || details FROM audit_log`)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var b strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			s.t.Fatal(err)
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	return b.String()
}

// wire is what a client can see of a response.
func wire(rec *httptest.ResponseRecorder) (status int, challenge string, body []byte) {
	return rec.Code, rec.Header().Get("WWW-Authenticate"), rec.Body.Bytes()
}

const wantChallenge = `Bearer error="invalid_token"`

// TestBearerRefusalsAreIdentical: every refused TierPlan bearer is the same 401 on
// the wire and carries its real cause only in the audit log (D-06).
func TestBearerRefusalsAreIdentical(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	const path = "/api/fleet/summary"

	t.Run("unknown token with a cookie", func(t *testing.T) {
		unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		before := s.refusalRow()
		rec := s.call(bearerCall{Path: path, Token: unknown, Cookie: s.cookieFor(servertest.ArchetypeInstanceAdmin)})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != "invalid_token" {
			t.Fatalf("problem type = %q, want invalid_token", got)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != wantChallenge {
			t.Fatalf("WWW-Authenticate = %q, want %q", got, wantChallenge)
		}
		after := s.refusalRow()
		if after.count != before.count+1 {
			t.Fatalf("permission.denied rows went from %d to %d, want one more", before.count, after.count)
		}
		if after.reason != auth.ReasonUnknownToken || after.actorType != "anonymous" {
			t.Fatalf("audit row reason %q actor %q, want %q anonymous", after.reason, after.actorType, auth.ReasonUnknownToken)
		}
		if strings.Contains(s.allAuditText(), unknown) || strings.Contains(rec.Body.String(), unknown) || strings.Contains(rec.Header().Get("WWW-Authenticate"), unknown) {
			t.Fatal("the presented token appears in an audit row or the response")
		}
	})

	// refusedAs sends one request and checks the wire is the common 401, then
	// returns the response and the new audit row. secrets are values that must
	// appear in no row and no response.
	var golden []byte
	refusedAs := func(t *testing.T, c bearerCall, wantReason string, secrets ...string) (*httptest.ResponseRecorder, refusalRow) {
		t.Helper()
		before := s.refusalRow()
		rec := s.call(c)
		status, challenge, body := wire(rec)
		if status != http.StatusUnauthorized || challenge != wantChallenge {
			t.Fatalf("status %d, WWW-Authenticate %q, want 401 and %q; body %s", status, challenge, wantChallenge, body)
		}
		if got := problemTypeOf(body); got != "invalid_token" {
			t.Fatalf("problem type = %q, want invalid_token", got)
		}
		if golden == nil {
			golden = append([]byte(nil), body...)
		} else if !bytes.Equal(golden, body) {
			t.Fatalf("body differs from the other refusals:\n got %s\nwant %s", body, golden)
		}
		after := s.refusalRow()
		if after.count != before.count+1 {
			t.Fatalf("permission.denied rows went from %d to %d, want one more", before.count, after.count)
		}
		if after.reason != wantReason || after.actorType != "anonymous" {
			t.Fatalf("audit row reason %q actor %q, want %q anonymous", after.reason, after.actorType, wantReason)
		}
		var details map[string]string
		if err := json.Unmarshal([]byte(after.details), &details); err != nil {
			t.Fatalf("details %q: %v", after.details, err)
		}
		if details["via"] != "bearer" {
			t.Fatalf("details = %v, want via=bearer", details)
		}
		text := s.allAuditText() + rec.Body.String() + rec.Header().Get("WWW-Authenticate")
		for _, secret := range secrets {
			if secret != "" && strings.Contains(text, secret) {
				t.Fatal("a presented token appears in an audit row or the response")
			}
		}
		return rec, after
	}
	// withID asserts the row carries the credential_id of the found token.
	withID := func(t *testing.T, row refusalRow, id string) {
		t.Helper()
		var details map[string]string
		if err := json.Unmarshal([]byte(row.details), &details); err != nil {
			t.Fatal(err)
		}
		if details["credential_id"] != id {
			t.Fatalf("credential_id = %q, want %q", details["credential_id"], id)
		}
	}
	// The reference body every later refusal must match byte for byte.
	{
		unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		rec := s.call(bearerCall{Path: path, Token: unknown})
		golden = append([]byte(nil), rec.Body.Bytes()...)
	}

	t.Run("invalid format, a flipped checksum", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "flip", nil)
		last := raw[len(raw)-1]
		flip := byte('0')
		if last == '0' {
			flip = '1'
		}
		bad := raw[:len(raw)-1] + string(flip)
		refusedAs(t, bearerCall{Path: path, Token: bad}, auth.ReasonInvalidFormat, bad, raw)
	})
	t.Run("a bare marker", func(t *testing.T) {
		refusedAs(t, bearerCall{Path: path, Token: "tpu_"}, auth.ReasonInvalidFormat)
	})
	t.Run("a marker with the wrong length", func(t *testing.T) {
		wrong := "tpu_" + strings.Repeat("a", 48) // 52 characters
		if len(wrong) != 52 {
			t.Fatalf("test value is %d characters", len(wrong))
		}
		refusedAs(t, bearerCall{Path: path, Token: wrong}, auth.ReasonInvalidFormat, wrong)
	})
	t.Run("unknown", func(t *testing.T) {
		unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		refusedAs(t, bearerCall{Path: path, Token: unknown}, auth.ReasonUnknownToken, unknown)
	})
	t.Run("revoked", func(t *testing.T) {
		raw, id := s.mint(servertest.ArchetypeViewerAll, "revoked", nil)
		if rec := s.call(bearerCall{Path: path, Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("a live token answered %d, want 200", rec.Code)
		}
		if _, err := s.srv.Store().Write.Exec(`UPDATE api_tokens SET revoked_at = ?, revoked_by = ? WHERE id = ?`,
			s.clk.now().UnixNano(), s.ids[servertest.ArchetypeInstanceAdmin], id); err != nil {
			t.Fatal(err)
		}
		_, row := refusedAs(t, bearerCall{Path: path, Token: raw}, auth.ReasonTokenRevoked, raw)
		withID(t, row, id)
	})
	t.Run("expired at the boundary and after it", func(t *testing.T) {
		at := s.clk.now()
		raw, id := s.mint(servertest.ArchetypeViewerAll, "edge", &at)
		_, row := refusedAs(t, bearerCall{Path: path, Token: raw}, auth.ReasonTokenExpired, raw)
		withID(t, row, id)

		later := s.clk.now().Add(time.Hour)
		raw2, id2 := s.mint(servertest.ArchetypeViewerAll, "later", &later)
		if rec := s.call(bearerCall{Path: path, Token: raw2}); rec.Code != http.StatusOK {
			t.Fatalf("a token before its expiry answered %d, want 200", rec.Code)
		}
		s.clk.advance(2 * time.Hour)
		_, row = refusedAs(t, bearerCall{Path: path, Token: raw2}, auth.ReasonTokenExpired, raw2)
		withID(t, row, id2)
	})
	t.Run("owner disabled", func(t *testing.T) {
		raw, id := s.mint(servertest.ArchetypeDisabled, "disabled-owner", nil)
		_, row := refusedAs(t, bearerCall{Path: path, Token: raw}, auth.ReasonOwnerDisabled, raw)
		withID(t, row, id)
	})
	t.Run("owner disabled changes no row", func(t *testing.T) {
		raw, id := s.mint(servertest.ArchetypeDisabled, "disabled-untouched", nil)
		owner := s.ids[servertest.ArchetypeDisabled]
		snapshot := func() string {
			var tok, usr string
			if err := s.srv.Store().Read.QueryRow(`SELECT coalesce(revoked_at, 'null') || '|' || coalesce(last_used_at, 'null') || '|' || last_used_ip FROM api_tokens WHERE id = ?`, id).Scan(&tok); err != nil {
				t.Fatal(err)
			}
			if err := s.srv.Store().Read.QueryRow(`SELECT disabled || '|' || updated_at FROM users WHERE id = ?`, owner).Scan(&usr); err != nil {
				t.Fatal(err)
			}
			return tok + "#" + usr
		}
		before := snapshot()
		refusedAs(t, bearerCall{Path: path, Token: raw}, auth.ReasonOwnerDisabled, raw)
		if after := snapshot(); after != before {
			t.Fatalf("rows changed by a refusal: %q -> %q", before, after)
		}
		if !strings.HasPrefix(before, "null|") {
			t.Fatalf("token revoked_at = %q before the refusal, want null", before)
		}
	})
	t.Run("two TierPlan bearers", func(t *testing.T) {
		a, _ := s.mint(servertest.ArchetypeViewerAll, "one", nil)
		b, _ := s.mint(servertest.ArchetypeViewerAll, "two", nil)
		refusedAs(t, bearerCall{Path: path, Auth: []string{"Bearer " + a, "Bearer " + b}, Cookie: s.cookieFor(servertest.ArchetypeInstanceAdmin)},
			auth.ReasonAmbiguousCredential, a, b)
	})
	t.Run("a Public route and a foreign Origin are answered first", func(t *testing.T) {
		unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		_, row := refusedAs(t, bearerCall{
			Method: http.MethodPost, Path: "/api/auth/login", Token: unknown, Origin: "https://evil.example",
			Body: `{"username":"x","password":"y"}`,
		}, auth.ReasonUnknownToken, unknown)
		if row.target != "POST /api/auth/login" {
			t.Fatalf("target = %q", row.target)
		}
	})
	t.Run("an empty bearer falls through to the session", func(t *testing.T) {
		rec := s.call(bearerCall{Path: "/api/me", Auth: []string{"Bearer "}, Cookie: s.cookieFor(servertest.ArchetypeInstanceAdmin)})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		if got, want := meUserID(t, rec), s.ids[servertest.ArchetypeInstanceAdmin]; got != want {
			t.Fatalf("answered as %q, want the admin %q", got, want)
		}
	})
}
