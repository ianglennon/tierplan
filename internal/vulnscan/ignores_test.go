// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"slices"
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

func (s IgnoreStore) update(t testing.TB, id string, c IgnoreChange, now time.Time) (before, after IgnoreRecord, changed bool, err error) {
	t.Helper()
	err = s.inTx(t, func(q *sqlc.Queries) (err error) {
		before, after, changed, err = s.Update(context.Background(), q, id, c, "bob", now)
		return err
	})
	return before, after, changed, err
}

func (s IgnoreStore) auditedAt(t testing.TB, id string) (n int64) {
	t.Helper()
	if err := s.W.QueryRow(`SELECT expiry_audited_at FROM vuln_ignores WHERE id = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestIgnoreStoreUpdateKeepsScope(t *testing.T) {
	t.Parallel()
	s, clk := newIgnoreStore(t, "e1")
	in := validIgnore()
	in.EnvID, in.Pkg, in.Repository = "e1", "openssl", "nginx"
	rec := s.mustCreate(t, in, clk.Now())

	exp := clk.Now().Add(24 * time.Hour)
	c := IgnoreChange{Reason: "accepted for now", Category: "accepted_risk", ExpiresAt: exp}
	before, after, changed, err := s.update(t, rec.ID, c, clk.Now().Add(time.Minute))
	if err != nil || !changed {
		t.Fatalf("Update = changed %v, %v; want changed", changed, err)
	}
	if before.Reason != "not reachable" || after.Reason != "accepted for now" || after.Category != "accepted_risk" || !after.ExpiresAt.Equal(exp) {
		t.Fatalf("Update before %+v after %+v; want the new reason, category and expiry", before, after)
	}
	if after.VulnID != rec.VulnID || after.Pkg != "openssl" || after.Repository != "docker.io/library/nginx" || after.EnvID != "e1" {
		t.Fatalf("the scope changed: %+v", after)
	}
	if after.UpdatedBy != "bob" || after.CreatedBy != "alice" {
		t.Fatalf("created/updated by = %q/%q, want alice/bob", after.CreatedBy, after.UpdatedBy)
	}
	if _, _, changed, err := s.update(t, rec.ID, c, clk.Now().Add(2*time.Minute)); err != nil || changed {
		t.Fatalf("the same values again = changed %v, %v; want unchanged", changed, err)
	}
	if _, _, _, err := s.update(t, "missing", c, clk.Now()); !errors.Is(err, ErrIgnoreNotFound) {
		t.Fatalf("an unknown ID = %v, want ErrIgnoreNotFound", err)
	}
}

func TestIgnoreStoreUpdateRefusesIdenticalActive(t *testing.T) {
	t.Parallel()
	s, clk := newIgnoreStore(t, "e1")
	in := validIgnore()
	in.EnvID, in.Pkg, in.Repository = "e1", "openssl", "nginx"
	in.ExpiresAt = clk.Now().Add(time.Hour)
	expired := s.mustCreate(t, in, clk.Now())

	// A expires; an identical B is created, which is allowed.
	clk.Advance(2 * time.Hour)
	in.ExpiresAt = clk.Now().Add(24 * time.Hour)
	active := s.mustCreate(t, in, clk.Now())

	// An expired ignore cannot come back as a second identical active one, with a new expiry or with none.
	for name, expiry := range map[string]time.Time{"a new expiry": clk.Now().Add(time.Hour), "no expiry": {}} {
		_, _, changed, err := s.update(t, expired.ID, IgnoreChange{Reason: "not reachable", Category: "not_affected", ExpiresAt: expiry}, clk.Now())
		if !errors.Is(err, ErrIgnoreExists) || changed {
			t.Fatalf("%s: Update = changed %v, %v; want ErrIgnoreExists", name, changed, err)
		}
		if got, err := s.Get(context.Background(), s.Q, expired.ID); err != nil || !got.ExpiresAt.Equal(expired.ExpiresAt) {
			t.Fatalf("%s: the refused ignore is %+v, %v; want it expiring as it did, %v", name, got.ExpiresAt, err, expired.ExpiresAt)
		}
	}

	// Editing the reason of the expired one leaves it expired, which is no duplicate.
	if _, _, changed, err := s.update(t, expired.ID, IgnoreChange{Reason: "new words", Category: "not_affected", ExpiresAt: expired.ExpiresAt}, clk.Now()); err != nil || !changed {
		t.Fatalf("a reason change of the expired ignore = changed %v, %v; want it written", changed, err)
	}
	// Changing the active one is no new duplicate either.
	if _, _, changed, err := s.update(t, active.ID, IgnoreChange{Reason: "other words", Category: "not_affected"}, clk.Now()); err != nil || !changed {
		t.Fatalf("a change of the active ignore = changed %v, %v; want it written", changed, err)
	}

	// With the identical one gone, the expired ignore may come back.
	if err := s.inTx(t, func(q *sqlc.Queries) error {
		_, err := s.Delete(context.Background(), q, active.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, after, changed, err := s.update(t, expired.ID, IgnoreChange{Reason: "new words", Category: "not_affected", ExpiresAt: clk.Now().Add(time.Hour)}, clk.Now()); err != nil || !changed || !after.Active(clk.Now()) {
		t.Fatalf("Update = %+v, changed %v, %v; want the ignore active again", after, changed, err)
	}
}

func TestIgnoreStoreUpdateResetsExpiryAudit(t *testing.T) {
	t.Parallel()
	s, clk := newIgnoreStore(t, "e1")
	in := validIgnore()
	in.ExpiresAt = clk.Now().Add(time.Hour)
	rec := s.mustCreate(t, in, clk.Now())
	clk.Advance(2 * time.Hour)
	if err := s.inTx(t, func(q *sqlc.Queries) error {
		return s.MarkExpiryAudited(context.Background(), q, rec.ID, clk.Now())
	}); err != nil {
		t.Fatal(err)
	}
	if s.auditedAt(t, rec.ID) == 0 {
		t.Fatal("the expiry was not marked audited")
	}
	// A change of the reason alone, on the expired ignore, keeps the mark.
	if _, _, changed, err := s.update(t, rec.ID, IgnoreChange{Reason: "new words", Category: "not_affected", ExpiresAt: in.ExpiresAt}, clk.Now()); err != nil || !changed {
		t.Fatalf("a reason change = changed %v, %v", changed, err)
	}
	if s.auditedAt(t, rec.ID) == 0 {
		t.Fatal("a reason-only change reset the audit mark")
	}
	// A new future expiry resets it.
	if _, _, _, err := s.update(t, rec.ID, IgnoreChange{Reason: "new words", Category: "not_affected", ExpiresAt: clk.Now().Add(time.Hour)}, clk.Now()); err != nil {
		t.Fatal(err)
	}
	if got := s.auditedAt(t, rec.ID); got != 0 {
		t.Fatalf("expiry_audited_at = %d after a new expiry, want 0", got)
	}
}

func TestIgnoreStoreDelete(t *testing.T) {
	t.Parallel()
	s, clk := newIgnoreStore(t)
	rec := s.mustCreate(t, validIgnore(), clk.Now())
	del := func() (IgnoreRecord, error) {
		var got IgnoreRecord
		err := s.inTx(t, func(q *sqlc.Queries) (err error) {
			got, err = s.Delete(context.Background(), q, rec.ID)
			return err
		})
		return got, err
	}
	got, err := del()
	if err != nil || got.ID != rec.ID || got.Reason != "not reachable" {
		t.Fatalf("Delete = %+v, %v; want the removed record", got, err)
	}
	if _, err := del(); !errors.Is(err, ErrIgnoreNotFound) {
		t.Fatalf("a second Delete = %v, want ErrIgnoreNotFound", err)
	}
}

func TestIgnoreStoreListOrder(t *testing.T) {
	t.Parallel()
	s, clk := newIgnoreStore(t, "e1", "e2")
	ctx := testsupport.Context(t)
	mk := func(vuln, pkg, env string, at time.Time) IgnoreRecord {
		in := validIgnore()
		in.VulnID, in.Pkg, in.EnvID = vuln, pkg, env
		return s.mustCreate(t, in, at)
	}
	t1, t2 := clk.Now(), clk.Now().Add(time.Second)
	// Inserted out of order.
	d := mk("CVE-2026-0002", "", "e1", t1)
	c := mk("CVE-2026-0001", "zlib", "e1", t1)
	allA := mk("CVE-2026-0001", "openssl", "", t2)
	envA := mk("CVE-2026-0001", "openssl", "e1", t1)
	mk("CVE-2026-0001", "openssl", "e2", t1) // e2's, never in e1's list
	// An expired one is listed too.
	exp := validIgnore()
	exp.VulnID, exp.EnvID, exp.ExpiresAt = "CVE-2026-0003", "e1", t1.Add(time.Hour)
	e := s.mustCreate(t, exp, t1)
	clk.Advance(2 * time.Hour)

	got, err := s.ListForEnv(ctx, "e1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{envA.ID, allA.ID, c.ID, d.ID, e.ID}
	var ids []string
	for _, r := range got {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("ListForEnv(e1) = %v, want %v (env before all-environment, expired listed)", ids, want)
	}
	all, err := s.ListAllEnvironments(ctx)
	if err != nil || len(all) != 1 || all[0].ID != allA.ID {
		t.Fatalf("ListAllEnvironments = %+v, %v; want only the all-environment ignore", all, err)
	}
}

func TestIgnoreExpiredUnauditedAndPrune(t *testing.T) {
	t.Parallel()
	s, clk := newIgnoreStore(t)
	ctx := testsupport.Context(t)
	T := clk.Now().Add(time.Hour)
	mk := func(vuln string, exp time.Time) IgnoreRecord {
		in := validIgnore()
		in.VulnID, in.ExpiresAt = vuln, exp
		return s.mustCreate(t, in, clk.Now())
	}
	atT := mk("CVE-2026-0001", T)
	later := mk("CVE-2026-0002", T.Add(1))
	never := mk("CVE-2026-0003", time.Time{})

	got, err := s.ExpiredUnaudited(ctx, T)
	if err != nil || len(got) != 1 || got[0].ID != atT.ID {
		t.Fatalf("ExpiredUnaudited(T) = %+v, %v; want only the one expiring at T", got, err)
	}
	if err := s.inTx(t, func(q *sqlc.Queries) error { return s.MarkExpiryAudited(ctx, q, atT.ID, T) }); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ExpiredUnaudited(ctx, T); len(got) != 0 {
		t.Fatalf("ExpiredUnaudited after marking = %+v, want none", got)
	}
	n, err := s.PruneExpired(ctx, T)
	if err != nil || n != 1 {
		t.Fatalf("PruneExpired(T) = %d, %v; want 1", n, err)
	}
	left, err := s.ListAllEnvironments(ctx)
	if err != nil || len(left) != 2 {
		t.Fatalf("after pruning %d ignores remain, want 2 (%v)", len(left), err)
	}
	for _, r := range left {
		if r.ID != later.ID && r.ID != never.ID {
			t.Fatalf("the wrong ignore remains: %+v", r)
		}
	}
}
