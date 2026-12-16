// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"database/sql"
	"net/http"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// usageRow is a token's last use as the table holds it.
type usageRow struct {
	at sql.NullInt64
	ip string
}

func (s *bearerServer) usageRow(id string) usageRow {
	s.t.Helper()
	var r usageRow
	if err := s.srv.Store().Read.QueryRow(`SELECT last_used_at, last_used_ip FROM api_tokens WHERE id = ?`, id).Scan(&r.at, &r.ip); err != nil {
		s.t.Fatal(err)
	}
	return r
}

// flushUsage writes the pending uses, as the minute flusher would.
func (s *bearerServer) flushUsage() {
	s.t.Helper()
	if err := s.srv.TokenUsage().Flush(s.t.Context()); err != nil {
		s.t.Fatal(err)
	}
}

// TestBearerUsage: a token's last use is kept in memory and written by a flush, never
// on the request path, with the canonical address of the client (D-13, TOK-03).
func TestBearerUsage(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	const path = "/api/fleet/summary"

	t.Run("use then flush", func(t *testing.T) {
		raw, id := s.mint(servertest.ArchetypeViewerAll, "usage-flush", nil)
		if rec := s.call(bearerCall{Path: path, Token: raw, Addr: "[2001:DB8:0:0::1]:40000"}); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		s.flushUsage()
		r := s.usageRow(id)
		if want := s.clk.now().UnixNano(); !r.at.Valid || r.at.Int64 != want {
			t.Errorf("last_used_at = %v, want %d", r.at, want)
		}
		if r.ip != "2001:db8::1" {
			t.Errorf("last_used_ip = %q, want 2001:db8::1", r.ip)
		}
	})

	t.Run("no write before flush", func(t *testing.T) {
		raw, id := s.mint(servertest.ArchetypeViewerAll, "usage-nowrite", nil)
		if rec := s.call(bearerCall{Path: path, Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		if r := s.usageRow(id); r.at.Valid || r.ip != "" {
			t.Fatalf("row written on the request path: %+v", r)
		}
		s.flushUsage()
		if r := s.usageRow(id); !r.at.Valid {
			t.Fatal("the flush did not write the use")
		}
	})

	t.Run("refusals do not touch", func(t *testing.T) {
		exp := s.clk.now().Add(time.Minute)
		raw, id := s.mint(servertest.ArchetypeViewerAll, "usage-expired", &exp)
		s.clk.advance(2 * time.Minute)
		if rec := s.call(bearerCall{Path: path, Token: raw}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body)
		}
		s.flushUsage()
		if r := s.usageRow(id); r.at.Valid || r.ip != "" {
			t.Fatalf("a refused request touched the row: %+v", r)
		}
	})

	t.Run("forwarded header from an untrusted peer is ignored", func(t *testing.T) {
		raw, id := s.mint(servertest.ArchetypeViewerAll, "usage-forwarded", nil)
		rec := s.call(bearerCall{Path: path, Token: raw, Addr: "198.51.100.7:40000", Forwarded: "203.0.113.9"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		s.flushUsage()
		if r := s.usageRow(id); r.ip != "198.51.100.7" {
			t.Fatalf("last_used_ip = %q, want 198.51.100.7", r.ip)
		}
	})

	t.Run("ipv4 stays dotted", func(t *testing.T) {
		raw, id := s.mint(servertest.ArchetypeViewerAll, "usage-v4", nil)
		if rec := s.call(bearerCall{Path: path, Token: raw, Addr: "192.0.2.44:40000"}); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		s.flushUsage()
		if r := s.usageRow(id); r.ip != "192.0.2.44" {
			t.Fatalf("last_used_ip = %q, want 192.0.2.44", r.ip)
		}
	})
}
