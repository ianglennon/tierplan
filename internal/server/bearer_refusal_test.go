// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
}
