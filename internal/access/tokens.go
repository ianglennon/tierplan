// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// Limits of a personal API token (D-16).
const (
	// MaxLiveTokens is how many live tokens one owner may hold. A live token is
	// unrevoked and unexpired (AM-02).
	MaxLiveTokens = 50
	// MaxTokenName is the longest token name, in Unicode code points.
	MaxTokenName = 64
	// MaxTokenYears is how far ahead a custom expiry may lie. It keeps the instant well inside
	// the range UnixNano can store (it wraps after the year 2262).
	MaxTokenYears = 100
)

// The mode and scope every token of this phase carries. Write and
// environment-narrowed tokens are Phase 41's.
const (
	tokenModeRead     = "read"
	tokenEnvScopeAll  = "all"
	tokenNeverExpires = "never"
	tokenRevokeManual = "owner"
	tokenRevokeOwner  = "owner_deleted"
	tokenTimeLayout   = "2006-01-02T15:04:05Z07:00"
)

var (
	// ErrTokenNotFound is a token that is not one of the owner's unrevoked
	// tokens: unknown, already revoked, or another user's. The three look alike.
	ErrTokenNotFound = errors.New("access: no such token")
	// ErrTokenNameTaken is a name one of the owner's live tokens already has.
	ErrTokenNameTaken = errors.New("access: a live token already has that name")
	// ErrTokenName is a name that is empty after trimming or over 64 characters.
	ErrTokenName = errors.New("access: a token name is 1 to 64 characters")
	// ErrTokenExpiry is an expiry that is not in the future or lies more than MaxTokenYears ahead.
	ErrTokenExpiry = errors.New("access: a token's expiry must be in the future, within 100 years")
	// ErrTokenLimit is the owner already holding 50 live tokens; the error
	// returned is a TokenLimitError that carries the count.
	ErrTokenLimit = errors.New("access: the owner holds the most live tokens allowed")
)

// TokenLimitError is the refusal of a create past the cap. It matches
// ErrTokenLimit with errors.Is.
type TokenLimitError struct {
	// Live is how many live tokens the owner holds.
	Live int
}

// Error implements error.
func (e *TokenLimitError) Error() string {
	return fmt.Sprintf("access: the owner already holds %d live tokens, the most allowed", e.Live)
}

// Is makes errors.Is(err, ErrTokenLimit) true.
func (e *TokenLimitError) Is(target error) bool { return target == ErrTokenLimit }

// CreateTokenInput is what an owner chooses for a new token.
type CreateTokenInput struct {
	Name string
	// ExpiresAt is when the token ends; nil means never.
	ExpiresAt *time.Time
}

// TokenInfo is one token as the owner sees it. The secret is never part of it.
type TokenInfo struct {
	ID, Name, Hint, Mode, EnvScope string
	CreatedAt                      time.Time
	ExpiresAt, LastUsedAt          *time.Time
	LastUsedIP                     string
	// Expired is true when ExpiresAt is at or before the moment of the read.
	Expired bool
}

// CreateToken mints a read-only, all-environments personal token for ownerID and
// returns its description and the secret. The secret is shown this once: only its
// hash and hint are stored, and it is in no log or error (D-01, TOK-02). The name
// and cap checks run in the single-writer transaction, so concurrent creates
// cannot break either limit (D-16).
func (s *Service) CreateToken(ctx context.Context, actor audit.Actor, ownerID string, in CreateTokenInput, opts ...Option) (TokenInfo, string, error) {
	o := optionsOf(opts)
	name := strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(name); n < 1 || n > MaxTokenName {
		return TokenInfo{}, "", ErrTokenName
	}
	now := s.now()
	var expires sql.NullInt64
	expiresText := tokenNeverExpires
	if in.ExpiresAt != nil {
		if !in.ExpiresAt.After(now) || in.ExpiresAt.After(now.AddDate(MaxTokenYears, 0, 0)) {
			return TokenInfo{}, "", ErrTokenExpiry
		}
		expires = sql.NullInt64{Int64: in.ExpiresAt.UnixNano(), Valid: true}
		expiresText = in.ExpiresAt.UTC().Format(tokenTimeLayout)
	}
	secret, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: mint token: %w", err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: token id: %w", err)
	}
	hint := auth.TokenHint(secret)

	tx, err := s.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.Store.Q.WithTx(tx)

	owner, err := liveUserTx(ctx, q, ownerID)
	if err != nil {
		return TokenInfo{}, "", err
	}
	if owner.Disabled != 0 {
		return TokenInfo{}, "", ErrNotFound
	}
	liveAt := sql.NullInt64{Int64: now.UnixNano(), Valid: true}
	taken, err := q.LiveOwnerAPITokenNameTaken(ctx, sqlc.LiveOwnerAPITokenNameTakenParams{OwnerID: ownerID, Name: name, Now: liveAt})
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: check token name: %w", err)
	}
	if taken {
		return TokenInfo{}, "", ErrTokenNameTaken
	}
	live, err := q.CountLiveOwnerAPITokens(ctx, sqlc.CountLiveOwnerAPITokensParams{OwnerID: ownerID, Now: liveAt})
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: count tokens: %w", err)
	}
	if live >= MaxLiveTokens {
		return TokenInfo{}, "", &TokenLimitError{Live: int(live)}
	}
	if err := q.InsertAPIToken(ctx, sqlc.InsertAPITokenParams{
		ID: id.String(), OwnerID: ownerID, Name: name, Hash: auth.HashToken(secret), Hint: hint,
		Mode: tokenModeRead, EnvScope: tokenEnvScopeAll, CreatedAt: now.UnixNano(), CreatedBy: actor.ID, ExpiresAt: expires,
	}); err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: store token: %w", err)
	}
	if err := s.Audit.RecordTx(ctx, tx, audit.Entry{
		Actor: actor, Action: audit.ActionTokenCreated, TargetType: audit.TargetTypeAPIToken, TargetID: id.String(),
		Result: audit.ResultSuccess, IP: o.ip, UserAgent: o.userAgent,
		Details: map[string]string{
			"credential_id": id.String(), "owner_id": ownerID, "name": name, "mode": tokenModeRead,
			"env_scope": tokenEnvScopeAll, "expires_at": expiresText,
		},
	}); err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: audit token created: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: commit: %w", err)
	}
	info := TokenInfo{
		ID: id.String(), Name: name, Hint: hint, Mode: tokenModeRead, EnvScope: tokenEnvScopeAll,
		CreatedAt: now,
	}
	if in.ExpiresAt != nil {
		t := in.ExpiresAt.UTC()
		info.ExpiresAt = &t
	}
	return info, secret, nil
}

// ListTokens lists the owner's unrevoked tokens, newest first and by ID descending
// among tokens made at the same instant. Expired tokens stay listed, marked
// Expired; revoked ones are gone (TOK-03).
func (s *Service) ListTokens(ctx context.Context, ownerID string) ([]TokenInfo, error) {
	rows, err := s.Store.RQ.ListOwnerAPITokens(ctx, ownerID)
	if err != nil {
		return nil, fmt.Errorf("access: list tokens: %w", err)
	}
	now := s.now()
	out := make([]TokenInfo, 0, len(rows))
	for _, r := range rows {
		t := TokenInfo{
			ID: r.ID, Name: r.Name, Hint: r.Hint, Mode: r.Mode, EnvScope: r.EnvScope,
			CreatedAt: time.Unix(0, r.CreatedAt).UTC(), LastUsedIP: r.LastUsedIp,
		}
		if r.ExpiresAt.Valid {
			e := time.Unix(0, r.ExpiresAt.Int64).UTC()
			t.ExpiresAt = &e
			t.Expired = !e.After(now)
		}
		if r.LastUsedAt.Valid {
			u := time.Unix(0, r.LastUsedAt.Int64).UTC()
			t.LastUsedAt = &u
		}
		out = append(out, t)
	}
	return out, nil
}

// RevokeToken revokes one of the owner's unrevoked tokens. A token that is
// unknown, already revoked or somebody else's is ErrTokenNotFound and writes
// nothing (TOK-04).
func (s *Service) RevokeToken(ctx context.Context, actor audit.Actor, ownerID, tokenID string, opts ...Option) error {
	o := optionsOf(opts)
	tx, err := s.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("access: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.Store.Q.WithTx(tx)

	row, err := q.GetOwnerAPIToken(ctx, sqlc.GetOwnerAPITokenParams{ID: tokenID, OwnerID: ownerID})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTokenNotFound
	}
	if err != nil {
		return fmt.Errorf("access: read token: %w", err)
	}
	if err := s.revokeTokenTx(ctx, tx, q, actor, ownerID, row.ID, row.Name, tokenRevokeManual, o); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("access: commit: %w", err)
	}
	return nil
}

// revokeTokenTx marks one token revoked and records token.revoked, in the caller's
// transaction.
func (s *Service) revokeTokenTx(ctx context.Context, tx *sql.Tx, q *sqlc.Queries, actor audit.Actor, ownerID, tokenID, name, reason string, o options) error {
	n, err := q.RevokeAPIToken(ctx, sqlc.RevokeAPITokenParams{
		RevokedAt: sql.NullInt64{Int64: s.now().UnixNano(), Valid: true},
		RevokedBy: sql.NullString{String: actor.ID, Valid: true},
		ID:        tokenID,
	})
	if err != nil {
		return fmt.Errorf("access: revoke token: %w", err)
	}
	if n == 0 {
		return ErrTokenNotFound
	}
	if err := s.Audit.RecordTx(ctx, tx, audit.Entry{
		Actor: actor, Action: audit.ActionTokenRevoked, TargetType: audit.TargetTypeAPIToken, TargetID: tokenID,
		Result: audit.ResultSuccess, IP: o.ip, UserAgent: o.userAgent,
		Details: map[string]string{"credential_id": tokenID, "owner_id": ownerID, "name": name, "reason": reason},
	}); err != nil {
		return fmt.Errorf("access: audit token revoked: %w", err)
	}
	return nil
}

// revokeOwnerTokensTx revokes every unrevoked token of a user being deleted, one
// token.revoked entry each with reason owner_deleted, in the deletion's own
// transaction so a refused deletion revokes nothing (D-09).
func (s *Service) revokeOwnerTokensTx(ctx context.Context, tx *sql.Tx, q *sqlc.Queries, actor audit.Actor, ownerID string, o options) error {
	rows, err := q.ListUnrevokedAPITokensByOwner(ctx, ownerID)
	if err != nil {
		return fmt.Errorf("access: list owner tokens: %w", err)
	}
	for _, r := range rows {
		if err := s.revokeTokenTx(ctx, tx, q, actor, ownerID, r.ID, r.Name, tokenRevokeOwner, o); err != nil {
			return err
		}
	}
	return nil
}
