// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// baseUnpacked is the unpacked size of the DB in use in the promotion tests. The fixture limits cap a DB at
// 1 MiB, and 201% of it still fits.
const baseUnpacked = 400_000

func TestPromotionRules(t *testing.T) {
	// The injected clock reads 2026-12-06 12:00 UTC; the DB in use was built a day before.
	now := newClock().Now()
	built := now.Add(-24 * time.Hour)

	type row struct {
		name string
		// at is the new build's time; pad its unpacked size.
		at  time.Time
		pad int
		// want is the Outcome state, and code the failure code when it is OutcomeFailed.
		want, code string
		// detail is a substring the failure's detail must hold.
		detail string
	}
	rows := []row{
		{name: "equal build is a no-op", at: built, pad: baseUnpacked + 1, want: OutcomeUnchanged},
		{name: "older build", at: built.Add(-time.Minute), pad: baseUnpacked, want: OutcomeFailed, code: dbwire.ErrOlderBuild},
		{name: "61 minutes ahead of the clock", at: now.Add(61 * time.Minute), pad: baseUnpacked, want: OutcomeFailed, code: dbwire.ErrBadLayout,
			detail: now.Add(61 * time.Minute).Format(time.RFC3339)},
		{name: "59 minutes ahead of the clock", at: now.Add(59 * time.Minute), pad: baseUnpacked, want: OutcomePromoted},
		{name: "49 percent of the current size", at: now, pad: baseUnpacked * 49 / 100, want: OutcomeFailed, code: dbwire.ErrSizeOutOfBand,
			detail: "196000"},
		{name: "201 percent of the current size", at: now, pad: baseUnpacked * 201 / 100, want: OutcomeFailed, code: dbwire.ErrSizeOutOfBand,
			detail: "804000"},
		{name: "50 percent of the current size", at: now, pad: baseUnpacked * 50 / 100, want: OutcomePromoted},
		{name: "200 percent of the current size", at: now, pad: baseUnpacked * 200 / 100, want: OutcomePromoted},
		{name: "one second newer, same size", at: built.Add(time.Second), pad: baseUnpacked, want: OutcomePromoted},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			first := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: built, PadDBTo: baseUnpacked})
			next := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: r.at, PadDBTo: r.pad})
			reg := registrytest.New(t, registrytest.Options{})
			rg := newRig(t, ep(reg))
			ctx := testsupport.Context(t)

			publish(reg, first)
			if out, err := rg.m.Refresh(ctx, 2); err != nil || out.State != OutcomePromoted {
				t.Fatalf("the first refresh = %+v, %v", out, err)
			}
			publish(reg, next)
			gets := reg.BlobGets()
			rg.clock.Advance(time.Second)
			out, err := rg.m.Refresh(ctx, 2)
			if err != nil {
				t.Fatal(err)
			}
			if out.State != r.want || out.Code != r.code {
				t.Fatalf("outcome = %+v, want state %s code %q", out, r.want, r.code)
			}
			if reg.BlobGets() != gets+1 {
				t.Fatalf("blob GETs +%d, want the blob downloaded and verified (+1)", reg.BlobGets()-gets)
			}
			row := mustRow(t, rg, 2)

			if r.want == OutcomePromoted {
				if row.Digest != next.Digest || row.PrevDigest != first.Digest || !row.BuiltAt.Equal(r.at) {
					t.Fatalf("row after a promotion = %+v, want %s built at %v", row, next.Digest, r.at)
				}
				return
			}
			// Every other row leaves the DB in use as it was.
			if row.Digest != first.Digest || !row.BuiltAt.Equal(built) || row.PrevDigest != "" {
				t.Fatalf("row = %+v, want the first DB still in use (built %v)", row, built)
			}
			if got := blobFiles(t, rg, 2); len(got) != 1 || got[0] != fileOf(first) {
				t.Fatalf("blob directory holds %v, want only the blob in use", got)
			}
			f, err := rg.m.Open(2, first.Digest)
			if err != nil {
				t.Fatalf("the DB in use is not served: %v", err)
			}
			_ = readAll(t, f)
			if _, err := rg.m.Open(2, next.Digest); !errors.Is(err, ErrNotServed) {
				t.Fatalf("Open of the refused blob = %v, want ErrNotServed", err)
			}
			if r.want == OutcomeUnchanged {
				if row.LastErrorCode != "" || row.ConsecutiveFailures != 0 {
					t.Fatalf("an equal build recorded a failure: %+v", row)
				}
				if !row.LastCheckAt.Equal(rg.clock.Now()) || row.ManifestDigest == "" {
					t.Fatalf("the equal build was not recorded as a check: %+v", row)
				}
				return
			}
			if row.LastErrorCode != r.code || !strings.Contains(row.LastErrorDetail, r.detail) {
				t.Fatalf("row failure = %q %q, want %s naming %q", row.LastErrorCode, row.LastErrorDetail, r.code, r.detail)
			}
		})
	}
}

func TestPromotionRefusesAFutureBuildEvenWithNothingPromoted(t *testing.T) {
	now := newClock().Now()
	blob := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: now.Add(2 * time.Hour)})
	reg := registrytest.New(t, registrytest.Options{})
	publish(reg, blob)
	rg := newRig(t, ep(reg))

	out, err := rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeFailed || out.Code != dbwire.ErrBadLayout {
		t.Fatalf("outcome = %+v, want failed bad_layout", out)
	}
	if _, ok := rg.m.Latest(2); ok {
		t.Fatal("a far-future build was promoted")
	}
}

func TestPromotionSignatureSeam(t *testing.T) {
	now := newClock().Now()
	blob := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: now.Add(-time.Hour)})
	reg := registrytest.New(t, registrytest.Options{})
	m1 := publish(reg, blob)
	rg := newRig(t, ep(reg))
	ctx := testsupport.Context(t)

	if rg.m.Signature != nil {
		t.Fatal("a signature check is set although upstream publishes no signature")
	}
	var gotRef, gotManifest string
	rg.m.Signature = func(_ context.Context, ref, manifestDigest string) error {
		gotRef, gotManifest = ref, manifestDigest
		return errors.New("the signature is not by the pinned identity")
	}
	out, err := rg.m.Refresh(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeFailed || out.Code != dbwire.ErrSignatureInvalid {
		t.Fatalf("outcome = %+v, want failed signature_invalid", out)
	}
	if gotRef != upstreamRef(ep(reg)) || gotManifest != m1.Digest() {
		t.Fatalf("the seam was asked about %q %q", gotRef, gotManifest)
	}
	if _, ok := rg.m.Latest(2); ok {
		t.Fatal("a blob with a bad signature was promoted")
	}
	if got := blobFiles(t, rg, 2); len(got) != 0 {
		t.Fatalf("blob directory holds %v after a refused signature", got)
	}

	rg.m.Signature = func(context.Context, string, string) error { return nil }
	if out, err := rg.m.Refresh(ctx, 2); err != nil || out.State != OutcomePromoted {
		t.Fatalf("with a passing signature: %+v, %v", out, err)
	}
}
