// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// The expiry thresholds, from the loosest to the tightest, and how long an expired token stays a warning
// (D-14, D-16). They are tried tightest first.
const (
	// TokenWarnFirst, TokenWarnSecond and TokenWarnFinal are the time left at which a token starts to warn: 14, 7
	// and 1 days.
	TokenWarnFirst  = 14 * 24 * time.Hour
	TokenWarnSecond = 7 * 24 * time.Hour
	TokenWarnFinal  = 24 * time.Hour
	// TokenExpiredLinger is how long a token that has expired still gives an item.
	TokenExpiredLinger = 7 * 24 * time.Hour
)

// tokenWarnThresholds is the thresholds from the tightest to the loosest.
var tokenWarnThresholds = []time.Duration{TokenWarnFinal, TokenWarnSecond, TokenWarnFirst}

// TokenWarning is one token that is about to expire or has just expired. A token gives at most one, at the
// tightest threshold it has reached.
type TokenWarning struct {
	TokenID, Name string
	// Threshold is the days left that the token has reached: 14, 7 or 1; 0 once the token has expired.
	Threshold int
	ExpiresAt time.Time
	// OwnerID, OwnerName and OwnerKind (user or service) are the account that holds the token.
	OwnerID, OwnerName, OwnerKind string
}

// tokenWarningStage says whether a token with this creation and expiry gives an item at now, and at which
// threshold in days (D-14 to D-16, AM-04, AM-05). A threshold counts once the time left is at most the
// threshold, so a token exactly at it has reached it, and only when the token's whole life from creation to
// expiry is longer than the threshold, so a token made for 3 days first warns at 1 day. An expired token gives
// threshold 0 for less than seven days after its expiry, and only when its life was longer than one day.
// It is a pure function of its arguments: nothing is stored (D-13), and no switch is read (D-17).
func tokenWarningStage(created, expires, now time.Time) (days int, ok bool) {
	life := expires.Sub(created)
	remaining := expires.Sub(now)
	if remaining <= 0 {
		return 0, life > TokenWarnFinal && now.Sub(expires) < TokenExpiredLinger
	}
	for _, th := range tokenWarnThresholds {
		if remaining <= th && life > th {
			return int(th / (24 * time.Hour)), true
		}
	}
	return 0, false
}

// TokenWarnings lists the tokens of the caller that are about to expire or have just expired, nearest expiry
// first and by token ID among equal ones. It is the caller's own tokens and, when includeService is set,
// those of every service account too; another person's token is never among them (D-18). A token whose owner
// is disabled or deleted gives none, and neither the API-token switch nor the write-token switch is read
// (D-17). Every call works from the tokens as they are, so a revoke or a rotation to a later expiry removes
// the item at the next read (D-13); a rotation keeps created_at, so one to an expiry inside a threshold warns
// at once (AM-04). The result is never nil.
func (s *Service) TokenWarnings(ctx context.Context, callerID string, includeService bool) ([]TokenWarning, error) {
	now := s.now()
	var include int64
	if includeService {
		include = 1
	}
	// The bounds admit everything the rule can accept: an expiry at most the loosest threshold ahead, and an
	// expired one for less than the linger. The rule itself decides each row.
	rows, err := s.Store.RQ.ListExpiringAPITokens(ctx, sqlc.ListExpiringAPITokensParams{
		LowerBound:     sql.NullInt64{Int64: now.Add(-TokenExpiredLinger).UnixNano(), Valid: true},
		UpperBound:     sql.NullInt64{Int64: now.Add(TokenWarnFirst).UnixNano(), Valid: true},
		CallerID:       callerID,
		IncludeService: include,
	})
	if err != nil {
		return nil, fmt.Errorf("access: list token warnings: %w", err)
	}
	out := make([]TokenWarning, 0, len(rows))
	for _, r := range rows {
		if !r.ExpiresAt.Valid {
			continue
		}
		created, expires := time.Unix(0, r.CreatedAt).UTC(), time.Unix(0, r.ExpiresAt.Int64).UTC()
		days, ok := tokenWarningStage(created, expires, now)
		if !ok {
			continue
		}
		out = append(out, TokenWarning{
			TokenID: r.ID, Name: r.Name, Threshold: days, ExpiresAt: expires,
			OwnerID: r.OwnerID, OwnerName: r.OwnerName, OwnerKind: r.OwnerKind,
		})
	}
	return out, nil
}
