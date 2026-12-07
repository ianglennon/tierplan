// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The read API of the scan results (Phase 32, D-22, D-01): one environment's images with their scan state, counts, DB
// build and source, and the raw findings of one key. Every answer starts from the environment's own live holders, so
// nothing about another environment's images is read or returned.

// The names a source environment is shown under to a caller who may not read it, or when it is gone (D-01).
const (
	anotherEnvironmentName = "another environment"
	removedEnvironmentName = "a removed environment"
)

// VulnSourceBody says where a scan result came from (D-01).
type VulnSourceBody struct {
	EnvName        string `json:"envName" doc:"The environment the result was scanned in: its name when you may read it (environments.read), otherwise another environment, or a removed environment when it no longer exists"`
	EnvID          string `json:"envId" doc:"The environment's ID. Empty unless you may read the environment"`
	AgentID        string `json:"agentId" doc:"The agent that ran the scan. Empty unless you may read the environment"`
	NodeID         string `json:"nodeId" doc:"The node the scan ran on. Empty unless you may read the environment"`
	ScannerName    string `json:"scannerName" doc:"The scanner that produced the result"`
	ScannerVersion string `json:"scannerVersion" doc:"The scanner's version"`
	ScannerDigest  string `json:"scannerDigest" doc:"The digest of the scanner image the agent reported"`
}

// VulnCountsBody is the findings of one image by severity.
type VulnCountsBody struct {
	Critical int `json:"critical" minimum:"0" doc:"Findings of critical severity"`
	High     int `json:"high" minimum:"0" doc:"Findings of high severity"`
	Medium   int `json:"medium" minimum:"0" doc:"Findings of medium severity"`
	Low      int `json:"low" minimum:"0" doc:"Findings of low severity"`
	Unknown  int `json:"unknown" minimum:"0" doc:"Findings the scanner gave no severity"`
}

// VulnImageBody is one image the environment holds now, with its scan state (D-22).
type VulnImageBody struct {
	Key       string          `json:"key" doc:"The content key in the form the details route takes: the config digest hex, then the platform parts joined with underscores. Empty while the image's content key is not known yet"`
	Platform  string          `json:"platform" doc:"The image's platform, os/arch or os/arch/variant. Empty when its identity could not be read"`
	Names     []string        `json:"names" doc:"The image's tags and digests, sorted"`
	ImageIDs  []string        `json:"imageIds" doc:"The IDs the environment's engines list for the image, sorted"`
	Stacks    []string        `json:"stacks" doc:"The stacks whose containers use the image, sorted"`
	Nodes     int             `json:"nodes" minimum:"0" doc:"How many nodes of the environment hold the image"`
	Used      bool            `json:"used" doc:"Whether a container that is not dead uses the image"`
	State     string          `json:"state" enum:"not_scanned,queued,scanning,scanned,failed,unscannable,stale_db,source_revoked" doc:"Where the image is. queued and scanning still carry the last result; stale_db and source_revoked are results that are due to be replaced; unscannable says why in reason"`
	Code      string          `json:"code" doc:"The failure code of a failed image. Empty otherwise"`
	Reason    string          `json:"reason" doc:"Why an unscannable image cannot be scanned, for example local_socket_only, agent_needs_update or disabled_by_host. Empty otherwise"`
	NextRetry *time.Time      `json:"nextRetry,omitempty" doc:"The earliest the scan of a failed image is tried again. Absent when it is tried at the next pass"`
	Counts    VulnCountsBody  `json:"counts" doc:"The findings by severity. All zero with hasResult false means not scanned, not clean"`
	HasResult bool            `json:"hasResult" doc:"Whether a stored scan result is behind the counts"`
	DBSchema  int             `json:"dbSchema" minimum:"0" doc:"The schema of the vulnerability DB the result was matched against. 0 with no result"`
	DBBuiltAt *time.Time      `json:"dbBuiltAt,omitempty" doc:"The build time of the vulnerability DB the result was matched against. Absent with no result"`
	ScannedAt *time.Time      `json:"scannedAt,omitempty" doc:"When the result was produced. Absent with no result"`
	Via       string          `json:"via" enum:"full,rematch," doc:"full for a scan of the image, rematch for a re-evaluation of its stored package list against a newer DB. Empty with no result"`
	Source    *VulnSourceBody `json:"source,omitempty" doc:"Where the result came from. Absent with no result"`
}

// VulnImageListBody is the answer of the list route.
type VulnImageListBody struct {
	Images []VulnImageBody `json:"images" doc:"Every image the environment holds now, one for each content key (or for each image ID and platform whose key is not known yet), ordered by first name, then platform, then key"`
}

// VulnImageListOutput wraps VulnImageListBody for huma.
type VulnImageListOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnImageListBody
}

// VulnImageReader reads the scan state of an environment's images; *vulnscan.Viewer is one.
type VulnImageReader interface {
	// View lists the images the environment holds now.
	View(ctx context.Context, envID string) ([]vulnscan.ImageState, error)
	// Detail answers one key's state and findings, and false when the environment does not hold the key now.
	Detail(ctx context.Context, envID string, k vulnscan.Key) (vulnscan.ImageState, []scanwire.Finding, bool, error)
}

var _ VulnImageReader = (*vulnscan.Viewer)(nil)

// sourceNamer decides once per source environment whether the caller may read it, and names it.
type sourceNamer struct {
	ctx  context.Context
	d    VulnScanDeps
	p    *rbac.Principal
	seen map[string]*VulnSourceBody
}

func newSourceNamer(ctx context.Context, d VulnScanDeps, p *rbac.Principal) *sourceNamer {
	return &sourceNamer{ctx: ctx, d: d, p: p, seen: map[string]*VulnSourceBody{}}
}

// of returns the source as the caller may see it (D-01): the scanner and its digest always, the environment's name
// and the agent and node IDs only for a caller with environments.read on it.
func (n *sourceNamer) of(src vulnscan.SourceView) *VulnSourceBody {
	b := &VulnSourceBody{
		ScannerName: src.ScannerName, ScannerVersion: src.ScannerVersion, ScannerDigest: src.ScannerDigest,
		EnvName: anotherEnvironmentName,
	}
	id := src.EnvID
	if id == "" {
		return b
	}
	named, ok := n.seen[id]
	if !ok {
		named = &VulnSourceBody{EnvName: anotherEnvironmentName}
		dec := n.d.Checker.Check(n.ctx, n.p, rbac.Requirement{Perm: rbac.PermEnvironmentsRead, Scope: rbac.ScopeEnvironment}, id)
		if dec.Err == nil && dec.Allowed {
			// The IDs are given only for an environment that exists: a removed one has none to show.
			switch e, err := n.d.Envs.Get(n.ctx, id); {
			case err == nil:
				named.EnvID, named.EnvName = id, e.Name
			case errors.Is(err, envs.ErrNotFound):
				named.EnvName = removedEnvironmentName
			}
		}
		n.seen[id] = named
	}
	b.EnvName = named.EnvName
	if named.EnvID != "" {
		b.EnvID, b.AgentID, b.NodeID = id, src.AgentID, src.NodeID
	}
	return b
}

// vulnImageBody maps one image's state to its body.
func vulnImageBody(s vulnscan.ImageState, names *sourceNamer) VulnImageBody {
	b := VulnImageBody{
		Platform: s.Platform, Names: nonNil(s.Names), ImageIDs: nonNil(s.ImageIDs), Stacks: nonNil(s.Stacks), Nodes: s.Nodes, Used: s.Used,
		State: s.State, Code: s.Code, Reason: s.Reason, NextRetry: instantPtr(s.NextRetry),
		Counts:    VulnCountsBody{Critical: s.Counts.Critical, High: s.Counts.High, Medium: s.Counts.Medium, Low: s.Counts.Low, Unknown: s.Counts.Unknown},
		HasResult: s.HasResult, DBSchema: s.DBSchema, DBBuiltAt: instantPtr(s.DBBuiltAt), ScannedAt: instantPtr(s.ScannedAt), Via: s.Via,
	}
	if s.Key != nil {
		b.Key = s.Key.Token()
	}
	if s.HasResult {
		b.Source = names.of(s.Source)
	}
	return b
}

func vulnImagesUnavailable() error {
	return httpx.Problem(http.StatusServiceUnavailable, "vulnscan_unavailable", "Vulnerability scanning is not running on this server.")
}

// registerVulnScanImages registers the read routes of an environment's scan results.
func registerVulnScanImages(r *httpx.Router, d VulnScanDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "listVulnImages", Method: http.MethodGet, Path: "/api/env/{envId}/vulns/images",
		Summary: "List the environment's images with their scan state",
		Description: "Every image the environment holds now, one entry for each content key (or for each image ID and platform whose key is not known yet), with its state " +
			"(not_scanned, queued, scanning, scanned, failed with its code and next retry, unscannable with its reason, stale_db or source_revoked), the findings by severity, the vulnerability DB build and schema, when it was scanned and how, and where the result came from. " +
			"The list is the environment's own images joined with the results it may read: its own, then the shared ones while it shares its results. Nothing about another environment's images is read. " +
			"The source names its environment only to a caller who may read that environment (environments.read), and gives the agent and node IDs only then; any other caller sees another environment and no IDs. " +
			"An image that only the server's own socket holds is unscannable with the reason local_socket_only. Needs images.read (Viewer) on the environment.",
		Tags: []string{"images"},
	}, rbac.Requirement{Perm: rbac.PermImagesRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, _ *EnvironmentPathInput) (*VulnImageListOutput, error) {
			p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
			if p == nil {
				return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
			}
			if env == nil || d.Images == nil || d.Checker == nil || d.Envs == nil {
				return nil, vulnImagesUnavailable()
			}
			states, err := d.Images.View(ctx, env.ID)
			if err != nil {
				return nil, vulnScanFailure(d, "list the images", err)
			}
			names := newSourceNamer(ctx, d, p)
			body := VulnImageListBody{Images: make([]VulnImageBody, 0, len(states))}
			for _, s := range states {
				body.Images = append(body.Images, vulnImageBody(s, names))
			}
			return &VulnImageListOutput{CacheControl: "no-store", Body: body}, nil
		})
}
