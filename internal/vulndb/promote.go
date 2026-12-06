// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
)

// The promotion rules of D-15 that need the DB in use: checks 3 and 5. They run after dbwire.Verify has
// accepted the blob, so everything they read is a verified claim of the blob itself.
const (
	// FutureSkew is how far past the server's clock a build time may be before the blob is refused. A build
	// time in the far future would look fresh for years (T-31-39).
	FutureSkew = time.Hour
	// BandLowPct and BandHighPct bound the unpacked size of a new build against the one in use, in percent
	// (D-15 check 3). The absolute band, 0.5 to 8 GiB, is dbwire.MirrorLimits.
	BandLowPct  = 50
	BandHighPct = 200
)

// verdict is what checkPromotion decides for a verified blob.
type verdict int

const (
	// verdictPromote: the blob is strictly newer and plausibly sized; it becomes the DB in use.
	verdictPromote verdict = iota
	// verdictNoop: the blob is the build already in use; nothing changes.
	verdictNoop
)

// checkPromotion applies D-15 checks 5 and 3 to a verified blob against cur, the state before this refresh, at
// the server time now. A non-nil error is the refusal to record and the DB in use stays. With no promoted DB
// only the future-dated check applies.
//
// The order is: a build time more than FutureSkew ahead of now (bad_layout); an equal build (a no-op) or an
// older one (older_build); an unpacked size outside BandLowPct..BandHighPct of the current one
// (size_out_of_band). Only a strictly newer build inside the band is promoted (T-31-38).
func checkPromotion(cur State, res dbwire.Result, now time.Time) (verdict, *dbwire.VerifyError) {
	if res.UpdatedAt.After(now.Add(FutureSkew)) {
		return verdictPromote, &dbwire.VerifyError{
			Code: dbwire.ErrBadLayout,
			Detail: fmt.Sprintf("the DB build time %s is more than 1 hour in the future (the server clock reads %s)",
				res.UpdatedAt.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339)),
		}
	}
	if cur.Digest == "" {
		return verdictPromote, nil
	}
	switch {
	case res.UpdatedAt.Equal(cur.BuiltAt):
		return verdictNoop, nil
	case res.UpdatedAt.Before(cur.BuiltAt):
		return verdictPromote, &dbwire.VerifyError{
			Code: dbwire.ErrOlderBuild,
			Detail: fmt.Sprintf("the DB build time %s is older than the one in use, %s",
				res.UpdatedAt.UTC().Format(time.RFC3339), cur.BuiltAt.UTC().Format(time.RFC3339)),
		}
	}
	if cur.UnpackedSize > 0 {
		got, was := res.UnpackedBytes, cur.UnpackedSize
		if got*100 < was*BandLowPct || got*100 > was*BandHighPct {
			return verdictPromote, &dbwire.VerifyError{
				Code: dbwire.ErrSizeOutOfBand,
				Detail: fmt.Sprintf("the unpacked DB is %d bytes, outside %d%% to %d%% of the %d bytes in use",
					got, BandLowPct, BandHighPct, was),
			}
		}
	}
	return verdictPromote, nil
}
