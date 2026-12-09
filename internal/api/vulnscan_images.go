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
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/vulns"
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

// VulnImageBadgeBody is the badge state of one image, decided by the server (Phase 34, D-07): the browser draws it and never
// works it out again.
type VulnImageBadgeBody struct {
	State     string `json:"state" enum:"agent_needed,unscannable,vulnerable,failed,scanning,queued,stale_db,not_scanned,clean" doc:"What the image's badge says. agent_needed for every image of a local environment and for one only the local socket holds, then unscannable, then vulnerable when a finding counts for notify, then failed, scanning, queued, stale_db and not_scanned, and clean only for a scanned result with a current DB and nothing that counts for notify. An image with no result is never clean"`
	Reason    string `json:"reason" doc:"Why the image cannot be scanned, for agent_needed and unscannable. Empty otherwise"`
	DBLevel   string `json:"dbLevel" enum:"none,current,stale,escalated" doc:"How old the vulnerability DB the result was matched against is: none with no result or in a local environment, then current, stale or escalated"`
	DBAgeDays int    `json:"dbAgeDays" minimum:"0" doc:"The age of that DB in whole days. 0 when dbLevel is none"`
}

// VulnImageBody is one image the environment holds now, with its scan state (D-22).
type VulnImageBody struct {
	Key       string             `json:"key" doc:"The content key in the form the details route takes: the config digest hex, then the platform parts joined with underscores. Empty while the image's content key is not known yet"`
	Platform  string             `json:"platform" doc:"The image's platform, os/arch or os/arch/variant. Empty when its identity could not be read"`
	Names     []string           `json:"names" doc:"The image's tags and digests, sorted"`
	ImageIDs  []string           `json:"imageIds" doc:"The IDs the environment's engines list for the image, sorted"`
	Stacks    []string           `json:"stacks" doc:"The stacks whose containers use the image, sorted"`
	Nodes     int                `json:"nodes" minimum:"0" doc:"How many nodes of the environment hold the image"`
	Used      bool               `json:"used" doc:"Whether a container that is not dead uses the image"`
	State     string             `json:"state" enum:"not_scanned,queued,scanning,scanned,failed,unscannable,stale_db,source_revoked" doc:"Where the image is. queued and scanning still carry the last result; stale_db and source_revoked are results that are due to be replaced; unscannable says why in reason"`
	Badge     VulnImageBadgeBody `json:"badge" doc:"The badge state the page draws for the image: the server's answer to how far the image is covered, which takes the environment's kind and the DB's age into account"`
	Code      string             `json:"code" doc:"The failure code of a failed image. Empty otherwise"`
	Reason    string             `json:"reason" doc:"Why an unscannable image cannot be scanned, for example local_socket_only, agent_needs_update or disabled_by_host. Empty otherwise"`
	NextRetry *time.Time         `json:"nextRetry,omitempty" doc:"The earliest the scan of a failed image is tried again. Absent when it is tried at the next pass"`
	Counts    VulnCountsBody     `json:"counts" doc:"The findings by severity. All zero with hasResult false means not scanned, not clean"`
	HasResult bool               `json:"hasResult" doc:"Whether a stored scan result is behind the counts"`
	DBSchema  int                `json:"dbSchema" minimum:"0" doc:"The schema of the vulnerability DB the result was matched against. 0 with no result"`
	DBBuiltAt *time.Time         `json:"dbBuiltAt,omitempty" doc:"The build time of the vulnerability DB the result was matched against. Absent with no result"`
	ScannedAt *time.Time         `json:"scannedAt,omitempty" doc:"When the result was produced. Absent with no result"`
	Via       string             `json:"via" enum:"full,rematch," doc:"full for a scan of the image, rematch for a re-evaluation of its stored package list against a newer DB. Empty with no result"`
	Source    *VulnSourceBody    `json:"source,omitempty" doc:"Where the result came from. Absent with no result"`
	// Verdict and Repositories are the policy's view of the image (D-19, D-10).
	Verdict      *VulnVerdictBody `json:"verdict,omitempty" doc:"How the environment's thresholds and active ignores judge the image's findings: the thresholds, the findings by band, the unscored, estimated, ignored, fixable and not fixable ones, how many count for notify and for block, and the worst score. Ignored findings are in ignored only. Unscored ones are in unscored and in no band, and in fixable or noFix like every finding that is not ignored. Absent when the image has no scanned result"`
	Repositories []string         `json:"repositories" doc:"The repositories of the image's names, sorted, in the form an ignore of a repository takes"`
}

// VulnVerdictBody is the verdict of one image, or the sum of the verdicts of the images a stack, service or container uses
// (D-19). Every score is the stored tenths divided by ten, so 98 tenths is 9.8.
type VulnVerdictBody struct {
	NotifyMin      float64 `json:"notifyMin" doc:"The score at and above which a finding counts for the bell and the badges"`
	BlockMin       float64 `json:"blockMin" doc:"The score at and above which a finding counts for the deploy gate"`
	Critical       int     `json:"critical" minimum:"0" doc:"Findings that count and score 9.0 or more"`
	High           int     `json:"high" minimum:"0" doc:"Findings that count and score from 7.0 to below 9.0"`
	Medium         int     `json:"medium" minimum:"0" doc:"Findings that count and score from 4.0 to below 7.0"`
	Low            int     `json:"low" minimum:"0" doc:"Findings that count and score from 0.1 to below 4.0"`
	Unscored       int     `json:"unscored" minimum:"0" doc:"Findings that count and have no score and no usable severity. They are in no band and never in notify or block"`
	Estimated      int     `json:"estimated" minimum:"0" doc:"Findings in a band whose score is the floor of the scanner's severity word, not a score from a source"`
	Ignored        int     `json:"ignored" minimum:"0" doc:"Findings an active ignore applies to. They are in no other count"`
	Fixable        int     `json:"fixable" minimum:"0" doc:"Findings that are not ignored, unscored ones included, and have a fixed version"`
	NoFix          int     `json:"noFix" minimum:"0" doc:"Findings that are not ignored, unscored ones included, and have no fixed version"`
	Notify         int     `json:"notify" minimum:"0" doc:"Findings that count and score at or above notifyMin"`
	NotifyCritical int     `json:"notifyCritical" minimum:"0" doc:"Findings that count for notify and score 9.0 or more"`
	NotifyHigh     int     `json:"notifyHigh" minimum:"0" doc:"Findings that count for notify and score from 7.0 to below 9.0"`
	NotifyMedium   int     `json:"notifyMedium" minimum:"0" doc:"Findings that count for notify and score from 4.0 to below 7.0"`
	NotifyLow      int     `json:"notifyLow" minimum:"0" doc:"Findings that count for notify and score from 0.1 to below 4.0. The four notify counts add up to notify"`
	Block          int     `json:"block" minimum:"0" doc:"Findings that count and score at or above blockMin, fixed version or not"`
	WorstScore     float64 `json:"worstScore" doc:"The highest score among the findings that count, 0 when none does"`
}

// vulnVerdictBody maps a summary and the thresholds it was judged by.
func vulnVerdictBody(t vulns.Thresholds, s vulns.Summary) VulnVerdictBody {
	return VulnVerdictBody{
		NotifyMin: float64(t.NotifyMin) / 10, BlockMin: float64(t.BlockMin) / 10,
		Critical: s.Critical, High: s.High, Medium: s.Medium, Low: s.Low, Unscored: s.Unscored, Estimated: s.Estimated,
		Ignored: s.Ignored, Fixable: s.Fixable, NoFix: s.NoFix, Notify: s.Notify, Block: s.Block,
		NotifyCritical: s.NotifyCritical, NotifyHigh: s.NotifyHigh, NotifyMedium: s.NotifyMedium, NotifyLow: s.NotifyLow,
		WorstScore: float64(s.WorstTenths) / 10,
	}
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

// VulnCVSSBody is one source's scores and vectors for a finding.
type VulnCVSSBody struct {
	V2Score   float64 `json:"v2Score" doc:"The CVSS v2 base score, 0 when the source gave none"`
	V3Score   float64 `json:"v3Score" doc:"The CVSS v3 base score, 0 when the source gave none"`
	V40Score  float64 `json:"v40Score" doc:"The CVSS v4.0 base score, 0 when the source gave none"`
	V2Vector  string  `json:"v2Vector" doc:"The CVSS v2 vector, empty when the source gave none"`
	V3Vector  string  `json:"v3Vector" doc:"The CVSS v3 vector, empty when the source gave none"`
	V40Vector string  `json:"v40Vector" doc:"The CVSS v4.0 vector, empty when the source gave none"`
}

// VulnFindingBody is one vulnerability in one package of an image.
type VulnFindingBody struct {
	VulnID     string                  `json:"vulnId" doc:"The advisory ID, for example CVE-2024-12345"`
	Pkg        string                  `json:"pkg" doc:"The package the vulnerability is in"`
	PkgType    string                  `json:"pkgType" doc:"What kind of package it is, for example os"`
	Installed  string                  `json:"installed" doc:"The version found in the image"`
	Fixed      string                  `json:"fixed" doc:"The version that fixes it. Empty when none is known"`
	Status     string                  `json:"status" doc:"The scanner's status of the finding, for example fixed or affected. Empty when it gave none"`
	Severity   string                  `json:"severity" doc:"The severity, as the scanner gave it"`
	CVSS       map[string]VulnCVSSBody `json:"cvss,omitempty" doc:"The scores by source (nvd, redhat, ghsa, and so on). Absent for a finding with no scores, which is not a zero score"`
	DataSource string                  `json:"dataSource" doc:"The advisory database the finding came from. Empty when the scanner gave none"`
	Effective  VulnEffectiveBody       `json:"effective" doc:"The score the policy judges the finding by, the first of these that exists: NVD v3.x, NVD v4.0, the finding's own data source (dataSource) v3.x then v4.0, any other source's v3.x, any other source's v4.0 (those two with ghsa first, then by name), v2.0 (NVD first, then the others), the floor of the severity word marked as estimated, otherwise unscored"`
	Band       string                  `json:"band" enum:"critical,high,medium,low," doc:"The band of the effective score: critical 9.0 and above, high 7.0, medium 4.0, low 0.1. Empty when the finding is unscored"`
	Fixable    bool                    `json:"fixable" doc:"Whether the finding has a fixed version"`
	Notify     bool                    `json:"notify" doc:"Whether the finding counts for the bell and the badges: not ignored and at or above the environment's notify threshold. Never true for an unscored finding"`
	Block      bool                    `json:"block" doc:"Whether the finding counts for the deploy gate: not ignored and at or above the environment's block threshold. Never true for an unscored finding"`
	Ignored    bool                    `json:"ignored" doc:"Whether an active ignore applies to the finding. Only true when showIgnored is set, as ignored findings are left out otherwise"`
	Ignore     *VulnFindingIgnoreBody  `json:"ignore,omitempty" doc:"The ignore that applies, when ignored is true"`
}

// VulnEffectiveBody is the effective score of one finding (D-03).
type VulnEffectiveBody struct {
	Score   float64 `json:"score" doc:"The score, one decimal. 0 for an unscored finding"`
	Version string  `json:"version" enum:"3.x,4.0,2.0," doc:"The CVSS version of the score. Empty for an estimated or unscored finding"`
	Source  string  `json:"source" doc:"The source of the score, for example nvd. Empty for an estimated or unscored finding"`
	Kind    string  `json:"kind" enum:"scored,estimated,unscored" doc:"scored is a CVSS score of a source, estimated the floor of the scanner's severity word, unscored neither"`
}

// VulnFindingIgnoreBody is the ignore that applies to a finding.
type VulnFindingIgnoreBody struct {
	ID        string     `json:"id" doc:"The ignore's ID"`
	Scope     string     `json:"scope" enum:"environment,all" doc:"environment for an ignore of this environment only, all for one of every environment"`
	Category  string     `json:"category" doc:"Why the vulnerability is ignored, as the person chose it"`
	Reason    string     `json:"reason" doc:"The reason the person gave"`
	ExpiresAt *time.Time `json:"expiresAt" nullable:"true" doc:"When the ignore stops applying. Null when it never expires"`
	// CreatedBy and CreatedAt are filled by the findings route for the lines of one image, so the page can say who ignored a finding.
	CreatedBy string     `json:"createdBy,omitempty" doc:"Display name of who created the ignore. Only the findings route's finding lines (key) carry it; empty when that person is gone"`
	CreatedAt *time.Time `json:"createdAt,omitempty" doc:"When the ignore was created. Only the findings route's finding lines (key) carry it"`
}

// VulnImageDetailBody is the answer of the key route: the image's entry and its raw findings.
type VulnImageDetailBody struct {
	Image    VulnImageBody     `json:"image" doc:"The image's entry, the same as in the list"`
	Findings []VulnFindingBody `json:"findings" doc:"The findings of the stored result, critical first, then by vulnerability ID, then by package. Empty when the image has no result"`
}

// VulnImageDetailOutput wraps VulnImageDetailBody for huma.
type VulnImageDetailOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnImageDetailBody
}

// VulnImageInput is the path of the key route.
type VulnImageInput struct {
	EnvironmentPathInput
	Key         string `path:"key" maxLength:"200" doc:"The image's content key, as the list gives it: the 64 hex digits of the config digest, then the platform parts, joined with underscores (for example <hex>_linux_arm64_v8)"`
	ShowIgnored bool   `query:"showIgnored" doc:"List the findings an active ignore applies to as well, each with ignored true and its ignore. By default they are left out of the findings, and in either case they are in no count but ignored"`
}

// VulnImageReader reads the scan state of an environment's images; *vulnscan.Viewer is one.
type VulnImageReader interface {
	// View lists the images the environment holds now.
	View(ctx context.Context, envID string) ([]vulnscan.ImageState, error)
	// DetailVerdicts answers one key's state, findings and a verdict per finding in the findings' order, and false when
	// the environment does not hold the key now.
	DetailVerdicts(ctx context.Context, envID string, k vulnscan.Key) (vulnscan.ImageState, []scanwire.Finding, []vulns.Verdict, bool, error)
	// Rollups sums the verdicts of the images each stack, swarm service and container of the environment uses, and says each
	// group's badge state. local is true for an environment of kind local.
	Rollups(ctx context.Context, envID string, local bool) (vulnscan.EnvRollups, error)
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

// vulnImageBody maps one image's state to its body. local is whether the environment is a local one, whose images are all
// agent_needed, and at the moment the badge's DB age is measured at.
func vulnImageBody(s vulnscan.ImageState, names *sourceNamer, local bool, at time.Time) VulnImageBody {
	badge := vulnscan.ImageBadge(s, local, at)
	b := VulnImageBody{
		Badge:    VulnImageBadgeBody{State: badge.State, Reason: badge.Reason, DBLevel: badge.DBLevel, DBAgeDays: badge.DBAgeDays},
		Platform: s.Platform, Names: nonNil(s.Names), ImageIDs: nonNil(s.ImageIDs), Stacks: nonNil(s.Stacks), Nodes: s.Nodes, Used: s.Used,
		State: s.State, Code: s.Code, Reason: s.Reason, NextRetry: instantPtr(s.NextRetry),
		Counts:    VulnCountsBody{Critical: s.Counts.Critical, High: s.Counts.High, Medium: s.Counts.Medium, Low: s.Counts.Low, Unknown: s.Counts.Unknown},
		HasResult: s.HasResult, DBSchema: s.DBSchema, DBBuiltAt: instantPtr(s.DBBuiltAt), ScannedAt: instantPtr(s.ScannedAt), Via: s.Via,
		Repositories: nonNil(s.Repositories),
	}
	if s.Verdict != nil {
		v := vulnVerdictBody(s.Verdict.Thresholds, s.Verdict.Summary)
		b.Verdict = &v
	}
	if s.Key != nil {
		b.Key = s.Key.Token()
	}
	if s.HasResult {
		b.Source = names.of(s.Source)
	}
	return b
}

// vulnFindingBodies maps the findings with their verdicts, which are in the same order. A finding an active ignore applies
// to is left out unless showIgnored is set (D-12).
func vulnFindingBodies(fs []scanwire.Finding, vs []vulns.Verdict, showIgnored bool) []VulnFindingBody {
	out := make([]VulnFindingBody, 0, len(fs))
	for i, f := range fs {
		var v vulns.Verdict
		if i < len(vs) {
			v = vs[i]
		}
		if v.Ignore != nil && !showIgnored {
			continue
		}
		b := VulnFindingBody{
			VulnID: f.ID, Pkg: f.Pkg, PkgType: f.PkgType, Installed: f.Installed, Fixed: f.Fixed, Status: f.Status,
			Severity: f.Severity, DataSource: f.DataSource,
			Effective: VulnEffectiveBody{Score: v.Score.Value(), Version: v.Score.Version, Source: v.Score.Source, Kind: string(v.Score.Kind)},
			Band:      string(v.Band), Fixable: v.Fixable, Notify: v.Notify, Block: v.Block,
		}
		if v.Score.Kind == "" {
			b.Effective.Kind = string(vulns.KindUnscored)
		}
		if ig := v.Ignore; ig != nil {
			b.Ignored = true
			b.Ignore = &VulnFindingIgnoreBody{ID: ig.ID, Scope: ig.Scope(), Category: ig.Category, Reason: ig.Reason, ExpiresAt: instantPtr(ig.ExpiresAt)}
		}
		if len(f.CVSS) > 0 {
			b.CVSS = make(map[string]VulnCVSSBody, len(f.CVSS))
			for src, c := range f.CVSS {
				b.CVSS[src] = VulnCVSSBody{
					V2Score: c.V2Score, V3Score: c.V3Score, V40Score: c.V40Score,
					V2Vector: c.V2Vector, V3Vector: c.V3Vector, V40Vector: c.V40Vector,
				}
			}
		}
		out = append(out, b)
	}
	return out
}

// VulnCoverageBody counts the images behind a roll-up by what keeps them from a clean answer (Phase 34, G7). An image is counted by
// its gap whatever its findings, so a group that is vulnerable still says that an image is scanning or failed.
type VulnCoverageBody struct {
	AgentNeeded int `json:"agentNeeded" minimum:"0" doc:"Images on a host only the local socket reaches, so a scan needs an agent"`
	Unscannable int `json:"unscannable" minimum:"0" doc:"Images no agent can scan, for another reason than the local socket"`
	Failed      int `json:"failed" minimum:"0" doc:"Images whose last scan failed"`
	Scanning    int `json:"scanning" minimum:"0" doc:"Images being scanned now"`
	Queued      int `json:"queued" minimum:"0" doc:"Images waiting for a scan"`
	Stale       int `json:"stale" minimum:"0" doc:"Images whose result is due to be replaced: its vulnerability DB is stale or newer ones exist"`
	NotScanned  int `json:"notScanned" minimum:"0" doc:"Images that were never scanned. A revoked source is in revoked, not here"`
	Revoked     int `json:"revoked" minimum:"0" doc:"Images whose result came from a source that was revoked. Their findings are in the verdict, and for the state they count as not scanned"`
}

// VulnRollupBody is the verdicts of the images one stack, swarm service or container uses (D-19).
type VulnRollupBody struct {
	Name      string           `json:"name" doc:"The stack or service name, or the container's name. Empty for the environment"`
	ID        string           `json:"id" doc:"The container's ID. Empty for a stack or a service"`
	NodeID    string           `json:"nodeId" doc:"The node the container runs on. Empty for a stack or a service"`
	Verdict   VulnVerdictBody  `json:"verdict" doc:"The sum of the verdicts of the distinct images the group uses, so an image three containers share counts once. worstScore is the highest. An image whose source was revoked keeps its findings here, as in the image list; an image with no verdict adds nothing"`
	Images    int              `json:"images" minimum:"0" doc:"How many distinct images the group uses"`
	Unscanned int              `json:"unscanned" minimum:"0" doc:"How many of them have no verdict at all: never scanned, or unscannable with no result. An image whose source was revoked has a verdict and is counted in coverage.revoked"`
	State     string           `json:"state" enum:"agent_needed,unscannable,vulnerable,failed,scanning,queued,stale_db,not_scanned,clean" doc:"What the group's badge says, decided by the server: agent_needed when any image is, then unscannable, then vulnerable when the verdict's notify is above 0, then failed, scanning, queued, stale_db and not_scanned when any image is in that state, else clean. A group with an image that is not covered is never clean, and every group of a local environment is agent_needed"`
	Reason    string           `json:"reason" doc:"Why the host cannot be scanned, for agent_needed and unscannable. Empty otherwise"`
	Coverage  VulnCoverageBody `json:"coverage" doc:"The images behind the group by what keeps them from a clean answer, for the badge's tooltip"`
	FailCode  string           `json:"failCode" doc:"The failure code of the first failed image. Empty when none failed"`
	NextRetry *time.Time       `json:"nextRetry,omitempty" doc:"The earliest the scan of a failed image is tried again. Absent when none failed or the next pass tries it"`
	DBLevel   string           `json:"dbLevel" enum:"none,current,stale,escalated" doc:"The worst staleness level of the vulnerability DBs the group's results were matched against. none with no result, and in a local environment"`
	DBAgeDays int              `json:"dbAgeDays" minimum:"0" doc:"The largest age of those DBs in whole days. 0 when dbLevel is none"`
	ScannedAt *time.Time       `json:"scannedAt,omitempty" doc:"The oldest scan time among the images that have a verdict. Absent when none has"`
}

// VulnRunningScanBody is a vulnerability scan of the environment that has not ended: what the page shows as scanning, with its progress.
type VulnRunningScanBody struct {
	JobID    string `json:"jobId" doc:"The scan job: read it at GET /api/env/{envId}/vulns/scan/jobs/{jobId} or follow it at .../stream"`
	State    string `json:"state" enum:"running" doc:"running: a job that has ended is not listed"`
	Scope    string `json:"scope" enum:"image,stack,environment" doc:"What was asked to be scanned"`
	Image    string `json:"image" doc:"The image asked for, empty unless the scope is image"`
	Platform string `json:"platform" doc:"The platform asked for, empty for every platform"`
	Stack    string `json:"stack" doc:"The stack asked for, empty unless the scope is stack"`
	Done     int    `json:"done" minimum:"0" doc:"How many of the job's images have ended"`
	Total    int    `json:"total" minimum:"0" doc:"How many images the job holds"`
}

// VulnSummaryBody is the answer of the summary route.
type VulnSummaryBody struct {
	NotifyMin   float64               `json:"notifyMin" doc:"The environment's notify threshold, as a score"`
	BlockMin    float64               `json:"blockMin" doc:"The environment's block threshold, as a score"`
	Environment VulnRollupBody        `json:"environment" doc:"The environment's own roll-up over the distinct images at least one container uses, so its verdict.notify is the count the bell and the dashboard tile show. Its state is agent_needed for a local environment, and not_scanned when no container uses an image"`
	Local       bool                  `json:"local" doc:"Whether the environment is the server's own local socket, which is scanned only through an agent"`
	ScanOn      bool                  `json:"scanOn" doc:"Whether scanning is on for the environment: its own setting over the instance default. False too when the server holds no scan policy"`
	LastScanAt  *time.Time            `json:"lastScanAt,omitempty" doc:"The newest time any of the environment's images was scanned. Absent when none was"`
	Scans       []VulnRunningScanBody `json:"scans" doc:"The environment's vulnerability scans that have not ended, newest first. Empty when none runs or the server keeps no scan jobs"`
	Stacks      []VulnRollupBody      `json:"stacks" doc:"One roll-up for each stack that uses an image of the environment, ordered by name"`
	Services    []VulnRollupBody      `json:"services" doc:"One roll-up for each swarm service whose containers use an image, ordered by name"`
	Containers  []VulnRollupBody      `json:"containers" doc:"One roll-up for each live container, ordered by name and then ID"`
}

// VulnSummaryOutput wraps VulnSummaryBody for huma.
type VulnSummaryOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnSummaryBody
}

func vulnRollupBody(r vulnscan.Rollup, t vulns.Thresholds) VulnRollupBody {
	c := r.Coverage
	return VulnRollupBody{
		Name: r.Name, ID: r.ID, NodeID: r.NodeID, Verdict: vulnVerdictBody(t, r.Summary), Images: r.Images, Unscanned: r.Unscanned,
		State: r.State, Reason: r.Reason,
		Coverage: VulnCoverageBody{
			AgentNeeded: c.AgentNeeded, Unscannable: c.Unscannable, Failed: c.Failed, Scanning: c.Scanning, Queued: c.Queued,
			Stale: c.Stale, NotScanned: c.NotScanned, Revoked: c.Revoked,
		},
		FailCode: r.FailCode, NextRetry: instantPtr(r.NextRetry), DBLevel: r.DBLevel, DBAgeDays: r.DBAgeDays, ScannedAt: instantPtr(r.ScannedAt),
	}
}

func vulnRollupBodies(rs []vulnscan.Rollup, t vulns.Thresholds) []VulnRollupBody {
	out := make([]VulnRollupBody, 0, len(rs))
	for _, r := range rs {
		out = append(out, vulnRollupBody(r, t))
	}
	return out
}

// The problem types of the key route.
const (
	problemVulnImageNotFound = "vuln_image_not_found"
	problemVulnImageBadKey   = "invalid_vuln_image_key"
)

// envIsLocal reports whether the environment is the server's own socket, whose images are all agent_needed (D-10). httpx.Env has
// no kind, so it is read from the environments service.
func (d VulnScanDeps) envIsLocal(ctx context.Context, envID string) (bool, error) {
	e, err := d.Envs.Get(ctx, envID)
	if err != nil {
		return false, err
	}
	return e.Kind == envs.KindLocal, nil
}

// runningScans are the environment's vulnerability scan jobs that have not ended, newest first, never nil.
func (d VulnScanDeps) runningScans(envID string) []VulnRunningScanBody {
	out := []VulnRunningScanBody{}
	if d.Jobs == nil {
		return out
	}
	for _, j := range d.Jobs.List(func(j jobs.Job) bool { return vulnScanJobOf(j, envID) && !j.Finished() }) {
		b := vulnScanJobBody(j)
		out = append(out, VulnRunningScanBody{
			JobID: b.ID, State: b.State, Scope: b.Scope, Image: b.Image, Platform: b.Platform, Stack: b.Stack, Done: b.Done, Total: b.Total,
		})
	}
	return out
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
			"The list is the environment's own images joined with the results it may read: its own, then the shared ones (an environment that does not share its own results still reads the shared ones of others). Nothing about another environment's images is read. " +
			"The source names its environment only to a caller who may read that environment (environments.read), and gives the agent and node IDs only then; any other caller sees another environment and no IDs. " +
			"Each scanned image carries its verdict (the thresholds and the findings by band, the unscored, estimated, ignored, fixable and not fixable ones, how many count for notify and for block, and the worst score) and its repositories; an image with no scanned result has no verdict. " +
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
			local, err := d.envIsLocal(ctx, env.ID)
			if err != nil {
				return nil, vulnScanFailure(d, "read the environment", err)
			}
			states, err := d.Images.View(ctx, env.ID)
			if err != nil {
				return nil, vulnScanFailure(d, "list the images", err)
			}
			names, at := newSourceNamer(ctx, d, p), d.now()
			body := VulnImageListBody{Images: make([]VulnImageBody, 0, len(states))}
			for _, s := range states {
				body.Images = append(body.Images, vulnImageBody(s, names, local, at))
			}
			return &VulnImageListOutput{CacheControl: "no-store", Body: body}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "getVulnImage", Method: http.MethodGet, Path: "/api/env/{envId}/vulns/images/{key}",
		Summary: "Read the raw findings of one image of the environment",
		Description: "The image's entry, the same as in the list, and the findings of its stored result: critical first, then by vulnerability ID, then by package, each with its CVSS scores by source. " +
			"Each finding carries its effective score ({score, version, source, kind}), its band, whether it is fixable and whether it counts for notify and for block under the environment's thresholds, and the image carries its verdict. " +
			"Findings an active ignore applies to are left out, and out of every count, unless showIgnored is true: then they are listed with ignored true and the ignore's ID, scope, category, reason and expiry. " +
			"The key is the one the list gives. It is answered only while this environment holds the image now: a key the environment does not hold is 404 vuln_image_not_found, " +
			"the same answer whether or not another environment holds it. A key that is not a config digest and platform is 422 invalid_vuln_image_key. Needs images.read (Viewer) on the environment.",
		Tags: []string{"images"},
	}, rbac.Requirement{Perm: rbac.PermImagesRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *VulnImageInput) (*VulnImageDetailOutput, error) {
			p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
			if p == nil {
				return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
			}
			if env == nil || d.Images == nil || d.Checker == nil || d.Envs == nil {
				return nil, vulnImagesUnavailable()
			}
			k, err := vulnscan.ParseToken(in.Key)
			if err != nil {
				return nil, httpx.Problem(http.StatusUnprocessableEntity, problemVulnImageBadKey,
					"That is not an image key. Use the key the list of images gives: the digest's 64 hex digits, then the platform parts, joined with underscores.")
			}
			local, err := d.envIsLocal(ctx, env.ID)
			if err != nil {
				return nil, vulnScanFailure(d, "read the environment", err)
			}
			state, findings, verdicts, held, err := d.Images.DetailVerdicts(ctx, env.ID, k)
			if err != nil {
				return nil, vulnScanFailure(d, "read the image", err)
			}
			if !held {
				return nil, httpx.Problem(http.StatusNotFound, problemVulnImageNotFound, "This environment does not hold that image.")
			}
			return &VulnImageDetailOutput{CacheControl: "no-store", Body: VulnImageDetailBody{
				Image: vulnImageBody(state, newSourceNamer(ctx, d, p), local, d.now()), Findings: vulnFindingBodies(findings, verdicts, in.ShowIgnored),
			}}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "getVulnSummary", Method: http.MethodGet, Path: "/api/env/{envId}/vulns/summary",
		Summary: "Sum the environment's findings by stack, service and container",
		Description: "The environment's notify and block thresholds and a roll-up for each stack, each swarm service and each container that uses an image of the environment. " +
			"A roll-up sums the verdicts of the distinct images its group uses, so an image three containers of a service share counts once for that service; worstScore is the highest score. " +
			"Findings an active ignore applies to are in ignored only. Unscored ones are in unscored and in no band, and in fixable or noFix like every finding that is not ignored. An image with no verdict (never scanned) is counted in unscanned and adds no findings. An image whose source was revoked keeps its findings in the sums, as in the image list, and is counted in coverage.revoked; for the state it counts as not scanned, so its group is never clean. " +
			"Each roll-up says its badge state (agent_needed, unscannable, vulnerable, failed, scanning, queued, stale_db, not_scanned or clean, in that order of precedence), the coverage gaps behind it, the failure code and next retry of a failed image, the DB's staleness and the oldest scan time, so a page draws a state and works none out. Every group of a local environment is agent_needed. " +
			"The environment's own roll-up (environment) covers the images containers use, so its notify count is the bell's; local says whether the environment is the server's own socket, scanOn whether scanning is on, lastScanAt when an image was last scanned, and scans lists the vulnerability scans that have not ended with their progress. " +
			"Every list is ordered by name and then ID, and is empty for an environment with no images. Scores are given as a number with one decimal. Needs images.read (Viewer) on the environment.",
		Tags: []string{"images"},
	}, rbac.Requirement{Perm: rbac.PermImagesRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, _ *EnvironmentPathInput) (*VulnSummaryOutput, error) {
			p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
			if p == nil {
				return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
			}
			if env == nil || d.Images == nil || d.Checker == nil || d.Envs == nil {
				return nil, vulnImagesUnavailable()
			}
			local, err := d.envIsLocal(ctx, env.ID)
			if err != nil {
				return nil, vulnScanFailure(d, "read the environment", err)
			}
			roll, err := d.Images.Rollups(ctx, env.ID, local)
			if err != nil {
				return nil, vulnScanFailure(d, "sum the findings", err)
			}
			t := roll.Thresholds
			scanOn := false
			if d.Policy != nil {
				pol, err := d.Policy.Effective(ctx, env.ID)
				if err != nil {
					return nil, vulnScanFailure(d, "read the scanning policy", err)
				}
				scanOn = pol.Enabled
			}
			return &VulnSummaryOutput{CacheControl: "no-store", Body: VulnSummaryBody{
				NotifyMin: float64(t.NotifyMin) / 10, BlockMin: float64(t.BlockMin) / 10,
				Environment: vulnRollupBody(roll.Environment, t), Local: local, ScanOn: scanOn, LastScanAt: instantPtr(roll.LastScanAt),
				Scans:  d.runningScans(env.ID),
				Stacks: vulnRollupBodies(roll.Stacks, t), Services: vulnRollupBodies(roll.Services, t), Containers: vulnRollupBodies(roll.Containers, t),
			}}, nil
		})
}
