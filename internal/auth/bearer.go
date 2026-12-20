// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store"
)

// Refusal reasons of the bearer path. They are what the audit log records (D-06);
// the client sees one fixed answer whatever the reason.
const (
	ReasonInvalidFormat       = "invalid_format"
	ReasonUnknownToken        = "unknown_token"
	ReasonTokenRevoked        = "token_revoked"
	ReasonTokenExpired        = "token_expired"
	ReasonOwnerDisabled       = "owner_disabled"
	ReasonUnsupportedScope    = "unsupported_scope"
	ReasonAmbiguousCredential = "ambiguous_credential"
	ReasonRateLimited         = "rate_limited"
	// ReasonTokenRotated is the refusal of the previous secret of a rotated token, presented at or after
	// the end of its overlap (D-13). The client sees the same 401 as for any bad token.
	ReasonTokenRotated = "rotated"
	// ReasonTokensDisabled is the refusal while the server-wide switch is off (D-11).
	ReasonTokensDisabled = "api_tokens_disabled" //nolint:gosec // G101: a refusal reason, not a credential
)

// InvalidTokenType and InvalidTokenDetail are what every refused bearer is
// answered with, so a refusal never says why (D-06). A wait on a job that ends
// because its token was revoked repeats them. TokensDisabledDetail is the words of
// the refusal while the server-wide switch is off.
const (
	InvalidTokenType     = "invalid_token"
	InvalidTokenDetail   = "The API token is not valid."
	TokensDisabledDetail = "API tokens are turned off on this server." //nolint:gosec // G101: the words of a refusal, not a credential
)

// BearerOptions are the optional parts of a Bearer. Every field may be left zero:
// later plans add a rate limiter, a usage recorder, an enable switch, an audit
// writer and a logger, each nil-safe, so a Bearer built with no options works.
type BearerOptions struct {
	// Now is the clock tokens expire by. A nil Now means time.Now.
	Now func() time.Time
	// Limiter bounds the failed attempts of one client address (D-12). A nil
	// Limiter means no limit.
	Limiter *IPLimiter
	// Usage records each accepted token's last use in memory (D-13). A nil Usage
	// records nothing.
	Usage *TokenUsage
	// Enabled reports the server-wide API token switch (D-11), read on every request
	// and every recheck. A nil Enabled means on.
	Enabled func() bool
	// Audit receives the token.used row of a token's first use from an address in
	// an hour (D-14). A nil Audit records nothing.
	Audit AuditRecorder
	// Log reports an audit write that failed. A nil Log means slog.Default.
	Log *slog.Logger
}

// Bearer authenticates a personal API token (Phase 40). It reads the token and its
// owner in one read-pool query per request, caches nothing and never writes, so a
// revocation or a disabled owner takes effect on the next request (D-07).
type Bearer struct {
	st      *store.Store
	now     func() time.Time
	limiter *IPLimiter
	usage   *TokenUsage
	enabled func() bool
	audit   AuditRecorder
	log     *slog.Logger

	// expiredMu guards expired, the tokens whose expiry was already audited. It is
	// in memory only, so a restart may write one more row for the same token (AM-03).
	expiredMu sync.Mutex
	expired   map[string]struct{}
}

// NewBearer builds a Bearer over st.
func NewBearer(st *store.Store, o BearerOptions) *Bearer {
	b := &Bearer{st: st, now: o.Now, limiter: o.Limiter, usage: o.Usage, enabled: o.Enabled, audit: o.Audit, log: o.Log, expired: map[string]struct{}{}}
	if b.now == nil {
		b.now = time.Now
	}
	if b.log == nil {
		b.log = slog.Default()
	}
	return b
}

// invalidToken builds the one refusal of the bearer path: 401 invalid_token, a
// fixed detail and a WWW-Authenticate challenge, with the real cause in Reason for
// the audit. tokenID is the row that matched, "" when none did.
func invalidToken(reason, tokenID string) *httpx.AuthRefusal {
	details := map[string]string{"via": "bearer"}
	if tokenID != "" {
		details["credential_id"] = tokenID
	}
	challenge := http.Header{}
	challenge.Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	return &httpx.AuthRefusal{
		Status:  http.StatusUnauthorized,
		Type:    InvalidTokenType,
		Reason:  reason,
		Detail:  InvalidTokenDetail,
		Header:  challenge,
		Details: details,
	}
}

// Authenticate resolves raw, the credential of a request's Authorization header,
// to the token's owner narrowed by the token's scope. A credential that cannot be
// accepted is a *httpx.AuthRefusal; any other error is a failed lookup.
//
// The principal is the owner (Type user, ID the owner's user ID) with a Token
// scope and no SessionIDHash, so the Checker applies the owner's current access
// narrowed by the scope (D-07).
//
// A rotated token has two secrets for its overlap, the current one and the previous
// one (D-09). Which of them matched never changes the scope or the principal; it only
// decides whether the previous-secret refusal applies and how the use is audited.
func (b *Bearer) Authenticate(r *http.Request, raw string) (*rbac.Principal, error) {
	// The switch is the first check: while it is off nothing is looked up and no
	// rate-limit budget is peeked or spent (D-11).
	if !b.on() {
		return nil, tokensDisabled()
	}
	ip := httpx.ClientIP(r.Context())
	if b.limiter != nil {
		if limited, wait := b.limiter.Exhausted(ip); limited {
			return nil, rateLimited(wait)
		}
	}
	p, viaPrevious, ownerKind, err := b.authenticate(r, raw)
	if err == nil && p != nil && p.Token != nil && b.usage != nil {
		// Success only: a refusal never touches usage. This is a map update, not a write (D-13).
		// A use that opens a new window for this token and address is the one that is audited (D-14).
		// A use of the previous secret has a window of its own, so a recent use of the current secret
		// never hides it, and both feed the one last_used_at (research Pitfall 9).
		touch := b.usage.Touch
		if viaPrevious {
			touch = b.usage.TouchPrevious
		}
		if touch(p.Token.ID, ip, b.now()) {
			b.recordUsed(r, p, ip, viaPrevious, ownerKind)
		}
	}
	if b.limiter != nil {
		var ref *httpx.AuthRefusal
		if errors.As(err, &ref) && countsAsFailure(ref.Reason) {
			b.limiter.Allow(ip)
		}
	}
	return p, err
}

// recordUsed writes the token.used row of a use that opened a window; a use of the
// previous secret of a rotated token carries previous=true (D-13). It is best
// effort: a failed write is logged, with no token value, and the request goes on
// (research A6). The row names the owner kind only for a service account, so an
// admin can tell automation traffic from a person's (D-22).
func (b *Bearer) recordUsed(r *http.Request, p *rbac.Principal, ip string, viaPrevious bool, ownerKind string) {
	if b.audit == nil {
		return
	}
	details := map[string]string{"credential_id": p.Token.ID, "via": "bearer"}
	if viaPrevious {
		details["previous"] = "true"
	}
	if ownerKind == kindService {
		details["owner_kind"] = "service"
	}
	err := b.audit.Record(r.Context(), audit.Entry{
		Actor:      p.AuditActor(),
		Action:     audit.ActionTokenUsed,
		TargetType: audit.TargetTypeAPIToken,
		TargetID:   p.Token.ID,
		Result:     audit.ResultSuccess,
		IP:         ip,
		UserAgent:  r.UserAgent(),
		Details:    details,
	})
	if err != nil {
		b.log.Error("could not audit a token use", "error", err, "credential_id", p.Token.ID)
	}
}

// recordExpired writes the token.expired row of a token's first refused use after its
// expiry, once per token per process (AM-03). The token is marked first, so concurrent
// refusals write one row; a failed write is logged and not retried.
func (b *Bearer) recordExpired(r *http.Request, tokenID, ownerID, ownerKind string, expiresAtNano int64) {
	if b.audit == nil {
		return
	}
	b.expiredMu.Lock()
	_, done := b.expired[tokenID]
	b.expired[tokenID] = struct{}{}
	b.expiredMu.Unlock()
	if done {
		return
	}
	details := map[string]string{
		"credential_id": tokenID,
		"owner_id":      ownerID,
		"expires_at":    time.Unix(0, expiresAtNano).UTC().Format(time.RFC3339),
	}
	if ownerKind == kindService { // D-22: a human's row has no owner_kind key
		details["owner_kind"] = "service"
	}
	err := b.audit.Record(r.Context(), audit.Entry{
		Actor:      audit.SystemAPITokens,
		Action:     audit.ActionTokenExpired,
		TargetType: audit.TargetTypeAPIToken,
		TargetID:   tokenID,
		Result:     audit.ResultDenied,
		IP:         httpx.ClientIP(r.Context()),
		UserAgent:  r.UserAgent(),
		Details:    details,
	})
	if err != nil {
		b.log.Error("could not audit a token expiry", "error", err, "credential_id", tokenID)
	}
}

// on reports whether the server-wide switch lets tokens work.
func (b *Bearer) on() bool { return b.enabled == nil || b.enabled() }

// tokensDisabled is the refusal while the switch is off: 403 api_tokens_disabled.
// Unlike the 401 of a bad token it says why, because it is the same for every
// token and so tells a caller nothing about any one of them.
func tokensDisabled() *httpx.AuthRefusal {
	return &httpx.AuthRefusal{
		Status:  http.StatusForbidden,
		Type:    ReasonTokensDisabled,
		Reason:  ReasonTokensDisabled,
		Detail:  TokensDisabledDetail,
		Details: map[string]string{"via": "bearer"},
	}
}

// countsAsFailure reports whether a refusal with this reason spends the address's
// failure budget. A disabled owner does not: the token was right, the account is
// the cause (research A5).
func countsAsFailure(reason string) bool {
	switch reason {
	case ReasonInvalidFormat, ReasonUnknownToken, ReasonTokenRevoked, ReasonTokenExpired, ReasonUnsupportedScope, ReasonTokenRotated:
		return true
	}
	return false
}

// rateLimited is the refusal of an address that has used up its failed attempts:
// 429 with Retry-After in whole seconds, rounded up, at least 1.
func rateLimited(wait time.Duration) *httpx.AuthRefusal {
	secs := int64((wait + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	h := http.Header{}
	h.Set("Retry-After", strconv.FormatInt(secs, 10))
	return &httpx.AuthRefusal{
		Status:  http.StatusTooManyRequests,
		Type:    "rate_limited",
		Reason:  ReasonRateLimited,
		Detail:  "Too many failed token attempts from this address. Try again later.",
		Header:  h,
		Details: map[string]string{"via": "bearer"},
	}
}

// authenticate resolves raw to a principal and reports whether the previous secret of a
// rotated token matched. The flag stays here and in Authenticate: it never travels on
// rbac.TokenScope (research Pitfall 9). The principal carries only the hash of the secret
// presented, as an opaque value that Recheck alone reads (WR-01).
func (b *Bearer) authenticate(r *http.Request, raw string) (*rbac.Principal, bool, string, error) {
	if err := CheckToken(raw); err != nil {
		return nil, false, "", invalidToken(ReasonInvalidFormat, "")
	}
	hash := HashToken(raw)
	row, err := b.st.RQ.GetAPITokenForAuth(r.Context(), hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, "", invalidToken(ReasonUnknownToken, "")
	}
	if err != nil {
		return nil, false, "", fmt.Errorf("auth: look up api token: %w", err)
	}
	// Both columns are always compared, so which one matched (or that neither did) is not told by timing (D-09).
	cur := subtle.ConstantTimeCompare(row.Hash, hash)
	prev := subtle.ConstantTimeCompare(row.PrevHash, hash)
	if cur != 1 && prev != 1 {
		return nil, false, "", invalidToken(ReasonUnknownToken, "")
	}
	viaPrevious := prev == 1
	state := tokenState(row)
	// The token's own state applies to both secrets, in the Phase 40 order, before the overlap is looked at.
	if reason := b.stateRefusal(state); reason != "" {
		if reason == ReasonTokenExpired {
			b.recordExpired(r, row.ID, row.OwnerID, row.Kind, row.ExpiresAt.Int64)
		}
		return nil, false, "", invalidToken(reason, row.ID)
	}
	// The scope is built once, here. A mode or environment scope this build does not know is refused (fail
	// closed), and a scope is never wider than the row (scopeOf).
	scope, ok := scopeOf(state, nil)
	if !ok {
		return nil, false, "", invalidToken(ReasonUnsupportedScope, row.ID)
	}
	// The previous secret works while now is strictly before prev_expires_at: the window is half-open (D-09).
	if viaPrevious && !b.previousWorks(state) {
		return nil, false, "", invalidToken(ReasonTokenRotated, row.ID)
	}
	// A listed token's environments are read in this request, so a deleted environment
	// drops out at once (D-05). A failed read is a lookup error, never an All scope.
	if state.EnvScope == envScopeListed {
		envs, envErr := b.st.RQ.ListAPITokenEnvIDs(r.Context(), row.ID)
		if envErr != nil {
			return nil, false, "", fmt.Errorf("auth: read api token environments: %w", envErr)
		}
		scope.Envs = append([]string{}, envs...)
	}
	return &rbac.Principal{
		Type:  rbac.PrincipalUser,
		ID:    row.OwnerID,
		Name:  row.Username,
		Token: scope,
		// The hash of the secret that opened the request, for the recheck of a stream (WR-01).
		TokenSecretHash: hash,
	}, viaPrevious, row.Kind, nil
}

// previousWorks reports whether the previous secret of the token in state s is still inside its overlap.
// The window is half-open: it works while now is strictly before prev_expires_at (D-09).
func (b *Bearer) previousWorks(s tokenState) bool {
	return len(s.PrevHash) > 0 && s.PrevExpiresAt.Valid && b.now().UTC().UnixNano() < s.PrevExpiresAt.Int64
}

// secretWorks reports whether the secret whose hash is h still works for the token in state s: it is
// the current secret, or it is the previous secret and its overlap has not ended. Both columns are
// always compared, in constant time. An empty h matches nothing.
func (b *Bearer) secretWorks(s tokenState, h []byte) bool {
	if len(h) == 0 {
		return false
	}
	cur := subtle.ConstantTimeCompare(s.Hash, h)
	prev := subtle.ConstantTimeCompare(s.PrevHash, h)
	return cur == 1 || (prev == 1 && b.previousWorks(s))
}

// Recheck reports whether the token behind p is still valid: the row exists, it is
// not revoked or expired, it belongs to p's user, the owner is neither disabled nor
// deleted, the scope is still one this build honours and the secret p was opened with
// still works (D-10, WR-01). A stream opened with a secret that has since been retired,
// by the end of the overlap, by "stop the old secret now" or by a later rotation, ends at
// its next recheck, so a leaked secret does not outlive the owner's answer to it. A
// rotation moves the secret a stream was opened with to the previous slot, so such a
// stream keeps running through the overlap and ends at the first recheck after it; a
// stream opened with the new secret is unaffected. Like the session Recheck it
// never writes, so an open stream cannot keep a token alive.
func (b *Bearer) Recheck(ctx context.Context, p *rbac.Principal) (bool, error) {
	if p == nil || p.Token == nil || !b.on() {
		return false, nil
	}
	row, err := b.st.RQ.GetAPITokenForRecheck(ctx, p.Token.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("auth: recheck api token: %w", err)
	}
	if row.OwnerID != p.ID {
		return false, nil
	}
	state := tokenState(row)
	if b.refusal(state) != "" {
		return false, nil
	}
	return b.secretWorks(state, p.TokenSecretHash), nil
}

// tokenState is the part of a token row and its owner that decides whether the
// token may be used. Both lookups return it in the same columns.
type tokenState struct {
	ID        string
	OwnerID   string
	Hash      []byte
	Mode      string
	EnvScope  string
	ExpiresAt sql.NullInt64
	RevokedAt sql.NullInt64
	// PrevHash and PrevExpiresAt are the previous secret of a rotated token and the instant its overlap
	// ends (D-09). The recheck compares the hash a stream was opened with against both (WR-01).
	PrevHash      []byte
	PrevExpiresAt sql.NullInt64
	Username      string
	Disabled      int64
	DeletedAt     sql.NullInt64
	// Kind is the owner's users.kind. It is last because both query row types convert to
	// tokenState and the fields must equal the select list in order.
	Kind string
}

// The stored strings of a token's mode and environment scope (migration 00054).
const (
	modeRead       = "read"
	modeWrite      = "write"
	envScopeAll    = "all"
	envScopeListed = "listed"
)

// scopeOf is the scope the row's mode and env_scope store, with envs as the
// environments of a listed token (nil or empty for none, which holds nothing). It
// reports false for a mode or environment scope this build does not know, and never
// builds a scope wider than the row: a read row is never write, a listed row is
// never All. The scope carries no ID.
func scopeOf(s tokenState, envs []string) (*rbac.TokenScope, bool) {
	scope := &rbac.TokenScope{ID: s.ID}
	switch s.Mode {
	case modeRead:
		scope.Mode = rbac.TokenModeRead
	case modeWrite:
		scope.Mode = rbac.TokenModeWrite
	default:
		return nil, false
	}
	switch s.EnvScope {
	case envScopeAll:
		scope.EnvScope = rbac.TokenEnvsAll
	case envScopeListed:
		scope.EnvScope = rbac.TokenEnvsListed
		scope.Envs = append([]string{}, envs...)
	default:
		return nil, false
	}
	return scope, true
}

// stateRefusal is the reason the token's own state turns it away now, "" when it does not: revoked,
// expired or an owner who is disabled or deleted. A token that expires at exactly now is expired
// (TOK-03).
func (b *Bearer) stateRefusal(s tokenState) string {
	now := b.now().UTC().UnixNano()
	switch {
	case s.RevokedAt.Valid:
		return ReasonTokenRevoked
	case s.ExpiresAt.Valid && now >= s.ExpiresAt.Int64:
		return ReasonTokenExpired
	case s.Disabled != 0 || s.DeletedAt.Valid:
		return ReasonOwnerDisabled
	}
	return ""
}

// refusal is the reason a token in state s is not accepted now, "" when it is: its own state, then a
// mode or environment scope this build does not know, which is refused (fail closed), so a token can
// never act with more than it was understood to have. Read and write, all and listed, are known. The
// recheck of a stream uses it; authenticate builds the scope itself, once.
func (b *Bearer) refusal(s tokenState) string {
	if reason := b.stateRefusal(s); reason != "" {
		return reason
	}
	if _, ok := scopeOf(s, nil); !ok {
		return ReasonUnsupportedScope
	}
	return ""
}
