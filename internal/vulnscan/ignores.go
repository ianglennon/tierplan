// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/vulns"
)

// The ignore store (D-14, D-15). An ignore hides one finding for a stated reason: scope is the advisory ID,
// optionally one package, one image repository and one environment. Writes run on the caller's
// transaction, so the route writes its audit row in the same one; reads run on the store's own reader.

// IgnoreStore reads and writes vuln_ignores.
type IgnoreStore struct {
	Q *sqlc.Queries
	W *sql.DB
}

// IgnoreInput is an ignore a person asked for. Pkg "" is any package, Repository "" is every image and EnvID ""
// is every environment. A zero ExpiresAt never expires.
type IgnoreInput struct {
	VulnID, Pkg, Repository, EnvID, Category, Reason string
	ExpiresAt                                        time.Time
}

// IgnoreRecord is a stored ignore with who made and last changed it.
type IgnoreRecord struct {
	vulns.Ignore
	CreatedBy, UpdatedBy string
	CreatedAt, UpdatedAt time.Time
	ExpiryAuditedAt      time.Time
}

// NormaliseIgnore is the first step of the validation Task 2 completes: the advisory ID is trimmed and
// upper-cased.
func NormaliseIgnore(in IgnoreInput, now time.Time) (IgnoreInput, error) {
	in.VulnID = strings.ToUpper(strings.TrimSpace(in.VulnID))
	return in, nil
}

// Create stores one ignore on the caller's transaction q and returns it. now is the creation time.
func (s IgnoreStore) Create(ctx context.Context, q *sqlc.Queries, in IgnoreInput, by string, now time.Time) (IgnoreRecord, error) {
	in, err := NormaliseIgnore(in, now)
	if err != nil {
		return IgnoreRecord{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return IgnoreRecord{}, fmt.Errorf("make an ignore ID: %w", err)
	}
	at := now.UTC().UnixNano()
	err = q.InsertVulnIgnore(ctx, sqlc.InsertVulnIgnoreParams{
		ID: id.String(), VulnID: in.VulnID, Pkg: in.Pkg, Repository: in.Repository, EnvID: nullString(in.EnvID),
		Category: in.Category, Reason: in.Reason, ExpiresAt: nullNanos(in.ExpiresAt),
		CreatedBy: by, CreatedAt: at, UpdatedBy: by, UpdatedAt: at,
	})
	if err != nil {
		return IgnoreRecord{}, fmt.Errorf("store an ignore: %w", err)
	}
	row, err := q.GetVulnIgnore(ctx, id.String())
	if err != nil {
		return IgnoreRecord{}, fmt.Errorf("read back an ignore: %w", err)
	}
	return recordOf(row), nil
}

// ActiveForEnv is the ignores that apply to the environment (its own and every-environment ones) and are
// active at now.
func (s IgnoreStore) ActiveForEnv(ctx context.Context, envID string, now time.Time) ([]vulns.Ignore, error) {
	rows, err := s.Q.ListActiveVulnIgnoresForEnv(ctx, sqlc.ListActiveVulnIgnoresForEnvParams{
		EnvID: nullString(envID), ExpiresAt: sql.NullInt64{Int64: now.UTC().UnixNano(), Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("list the active ignores of an environment: %w", err)
	}
	out := make([]vulns.Ignore, 0, len(rows))
	for _, r := range rows {
		out = append(out, recordOf(r).Ignore)
	}
	return out, nil
}

func nullString(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

// nullNanos is an expiry as UTC unix nanoseconds, NULL for none.
func nullNanos(t time.Time) sql.NullInt64 {
	if t.IsZero() {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.UTC().UnixNano(), Valid: true}
}

func recordOf(r sqlc.VulnIgnore) IgnoreRecord {
	rec := IgnoreRecord{
		Ignore: vulns.Ignore{
			ID: r.ID, VulnID: r.VulnID, Pkg: r.Pkg, Repository: r.Repository, EnvID: r.EnvID.String,
			Category: r.Category, Reason: r.Reason,
		},
		CreatedBy: r.CreatedBy, UpdatedBy: r.UpdatedBy,
		CreatedAt: time.Unix(0, r.CreatedAt).UTC(), UpdatedAt: time.Unix(0, r.UpdatedAt).UTC(),
	}
	if r.ExpiresAt.Valid {
		rec.ExpiresAt = time.Unix(0, r.ExpiresAt.Int64).UTC()
	}
	if r.ExpiryAuditedAt != 0 {
		rec.ExpiryAuditedAt = time.Unix(0, r.ExpiryAuditedAt).UTC()
	}
	return rec
}
