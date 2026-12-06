// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/proto/dbwire"
)

func TestStateStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	clock := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	ss := vulndb.NewStateStore(storetest.New(t), func() time.Time { return clock })

	if _, ok, err := ss.Get(ctx, 2); err != nil || ok {
		t.Fatalf("Get before Ensure = ok %v, err %v; want a miss", ok, err)
	}
	if err := ss.RecordFailure(ctx, 2, "ref", dbwire.ErrFetchFailed, "x", clock); !errors.Is(err, vulndb.ErrNoState) {
		t.Fatalf("RecordFailure without a row = %v, want ErrNoState", err)
	}

	if err := ss.Ensure(ctx, 2); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ss.Get(ctx, 2)
	if err != nil || !ok {
		t.Fatalf("Get after Ensure = ok %v, err %v", ok, err)
	}
	if got.Digest != "" || !got.BuiltAt.IsZero() || got.ConsecutiveFailures != 0 {
		t.Fatalf("a fresh row is not unfilled: %+v", got)
	}

	built1 := clock.Add(-6 * time.Hour)
	p1 := vulndb.Promotion{
		Digest: "sha256:aaa", Size: 146_000_000, SHA256: "aaa", UnpackedSize: 1_850_000_000,
		BuiltAt: built1, FetchedAt: clock, CheckedAt: clock, UpstreamRef: "ghcr.io/aquasecurity/trivy-db:2",
		ManifestDigest: "sha256:m1",
	}
	if err := ss.RecordPromotion(ctx, 2, p1); err != nil {
		t.Fatal(err)
	}
	got, _, _ = ss.Get(ctx, 2)
	if got.Digest != p1.Digest || got.PrevDigest != "" || got.Size != p1.Size || got.SHA256 != "aaa" ||
		got.UnpackedSize != p1.UnpackedSize || !got.BuiltAt.Equal(built1) || !got.FetchedAt.Equal(clock) ||
		got.UpstreamRef != p1.UpstreamRef || got.ManifestDigest != "sha256:m1" {
		t.Fatalf("promotion did not round trip: %+v", got)
	}

	// A failure keeps the promoted columns and counts.
	later := clock.Add(time.Hour)
	if err := ss.RecordFailure(ctx, 2, "mirror.gcr.io/aquasec/trivy-db:2", dbwire.ErrDigestMismatch, "got b", later); err != nil {
		t.Fatal(err)
	}
	if err := ss.RecordFailure(ctx, 2, "mirror.gcr.io/aquasec/trivy-db:2", dbwire.ErrTruncated, "eof", later); err != nil {
		t.Fatal(err)
	}
	got, _, _ = ss.Get(ctx, 2)
	if got.Digest != p1.Digest || !got.BuiltAt.Equal(built1) || got.Size != p1.Size || !got.FetchedAt.Equal(clock) {
		t.Fatalf("a failure changed the promoted columns: %+v", got)
	}
	if got.LastErrorCode != dbwire.ErrTruncated || got.LastErrorDetail != "eof" || got.ConsecutiveFailures != 2 || !got.LastCheckAt.Equal(later) {
		t.Fatalf("failure not recorded: %+v", got)
	}

	// A clean check clears the last error and the failure count (they count the failures since the last good
	// check) and does not touch the promoted columns (A-WR-02).
	if err := ss.RecordCheck(ctx, 2, "ghcr.io/aquasecurity/trivy-db:2", "sha256:m1", later.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, _, _ = ss.Get(ctx, 2)
	if got.LastErrorCode != "" || got.LastErrorDetail != "" || got.ConsecutiveFailures != 0 {
		t.Fatalf("a good check left the failure: %+v", got)
	}
	if got.Digest != p1.Digest || got.Size != p1.Size || !got.BuiltAt.Equal(built1) || !got.FetchedAt.Equal(clock) ||
		!got.LastCheckAt.Equal(later.Add(time.Minute)) || got.UpstreamRef != "ghcr.io/aquasecurity/trivy-db:2" {
		t.Fatalf("a check changed more than the check columns: %+v", got)
	}
	// The next failure counts from zero again.
	if err := ss.RecordFailure(ctx, 2, "ghcr.io/aquasecurity/trivy-db:2", dbwire.ErrFetchFailed, "down", later.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, _, _ = ss.Get(ctx, 2)
	if got.ConsecutiveFailures != 1 || got.LastErrorCode != dbwire.ErrFetchFailed {
		t.Fatalf("a failure after a good check: %+v, want one consecutive failure", got)
	}

	// A refusal of the promoted digest counts; of an older digest, it changes nothing.
	if err := ss.RecordRefusal(ctx, 2, p1.Digest, dbwire.ErrBadDBFile); err != nil {
		t.Fatal(err)
	}
	if err := ss.RecordRefusal(ctx, 2, "sha256:older", dbwire.ErrWrongSchema); err != nil {
		t.Fatal(err)
	}
	got, _, _ = ss.Get(ctx, 2)
	if got.RefusalCode != dbwire.ErrBadDBFile || got.RefusalCount != 1 {
		t.Fatalf("refusal = %q x%d, want bad_db_file x1", got.RefusalCode, got.RefusalCount)
	}

	// A new promotion moves the old digest to prev_digest and clears error, failures and refusals.
	built2 := clock.Add(6 * time.Hour)
	p2 := vulndb.Promotion{
		Digest: "sha256:bbb", Size: 147_000_000, SHA256: "bbb", UnpackedSize: 1_860_000_000,
		BuiltAt: built2, FetchedAt: built2, CheckedAt: built2, UpstreamRef: p1.UpstreamRef, ManifestDigest: "sha256:m2",
	}
	if err := ss.RecordPromotion(ctx, 2, p2); err != nil {
		t.Fatal(err)
	}
	got, _, _ = ss.Get(ctx, 2)
	if got.Digest != "sha256:bbb" || got.PrevDigest != p1.Digest || got.LastErrorCode != "" || got.LastErrorDetail != "" ||
		got.ConsecutiveFailures != 0 || got.RefusalCode != "" || got.RefusalCount != 0 || !got.BuiltAt.Equal(built2) {
		t.Fatalf("second promotion: %+v", got)
	}

	// NoteReported creates a missing row and only moves last_reported_at on an existing one.
	rep := clock.Add(48 * time.Hour)
	if err := ss.NoteReported(ctx, 2, rep); err != nil {
		t.Fatal(err)
	}
	if err := ss.NoteReported(ctx, 3, rep); err != nil {
		t.Fatal(err)
	}
	got, _, _ = ss.Get(ctx, 2)
	if !got.LastReportedAt.Equal(rep) || got.Digest != "sha256:bbb" {
		t.Fatalf("NoteReported on an existing row: %+v", got)
	}
	all, err := ss.List(ctx)
	if err != nil || len(all) != 2 || all[0].Schema != 2 || all[1].Schema != 3 {
		t.Fatalf("List = %+v, err %v; want schemas 2 and 3", all, err)
	}

	if err := ss.Delete(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ss.Get(ctx, 3); ok {
		t.Fatal("row 3 survived Delete")
	}
}

func TestStateStoreRefusesCodesOutsideTheTypedSet(t *testing.T) {
	ctx := context.Background()
	ss := vulndb.NewStateStore(storetest.New(t), nil)
	if err := ss.Ensure(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if err := ss.RecordFailure(ctx, 2, "ref", "made_up", "", time.Now()); !errors.Is(err, vulndb.ErrBadCode) {
		t.Fatalf("RecordFailure(made_up) = %v, want ErrBadCode", err)
	}
	// busy is an agent code, not one of the mirror's ten.
	if err := ss.RecordFailure(ctx, 2, "ref", dbwire.ErrBusy, "", time.Now()); !errors.Is(err, vulndb.ErrBadCode) {
		t.Fatalf("RecordFailure(busy) = %v, want ErrBadCode", err)
	}
	if err := ss.RecordRefusal(ctx, 2, "sha256:x", "made_up"); !errors.Is(err, vulndb.ErrBadCode) {
		t.Fatalf("RecordRefusal(made_up) = %v, want ErrBadCode", err)
	}
}

// The CHECK in migration 00050 lists the ten D-15 codes by hand; every one of dbwire.MirrorCodes must pass it.
func TestEveryMirrorCodeIsAcceptedByTheTable(t *testing.T) {
	ctx := context.Background()
	ss := vulndb.NewStateStore(storetest.New(t), nil)
	if err := ss.Ensure(ctx, 2); err != nil {
		t.Fatal(err)
	}
	for i, code := range dbwire.MirrorCodes() {
		if err := ss.RecordFailure(ctx, 2, "ref", code, "", time.Now()); err != nil {
			t.Fatalf("RecordFailure(%q): %v", code, err)
		}
		got, _, _ := ss.Get(ctx, 2)
		if got.LastErrorCode != code || got.ConsecutiveFailures != i+1 {
			t.Fatalf("after %q: %+v", code, got)
		}
	}
	if n := len(dbwire.MirrorCodes()); n != 10 {
		t.Fatalf("MirrorCodes has %d codes, want the ten of D-15", n)
	}
}
