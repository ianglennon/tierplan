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
	"github.com/ianglennon/tierplan/internal/store/sqlc"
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

// VulnIgnoreInput is the path and agent of the change and removal routes of an environment's ignore.
type VulnIgnoreInput struct {
	EnvironmentPathInput
	ID string `path:"id" doc:"The ignore's ID"`
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
}

// VulnIgnoreChangeInput is the path and body of the change route of an environment's ignore.
type VulnIgnoreChangeInput struct {
	VulnIgnoreInput
	Body VulnIgnoreChange
}

// VulnIgnoreAllInput is the path and agent of the change and removal routes of an ignore of every environment.
type VulnIgnoreAllInput struct {
	ID        string `path:"id" doc:"The ignore's ID"`
	UserAgent string `header:"User-Agent" hidden:"true"`
}

// VulnIgnoreAllChangeInput is the path and body of the change route of an ignore of every environment.
type VulnIgnoreAllChangeInput struct {
	VulnIgnoreAllInput
	Body VulnIgnoreChange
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
	registerVulnIgnoreAllRoutes(r, d)
}

// ignoreCaller is the signed-in caller of a write route, or the 401 or 503 to answer when there is none or the
// routes have not got what they need.
func ignoreCaller(ctx context.Context, d VulnScanDeps) (*rbac.Principal, error) {
	p := httpx.PrincipalFrom(ctx)
	if p == nil {
		return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
	}
	if !d.vulnIgnoresReady() {
		return nil, vulnScanUnavailable()
	}
	return p, nil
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
	httpx.Register(r, huma.Operation{
		OperationID: "changeVulnIgnore", Method: http.MethodPatch, Path: "/api/env/{envId}/vulns/ignores/{id}",
		Summary: "Change an environment's ignore",
		Description: "Replaces the category, the reason and the expiry of one of this environment's own ignores; its scope never changes (remove it and create another to move it). " +
			"The same bounds as a creation apply (422 invalid_ignore, 422 invalid_ignore_expiry). An ignore of every environment, or of another environment, is 404 ignore_not_found here. " +
			"A change that alters nothing answers 200 and writes nothing. Needs vulns.ignore (Env Admin) on the environment. Audited as vuln.ignore_changed with the old and new value of each changed field.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermVulnsIgnore, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *VulnIgnoreChangeInput) (*VulnIgnoreOutput, error) {
			p, err := ignoreCaller(ctx, d)
			if err != nil {
				return nil, err
			}
			env := httpx.EnvFrom(ctx)
			if env == nil {
				return nil, vulnScanUnavailable()
			}
			b, err := changeVulnIgnore(ctx, d, p, env.ID, in.ID, in.UserAgent, in.Body)
			if err != nil {
				return nil, err
			}
			return &VulnIgnoreOutput{CacheControl: "no-store", Body: b}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "deleteVulnIgnore", Method: http.MethodDelete, Path: "/api/env/{envId}/vulns/ignores/{id}",
		Summary: "Remove an environment's ignore", DefaultStatus: http.StatusNoContent,
		Description: "Removes one of this environment's own ignores, so what it hid is shown again. An ignore of every environment, or of another environment, is 404 ignore_not_found here. " +
			"Needs vulns.ignore (Env Admin) on the environment. Audited as vuln.ignore_removed in the same transaction.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermVulnsIgnore, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *VulnIgnoreInput) (*struct{}, error) {
			p, err := ignoreCaller(ctx, d)
			if err != nil {
				return nil, err
			}
			env := httpx.EnvFrom(ctx)
			if env == nil {
				return nil, vulnScanUnavailable()
			}
			return nil, deleteVulnIgnore(ctx, d, p, env.ID, in.ID, in.UserAgent)
		})
}

// registerVulnIgnoreAllRoutes registers the routes of the ignores of every environment. They need vulns.ignore_all,
// which is the instance admin's: such an ignore changes verdicts in environments the caller may not see (D-17). The
// list needs it too, so the instance-wide list is never a way to read ignores outside the caller's environments; a
// person without it reads the ignores of every environment through an environment's own list.
func registerVulnIgnoreAllRoutes(r *httpx.Router, d VulnScanDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "listAllVulnIgnores", Method: http.MethodGet, Path: "/api/vulns/ignores",
		Summary: "List the ignores of every environment",
		Description: "The ignores that apply to every environment, active and expired, in the order of vulnerability ID, package, repository, creation time and ID. " +
			"Needs vulns.ignore_all, which is the instance admin's. A person without it reads these ignores, together with an environment's own, through the list of an environment they can read.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermVulnsIgnoreAll, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*VulnIgnoreListOutput, error) {
		if d.Ignores == nil || d.Store == nil {
			return nil, vulnScanUnavailable()
		}
		recs, err := d.Ignores.ListAllEnvironments(ctx)
		if err != nil {
			return nil, vulnScanFailure(d, "list the ignores of every environment", err)
		}
		return &VulnIgnoreListOutput{CacheControl: "no-store", Body: vulnIgnoreList(ctx, d, recs)}, nil
	})
	httpx.Register(r, huma.Operation{
		OperationID: "createAllVulnIgnore", Method: http.MethodPost, Path: "/api/vulns/ignores",
		Summary: "Ignore a vulnerability in every environment", DefaultStatus: http.StatusCreated,
		Description: "As creating an ignore in an environment, for every environment at once (scope all, envId null). 409 ignore_exists, 422 invalid_ignore, 422 invalid_ignore_expiry. " +
			"Needs vulns.ignore_all, which is the instance admin's. Audited as vuln.ignore_created with scope all.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermVulnsIgnoreAll, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *VulnIgnoreAllCreateInput) (*VulnIgnoreOutput, error) {
		p, err := ignoreCaller(ctx, d)
		if err != nil {
			return nil, err
		}
		b, err := createVulnIgnore(ctx, d, p, "", in.UserAgent, in.Body)
		if err != nil {
			return nil, err
		}
		return &VulnIgnoreOutput{CacheControl: "no-store", Body: b}, nil
	})
	httpx.Register(r, huma.Operation{
		OperationID: "changeAllVulnIgnore", Method: http.MethodPatch, Path: "/api/vulns/ignores/{id}",
		Summary: "Change an ignore of every environment",
		Description: "Replaces the category, the reason and the expiry of an ignore of every environment; its scope never changes. An environment's own ignore is 404 ignore_not_found here. " +
			"Needs vulns.ignore_all, which is the instance admin's. Audited as vuln.ignore_changed.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermVulnsIgnoreAll, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *VulnIgnoreAllChangeInput) (*VulnIgnoreOutput, error) {
		p, err := ignoreCaller(ctx, d)
		if err != nil {
			return nil, err
		}
		b, err := changeVulnIgnore(ctx, d, p, "", in.ID, in.UserAgent, in.Body)
		if err != nil {
			return nil, err
		}
		return &VulnIgnoreOutput{CacheControl: "no-store", Body: b}, nil
	})
	httpx.Register(r, huma.Operation{
		OperationID: "deleteAllVulnIgnore", Method: http.MethodDelete, Path: "/api/vulns/ignores/{id}",
		Summary: "Remove an ignore of every environment", DefaultStatus: http.StatusNoContent,
		Description: "Removes an ignore of every environment. An environment's own ignore is 404 ignore_not_found here. " +
			"Needs vulns.ignore_all, which is the instance admin's. Audited as vuln.ignore_removed.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermVulnsIgnoreAll, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *VulnIgnoreAllInput) (*struct{}, error) {
		p, err := ignoreCaller(ctx, d)
		if err != nil {
			return nil, err
		}
		return nil, deleteVulnIgnore(ctx, d, p, "", in.ID, in.UserAgent)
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

// ignoreInScope reads the ignore id on the transaction's queries and answers 404 unless it belongs to envID, "" being the
// ignores of every environment: a route never acts on an ignore of another scope.
func (d VulnScanDeps) ignoreInScope(ctx context.Context, q *sqlc.Queries, envID, id string) (vulnscan.IgnoreRecord, error) {
	rec, err := d.Ignores.Get(ctx, q, id)
	if err != nil {
		if prob := vulnIgnoreProblem(err); prob != nil {
			return vulnscan.IgnoreRecord{}, prob
		}
		return vulnscan.IgnoreRecord{}, vulnScanFailure(d, "read an ignore", err)
	}
	if rec.EnvID != envID {
		return vulnscan.IgnoreRecord{}, ignoreNotFound()
	}
	return rec, nil
}

// changeVulnIgnore replaces the mutable fields of an ignore of envID ("" for every environment) and records the change
// in one transaction. A change that alters nothing writes and tells nothing.
func changeVulnIgnore(ctx context.Context, d VulnScanDeps, p *rbac.Principal, envID, id, userAgent string, in VulnIgnoreChange) (VulnIgnoreBody, error) {
	tx, err := d.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return VulnIgnoreBody{}, vulnScanFailure(d, "begin", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := d.Store.Q.WithTx(tx)
	if _, err := d.ignoreInScope(ctx, q, envID, id); err != nil {
		return VulnIgnoreBody{}, err
	}
	now := d.now()
	before, after, changed, err := d.Ignores.Update(ctx, q, id, vulnscan.IgnoreChange{
		Reason: in.Reason, Category: in.Category, ExpiresAt: optionalTime(in.ExpiresAt),
	}, p.ID, now)
	if err != nil {
		if prob := vulnIgnoreProblem(err); prob != nil {
			return VulnIgnoreBody{}, prob
		}
		return VulnIgnoreBody{}, vulnScanFailure(d, "change an ignore", err)
	}
	if changed {
		if err := d.Audit.RecordTx(ctx, tx, ignoreAuditEntry(ctx, p, userAgent, audit.ActionVulnIgnoreChanged, after, changedIgnoreDetails(before, after))); err != nil {
			return VulnIgnoreBody{}, vulnScanFailure(d, "audit", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return VulnIgnoreBody{}, vulnScanFailure(d, "commit", err)
	}
	if changed {
		d.alertsChanged(envID)
	}
	return vulnIgnoreBody(ctx, d, after, now, map[string]string{}), nil
}

// changedIgnoreDetails is the audit details of a change: the scope keys, and <field>_from and <field>_to for each field
// that changed.
func changedIgnoreDetails(before, after vulnscan.IgnoreRecord) map[string]string {
	out := ignoreAuditDetails(after)
	if before.Category != after.Category {
		out["category_from"], out["category_to"] = before.Category, after.Category
	}
	if before.Reason != after.Reason {
		out["reason_from"], out["reason_to"] = before.Reason, after.Reason
	}
	if !before.ExpiresAt.Equal(after.ExpiresAt) {
		out["expires_at_from"], out["expires_at_to"] = expiryText(before.ExpiresAt), expiryText(after.ExpiresAt)
	}
	return out
}

// deleteVulnIgnore removes an ignore of envID ("" for every environment) and records the removal in one transaction.
func deleteVulnIgnore(ctx context.Context, d VulnScanDeps, p *rbac.Principal, envID, id, userAgent string) error {
	tx, err := d.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return vulnScanFailure(d, "begin", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := d.Store.Q.WithTx(tx)
	if _, err := d.ignoreInScope(ctx, q, envID, id); err != nil {
		return err
	}
	rec, err := d.Ignores.Delete(ctx, q, id)
	if err != nil {
		if prob := vulnIgnoreProblem(err); prob != nil {
			return prob
		}
		return vulnScanFailure(d, "remove an ignore", err)
	}
	details := ignoreAuditDetails(rec)
	details["category"], details["reason"], details["expires_at"] = rec.Category, rec.Reason, expiryText(rec.ExpiresAt)
	if err := d.Audit.RecordTx(ctx, tx, ignoreAuditEntry(ctx, p, userAgent, audit.ActionVulnIgnoreRemoved, rec, details)); err != nil {
		return vulnScanFailure(d, "audit", err)
	}
	if err := tx.Commit(); err != nil {
		return vulnScanFailure(d, "commit", err)
	}
	d.alertsChanged(envID)
	return nil
}
