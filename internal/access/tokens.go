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
)

// The mode and scope every token of this phase carries. Write and
// environment-narrowed tokens are Phase 41's.
const (
	tokenModeRead     = "read"
	tokenEnvScopeAll  = "all"
	tokenNeverExpires = "never"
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
	// ErrTokenExpiry is an expiry that is not in the future.
	ErrTokenExpiry = errors.New("access: a token's expiry must be in the future")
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
		if !in.ExpiresAt.After(now) {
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
		Actor: actor, Action: audit.ActionTokenCreated, TargetType: "user", TargetID: ownerID,
		Result: audit.ResultSuccess, IP: o.ip, UserAgent: o.userAgent,
		Details: map[string]string{
			"credential_id": id.String(), "name": name, "mode": tokenModeRead,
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
