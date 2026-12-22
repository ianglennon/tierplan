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
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/rbac"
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

// The modes and environment scopes a token may carry (Phase 41 D-01, D-05), and the
// reasons a token is revoked.
const (
	// TokenModeRead and TokenModeWrite are the stored and the API's words for a token's mode.
	TokenModeRead  = "read"
	TokenModeWrite = "write"

	tokenEnvScopeAll    = "all"
	tokenEnvScopeListed = "listed"
	tokenNeverExpires   = "never"
	tokenRevokeManual   = "owner"
	tokenRevokeOwner    = "owner_deleted"
	tokenTimeLayout     = "2006-01-02T15:04:05Z07:00"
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
	// ErrTokenMode is a token mode that is neither read nor write (D-01).
	ErrTokenMode = errors.New("access: a token's mode is read or write")
	// ErrTokenEnvScope is an environment scope that is neither all nor listed (D-05).
	ErrTokenEnvScope = errors.New("access: a token's environment scope is all or listed")
	// ErrTokenEnvsRequired is a listed token that names no environment (D-05).
	ErrTokenEnvsRequired = errors.New("access: a listed token names at least one environment")
	// ErrTokenEnvsUnexpected is an all-environments token that names environments (D-05).
	ErrTokenEnvsUnexpected = errors.New("access: an all-environments token names no environments")
	// ErrTokenEnvNotFound is a listed environment that does not exist or that the
	// owner does not reach. The two look alike, so a create is no existence oracle (D-05).
	ErrTokenEnvNotFound = errors.New("access: no such environment")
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
	// Mode is "read" or "write". Empty means read; anything else is ErrTokenMode (D-01).
	Mode string
	// EnvScope is "all" or "listed". Empty means all; anything else is ErrTokenEnvScope (D-05).
	EnvScope string
	// EnvIDs are the environments of a listed token. A listed token needs at least
	// one and an all token takes none; repeated IDs count once. Every ID must name an
	// environment the owner reaches now (D-05).
	EnvIDs []string
}

// TokenEnv is one environment of a listed token as the owner sees it.
type TokenEnv struct {
	ID string
	// Name comes from the server: the owner may no longer see the environment.
	Name string
	// Reachable is whether the owner reaches the environment now. A token never
	// reaches more than its owner does, so an unreachable one is listed but inert (D-08).
	Reachable bool
}

// TokenInfo is one token as the owner sees it. The secret is never part of it.
type TokenInfo struct {
	ID, Name, Hint, Mode, EnvScope string
	CreatedAt                      time.Time
	ExpiresAt, LastUsedAt          *time.Time
	LastUsedIP                     string
	// Expired is true when ExpiresAt is at or before the moment of the read.
	Expired bool
	// Envs are the environments of a listed token, ordered by name. It is nil for
	// an all-environments token and non-nil, possibly empty, for a listed one.
	Envs []TokenEnv
	// PreviousUntil is when the previous secret of a rotation stops working. It is present only
	// while that secret still works, that is strictly after the moment of the read, and nil
	// otherwise (D-11, IN-02). The stored previous hash and hint stay in the row until the next
	// rotation: the audit of a refused old secret needs them (AM-05).
	PreviousUntil *time.Time
	// RevokedAt and RevokedByName are set only on a token somebody other than its owner revoked,
	// which a person's own list still shows (D-10, AM-01): when, and the revoker's username (empty
	// when no user matches the stored revoker). Nothing else about the revoker leaves the service.
	RevokedAt     *time.Time
	RevokedByName string
}

// CreateToken mints a personal token for ownerID and returns its description and
// the secret. The token is read-only and all-environments unless the input asks for
// write mode or a listed scope (D-01, D-05). The secret is shown this once: only its
// hash and hint are stored, and it is in no log or error (TOK-02). The name, cap and
// environment checks and every insert run in the single-writer transaction, so
// concurrent creates cannot break either limit (D-16) and a refusal leaves no row.
func (s *Service) CreateToken(ctx context.Context, actor audit.Actor, ownerID string, in CreateTokenInput, opts ...Option) (TokenInfo, string, error) {
	o := optionsOf(opts)
	name, mode, envScope, envIDs, err := checkCreateInput(in)
	if err != nil {
		return TokenInfo{}, "", err
	}
	now := s.now()
	expires, expiresText, err := tokenExpiry(in.ExpiresAt, now)
	if err != nil {
		return TokenInfo{}, "", err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: token id: %w", err)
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
	// The prefix follows the owner's stored kind, read in this transaction, so a secret that acts as a
	// service account is never minted for a human and the reverse (AM-05).
	secret, err := auth.NewToken(tokenPrefixOf(owner.Kind), rand.Reader)
	if err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: mint token: %w", err)
	}
	hint := auth.TokenHint(secret)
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
	envs, err := s.listedEnvsTx(ctx, q, ownerID, envIDs)
	if err != nil {
		return TokenInfo{}, "", err
	}
	if err := q.InsertAPIToken(ctx, sqlc.InsertAPITokenParams{
		ID: id.String(), OwnerID: ownerID, Name: name, Hash: auth.HashToken(secret), Hint: hint,
		Mode: mode, EnvScope: envScope, CreatedAt: now.UnixNano(), CreatedBy: actor.ID, ExpiresAt: expires,
	}); err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: store token: %w", err)
	}
	for _, e := range envs {
		if err := q.InsertAPITokenEnv(ctx, sqlc.InsertAPITokenEnvParams{TokenID: id.String(), EnvID: e.ID}); err != nil {
			return TokenInfo{}, "", fmt.Errorf("access: store token environment: %w", err)
		}
	}
	details := map[string]string{
		"credential_id": id.String(), "owner_id": ownerID, "name": name, "mode": mode,
		"env_scope": envScope, "env_count": strconv.Itoa(len(envs)), "expires_at": expiresText,
	}
	if envScope == tokenEnvScopeListed {
		// The writer may cut a long list; env_count stays whole (research Pitfall 8).
		details["env_ids"] = strings.Join(envIDs, ",")
	}
	addOwnerKind(details, owner.Kind)
	if err := s.Audit.RecordTx(ctx, tx, audit.Entry{
		Actor: actor, Action: audit.ActionTokenCreated, TargetType: audit.TargetTypeAPIToken, TargetID: id.String(),
		Result: audit.ResultSuccess, IP: o.ip, UserAgent: o.userAgent, Details: details,
	}); err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: audit token created: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return TokenInfo{}, "", fmt.Errorf("access: commit: %w", err)
	}
	info := TokenInfo{
		ID: id.String(), Name: name, Hint: hint, Mode: mode, EnvScope: envScope,
		CreatedAt: now, Envs: envs,
	}
	// The token is made and the secret is shown once, so a failed read here keeps the
	// environments checked in the transaction instead of failing the create.
	if got, err := s.tokenEnvsOne(ctx, s.Store.RQ, ownerID, info.ID, envScope); err == nil {
		info.Envs = got
	}
	if in.ExpiresAt != nil {
		t := in.ExpiresAt.UTC()
		info.ExpiresAt = &t
	}
	return info, secret, nil
}

// ownerForTokenChange reads the owner of a token about to be minted or replaced, inside the caller's write
// transaction. The owner must be a live account of the kind the call expects (ErrNotFound otherwise, AM-05).
// A disabled service account is ErrServiceAccountDisabled (D-14); a disabled human stays ErrNotFound, as
// in Phase 40, so the response does not say the person exists.
func ownerForTokenChange(ctx context.Context, q *sqlc.Queries, ownerID string, o options) (sqlc.User, error) {
	owner, err := liveAccountTx(ctx, q, ownerID, o.accountKind())
	if err != nil {
		return sqlc.User{}, err
	}
	if owner.Disabled != 0 {
		if owner.Kind == KindService {
			return sqlc.User{}, ErrServiceAccountDisabled
		}
		return sqlc.User{}, ErrNotFound
	}
	return owner, nil
}

// tokenPrefixOf is the secret prefix of a token owned by an account of this kind (D-19).
func tokenPrefixOf(kind string) string {
	if kind == KindService {
		return auth.PrefixService
	}
	return auth.PrefixPersonal
}

// addOwnerKind marks the audit details of a service account's token. A human's rows carry no owner_kind,
// so the Phase 40 rows are unchanged (D-22).
func addOwnerKind(details map[string]string, kind string) {
	if kind == KindService {
		details["owner_kind"] = KindService
	}
}

// checkCreateInput runs the checks of a create that need neither the store nor the owner, in the
// order a create reports them, and returns the stored forms: the trimmed name, the mode, the
// environment scope and the trimmed, de-duplicated environment IDs.
func checkCreateInput(in CreateTokenInput) (name, mode, envScope string, envIDs []string, err error) {
	name = strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(name); n < 1 || n > MaxTokenName {
		return "", "", "", nil, ErrTokenName
	}
	if mode, err = tokenModeOf(in.Mode); err != nil {
		return "", "", "", nil, err
	}
	if envScope, envIDs, err = tokenEnvsOf(in.EnvScope, in.EnvIDs); err != nil {
		return "", "", "", nil, err
	}
	return name, mode, envScope, envIDs, nil
}

// tokenExpiry checks an expiry against now (in the future, within MaxTokenYears) and returns the
// stored value and the text the audit row carries. Nil means never.
func tokenExpiry(at *time.Time, now time.Time) (sql.NullInt64, string, error) {
	if at == nil {
		return sql.NullInt64{}, tokenNeverExpires, nil
	}
	if !at.After(now) || at.After(now.AddDate(MaxTokenYears, 0, 0)) {
		return sql.NullInt64{}, "", ErrTokenExpiry
	}
	return sql.NullInt64{Int64: at.UnixNano(), Valid: true}, at.UTC().Format(tokenTimeLayout), nil
}

// ValidateCreateToken runs the checks of CreateToken that depend on the input alone: the name, the
// mode, the environment scope and list and the expiry. It reads nothing and writes nothing, and
// reports the same errors CreateToken would, so a caller can refuse a request that cannot succeed
// before it spends anything on it, such as a password attempt (IN-04). It does not look at the owner's
// tokens or environments: a name that is taken, the limit and an unknown environment are still found
// by CreateToken.
func (s *Service) ValidateCreateToken(in CreateTokenInput) error {
	if _, _, _, _, err := checkCreateInput(in); err != nil {
		return err
	}
	_, _, err := tokenExpiry(in.ExpiresAt, s.now())
	return err
}

// ValidateRotateToken is ValidateCreateToken for a rotation: the new expiry, which is all a rotation
// takes from its input.
func (s *Service) ValidateRotateToken(in RotateTokenInput) error {
	if in.KeepExpiry {
		// The current expiry is checked against the stored row by RotateToken.
		return nil
	}
	_, _, err := tokenExpiry(in.ExpiresAt, s.now())
	return err
}

// ValidateRotateTokenFor is ValidateRotateToken for a known token: when the request keeps the current
// expiry, the stored expiry must not have passed, the same answer RotateToken gives, so a handler can
// refuse before it asks for a password (D-16). A token that is unknown, revoked or another owner's is
// ErrTokenNotFound. When the request carries a new expiry the row is not read.
func (s *Service) ValidateRotateTokenFor(ctx context.Context, ownerID, tokenID string, in RotateTokenInput) error {
	if !in.KeepExpiry {
		return s.ValidateRotateToken(in)
	}
	row, err := s.Store.RQ.GetOwnerAPITokenForRotate(ctx, sqlc.GetOwnerAPITokenForRotateParams{ID: tokenID, OwnerID: ownerID})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTokenNotFound
	}
	if err != nil {
		return fmt.Errorf("access: read token: %w", err)
	}
	if row.ExpiresAt.Valid && s.now().UnixNano() >= row.ExpiresAt.Int64 {
		return ErrTokenExpiry
	}
	return nil
}

// tokenModeOf is the stored mode for a requested one: empty means read (D-01).
func tokenModeOf(mode string) (string, error) {
	switch mode {
	case "", TokenModeRead:
		return TokenModeRead, nil
	case TokenModeWrite:
		return TokenModeWrite, nil
	}
	return "", ErrTokenMode
}

// tokenEnvsOf validates the requested environment scope and list and returns the
// stored scope and the IDs, trimmed, de-duplicated and sorted. An empty ID is kept:
// it is not an environment, so the lookup refuses it as not found (D-05).
func tokenEnvsOf(scope string, ids []string) (string, []string, error) {
	switch scope {
	case "", tokenEnvScopeAll:
		if len(ids) > 0 {
			return "", nil, ErrTokenEnvsUnexpected
		}
		return tokenEnvScopeAll, nil, nil
	case tokenEnvScopeListed:
		if len(ids) == 0 {
			return "", nil, ErrTokenEnvsRequired
		}
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			out = append(out, strings.TrimSpace(id))
		}
		slices.Sort(out)
		return tokenEnvScopeListed, slices.Compact(out), nil
	}
	return "", nil, ErrTokenEnvScope
}

// listedEnvsTx resolves the environments of a listed token inside the create
// transaction: each must exist and be reached by the owner now. An unknown ID and an
// unseen one both give ErrTokenEnvNotFound. It returns them ordered by name, then ID.
// No IDs (an all token) is a nil result.
func (s *Service) listedEnvsTx(ctx context.Context, q *sqlc.Queries, ownerID string, ids []string) ([]TokenEnv, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	owned, err := s.Checker.AccessQ(ctx, q, ownerID)
	if err != nil {
		return nil, fmt.Errorf("access: read owner access: %w", err)
	}
	out := make([]TokenEnv, 0, len(ids))
	for _, id := range ids {
		env, err := q.GetEnvironment(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrTokenEnvNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("access: read environment: %w", err)
		}
		if owned.For(id).Role == rbac.RoleNone {
			return nil, ErrTokenEnvNotFound
		}
		out = append(out, TokenEnv{ID: id, Name: env.Name, Reachable: true})
	}
	sortTokenEnvs(out)
	return out, nil
}

// sortTokenEnvs orders environments by name, then ID.
func sortTokenEnvs(envs []TokenEnv) {
	slices.SortFunc(envs, func(a, b TokenEnv) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// ListTokens lists the owner's unrevoked tokens, newest first and by ID descending
// among tokens made at the same instant. Expired tokens stay listed, marked
// Expired (TOK-03). Revoked ones are gone, except for a person's list, which also
// returns the tokens somebody else revoked, after the live ones and with the latest
// revocation first (D-10, AM-01); a token the owner revoked is gone at once. A listed
// token carries its environments, ordered by name, each with whether the owner reaches it now (D-08).
//
// A call with ForServiceAccount never returns a revoked token: only admins read a service
// account's list, and every revoke of its tokens is by an admin, who finds them in the list
// of every token (AM-01).
func (s *Service) ListTokens(ctx context.Context, ownerID string, opts ...Option) ([]TokenInfo, error) {
	o := optionsOf(opts)
	// A disabled account still lists its tokens, so an admin can see and revoke them (D-14).
	if _, err := liveAccountTx(ctx, s.Store.RQ, ownerID, o.accountKind()); err != nil {
		return nil, err
	}
	var others int64
	if o.accountKind() == KindUser {
		others = 1
	}
	rows, err := s.Store.RQ.ListOwnerAPITokens(ctx, sqlc.ListOwnerAPITokensParams{OwnerID: ownerID, RevokedByOthers: others})
	if err != nil {
		return nil, fmt.Errorf("access: list tokens: %w", err)
	}
	var envs map[string][]TokenEnv
	if slices.ContainsFunc(rows, func(t sqlc.ListOwnerAPITokensRow) bool { return t.EnvScope == tokenEnvScopeListed }) {
		if envs, err = s.tokenEnvsByToken(ctx, s.Store.RQ, ownerID, "", others); err != nil {
			return nil, err
		}
	}
	now := s.now()
	out := make([]TokenInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, tokenInfoOfRow(r, envs, now))
	}
	return out, nil
}

// tokenInfoOfRow is how every result describes a token: the list row, with the environments of
// a listed token (non-nil, possibly empty) and the end of the previous secret's overlap while the
// overlap is still running at now.
func tokenInfoOfRow(r sqlc.ListOwnerAPITokensRow, envs map[string][]TokenEnv, now time.Time) TokenInfo {
	t := TokenInfo{
		ID: r.ID, Name: r.Name, Hint: r.Hint, Mode: r.Mode, EnvScope: r.EnvScope,
		CreatedAt: time.Unix(0, r.CreatedAt).UTC(), LastUsedIP: r.LastUsedIp,
	}
	if r.EnvScope == tokenEnvScopeListed {
		t.Envs = envs[r.ID]
		if t.Envs == nil {
			t.Envs = []TokenEnv{}
		}
	}
	revoked := r.RevokedAt.Valid
	if revoked {
		at := time.Unix(0, r.RevokedAt.Int64).UTC()
		t.RevokedAt, t.RevokedByName = &at, r.RevokedByName
	}
	if r.ExpiresAt.Valid {
		e := time.Unix(0, r.ExpiresAt.Int64).UTC()
		t.ExpiresAt = &e
		// A revoked token is not reported as expired (D-10).
		t.Expired = !revoked && !e.After(now)
	}
	if r.LastUsedAt.Valid {
		u := time.Unix(0, r.LastUsedAt.Int64).UTC()
		t.LastUsedAt = &u
	}
	if r.PrevExpiresAt.Valid && !revoked {
		// The half-open window of the bearer: the previous secret works while now is before this instant.
		if p := time.Unix(0, r.PrevExpiresAt.Int64).UTC(); p.After(now) {
			t.PreviousUntil = &p
		}
	}
	return t
}

// tokenEnvsByToken reads the environments of the owner's listed tokens once, or of one token
// when tokenID is set, and the owner's access once, through q, and groups the environments by
// token. The names come from the server; Reachable is the owner's role on the environment now,
// not at create time (D-08). revokedByOthers is the switch of ListOwnerAPITokens: 1 also reads the
// environments of tokens somebody else revoked.
func (s *Service) tokenEnvsByToken(ctx context.Context, q *sqlc.Queries, ownerID, tokenID string, revokedByOthers int64) (map[string][]TokenEnv, error) {
	rows, err := q.ListOwnerAPITokenEnvs(ctx, sqlc.ListOwnerAPITokenEnvsParams{OwnerID: ownerID, RevokedByOthers: revokedByOthers})
	if err != nil {
		return nil, fmt.Errorf("access: list token environments: %w", err)
	}
	owned, err := s.Checker.AccessQ(ctx, q, ownerID)
	if err != nil {
		return nil, fmt.Errorf("access: read owner access: %w", err)
	}
	out := make(map[string][]TokenEnv)
	for _, r := range rows {
		if tokenID != "" && r.TokenID != tokenID {
			continue
		}
		out[r.TokenID] = append(out[r.TokenID], TokenEnv{ID: r.EnvID, Name: r.Name, Reachable: owned.For(r.EnvID).Role != rbac.RoleNone})
	}
	return out, nil
}

// tokenEnvsOne is the environments of one token the way ListTokens fills them: nil for an
// all-environments token, non-nil and possibly empty for a listed one. It reads nothing for an
// all token.
func (s *Service) tokenEnvsOne(ctx context.Context, q *sqlc.Queries, ownerID, tokenID, envScope string) ([]TokenEnv, error) {
	if envScope != tokenEnvScopeListed {
		return nil, nil
	}
	m, err := s.tokenEnvsByToken(ctx, q, ownerID, tokenID, 0)
	if err != nil {
		return nil, err
	}
	if got := m[tokenID]; got != nil {
		return got, nil
	}
	return []TokenEnv{}, nil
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

	// Revoking works for a disabled account too (D-14); only the kind is checked (AM-05).
	if _, err := liveAccountTx(ctx, q, ownerID, o.accountKind()); err != nil {
		return err
	}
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
	details := map[string]string{"credential_id": tokenID, "owner_id": ownerID, "name": name, "reason": reason}
	// o carries the kind of owner the call was made for, which the callers have checked against the row.
	addOwnerKind(details, o.accountKind())
	if err := s.Audit.RecordTx(ctx, tx, audit.Entry{
		Actor: actor, Action: audit.ActionTokenRevoked, TargetType: audit.TargetTypeAPIToken, TargetID: tokenID,
		Result: audit.ResultSuccess, IP: o.ip, UserAgent: o.userAgent,
		Details: details,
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
