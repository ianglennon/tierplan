// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/registry"
)

// The per-repository mutes of the findings bell (Phase 33, D-16b, D-17, D-18): a mute leaves one repository's findings out of
// the bell of an environment and changes nothing else. The facts of the bell read the mutes at each request, so a change needs
// no reconcile. Like the restart-loop mutes the routes are path-scoped and take no body.

const (
	problemInvalidRepository = "invalid_repository"

	// targetEnvironment is the audit target type of a mute: the environment, with the repository in the details.
	targetEnvironment = "environment"
	// unnamedRepositorySegment is the path segment that names the images with no name. It is never a valid repository.
	unnamedRepositorySegment = "-"
	// maxMuteRepositoryLen bounds the decoded repository, as the ignores bound theirs.
	maxMuteRepositoryLen = 512
)

// VulnAlertMuteInput names the environment and the repository whose finding alerts are muted or unmuted.
type VulnAlertMuteInput struct {
	EnvironmentPathInput
	Repository string `path:"repository" maxLength:"1024" doc:"One URL-escaped path segment: send '/' as %2F. '-' names images with no name."`
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
}

// VulnAlertMuteBody is one muted repository.
type VulnAlertMuteBody struct {
	Repository string    `json:"repository" doc:"The muted repository without tag or digest, for example docker.io/library/nginx. Empty for images with no name"`
	MutedBy    string    `json:"mutedBy" doc:"Display name of who muted the repository. Empty when that person is gone"`
	MutedAt    time.Time `json:"mutedAt" doc:"When the repository was muted"`
}

// VulnAlertMuteListBody is the answer of the list route.
type VulnAlertMuteListBody struct {
	Mutes []VulnAlertMuteBody `json:"mutes" doc:"The muted repositories of the environment, by repository"`
}

// VulnAlertMuteListOutput wraps VulnAlertMuteListBody for huma.
type VulnAlertMuteListOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnAlertMuteListBody
}

// VulnAlertMuteResult is the answer to a mute or an unmute.
type VulnAlertMuteResult struct {
	Repository string `json:"repository" doc:"The repository, normalised. Empty for images with no name"`
	Muted      bool   `json:"muted" doc:"Whether the repository's finding alerts are muted now"`
	Changed    bool   `json:"changed" doc:"False when the repository was in that state already, so nothing was written"`
}

// VulnAlertMuteOutput wraps VulnAlertMuteResult for huma.
type VulnAlertMuteOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnAlertMuteResult
}

// muteRepository is the repository a path segment names, in the normal form the ledger keeps. The segment is decoded once;
// "-" is the images with no name, stored as "". A segment that does not decode or does not parse is 422 invalid_repository.
func muteRepository(segment string) (string, error) {
	bad := func() error {
		return httpx.Problem(http.StatusUnprocessableEntity, problemInvalidRepository, "The repository is not valid: send one image repository, with '/' as %2F, or '-' for images with no name.")
	}
	raw, err := url.PathUnescape(segment)
	if err != nil {
		return "", bad()
	}
	if raw == unnamedRepositorySegment {
		return "", nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxMuteRepositoryLen {
		return "", bad()
	}
	ref, err := registry.ParseRef(raw)
	if err != nil {
		return "", bad()
	}
	return ref.Repo(), nil
}

// vulnAlertMutesReady says whether the routes that write mutes have what they need.
func (d VulnScanDeps) vulnAlertMutesReady() bool {
	return d.Alerts != nil && d.Store != nil && d.Audit != nil
}

// registerVulnAlertMutes registers the mute routes.
func registerVulnAlertMutes(r *httpx.Router, d VulnScanDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "listVulnAlertMutes", Method: http.MethodGet, Path: "/api/env/{envId}/vulns/alerts/mutes",
		Summary: "List the repositories whose finding alerts are muted",
		Description: "The repositories of this environment whose new findings are left out of the bell, by repository, each with who muted it and when. " +
			"A muted repository changes nothing else: its findings are still scanned and shown. Needs images.read (Viewer) on the environment.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermImagesRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, _ *EnvironmentPathInput) (*VulnAlertMuteListOutput, error) {
			env := httpx.EnvFrom(ctx)
			if env == nil || d.Alerts == nil || d.Store == nil {
				return nil, vulnScanUnavailable()
			}
			recs, err := d.Alerts.MuteRecords(ctx, env.ID)
			if err != nil {
				return nil, vulnScanFailure(d, "list the mutes", err)
			}
			names := map[string]string{}
			out := make([]VulnAlertMuteBody, 0, len(recs))
			for _, m := range recs {
				out = append(out, VulnAlertMuteBody{Repository: m.Repository, MutedBy: userDisplayName(ctx, d.Store, names, m.MutedBy), MutedAt: m.MutedAt})
			}
			return &VulnAlertMuteListOutput{CacheControl: "no-store", Body: VulnAlertMuteListBody{Mutes: out}}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "muteVulnAlerts", Method: http.MethodPut, Path: "/api/env/{envId}/vulns/alerts/mutes/{repository}",
		Summary: "Mute the finding alerts of a repository",
		Description: "Leaves the repository's new findings out of the bell of this environment from the next read of the bell, for everyone who can read the environment. " +
			"The repository is one URL-escaped path segment ('/' sent as %2F); '-' names images with no name. Muting a repository that is muted already changes and records nothing and answers 200 with changed false. " +
			"422 invalid_repository for a segment that is not a repository. Needs vulns.ignore (Env Admin) on the environment. Audited as vuln.alerts_muted in the same transaction.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermVulnsIgnore, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *VulnAlertMuteInput) (*VulnAlertMuteOutput, error) {
			body, err := setVulnAlertMute(ctx, d, in, true)
			if err != nil {
				return nil, err
			}
			return &VulnAlertMuteOutput{CacheControl: "no-store", Body: body}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "unmuteVulnAlerts", Method: http.MethodDelete, Path: "/api/env/{envId}/vulns/alerts/mutes/{repository}",
		Summary: "Unmute the finding alerts of a repository",
		Description: "Lets the repository's new findings into the bell again from the next read of the bell. The repository is one URL-escaped path segment ('/' sent as %2F); '-' names images with no name. " +
			"Unmuting a repository that is not muted changes and records nothing and answers 200 with changed false. 422 invalid_repository for a segment that is not a repository. " +
			"Needs vulns.ignore (Env Admin) on the environment. Audited as vuln.alerts_unmuted in the same transaction.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermVulnsIgnore, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *VulnAlertMuteInput) (*VulnAlertMuteOutput, error) {
			body, err := setVulnAlertMute(ctx, d, in, false)
			if err != nil {
				return nil, err
			}
			return &VulnAlertMuteOutput{CacheControl: "no-store", Body: body}, nil
		})
}

// setVulnAlertMute mutes or unmutes a repository in one transaction with its audit row. A no-op writes nothing.
func setVulnAlertMute(ctx context.Context, d VulnScanDeps, in *VulnAlertMuteInput, mute bool) (VulnAlertMuteResult, error) {
	p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
	if p == nil {
		return VulnAlertMuteResult{}, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
	}
	if env == nil || !d.vulnAlertMutesReady() {
		return VulnAlertMuteResult{}, vulnScanUnavailable()
	}
	repo, err := muteRepository(in.Repository)
	if err != nil {
		return VulnAlertMuteResult{}, err
	}
	tx, err := d.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return VulnAlertMuteResult{}, vulnScanFailure(d, "begin", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := d.Store.Q.WithTx(tx)
	action := audit.ActionVulnAlertsUnmuted
	var changed bool
	if mute {
		action = audit.ActionVulnAlertsMuted
		changed, err = d.Alerts.Mute(ctx, q, env.ID, repo, p.ID, d.now())
	} else {
		changed, err = d.Alerts.Unmute(ctx, q, env.ID, repo)
	}
	if err != nil {
		return VulnAlertMuteResult{}, vulnScanFailure(d, "change a mute", err)
	}
	if changed {
		if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
			Actor: p.AuditActor(), Action: action, TargetType: targetEnvironment, TargetID: env.ID, EnvID: env.ID,
			Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent, Details: map[string]string{"repository": repo},
		}); err != nil {
			return VulnAlertMuteResult{}, vulnScanFailure(d, "audit", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return VulnAlertMuteResult{}, vulnScanFailure(d, "commit", err)
	}
	return VulnAlertMuteResult{Repository: repo, Muted: mute, Changed: changed}, nil
}
