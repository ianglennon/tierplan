// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

var ignoreT0 = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

// newIgnoreStore is an IgnoreStore over a migrated database with the named environments present.
func newIgnoreStore(t testing.TB, envs ...string) (IgnoreStore, *testClock) {
	t.Helper()
	st := storetest.New(t)
	for _, id := range envs {
		if _, err := st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at)
			VALUES (?, 'agent', ?, '', 1, 1, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	return IgnoreStore{Q: st.Q, W: st.Write}, newTestClock(ignoreT0)
}

// inTx runs fn on one write transaction and commits it.
func (s IgnoreStore) inTx(t testing.TB, fn func(q *sqlc.Queries) error) error {
	t.Helper()
	tx, err := s.W.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := fn(s.Q.WithTx(tx)); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return nil
}

func (s IgnoreStore) mustCreate(t testing.TB, in IgnoreInput, now time.Time) IgnoreRecord {
	t.Helper()
	var rec IgnoreRecord
	err := s.inTx(t, func(q *sqlc.Queries) (err error) {
		rec, err = s.Create(context.Background(), q, in, "alice", now)
		return err
	})
	if err != nil {
		t.Fatalf("Create(%+v) = %v", in, err)
	}
	return rec
}

func TestIgnoreStoreCreateAndActive(t *testing.T) {
	t.Parallel()
	s, clk := newIgnoreStore(t, "e1", "e2")
	ctx := testsupport.Context(t)
	rec := s.mustCreate(t, IgnoreInput{
		VulnID: "CVE-2026-0001", EnvID: "e1", Category: "not_affected", Reason: "not reachable",
	}, clk.Now())

	got, err := s.ActiveForEnv(ctx, "e1", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("ActiveForEnv(e1) = %d ignores, want 1", len(got))
	}
	if g := got[0]; g.ID != rec.ID || g.VulnID != "CVE-2026-0001" || g.EnvID != "e1" || g.Repository != "" || g.Pkg != "" {
		t.Fatalf("ActiveForEnv(e1)[0] = %+v, want the created ignore with an empty package and repository", g)
	}
	other, err := s.ActiveForEnv(ctx, "e2", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("ActiveForEnv(e2) = %+v, want none", other)
	}
}

func validIgnore() IgnoreInput {
	return IgnoreInput{VulnID: "CVE-2026-0001", Category: "not_affected", Reason: "not reachable"}
}

func TestIgnoreNormaliseBounds(t *testing.T) {
	t.Parallel()
	now := ignoreT0
	rep := func(s string, n int) string { return strings.Repeat(s, n) }
	bad := map[string]func(*IgnoreInput){
		"empty ID":         func(in *IgnoreInput) { in.VulnID = "" },
		"129-char ID":      func(in *IgnoreInput) { in.VulnID = rep("A", 129) },
		"ID with a space":  func(in *IgnoreInput) { in.VulnID = "CVE 1" },
		"empty reason":     func(in *IgnoreInput) { in.Reason = "" },
		"blank reason":     func(in *IgnoreInput) { in.Reason = "   " },
		"501 ASCII":        func(in *IgnoreInput) { in.Reason = rep("a", 501) },
		"501 runes":        func(in *IgnoreInput) { in.Reason = "a" + rep("\U0001F600", 500) },
		"NUL":              func(in *IgnoreInput) { in.Reason = "a\x00b" },
		"line break":       func(in *IgnoreInput) { in.Reason = "a\nb" },
		"tab":              func(in *IgnoreInput) { in.Reason = "a\tb" },
		"invalid UTF-8":    func(in *IgnoreInput) { in.Reason = "a\xffb" },
		"category fixed":   func(in *IgnoreInput) { in.Category = "fixed" },
		"257-char package": func(in *IgnoreInput) { in.Pkg = rep("p", 257) },
		"package with NUL": func(in *IgnoreInput) { in.Pkg = "a\x00" },
	}
	for name, mut := range bad {
		in := validIgnore()
		mut(&in)
		if _, err := NormaliseIgnore(in, now); !errors.Is(err, ErrInvalidIgnore) {
			t.Errorf("%s: err = %v, want ErrInvalidIgnore", name, err)
		}
	}

	in := validIgnore()
	in.VulnID = " cve-2026-0001 "
	got, err := NormaliseIgnore(in, now)
	if err != nil || got.VulnID != "CVE-2026-0001" {
		t.Fatalf("a padded lower-case ID = %q, %v; want CVE-2026-0001", got.VulnID, err)
	}
	good := map[string]string{
		"128-char ID":   "",
		"500 ASCII":     rep("a", 500),
		"500 four-byte": rep("\U0001F600", 500),
		"padded 500":    "  " + rep("a", 500) + "  ",
	}
	for name, reason := range good {
		in := validIgnore()
		if name == "128-char ID" {
			in.VulnID = rep("A", 128)
		} else {
			in.Reason = reason
		}
		out, err := NormaliseIgnore(in, now)
		if err != nil {
			t.Errorf("%s: err = %v, want none", name, err)
			continue
		}
		if name != "128-char ID" && out.Reason != strings.TrimSpace(reason) {
			t.Errorf("%s: reason changed (%d bytes in, %d out)", name, len(reason), len(out.Reason))
		}
	}
}

func TestIgnoreNormaliseRepository(t *testing.T) {
	t.Parallel()
	digest := "sha256:" + strings.Repeat("a", 64)
	for in, want := range map[string]string{
		"nginx:1.27":                        "docker.io/library/nginx",
		"docker.io/library/nginx@" + digest: "docker.io/library/nginx",
		"ghcr.io/acme/app":                  "ghcr.io/acme/app",
		"":                                  "",
	} {
		i := validIgnore()
		i.Repository = in
		got, err := NormaliseIgnore(i, ignoreT0)
		if err != nil || got.Repository != want {
			t.Errorf("repository %q = %q, %v; want %q", in, got.Repository, err, want)
		}
	}
	i := validIgnore()
	i.Repository = "Nginx"
	if _, err := NormaliseIgnore(i, ignoreT0); !errors.Is(err, ErrInvalidIgnore) {
		t.Fatalf("repository Nginx: err = %v, want ErrInvalidIgnore", err)
	}
}

func TestIgnoreNormaliseExpiry(t *testing.T) {
	t.Parallel()
	now := ignoreT0
	with := func(exp time.Time) (IgnoreInput, error) {
		in := validIgnore()
		in.ExpiresAt = exp
		return NormaliseIgnore(in, now)
	}
	if got, err := with(time.Time{}); err != nil || !got.ExpiresAt.IsZero() {
		t.Fatalf("zero expiry = %v, %v; want none", got.ExpiresAt, err)
	}
	for name, exp := range map[string]time.Time{
		"now":              now,
		"before now":       now.Add(-time.Hour),
		"horizon plus 1ns": now.Add(MaxIgnoreHorizon + 1),
	} {
		if _, err := with(exp); !errors.Is(err, ErrInvalidIgnoreExpiry) {
			t.Errorf("%s: err = %v, want ErrInvalidIgnoreExpiry", name, err)
		}
	}
	for name, exp := range map[string]time.Time{"now+1ns": now.Add(1), "now+horizon": now.Add(MaxIgnoreHorizon)} {
		if _, err := with(exp); err != nil {
			t.Errorf("%s: err = %v, want none", name, err)
		}
	}
	zone := time.FixedZone("x", 5*3600)
	exp := now.Add(48 * time.Hour).In(zone)
	got, err := with(exp)
	if err != nil || got.ExpiresAt.Location() != time.UTC || !got.ExpiresAt.Equal(exp) {
		t.Fatalf("a non-UTC expiry = %v (%v), %v; want the same instant in UTC", got.ExpiresAt, got.ExpiresAt.Location(), err)
	}
}

func TestIgnoreStoreIdenticalActiveConflict(t *testing.T) {
	t.Parallel()
	s, clk := newIgnoreStore(t, "e1", "e2")
	in := validIgnore()
	in.EnvID = "e1"
	in.Pkg = "openssl"
	in.Repository = "nginx"
	in.ExpiresAt = clk.Now().Add(time.Hour)
	s.mustCreate(t, in, clk.Now())

	count := func() (n int) {
		if err := s.W.QueryRow(`SELECT COUNT(*) FROM vuln_ignores`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	err := s.inTx(t, func(q *sqlc.Queries) error {
		_, err := s.Create(context.Background(), q, in, "bob", clk.Now())
		return err
	})
	if !errors.Is(err, ErrIgnoreExists) || count() != 1 {
		t.Fatalf("identical create = %v with %d rows; want ErrIgnoreExists and 1 row", err, count())
	}

	for _, mut := range map[string]func(*IgnoreInput){
		"another environment": func(i *IgnoreInput) { i.EnvID = "e2" },
		"another package":     func(i *IgnoreInput) { i.Pkg = "zlib" },
		"another repository":  func(i *IgnoreInput) { i.Repository = "redis" },
		"all environments":    func(i *IgnoreInput) { i.EnvID = "" },
	} {
		other := in
		mut(&other)
		s.mustCreate(t, other, clk.Now())
	}
	if count() != 5 {
		t.Fatalf("%d rows after the four distinct creates, want 5", count())
	}

	// After the first expires, an identical create succeeds.
	clk.Advance(2 * time.Hour)
	again := in
	again.ExpiresAt = clk.Now().Add(time.Hour)
	s.mustCreate(t, again, clk.Now())
	if count() != 6 {
		t.Fatalf("%d rows after re-creating an expired ignore, want 6", count())
	}
}
