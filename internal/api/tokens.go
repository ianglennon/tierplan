// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// Problem types of the personal-token routes. The SPA maps each to its copy.
const (
	// problemTokenNotFound is a token that is not one of the caller's unrevoked tokens.
	problemTokenNotFound = "token_not_found"
	// problemTokenNameTaken is a name one of the caller's live tokens already has.
	problemTokenNameTaken = "token_name_taken"
	// problemTokenLimit is the caller already holding the most live tokens allowed.
	problemTokenLimit = "token_limit"
	// problemTokensDisabled is a create while the API-token switch is off.
	problemTokensDisabled = "api_tokens_disabled" //nolint:gosec // G101: a problem type, not a credential
	// problemTokenName is a name that is empty or too long.
	problemTokenName = "invalid_token_name"
	// problemTokenExpiry is an expiry that is not in the future.
	problemTokenExpiry = "invalid_token_expiry"
)

// Field problem codes of the environment fields of a create. None names the ID or says
// whether the environment exists.
const (
	// codeEnvNotFound is an ID that names no environment the caller can see: unknown and
	// unseen look alike, so the create is no existence oracle (D-05).
	codeEnvNotFound = "env_not_found"
	// codeEnvsRequired is a listed token that names no environment.
	codeEnvsRequired = "envs_required"
	// codeEnvsNotAllowed is an all-environments token that names environments.
	codeEnvsNotAllowed = "envs_not_allowed"
	// maxTokenEnvIDLen is the longest environment ID a create reads; a longer one names nothing.
	maxTokenEnvIDLen = 64
)

// TokenBody is one personal API token as its owner sees it. The secret and its hash
// never appear: only the create response carries the secret, once.
type TokenBody struct {
	ID         string     `json:"id" doc:"The token's ID, to revoke it by"`
	Name       string     `json:"name" doc:"The name the owner gave the token"`
	Hint       string     `json:"hint" doc:"The token's prefix and last four characters, to recognise it by"`
	Mode       string     `json:"mode" doc:"What the token may do: read or write"`
	EnvScope   string     `json:"envScope" doc:"Which environments the token reaches: all or listed"`
	CreatedAt  time.Time  `json:"createdAt" doc:"When the token was created"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty" doc:"When the token stops working; absent when it never expires"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty" doc:"When the token last authenticated a request; absent when it never has"`
	LastUsedIP string     `json:"lastUsedIp,omitempty" doc:"The address of that request; absent when the token was never used"`
	Expired    bool       `json:"expired" doc:"True when the token's expiry has passed"`
	// Envs is present for a listed token only. omitzero, not omitempty, keeps a listed token whose
	// environments were all deleted showing [] while an all-environments token has no key.
	Envs          []TokenEnvBody `json:"envs,omitzero" doc:"The environments of a listed token, ordered by name; [] when all of them were deleted. Absent for a token that reaches every environment"`
	PreviousUntil *time.Time     `json:"previousUntil,omitempty" doc:"When the previous secret of a rotation stops working; present while the previous secret still works, absent once its overlap has ended or when it was stopped at once"`
	RevokedAt     *time.Time     `json:"revokedAt,omitempty" doc:"When somebody other than you revoked the token. Present only in GET /api/me/tokens, for a token an admin revoked; absent for a live token"`
	RevokedBy     string         `json:"revokedBy,omitempty" doc:"The username of whoever revoked the token. Present only together with revokedAt; absent when that user is no longer known"`
}

// TokenEnvBody is one environment of a listed token.
type TokenEnvBody struct {
	ID        string `json:"id" doc:"The environment's ID"`
	Name      string `json:"name" doc:"The environment's name, as the server holds it, even when you can no longer see the environment"`
	Reachable bool   `json:"reachable" doc:"Whether you can reach the environment now. A token never reaches more than its owner, so an unreachable environment stays listed but the token gets nothing from it until the role returns"`
}

// TokensBody is the owner's tokens and the instance switch.
type TokensBody struct {
	Tokens           []TokenBody `json:"tokens" doc:"The caller's live tokens, newest first, and then, in the personal list, the tokens somebody else revoked, latest revocation first; they stay for 90 days. Expired ones stay listed"`
	APITokensEnabled bool        `json:"apiTokensEnabled" doc:"Whether API tokens are on for this instance. While off, no token authenticates and none can be created"`
	// APITokenWritesEnabled is the dialog-level switch: while off, a write token still authenticates but acts as read-only.
	APITokenWritesEnabled bool `json:"apiTokenWritesEnabled" doc:"Whether write tokens are on for this instance. While off, a write token acts as read-only (its writes are refused with 403 api_writes_disabled) and no write token can be created or rotated; read tokens are not affected"`
	// RotationOverlapSeconds is the server's own constant, so the rotate form never guesses it.
	RotationOverlapSeconds int `json:"rotationOverlapSeconds" doc:"How many seconds the previous secret of a rotated token keeps working, at most: it never outlasts the token's old expiry. A rotation that asks to stop the old secret keeps none"`
}

// TokensOutput wraps TokensBody for huma.
type TokensOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         TokensBody
}

// CreateTokenBody is what the owner chooses for a new token.
type CreateTokenBody struct {
	Name      string     `json:"name" maxLength:"256" doc:"A name for the token, 1 to 64 characters after trimming, unique among the caller's live tokens"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty" nullable:"true" doc:"RFC 3339; null or absent means the token never expires. It must be in the future and within 100 years"`
	Mode      string     `json:"mode,omitempty" enum:"read,write" doc:"read (the default) or write. A write token needs currentPassword"`
	// CurrentPassword has no maxLength tag: the schema's refusal would echo the value, so the handler checks the length instead.
	CurrentPassword string `json:"currentPassword,omitempty" doc:"Your current password, needed only for mode write; at most 1024 characters"`
	EnvScope        string `json:"envScope,omitempty" enum:"all,listed" doc:"all (the default): every environment you can see, including ones added later; listed: only envIds"`
	// EnvIDs has no per-item maxLength tag: the schema's refusal would echo the value, so the handler treats a long ID as unknown.
	EnvIDs []string `json:"envIds,omitempty" maxItems:"100" doc:"The environments of a listed token: 1 to 100 IDs of environments you can see now. Each ID is at most 64 characters; a longer one is env_not_found"`
}

// CreateTokenInput is the create request.
type CreateTokenInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      CreateTokenBody
}

// CreatedTokenBody is the new token and its secret.
type CreatedTokenBody struct {
	Token  TokenBody `json:"token" doc:"The new token"`
	Secret string    `json:"secret" doc:"The token's secret. It is shown this once and cannot be read again"`
}

// CreatedTokenOutput wraps CreatedTokenBody for huma.
type CreatedTokenOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         CreatedTokenBody
}

// RevokeTokenInput names one of the caller's own tokens.
type RevokeTokenInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	ID        string `path:"id" maxLength:"64" doc:"The token's ID, as the token list gives it"`
}

// ExpiryChoice is the expiresAt of a rotate body: a moment, or an explicit null for never. Unlike a
// *time.Time it remembers whether the key was in the body at all, so a body that leaves it out (keep
// the current expiry) is told apart from one that says null (never expires) (IN-01).
type ExpiryChoice struct {
	// Present is true when the key was in the body, null or not.
	Present bool
	// At is the chosen moment; nil means never.
	At *time.Time
}

// UnmarshalJSON runs only for a key that is in the body, and also for null.
func (e *ExpiryChoice) UnmarshalJSON(b []byte) error {
	e.Present = true
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		e.At = nil
		return nil
	}
	var t time.Time
	if err := json.Unmarshal(b, &t); err != nil {
		return err
	}
	e.At = &t
	return nil
}

// MarshalJSON writes the moment, or null for never.
func (e ExpiryChoice) MarshalJSON() ([]byte, error) {
	if e.At == nil {
		return []byte("null"), nil
	}
	return json.Marshal(e.At)
}

// Schema implements huma.SchemaProvider: an RFC 3339 date-time or null.
func (ExpiryChoice) Schema(_ huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeString, Format: "date-time", Nullable: true}
}

// RotateMyTokenBody is what the owner chooses when rotating a token. The name, mode and environments
// never change.
type RotateMyTokenBody struct {
	ExpiresAt    ExpiryChoice `json:"expiresAt" required:"false" doc:"The token's new expiry as RFC 3339, or null for a token that never expires. It must be in the future and within 100 years, and it replaces the old expiry. Leave it out to keep the token's current expiry; a token whose expiry has already passed must be given a new one (422 invalid_token_expiry)"`
	StopPrevious bool         `json:"stopPrevious,omitempty" doc:"true to stop the old secret at once; otherwise it keeps working for 1 hour, or until the token's old expiry if that comes first"`
	// CurrentPassword has no maxLength tag: the schema's refusal would echo the value, so the handler checks the length instead.
	CurrentPassword string `json:"currentPassword,omitempty" doc:"Your current password, needed only for a read-write token; at most 1024 characters"`
}

// RotateMyTokenInput is the rotate request.
type RotateMyTokenInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	ID        string `path:"id" maxLength:"64" doc:"The token's ID, as the token list gives it"`
	Body      RotateMyTokenBody
}

// RotatedMyTokenBody is the rotated token and its new secret.
type RotatedMyTokenBody struct {
	Token         TokenBody  `json:"token" doc:"The token, with its new hint"`
	Secret        string     `json:"secret" doc:"The token's new secret. It is shown this once and cannot be read again"`
	PreviousUntil *time.Time `json:"previousUntil,omitempty" doc:"When the old secret stops working; absent when it stopped at once"`
}

// RotatedMyTokenOutput wraps RotatedMyTokenBody for huma.
type RotatedMyTokenOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         RotatedMyTokenBody
}

// envIDsRead passes the IDs on, with an over-long one made empty: an empty ID names no
// environment, so the create refuses it as env_not_found and the answer never carries it.
func envIDsRead(ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		if len(id) <= maxTokenEnvIDLen {
			out[i] = id
		}
	}
	return out
}

func tokenBody(t access.TokenInfo) TokenBody {
	b := TokenBody{
		ID: t.ID, Name: t.Name, Hint: t.Hint, Mode: t.Mode, EnvScope: t.EnvScope,
		CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, LastUsedAt: t.LastUsedAt, LastUsedIP: t.LastUsedIP,
		Expired: t.Expired, PreviousUntil: t.PreviousUntil,
		RevokedAt: t.RevokedAt, RevokedBy: t.RevokedByName,
	}
	if t.Envs != nil {
		b.Envs = make([]TokenEnvBody, 0, len(t.Envs))
		for _, e := range t.Envs {
			b.Envs = append(b.Envs, TokenEnvBody{ID: e.ID, Name: e.Name, Reachable: e.Reachable})
		}
	}
	return b
}

// tokenError answers the errors the token routes share. It never includes the input.
func tokenError(d AccessDeps, op string, err error) error {
	var limit *access.TokenLimitError
	switch {
	case errors.Is(err, access.ErrTokenNotFound):
		return httpx.Problem(http.StatusNotFound, problemTokenNotFound, "That token doesn't exist or has already been revoked.")
	case errors.Is(err, access.ErrTokenNameTaken):
		return httpx.Problem(http.StatusConflict, problemTokenNameTaken, "You already have a token with that name. Choose another name.")
	case errors.As(err, &limit):
		return httpx.Problem(http.StatusConflict, problemTokenLimit,
			fmt.Sprintf("You have %d tokens. Revoke one you no longer use, then try again.", limit.Live))
	case errors.Is(err, access.ErrTokenName):
		return httpx.Problem(http.StatusUnprocessableEntity, problemTokenName, "A token name is 1 to 64 characters.")
	case errors.Is(err, access.ErrTokenMode):
		return validationProblem("body.mode", "invalid_mode")
	case errors.Is(err, access.ErrTokenExpiry):
		return httpx.Problem(http.StatusUnprocessableEntity, problemTokenExpiry, "The expiry must be in the future and no more than 100 years away.")
	case errors.Is(err, access.ErrTokenEnvScope):
		return validationProblem("body.envScope", "invalid_env_scope")
	case errors.Is(err, access.ErrTokenEnvsRequired):
		return validationProblem("body.envIds", codeEnvsRequired)
	case errors.Is(err, access.ErrTokenEnvsUnexpected):
		return validationProblem("body.envIds", codeEnvsNotAllowed)
	case errors.Is(err, access.ErrTokenEnvNotFound):
		return validationProblem("body.envIds", codeEnvNotFound)
	case errors.Is(err, access.ErrNotFound):
		return httpx.Problem(http.StatusNotFound, problemUserNotFound, "That user doesn't exist.")
	}
	d.Log.Error(op+" failed", "error", err)
	return huma.Error500InternalServerError("internal error")
}

// registerTokens registers the owner's personal-token routes. They are session-only: a
// token can never list, create or revoke tokens (D-15). Every one is scoped by the
// caller's own user ID.
func registerTokens(r *httpx.Router, d AccessDeps) {
	self := func(ctx context.Context) (*rbac.Principal, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		return p, nil
	}

	httpx.Register(r, huma.Operation{
		OperationID: "listMyTokens",
		Method:      http.MethodGet,
		Path:        "/api/me/tokens",
		Summary:     "List the signed-in user's API tokens",
		Description: "The caller's live personal tokens, newest first, then the ones somebody other than the caller revoked (revokedAt and revokedBy, the username only; they stay for 90 days), with the last four characters of each as a hint, " +
			"each one's mode (read or write) and environment scope (all or listed), when each was last used and whether it has expired, " +
			"whether API tokens and write tokens are on for this instance, and rotationOverlapSeconds, how long a rotation keeps the old secret working. A listed token carries its environments by name, " +
			"each with whether the caller can reach it now, and a token whose secret was rotated carries previousUntil while the previous secret still works. " +
			"The secret is never listed. Session only: a token is refused with session_required.",
		Tags: []string{"account"},
	}, rbac.SelfServiceSessionOnly, func(ctx context.Context, _ *struct{}) (*TokensOutput, error) {
		p, err := self(ctx)
		if err != nil {
			return nil, err
		}
		list, err := d.Access.ListTokens(ctx, p.ID)
		if err != nil {
			return nil, tokenError(d, "list tokens", err)
		}
		out := &TokensOutput{CacheControl: "no-store", Body: TokensBody{
			Tokens: make([]TokenBody, 0, len(list)), APITokensEnabled: d.Instance.APITokensEnabled(),
			APITokenWritesEnabled:  d.Instance.APITokenWritesEnabled(),
			RotationOverlapSeconds: int(access.TokenRotationOverlap / time.Second),
		}}
		for _, t := range list {
			out.Body.Tokens = append(out.Body.Tokens, tokenBody(t))
		}
		return out, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "createMyToken",
		Method:        http.MethodPost,
		Path:          "/api/me/tokens",
		Summary:       "Create an API token",
		DefaultStatus: http.StatusCreated,
		Description: "Makes a token and answers it with its secret. The mode is read (the default) or write; a write token needs " +
			"currentPassword and the write switch on (409 api_writes_disabled otherwise). The token reaches every environment the " +
			"caller can read, including ones added later (envScope all, the default), or only the environments in envIds (envScope listed, " +
			"1 to 100 IDs of environments the caller can see now). It never reaches more than its owner does. A write token's name, expiry and environment fields are checked " +
			"before the password, so a request that is refused for them spends no password attempt. " +
			"The secret is in this response only and cannot be read again. While API tokens are off: 409 api_tokens_disabled. " +
			"A name that is empty or over 64 characters or an expiry that is not in the future: 422. A listed token with no envIds: " +
			"422 envs_required on body.envIds; an all token with envIds: 422 envs_not_allowed; an ID that is unknown or that the caller " +
			"cannot see: the one 422 env_not_found, which never says which, and nothing is created. A name a live token " +
			"already has: 409 token_name_taken. The 51st live token: 409 token_limit. Audited as token.created. " +
			"Session only: a token is refused with session_required.",
		Tags: []string{"account"},
	}, rbac.SelfServiceSessionOnly, func(ctx context.Context, in *CreateTokenInput) (*CreatedTokenOutput, error) {
		p, err := self(ctx)
		if err != nil {
			return nil, err
		}
		if !d.Instance.APITokensEnabled() {
			return nil, httpx.Problem(http.StatusConflict, problemTokensDisabled, "API tokens are turned off, so a new token can't be created.")
		}
		if len(in.Body.CurrentPassword) > maxTokenPassword {
			// Refused here, not by the schema, so the response never carries the value.
			return nil, validationProblem("body.currentPassword", "too_long")
		}
		input := access.CreateTokenInput{
			Name: in.Body.Name, ExpiresAt: in.Body.ExpiresAt, Mode: in.Body.Mode,
			EnvScope: in.Body.EnvScope, EnvIDs: envIDsRead(in.Body.EnvIDs),
		}
		if in.Body.Mode == access.TokenModeWrite {
			if !d.Instance.APITokenWritesEnabled() {
				return nil, httpx.Problem(http.StatusConflict, rbac.TokenWritesDisabled,
					"Write tokens are turned off, so a token that can write can't be created.")
			}
			// What does not depend on the password is checked first, so a request that is going to fail
			// anyway does not spend one of the attempts the password change shares (IN-04).
			if err := d.Access.ValidateCreateToken(input); err != nil {
				return nil, tokenError(d, "create token", err)
			}
			if err := checkTokenPassword(ctx, d, p, in.Body.CurrentPassword, audit.ActionTokenCreated, in.UserAgent, nil); err != nil {
				return nil, err
			}
		}
		info, secret, err := d.Access.CreateToken(ctx, p.AuditActor(), p.ID, input,
			access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent))
		if err != nil {
			return nil, tokenError(d, "create token", err)
		}
		return &CreatedTokenOutput{CacheControl: "no-store", Body: CreatedTokenBody{Token: tokenBody(info), Secret: secret}}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "rotateMyToken",
		Method:      http.MethodPost,
		Path:        "/api/me/tokens/{id}/rotate",
		Summary:     "Rotate the secret of one of the caller's API tokens",
		Description: "Replaces the token's secret in place: the ID, name, mode and environments stay. The answer carries the new secret, " +
			"shown this once, and previousUntil, when the old secret keeps working: for 1 hour, or until the token's old expiry if that comes " +
			"first, unless stopPrevious is true. A token that has already expired is revived and keeps no old secret. expiresAt replaces the " +
			"expiry (null for never). Rotating a read-write token needs currentPassword (422 current_password_incorrect; 429 after too many " +
			"attempts) and the write switch on (409 api_writes_disabled); a read token never asks and rotates while writes are off. " +
			"While API tokens are off: 409 api_tokens_disabled. An unknown, revoked or another user's token: 404 token_not_found. " +
			"A revived token whose name a live token has: 409 token_name_taken; over the limit: 409 token_limit. An expiry that is not in the " +
			"future: 422 invalid_token_expiry, checked before the password, so it spends no password attempt. Leaving expiresAt out keeps the current expiry, " +
			"unless it has already passed (422 invalid_token_expiry, also checked before the password). Audited as token.rotated. Session only: a token is refused with session_required.",
		Tags: []string{"account"},
	}, rbac.SelfServiceSessionOnly, func(ctx context.Context, in *RotateMyTokenInput) (*RotatedMyTokenOutput, error) {
		p, err := self(ctx)
		if err != nil {
			return nil, err
		}
		if !d.Instance.APITokensEnabled() {
			return nil, httpx.Problem(http.StatusConflict, problemTokensDisabled, "API tokens are turned off, so a token can't be rotated now.")
		}
		if len(in.Body.CurrentPassword) > maxTokenPassword {
			// Refused here, not by the schema, so the response never carries the value.
			return nil, validationProblem("body.currentPassword", "too_long")
		}
		// A body that leaves expiresAt out keeps the current expiry; null is the explicit never (IN-01).
		input := access.RotateTokenInput{
			ExpiresAt: in.Body.ExpiresAt.At, KeepExpiry: !in.Body.ExpiresAt.Present, StopPrevious: in.Body.StopPrevious,
		}
		// The stored mode decides the steps, never the request (research Pitfall 10).
		mode, err := d.Access.TokenMode(ctx, p.ID, in.ID)
		if err != nil {
			return nil, tokenError(d, "rotate token", err)
		}
		if mode == access.TokenModeWrite {
			if !d.Instance.APITokenWritesEnabled() {
				return nil, httpx.Problem(http.StatusConflict, rbac.TokenWritesDisabled,
					"Write tokens are turned off, so a token that can write can't be rotated now.")
			}
			// The expiry is checked before the password, so a request that is going to fail anyway does not
			// spend one of the attempts the password change shares (IN-04). A request that keeps the stored
			// expiry is checked against the stored row, so an expired token is refused here too (D-16). The
			// token was found above, for its owner only, so this tells a caller nothing new.
			if err := d.Access.ValidateRotateTokenFor(ctx, p.ID, in.ID, input); err != nil {
				return nil, tokenError(d, "rotate token", err)
			}
			if err := checkTokenPassword(ctx, d, p, in.Body.CurrentPassword, audit.ActionTokenRotated, in.UserAgent, nil); err != nil {
				return nil, err
			}
		}
		info, secret, err := d.Access.RotateToken(ctx, p.AuditActor(), p.ID, in.ID, input,
			access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent))
		if err != nil {
			return nil, tokenError(d, "rotate token", err)
		}
		return &RotatedMyTokenOutput{CacheControl: "no-store", Body: RotatedMyTokenBody{
			Token: tokenBody(info), Secret: secret, PreviousUntil: info.PreviousUntil,
		}}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "revokeMyToken",
		Method:        http.MethodDelete,
		Path:          "/api/me/tokens/{id}",
		Summary:       "Revoke one of the caller's API tokens",
		DefaultStatus: http.StatusNoContent,
		Description: "The token stops working at once. An unknown, already revoked or another user's token answers " +
			"404 token_not_found. Works while API tokens are off. Audited as token.revoked. " +
			"Session only: a token is refused with session_required.",
		Tags: []string{"account"},
	}, rbac.SelfServiceSessionOnly, func(ctx context.Context, in *RevokeTokenInput) (*struct{}, error) {
		p, err := self(ctx)
		if err != nil {
			return nil, err
		}
		if err := d.Access.RevokeToken(ctx, p.AuditActor(), p.ID, in.ID,
			access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent)); err != nil {
			return nil, tokenError(d, "revoke token", err)
		}
		return nil, nil
	})
}
