// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/registry"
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

// Bounds on an ignore's text and expiry (D-09, D-10, D-11, D-22).
const (
	// MaxIgnoreReasonRunes is the longest reason, counted in characters and never in bytes: 500 four-byte
	// runes are 2,000 bytes, which is what the audit allowance of plan 33-04 is sized for.
	MaxIgnoreReasonRunes = 500
	// MaxIgnoreHorizon is how far ahead an expiry may be.
	MaxIgnoreHorizon = 2 * 365 * 24 * time.Hour

	maxIgnorePkgRunes = 256
)

var vulnIDPattern = regexp.MustCompile(`^[A-Z0-9][A-Z0-9._:-]{0,127}$`)

// ErrInvalidIgnore is wrapped by every error an ignore that cannot be stored gives, apart from its expiry.
var ErrInvalidIgnore = errors.New("vulnscan: invalid ignore")

// ErrInvalidIgnoreExpiry is the error of an expiry that is not after now or is too far ahead.
var ErrInvalidIgnoreExpiry = errors.New("vulnscan: invalid ignore expiry")

// ErrIgnoreExists means an identical ignore is active already, so nothing was written.
var ErrIgnoreExists = errors.New("vulnscan: an identical ignore is already active")

// ErrIgnoreNotFound means there is no ignore with that ID.
var ErrIgnoreNotFound = errors.New("vulnscan: ignore not found")

func invalidIgnore(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidIgnore, fmt.Sprintf(format, args...))
}

// cleanText reports whether s is valid UTF-8 without a control character.
func cleanText(s string) bool {
	return utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}

// NormaliseIgnore validates an ignore and returns it in the form that is stored: the advisory ID upper-cased,
// the repository without tag or digest (nginx:1.27 is docker.io/library/nginx), the reason trimmed and the
// expiry in UTC. now is the instant an expiry is measured from.
func NormaliseIgnore(in IgnoreInput, now time.Time) (IgnoreInput, error) {
	in.VulnID = strings.ToUpper(strings.TrimSpace(in.VulnID))
	if !vulnIDPattern.MatchString(in.VulnID) {
		return IgnoreInput{}, invalidIgnore("a vulnerability ID is 1 to 128 letters, digits, dots, colons, hyphens or underscores")
	}
	in.Pkg = strings.TrimSpace(in.Pkg)
	if n := utf8.RuneCountInString(in.Pkg); n > maxIgnorePkgRunes || !cleanText(in.Pkg) {
		return IgnoreInput{}, invalidIgnore("a package name is at most %d characters of plain text", maxIgnorePkgRunes)
	}
	repo, err := normaliseIgnoreRepo(in.Repository)
	if err != nil {
		return IgnoreInput{}, err
	}
	in.Repository = repo
	in.EnvID = strings.TrimSpace(in.EnvID)
	if err := checkIgnoreChange(&in.Reason, &in.Category, &in.ExpiresAt, now); err != nil {
		return IgnoreInput{}, err
	}
	return in, nil
}

// normaliseIgnoreRepo is the repository in its normal form, "" meaning every image.
func normaliseIgnoreRepo(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	ref, err := registry.ParseRef(raw)
	if err != nil {
		return "", invalidIgnore("the image repository is not valid: %v", err)
	}
	return ref.Repo(), nil
}

// checkIgnoreChange validates the three fields a change may set and normalises them in place.
func checkIgnoreChange(reason, category *string, expiresAt *time.Time, now time.Time) error {
	*reason = strings.TrimSpace(*reason)
	if n := utf8.RuneCountInString(*reason); n < 1 || n > MaxIgnoreReasonRunes {
		return invalidIgnore("a reason is 1 to %d characters", MaxIgnoreReasonRunes)
	}
	if !cleanText(*reason) {
		return invalidIgnore("a reason is plain text without control characters or line breaks")
	}
	if !vulns.ValidCategory(*category) {
		return invalidIgnore("the category is not_affected, accepted_risk or mitigated")
	}
	if expiresAt.IsZero() {
		return nil
	}
	if !expiresAt.After(now) {
		return fmt.Errorf("%w: an expiry must be after now", ErrInvalidIgnoreExpiry)
	}
	if expiresAt.After(now.Add(MaxIgnoreHorizon)) {
		return fmt.Errorf("%w: an expiry is at most 2 years ahead", ErrInvalidIgnoreExpiry)
	}
	*expiresAt = expiresAt.UTC()
	return nil
}

// Create stores one ignore on the caller's transaction q and returns it. now is the creation time.
func (s IgnoreStore) Create(ctx context.Context, q *sqlc.Queries, in IgnoreInput, by string, now time.Time) (IgnoreRecord, error) {
	in, err := NormaliseIgnore(in, now)
	if err != nil {
		return IgnoreRecord{}, err
	}
	_, err = q.FindActiveVulnIgnore(ctx, sqlc.FindActiveVulnIgnoreParams{
		VulnID: in.VulnID, Pkg: in.Pkg, Repository: in.Repository, EnvID: nullString(in.EnvID),
		ExpiresAt: sql.NullInt64{Int64: now.UTC().UnixNano(), Valid: true},
	})
	if err == nil {
		return IgnoreRecord{}, ErrIgnoreExists
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return IgnoreRecord{}, fmt.Errorf("check for an identical ignore: %w", err)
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

// IgnoreChange is what a change replaces: the reason, the category and the expiry. The scope of an ignore
// never changes (D-15): delete it and create another to move it.
type IgnoreChange struct {
	Reason, Category string
	ExpiresAt        time.Time
}

// Get is one ignore, read on q, or ErrIgnoreNotFound.
func (s IgnoreStore) Get(ctx context.Context, q *sqlc.Queries, id string) (IgnoreRecord, error) {
	row, err := q.GetVulnIgnore(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return IgnoreRecord{}, ErrIgnoreNotFound
	}
	if err != nil {
		return IgnoreRecord{}, fmt.Errorf("read an ignore: %w", err)
	}
	return recordOf(row), nil
}

// Update replaces the reason, category and expiry of an ignore on the caller's transaction q and returns it
// before and after. changed is false, and nothing is written, when the values are the ones it has. A change that makes an
// expired ignore active while an identical one is active is refused with ErrIgnoreExists, as Create refuses it. A new
// expiry resets the audit mark of the old one, so the later expiry is audited again (D-13). The expiry
// window is checked against now only when the expiry changes, so the reason of an expired ignore can still
// be edited.
func (s IgnoreStore) Update(ctx context.Context, q *sqlc.Queries, id string, c IgnoreChange, by string, now time.Time) (before, after IgnoreRecord, changed bool, err error) {
	row, err := q.GetVulnIgnore(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return IgnoreRecord{}, IgnoreRecord{}, false, ErrIgnoreNotFound
	}
	if err != nil {
		return IgnoreRecord{}, IgnoreRecord{}, false, fmt.Errorf("read an ignore: %w", err)
	}
	before = recordOf(row)
	reason, category, expiry := c.Reason, c.Category, c.ExpiresAt
	check := expiry
	if expiry.Equal(before.ExpiresAt) {
		check = time.Time{} // an unchanged expiry is not measured against now again
	}
	if err := checkIgnoreChange(&reason, &category, &check, now); err != nil {
		return IgnoreRecord{}, IgnoreRecord{}, false, err
	}
	if !expiry.IsZero() {
		expiry = expiry.UTC()
	}
	expiryChanged := !expiry.Equal(before.ExpiresAt)
	if reason == before.Reason && category == before.Category && !expiryChanged {
		return before, before, false, nil
	}
	// A change that brings an expired ignore back to life must not leave it as a second identical active ignore (D-14):
	// the same check Create makes, on the ignore's own scope. The ignore is expired in the store as yet, so what is found
	// can only be another one.
	if !before.Active(now) && (expiry.IsZero() || now.Before(expiry)) {
		_, err := q.FindActiveVulnIgnore(ctx, sqlc.FindActiveVulnIgnoreParams{
			VulnID: before.VulnID, Pkg: before.Pkg, Repository: before.Repository, EnvID: nullString(before.EnvID),
			ExpiresAt: sql.NullInt64{Int64: now.UTC().UnixNano(), Valid: true},
		})
		if err == nil {
			return IgnoreRecord{}, IgnoreRecord{}, false, ErrIgnoreExists
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return IgnoreRecord{}, IgnoreRecord{}, false, fmt.Errorf("check for an identical ignore: %w", err)
		}
	}
	audited := row.ExpiryAuditedAt
	if expiryChanged {
		audited = 0
	}
	n, err := q.UpdateVulnIgnore(ctx, sqlc.UpdateVulnIgnoreParams{
		Reason: reason, Category: category, ExpiresAt: nullNanos(expiry),
		UpdatedBy: by, UpdatedAt: now.UTC().UnixNano(), ExpiryAuditedAt: audited, ID: id,
	})
	if err != nil {
		return IgnoreRecord{}, IgnoreRecord{}, false, fmt.Errorf("change an ignore: %w", err)
	}
	if n == 0 {
		return IgnoreRecord{}, IgnoreRecord{}, false, ErrIgnoreNotFound
	}
	after, err = s.Get(ctx, q, id)
	if err != nil {
		return IgnoreRecord{}, IgnoreRecord{}, false, err
	}
	return before, after, true, nil
}

// Delete removes an ignore on the caller's transaction q and returns what was removed.
func (s IgnoreStore) Delete(ctx context.Context, q *sqlc.Queries, id string) (IgnoreRecord, error) {
	rec, err := s.Get(ctx, q, id)
	if err != nil {
		return IgnoreRecord{}, err
	}
	n, err := q.DeleteVulnIgnore(ctx, id)
	if err != nil {
		return IgnoreRecord{}, fmt.Errorf("delete an ignore: %w", err)
	}
	if n == 0 {
		return IgnoreRecord{}, ErrIgnoreNotFound
	}
	return rec, nil
}

// ListForEnv is the environment's own ignores and the all-environment ones, active and expired, by vuln ID,
// package, repository, the environment's own before the all-environment ones, then creation time and ID.
func (s IgnoreStore) ListForEnv(ctx context.Context, envID string) ([]IgnoreRecord, error) {
	rows, err := s.Q.ListVulnIgnoresForEnv(ctx, nullString(envID))
	if err != nil {
		return nil, fmt.Errorf("list the ignores of an environment: %w", err)
	}
	return recordsOf(rows), nil
}

// ListAllEnvironments is the ignores that are for every environment, active and expired.
func (s IgnoreStore) ListAllEnvironments(ctx context.Context) ([]IgnoreRecord, error) {
	rows, err := s.Q.ListVulnIgnoresAllEnvironments(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the ignores of every environment: %w", err)
	}
	return recordsOf(rows), nil
}

// ExpiredUnaudited is the ignores that expired at or before now and whose expiry has not been audited (D-13).
func (s IgnoreStore) ExpiredUnaudited(ctx context.Context, now time.Time) ([]IgnoreRecord, error) {
	rows, err := s.Q.ListExpiredUnauditedVulnIgnores(ctx, sql.NullInt64{Int64: now.UTC().UnixNano(), Valid: true})
	if err != nil {
		return nil, fmt.Errorf("list the expired ignores: %w", err)
	}
	return recordsOf(rows), nil
}

// MarkExpiryAudited records on q that the expiry of an ignore was audited at at.
func (s IgnoreStore) MarkExpiryAudited(ctx context.Context, q *sqlc.Queries, id string, at time.Time) error {
	n, err := q.MarkVulnIgnoreExpiryAudited(ctx, sqlc.MarkVulnIgnoreExpiryAuditedParams{ExpiryAuditedAt: at.UTC().UnixNano(), ID: id})
	if err != nil {
		return fmt.Errorf("mark an ignore's expiry audited: %w", err)
	}
	if n == 0 {
		return ErrIgnoreNotFound
	}
	return nil
}

// PruneExpired deletes the ignores that expired at or before the given instant and returns how many.
func (s IgnoreStore) PruneExpired(ctx context.Context, before time.Time) (int64, error) {
	n, err := s.Q.PruneExpiredVulnIgnores(ctx, sql.NullInt64{Int64: before.UTC().UnixNano(), Valid: true})
	if err != nil {
		return 0, fmt.Errorf("prune the expired ignores: %w", err)
	}
	return n, nil
}

func recordsOf(rows []sqlc.VulnIgnore) []IgnoreRecord {
	out := make([]IgnoreRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, recordOf(r))
	}
	return out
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
