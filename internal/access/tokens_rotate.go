// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// TokenRotationOverlap is how long the previous secret of a rotated token keeps working, at most
// (Phase 41 D-11). It is a constant, not a setting, and it never outlasts the token's old expiry.
const TokenRotationOverlap = time.Hour

// tokenNow is what the audit row of a rotation says when no previous secret is kept.
const tokenNow = "now"

// RotateTokenInput is what an owner chooses when rotating a token. Name, mode and
// environments are not inputs: a rotation never changes them (D-10).
type RotateTokenInput struct {
	// ExpiresAt is the token's new expiry, checked as a create checks it (in the future,
	// within MaxTokenYears). Nil means never. It replaces the old expiry. It is ignored when
	// KeepExpiry is set.
	ExpiresAt *time.Time
	// KeepExpiry keeps the token's current expiry instead of setting ExpiresAt: the caller did
	// not choose one. A token whose current expiry has already passed cannot keep it, so
	// rotating it that way is ErrTokenExpiry; a token that never expires keeps never.
	KeepExpiry bool
	// StopPrevious ends the previous secret at once: no overlap is kept (D-10).
	StopPrevious bool
}

// RotateToken replaces the secret of one of the owner's unrevoked tokens in place and returns
// the token and the new secret, shown this once. The row, its ID, name, mode and environments
// stay; the old secret moves to the previous-secret columns and keeps working for at most
// TokenRotationOverlap and never past the token's old expiry (D-09, D-11). A second rotation
// inside an overlap replaces the previous secret. StopPrevious, and a token that has already
// expired, keep no previous secret (D-10).
//
// Rotating an expired token revives it, so it must pass what a create passes: no live token of
// the owner has its name (its own row excluded) and the owner holds fewer than MaxLiveTokens
// live tokens (research Pitfall 5). A live token needs neither check. A token that is unknown,
// revoked or another owner's is ErrTokenNotFound. Every check, the update and the audit row run
// in one write transaction, so a refusal writes nothing.
func (s *Service) RotateToken(ctx context.Context, actor audit.Actor, ownerID, tokenID string, in RotateTokenInput, opts ...Option) (TokenInfo, string, error) {
	o := optionsOf(opts)
	now := s.now()
	var (
		expires     sql.NullInt64
		expiresText string
		err         error
	)
	if !in.KeepExpiry {
		if expires, expiresText, err = tokenExpiry(in.ExpiresAt, now); err != nil {
			return TokenInfo{}, "", err
		}
	}

	tx, err := s.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.Store.Q.WithTx(tx)

	owner, err := ownerForTokenChange(ctx, q, ownerID, o)
	if err != nil {
		return TokenInfo{}, "", err
	}
	row, err := q.GetOwnerAPITokenForRotate(ctx, sqlc.GetOwnerAPITokenForRotateParams{ID: tokenID, OwnerID: ownerID})
	if errors.Is(err, sql.ErrNoRows) {
		return TokenInfo{}, "", ErrTokenNotFound
	}
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: read token: %w", err)
	}
	// The prefix follows the owner's stored kind, read above in this transaction (AM-05).
	secret, err := auth.NewToken(tokenPrefixOf(owner.Kind), rand.Reader)
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: mint token: %w", err)
	}
	hint := auth.TokenHint(secret)

	expired := row.ExpiresAt.Valid && now.UnixNano() >= row.ExpiresAt.Int64
	if in.KeepExpiry {
		// Keeping an expiry that has passed would revive the token already expired.
		if expired {
			return TokenInfo{}, "", ErrTokenExpiry
		}
		expires, expiresText = row.ExpiresAt, tokenNeverExpires
		if expires.Valid {
			expiresText = time.Unix(0, expires.Int64).UTC().Format(tokenTimeLayout)
		}
	}
	if expired {
		liveAt := sql.NullInt64{Int64: now.UnixNano(), Valid: true}
		taken, err := q.LiveOwnerAPITokenNameTakenExcept(ctx, sqlc.LiveOwnerAPITokenNameTakenExceptParams{
			OwnerID: ownerID, Name: row.Name, Now: liveAt, ExceptID: row.ID,
		})
		if err != nil {
			return TokenInfo{}, "", fmt.Errorf("access: check token name: %w", err)
		}
		if taken {
			return TokenInfo{}, "", ErrTokenNameTaken
		}
		// The expired token is not live, so it is not in this count.
		live, err := q.CountLiveOwnerAPITokens(ctx, sqlc.CountLiveOwnerAPITokensParams{OwnerID: ownerID, Now: liveAt})
		if err != nil {
			return TokenInfo{}, "", fmt.Errorf("access: count tokens: %w", err)
		}
		if live >= MaxLiveTokens {
			return TokenInfo{}, "", &TokenLimitError{Live: int(live)}
		}
	}

	// The previous secret: none for an expired token or a stop-now, else the current one until the
	// overlap ends, and never past the old expiry (RESEARCH A1).
	arg := sqlc.RotateAPITokenParams{
		Hash: auth.HashToken(secret), Hint: hint, ExpiresAt: expires, ID: row.ID, OwnerID: ownerID,
	}
	previousUntil := tokenNow
	if !expired && !in.StopPrevious {
		until := now.Add(TokenRotationOverlap).UnixNano()
		if row.ExpiresAt.Valid && row.ExpiresAt.Int64 < until {
			until = row.ExpiresAt.Int64
		}
		arg.PrevHash = row.Hash
		arg.PrevHint = sql.NullString{String: row.Hint, Valid: true}
		arg.PrevExpiresAt = sql.NullInt64{Int64: until, Valid: true}
		previousUntil = time.Unix(0, until).UTC().Format(tokenTimeLayout)
	}
	n, err := q.RotateAPIToken(ctx, arg)
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: rotate token: %w", err)
	}
	if n != 1 {
		return TokenInfo{}, "", ErrTokenNotFound
	}

	envIDs, err := q.ListAPITokenEnvIDs(ctx, row.ID)
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: read token environments: %w", err)
	}
	details := map[string]string{
		"credential_id": row.ID, "owner_id": ownerID, "name": row.Name, "mode": row.Mode,
		"env_scope": row.EnvScope, "env_count": strconv.Itoa(len(envIDs)),
		"expires_at": expiresText, "previous_until": previousUntil,
	}
	if row.EnvScope == tokenEnvScopeListed {
		// The writer may cut a long list; env_count stays whole (research Pitfall 8).
		details["env_ids"] = strings.Join(slices.Sorted(slices.Values(envIDs)), ",")
	}
	addOwnerKind(details, owner.Kind)
	if err := s.Audit.RecordTx(ctx, tx, audit.Entry{
		Actor: actor, Action: audit.ActionTokenRotated, TargetType: audit.TargetTypeAPIToken, TargetID: row.ID,
		Result: audit.ResultSuccess, IP: o.ip, UserAgent: o.userAgent, Details: details,
	}); err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: audit token rotated: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: commit: %w", err)
	}

	var expiresAt *time.Time
	if expires.Valid {
		t := time.Unix(0, expires.Int64).UTC()
		expiresAt = &t
	}
	return s.rotatedInfo(ctx, ownerID, row, hint, expiresAt, arg.PrevExpiresAt), secret, nil
}

// rotatedInfo describes a token just rotated the way ListTokens does, read after the commit. The
// secret is shown once, so a failed read falls back to what the transaction knew instead of
// failing a rotation that happened.
func (s *Service) rotatedInfo(ctx context.Context, ownerID string, row sqlc.GetOwnerAPITokenForRotateRow, hint string, expiresAt *time.Time, prevUntil sql.NullInt64) TokenInfo {
	if rows, err := s.Store.RQ.ListOwnerAPITokens(ctx, sqlc.ListOwnerAPITokensParams{OwnerID: ownerID}); err == nil {
		if i := slices.IndexFunc(rows, func(r sqlc.ListOwnerAPITokensRow) bool { return r.ID == row.ID }); i >= 0 {
			envs, err := s.tokenEnvsOne(ctx, s.Store.RQ, ownerID, row.ID, row.EnvScope)
			if err == nil {
				return tokenInfoOfRow(rows[i], map[string][]TokenEnv{row.ID: envs}, s.now())
			}
		}
	}
	info := TokenInfo{ID: row.ID, Name: row.Name, Hint: hint, Mode: row.Mode, EnvScope: row.EnvScope}
	if expiresAt != nil {
		t := expiresAt.UTC()
		info.ExpiresAt = &t
	}
	if prevUntil.Valid {
		p := time.Unix(0, prevUntil.Int64).UTC()
		info.PreviousUntil = &p
	}
	return info
}

// TokenMode returns the stored mode of one of the owner's unrevoked tokens, "read" or
// "write". The API reads it before it asks for a password, so the step a rotation needs
// follows the token and not the request (research Pitfall 10). A token that is unknown,
// revoked or another owner's is ErrTokenNotFound.
func (s *Service) TokenMode(ctx context.Context, ownerID, tokenID string) (string, error) {
	row, err := s.Store.RQ.GetOwnerAPITokenForRotate(ctx, sqlc.GetOwnerAPITokenForRotateParams{ID: tokenID, OwnerID: ownerID})
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrTokenNotFound
	}
	if err != nil {
		return "", fmt.Errorf("access: read token: %w", err)
	}
	return row.Mode, nil
}
