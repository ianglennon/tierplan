// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// The ignore routes (Phase 33, D-14, D-15, D-17, D-18): an environment's own ignores under the environment, and the
// ignores of every environment under /api/vulns/ignores for instance admins. A write runs in one transaction with its
// audit row, and a committed change tells the alert ledger through VulnScanDeps.AlertsChanged.

const (
	problemIgnoreExists        = "ignore_exists"
	problemInvalidIgnore       = "invalid_ignore"
	problemInvalidIgnoreExpiry = "invalid_ignore_expiry"

	// targetVulnIgnore is the audit target type of an ignore.
	targetVulnIgnore = "vuln_ignore"
	ignoreScopeEnv   = "environment"
	ignoreScopeAll   = "all"
)

// VulnIgnoreBody is one ignore.
type VulnIgnoreBody struct {
	ID         string     `json:"id" doc:"The ignore's ID"`
	VulnID     string     `json:"vulnId" doc:"The advisory ID, upper-cased, for example CVE-2026-0001"`
	Pkg        string     `json:"pkg" doc:"The package the ignore is limited to. Empty means any package"`
	Repository string     `json:"repository" doc:"The image repository the ignore is limited to, without tag or digest, for example docker.io/library/nginx. Empty means every image"`
	EnvID      *string    `json:"envId" nullable:"true" doc:"The environment the ignore belongs to. Null for an ignore of every environment, which names no environment"`
	Scope      string     `json:"scope" enum:"environment,all" doc:"environment for an ignore of one environment, all for an ignore of every environment"`
	Category   string     `json:"category" enum:"not_affected,accepted_risk,mitigated" doc:"Why the finding is ignored"`
	Reason     string     `json:"reason" doc:"The reason, 1 to 500 characters"`
	ExpiresAt  *time.Time `json:"expiresAt" nullable:"true" doc:"When the ignore stops applying, RFC 3339. Null never expires"`
	Expired    bool       `json:"expired" doc:"Whether the ignore has expired: it no longer hides anything"`
	CreatedBy  string     `json:"createdBy" doc:"Display name of who created the ignore. Empty when that person is gone"`
	UpdatedBy  string     `json:"updatedBy" doc:"Display name of who changed the ignore last. Empty when that person is gone"`
	CreatedAt  time.Time  `json:"createdAt" doc:"When the ignore was created"`
	UpdatedAt  time.Time  `json:"updatedAt" doc:"When the ignore was last changed"`
}

// VulnIgnoreCreate is the body of an ignore's creation.
type VulnIgnoreCreate struct {
	VulnID     string     `json:"vulnId" minLength:"1" maxLength:"128" doc:"The advisory ID, for example CVE-2026-0001. Stored upper-cased"`
	Pkg        string     `json:"pkg" maxLength:"256" doc:"Limit the ignore to this package. Empty means any package"`
	Repository string     `json:"repository" maxLength:"512" doc:"Limit the ignore to this image repository (a tag or digest is dropped, nginx is docker.io/library/nginx). Empty means every image"`
	Category   string     `json:"category" enum:"not_affected,accepted_risk,mitigated" doc:"Why the finding is ignored"`
	Reason     string     `json:"reason" minLength:"1" maxLength:"500" doc:"1 to 500 characters, on one line (no control characters such as line breaks or tabs); kept whole in the audit log"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty" nullable:"true" doc:"When the ignore stops applying, RFC 3339, after now and at most 2 years ahead. Null or left out never expires"`
}

// VulnIgnoreChange is the body of an ignore's change: the mutable fields, all three required. The scope never changes.
type VulnIgnoreChange struct {
	Category  string     `json:"category" enum:"not_affected,accepted_risk,mitigated" doc:"Why the finding is ignored"`
	Reason    string     `json:"reason" minLength:"1" maxLength:"500" doc:"1 to 500 characters, on one line (no control characters such as line breaks or tabs); kept whole in the audit log"`
	ExpiresAt *time.Time `json:"expiresAt" nullable:"true" doc:"When the ignore stops applying, RFC 3339, after now and at most 2 years ahead. Null never expires"`
}

// VulnIgnoreListBody is the answer of the list routes.
type VulnIgnoreListBody struct {
	Ignores []VulnIgnoreBody `json:"ignores" doc:"The ignores, active and expired, by vulnerability ID, package, repository, the environment's own before those of every environment, then creation time and ID"`
}

// VulnIgnoreListOutput wraps VulnIgnoreListBody for huma.
type VulnIgnoreListOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnIgnoreListBody
}

// VulnIgnoreOutput wraps VulnIgnoreBody for huma.
type VulnIgnoreOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnIgnoreBody
}

// VulnIgnoreCreateInput is the body of the environment's create route.
type VulnIgnoreCreateInput struct {
	EnvironmentPathInput
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      VulnIgnoreCreate
}

// VulnIgnoreAllCreateInput is the body of the create route of an ignore of every environment.
type VulnIgnoreAllCreateInput struct {
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      VulnIgnoreCreate
}

// vulnIgnoreProblem maps an error of the ignore store to its answer, nil for any other error.
func vulnIgnoreProblem(err error) error {
	switch {
	case errors.Is(err, vulnscan.ErrIgnoreExists):
		return httpx.Problem(http.StatusConflict, problemIgnoreExists, "An identical ignore is already active.")
	case errors.Is(err, vulnscan.ErrInvalidIgnoreExpiry):
		return httpx.Problem(http.StatusUnprocessableEntity, problemInvalidIgnoreExpiry,
			strings.TrimPrefix(err.Error(), vulnscan.ErrInvalidIgnoreExpiry.Error()+": "))
	case errors.Is(err, vulnscan.ErrInvalidIgnore):
		return httpx.Problem(http.StatusUnprocessableEntity, problemInvalidIgnore,
			strings.TrimPrefix(err.Error(), vulnscan.ErrInvalidIgnore.Error()+": "))
	case errors.Is(err, vulnscan.ErrIgnoreNotFound):
		return ignoreNotFound()
	}
	return nil
}

func ignoreNotFound() error {
	return httpx.Problem(http.StatusNotFound, problemIgnoreNotFound, "This ignore does not exist. It may have been removed.")
}

// ignoreScopeOf is the scope name of an ignore's environment ID.
func ignoreScopeOf(envID string) string {
	if envID == "" {
		return ignoreScopeAll
	}
	return ignoreScopeEnv
}

// optionalTime is a request's expiry as the store takes it: the zero time for none. An explicit zero instant is not
// "none", so it is moved to the epoch, which the store refuses as not after now.
func optionalTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	if t.IsZero() {
		return time.Unix(0, 0).UTC()
	}
	return *t
}

// expiryText is an expiry as the audit rows keep it: RFC 3339 in UTC with nanoseconds, or "never".
func expiryText(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// vulnIgnoreBody is a stored ignore as the API shows it.
func vulnIgnoreBody(ctx context.Context, d VulnScanDeps, rec vulnscan.IgnoreRecord, now time.Time, names map[string]string) VulnIgnoreBody {
	b := VulnIgnoreBody{
		ID: rec.ID, VulnID: rec.VulnID, Pkg: rec.Pkg, Repository: rec.Repository, Scope: ignoreScopeOf(rec.EnvID),
		Category: rec.Category, Reason: rec.Reason,
		CreatedBy: userDisplayName(ctx, d.Store, names, rec.CreatedBy), UpdatedBy: userDisplayName(ctx, d.Store, names, rec.UpdatedBy),
		CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
	if rec.EnvID != "" {
		env := rec.EnvID
		b.EnvID = &env
	}
	if !rec.ExpiresAt.IsZero() {
		at := rec.ExpiresAt.UTC()
		b.ExpiresAt = &at
		b.Expired = !at.After(now)
	}
	return b
}

// ignoreAuditDetails are the keys every ignore row carries.
func ignoreAuditDetails(rec vulnscan.IgnoreRecord) map[string]string {
	return map[string]string{
		"ignore_id": rec.ID, "scope": ignoreScopeOf(rec.EnvID), "vuln_id": rec.VulnID, "pkg": rec.Pkg, "repository": rec.Repository,
	}
}

// ignoreAuditEntry is the audit entry of a write to an ignore.
func ignoreAuditEntry(ctx context.Context, p *rbac.Principal, userAgent, action string, rec vulnscan.IgnoreRecord, details map[string]string) audit.Entry {
	return audit.Entry{
		Actor: p.AuditActor(), Action: action, TargetType: targetVulnIgnore, TargetID: rec.ID, EnvID: rec.EnvID,
		Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: userAgent, Details: details,
	}
}

// vulnIgnoresReady says whether the routes that write ignores have what they need.
func (d VulnScanDeps) vulnIgnoresReady() bool {
	return d.Ignores != nil && d.Store != nil && d.Audit != nil
}

// registerVulnIgnores registers the ignore routes.
func registerVulnIgnores(r *httpx.Router, d VulnScanDeps) {
	registerVulnIgnoreEnvRoutes(r, d)
}

func registerVulnIgnoreEnvRoutes(r *httpx.Router, d VulnScanDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "listVulnIgnores", Method: http.MethodGet, Path: "/api/env/{envId}/vulns/ignores",
		Summary: "List an environment's ignores",
		Description: "The environment's own ignores and the ignores of every environment, active and expired, in the order of vulnerability ID, package, repository, the environment's own before those of every environment, creation time and ID. " +
			"Each carries its scope (environment or all) and expired. An ignore of every environment has a null envId and names no environment. Needs images.read (Viewer) on the environment.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermImagesRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, _ *EnvironmentPathInput) (*VulnIgnoreListOutput, error) {
			env := httpx.EnvFrom(ctx)
			if env == nil || d.Ignores == nil || d.Store == nil {
				return nil, vulnScanUnavailable()
			}
			recs, err := d.Ignores.ListForEnv(ctx, env.ID)
			if err != nil {
				return nil, vulnScanFailure(d, "list the ignores", err)
			}
			return &VulnIgnoreListOutput{CacheControl: "no-store", Body: vulnIgnoreList(ctx, d, recs)}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "createVulnIgnore", Method: http.MethodPost, Path: "/api/env/{envId}/vulns/ignores",
		Summary: "Ignore a vulnerability in an environment", DefaultStatus: http.StatusCreated,
		Description: "Hides one vulnerability (vulnId, optionally one package and one image repository) in this environment for a stated reason (category and reason, 1 to 500 characters on one line), optionally until expiresAt " +
			"(RFC 3339, after now and at most 2 years ahead). 409 ignore_exists when an identical ignore is active, 422 invalid_ignore for a field that is not valid, 422 invalid_ignore_expiry for an expiry outside the window. " +
			"Needs vulns.ignore (Env Admin) on the environment. Audited as vuln.ignore_created in the same transaction.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermVulnsIgnore, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *VulnIgnoreCreateInput) (*VulnIgnoreOutput, error) {
			p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
			if p == nil {
				return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
			}
			if env == nil || !d.vulnIgnoresReady() {
				return nil, vulnScanUnavailable()
			}
			b, err := createVulnIgnore(ctx, d, p, env.ID, in.UserAgent, in.Body)
			if err != nil {
				return nil, err
			}
			return &VulnIgnoreOutput{CacheControl: "no-store", Body: b}, nil
		})
}

// vulnIgnoreList is the records as the body of a list.
func vulnIgnoreList(ctx context.Context, d VulnScanDeps, recs []vulnscan.IgnoreRecord) VulnIgnoreListBody {
	now, names := d.now(), map[string]string{}
	out := make([]VulnIgnoreBody, 0, len(recs))
	for _, rec := range recs {
		out = append(out, vulnIgnoreBody(ctx, d, rec, now, names))
	}
	return VulnIgnoreListBody{Ignores: out}
}

// createVulnIgnore stores an ignore of envID ("" for every environment) and its audit row in one transaction.
func createVulnIgnore(ctx context.Context, d VulnScanDeps, p *rbac.Principal, envID, userAgent string, in VulnIgnoreCreate) (VulnIgnoreBody, error) {
	tx, err := d.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return VulnIgnoreBody{}, vulnScanFailure(d, "begin", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	now := d.now()
	rec, err := d.Ignores.Create(ctx, d.Store.Q.WithTx(tx), vulnscan.IgnoreInput{
		VulnID: in.VulnID, Pkg: in.Pkg, Repository: in.Repository, EnvID: envID, Category: in.Category, Reason: in.Reason,
		ExpiresAt: optionalTime(in.ExpiresAt),
	}, p.ID, now)
	if err != nil {
		if prob := vulnIgnoreProblem(err); prob != nil {
			return VulnIgnoreBody{}, prob
		}
		return VulnIgnoreBody{}, vulnScanFailure(d, "create an ignore", err)
	}
	details := ignoreAuditDetails(rec)
	details["category"], details["reason"], details["expires_at"] = rec.Category, rec.Reason, expiryText(rec.ExpiresAt)
	if err := d.Audit.RecordTx(ctx, tx, ignoreAuditEntry(ctx, p, userAgent, audit.ActionVulnIgnoreCreated, rec, details)); err != nil {
		return VulnIgnoreBody{}, vulnScanFailure(d, "audit", err)
	}
	if err := tx.Commit(); err != nil {
		return VulnIgnoreBody{}, vulnScanFailure(d, "commit", err)
	}
	d.alertsChanged(envID)
	return vulnIgnoreBody(ctx, d, rec, now, map[string]string{}), nil
}
