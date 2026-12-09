// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The Vulnerabilities page's one read (Phase 34, D-01, FIND-01): the findings of every environment the caller holds images.read
// on, grouped by image. The server filters, counts and caps; the browser draws rows and decides nothing. The route reads
// verdicts through the Viewer and never calls the scanner or changes a result.

// VulnFindingsReader reads what an environment holds and judges it; *vulnscan.Viewer is one.
type VulnFindingsReader interface {
	// Held lists every image the environment holds now.
	Held(ctx context.Context, envID string) (vulnscan.Held, error)
	// Rules reads the environment's thresholds and active ignores once.
	Rules(ctx context.Context, envID string) (vulnscan.Rules, error)
	// Evaluate judges one held image's stored findings under the rules, a verdict per finding in the findings' order.
	Evaluate(ctx context.Context, img vulnscan.HeldImage, r vulnscan.Rules) (vulns.Evaluation, []scanwire.Finding, error)
}

var _ VulnFindingsReader = (*vulnscan.Viewer)(nil)

// VulnFindingsInput is the query of GET /api/vulns/findings.
type VulnFindingsInput struct {
	Env         string `query:"env" maxLength:"2048" doc:"Only these environments, by ID, comma separated. An ID the caller cannot read images on is ignored, as one that does not exist"`
	Severity    string `query:"severity" enum:",critical,high,medium,low" doc:"Only findings whose effective score is in this band or above: critical 9.0, high 7.0, medium 4.0, low 0.1 (low is every scored finding). Unscored findings are never filtered by it. Applied before the 500-row cap, and never to the chips"`
	Fixable     string `query:"fixable" enum:",fixable,nofix" doc:"fixable keeps findings with a fixed version, nofix those without one. Applied before the 500-row cap"`
	ShowIgnored bool   `query:"showIgnored" doc:"Also list the findings an active ignore applies to, each with ignored true. They are left out by default"`
	Group       string `query:"group" enum:",image" doc:"How the answer is grouped: image (the default)"`
	Q           string `query:"q" maxLength:"200" doc:"Search: a case-insensitive substring of a vulnerability ID, a package or an image repository, at most 200 characters. Applied before the 500-row cap"`
	Key         string `query:"key" maxLength:"200" doc:"One image's content key, as the images list gives it. It needs exactly one environment in env (else 422): the answer holds that image only, and its rows carry the finding lines"`
}

// VulnFindingsChipsBody is how many scored finding lines each severity chip counts. They count after every filter but the severity,
// so they are the same whatever severity is chosen.
type VulnFindingsChipsBody struct {
	All      int `json:"all" minimum:"0" doc:"Every scored finding line that passes the other filters"`
	Medium   int `json:"medium" minimum:"0" doc:"Those with an effective score of 4.0 or more"`
	High     int `json:"high" minimum:"0" doc:"Those with an effective score of 7.0 or more"`
	Critical int `json:"critical" minimum:"0" doc:"Those with an effective score of 9.0 or more"`
}

// VulnFindingsBandsBody is the finding lines of one image row by band.
type VulnFindingsBandsBody struct {
	Critical int `json:"critical" minimum:"0" doc:"Lines scoring 9.0 or more"`
	High     int `json:"high" minimum:"0" doc:"Lines scoring from 7.0 to below 9.0"`
	Medium   int `json:"medium" minimum:"0" doc:"Lines scoring from 4.0 to below 7.0"`
	Low      int `json:"low" minimum:"0" doc:"Lines scoring from 0.1 to below 4.0"`
}

// VulnFindingsContainerBody is a container that uses an image.
type VulnFindingsContainerBody struct {
	ID      string `json:"id" doc:"The container's ID"`
	Name    string `json:"name" doc:"The container's name"`
	Service string `json:"service" doc:"The swarm service it belongs to. Empty for a standalone container"`
	NodeID  string `json:"nodeId" doc:"The node it runs on"`
}

// VulnFindingsImageBody is one image of one environment with its finding lines that pass the filters.
type VulnFindingsImageBody struct {
	EnvID            string                      `json:"envId" doc:"The environment that holds the image"`
	EnvName          string                      `json:"envName" doc:"Its name"`
	Key              string                      `json:"key" doc:"The image's content key, in the form the images routes take"`
	Platform         string                      `json:"platform" doc:"The image's platform. Empty when its identity could not be read"`
	Names            []string                    `json:"names" doc:"The image's tags and digests, sorted"`
	Repositories     []string                    `json:"repositories" doc:"The repositories of those names, sorted"`
	Repository       string                      `json:"repository" doc:"The repository Mute alerts acts on: the first of repositories. Empty for an image with no name"`
	WorstScore       float64                     `json:"worstScore" doc:"The highest effective score among the lines. 0 in the unscored section"`
	Counts           VulnFindingsBandsBody       `json:"counts" doc:"The scored lines by band. All zero in the unscored section"`
	Unscored         int                         `json:"unscored" minimum:"0" doc:"How many unscored lines the row holds. 0 in the scored groups: unscored findings are answered in the unscored section only"`
	Fixable          int                         `json:"fixable" minimum:"0" doc:"How many of the lines have a fixed version"`
	Stacks           []string                    `json:"stacks" doc:"The stacks whose containers use the image, sorted"`
	Services         []string                    `json:"services" doc:"The swarm services whose containers use the image, sorted"`
	Containers       []VulnFindingsContainerBody `json:"containers" doc:"The live containers that use the image, by name"`
	Used             bool                        `json:"used" doc:"Whether a container that is not dead uses the image"`
	Muted            bool                        `json:"muted" doc:"Whether alerts of the image's repository are muted in this environment"`
	ScannedAt        *time.Time                  `json:"scannedAt,omitempty" doc:"When the image's result was produced"`
	Findings         []VulnFindingBody           `json:"findings,omitempty" doc:"With key: the image's scored finding lines that pass the filters, highest score first, then by vulnerability ID and package"`
	UnscoredFindings []VulnFindingBody           `json:"unscoredFindings,omitempty" doc:"With key: the image's unscored finding lines that pass the filters other than the severity"`
}

// VulnFindingsGroupBody is the images of one environment among the rows returned.
type VulnFindingsGroupBody struct {
	EnvID      string                  `json:"envId" doc:"The environment"`
	EnvName    string                  `json:"envName" doc:"Its name"`
	LastScanAt *time.Time              `json:"lastScanAt,omitempty" doc:"The newest time any of the environment's images was scanned"`
	Images     []VulnFindingsImageBody `json:"images" doc:"The environment's images among the rows returned, in the answer's order: worst score first, then image name, content key"`
}

// VulnFindingsUnscoredBody is the findings that have no score and no usable severity, which are in no chip, count or worst score.
type VulnFindingsUnscoredBody struct {
	Images    []VulnFindingsImageBody `json:"images" doc:"The images with an unscored line that passes the filters other than the severity, by image name, content key, environment name and ID"`
	Total     int                     `json:"total" minimum:"0" doc:"How many such images match, whatever the cap"`
	Truncated bool                    `json:"truncated" doc:"True when total is more than the images returned"`
}

// VulnFindingsBody is the answer of GET /api/vulns/findings.
type VulnFindingsBody struct {
	Groups             []VulnFindingsGroupBody  `json:"groups" doc:"One group for each environment that has images among the rows returned, by environment name. An environment the caller holds no images.read on is absent"`
	Total              int                      `json:"total" minimum:"0" doc:"How many image rows match the filters, whatever the cap"`
	Truncated          bool                     `json:"truncated" doc:"True when total is more than the rows returned"`
	Chips              VulnFindingsChipsBody    `json:"chips" doc:"How many scored finding lines each severity chip counts, after every filter but the severity"`
	Unscored           VulnFindingsUnscoredBody `json:"unscored" doc:"The unscored findings, by image"`
	Coverage           string                   `json:"coverage" enum:"none,partial,complete" doc:"How far scanning reaches over the images of the environments that were read: none when no image has a result, complete when every one has, else partial"`
	UnscannedImages    int                      `json:"unscannedImages" minimum:"0" doc:"How many images of those environments have no result"`
	AgentNeeded        []FailedEnvironmentBody  `json:"agentNeeded" doc:"Local environments: they are scanned only through an agent, so they add no row, chip or count even when a shared result gives an image a verdict"`
	ScanOff            []FailedEnvironmentBody  `json:"scanOff" doc:"Environments whose scanning is off: they add nothing"`
	NotScanned         []FailedEnvironmentBody  `json:"notScanned" doc:"Environments that hold images none of which has a result yet"`
	FailedEnvironments []FailedEnvironmentBody  `json:"failedEnvironments" doc:"Environments whose images could not be read just now; the others are answered"`
}

// VulnFindingsOutput wraps VulnFindingsBody for huma.
type VulnFindingsOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnFindingsBody
}

// findingLine is one finding of one image with its verdict.
type findingLine struct {
	f scanwire.Finding
	v vulns.Verdict
}

// scored says whether the line has an effective score: an unscored finding is in no band.
func (l findingLine) scored() bool { return l.v.Band != vulns.BandNone }

// findingsImage is one held image of one environment with every line of its stored result judged.
type findingsImage struct {
	env   envs.Environment
	img   vulnscan.HeldImage
	lines []findingLine
}

// The states an environment can be left out in, before any image of it is read.
const (
	findingsEnvAgentNeeded = "agent_needed"
	findingsEnvScanOff     = "scan_off"
)

// findingsEnvRead is what the read of one environment gave.
type findingsEnvRead struct {
	// state is findingsEnvAgentNeeded or findingsEnvScanOff when the environment adds nothing, empty when it was read.
	state string
	// held is how many images the environment holds, and scanned how many of them have a stored result.
	held, scanned int
	// images are the images with a stored result.
	images []*findingsImage
	// lastScan is the newest time an image of the environment was scanned.
	lastScan time.Time
	// mutes are the repositories whose alerts are muted in the environment.
	mutes map[string]bool
}

// findingsRow is an image row with what the order and the cap read.
type findingsRow struct {
	body  VulnFindingsImageBody
	image *findingsImage
	// worst is the highest effective score of the row's lines in tenths.
	worst int
}

func registerVulnFindings(r *httpx.Router, d VulnScanDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "listVulnFindings", Method: http.MethodGet, Path: "/api/vulns/findings",
		Summary: "The vulnerability findings of every environment the caller may read, by image",
		Description: "One group for each environment that has images with findings, by environment name, each image with its worst score, its findings by band and where it runs. " +
			"It needs images.read on each environment it answers: an environment the caller does not hold images.read on is left out, and so is its name, rows, counts and failures. " +
			"env chooses environments by ID; an ID the caller cannot read is ignored, as one that does not exist.",
		Tags: []string{"images"},
	}, rbac.SelfService, func(ctx context.Context, in *VulnFindingsInput) (*VulnFindingsOutput, error) {
		return listVulnFindings(ctx, d, in)
	})
}

func listVulnFindings(ctx context.Context, d VulnScanDeps, in *VulnFindingsInput) (*VulnFindingsOutput, error) {
	p := httpx.PrincipalFrom(ctx)
	if p == nil {
		return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
	}
	if d.Findings == nil || d.Checker == nil || d.Envs == nil {
		return nil, vulnImagesUnavailable()
	}
	_, perEnv, err := d.Checker.EffectivePermissions(ctx, p)
	if err != nil {
		return nil, vulnScanFailure(d, "read the permissions", err)
	}
	all, err := d.Envs.List(ctx)
	if err != nil {
		return nil, vulnScanFailure(d, "list the environments", err)
	}
	chosen := splitIDs(in.Env)
	var list []envs.Environment
	for _, e := range all {
		if !e.Enabled || !canIn(perEnv, e.ID, rbac.PermImagesRead) {
			continue
		}
		if len(chosen) > 0 && !slices.Contains(chosen, e.ID) {
			continue
		}
		list = append(list, e)
	}
	results := fleetReadEachWithin(ctx, FleetDeps{}, list, fleetEnvTimeout, func(ctx context.Context, env envs.Environment) (findingsEnvRead, int, error) {
		got, err := d.readFindingsEnv(ctx, env)
		return got, 0, err
	})

	body := VulnFindingsBody{
		Groups: []VulnFindingsGroupBody{}, Coverage: "none",
		Unscored:    VulnFindingsUnscoredBody{Images: []VulnFindingsImageBody{}},
		AgentNeeded: []FailedEnvironmentBody{}, ScanOff: []FailedEnvironmentBody{}, NotScanned: []FailedEnvironmentBody{}, FailedEnvironments: []FailedEnvironmentBody{},
	}
	var rows []findingsRow
	lastScan := map[string]time.Time{}
	totalImages, scannedImages := 0, 0
	for _, r := range results {
		named := FailedEnvironmentBody{EnvID: r.Env.ID, EnvName: r.Env.Name}
		switch {
		case r.Err != nil:
			d.log().Error("the findings of an environment could not be read", "environment", r.Env.ID, "error", r.Err)
			body.FailedEnvironments = append(body.FailedEnvironments, named)
			continue
		case r.Val.state == findingsEnvAgentNeeded:
			body.AgentNeeded = append(body.AgentNeeded, named)
			continue
		case r.Val.state == findingsEnvScanOff:
			body.ScanOff = append(body.ScanOff, named)
			continue
		case r.Val.held == 0:
			continue
		}
		totalImages += r.Val.held
		scannedImages += r.Val.scanned
		if r.Val.scanned == 0 {
			body.NotScanned = append(body.NotScanned, named)
			continue
		}
		lastScan[r.Env.ID] = r.Val.lastScan
		for _, im := range r.Val.images {
			if row, ok := scoredRow(im, r.Val.mutes); ok {
				rows = append(rows, row)
			}
		}
	}
	body.UnscannedImages = totalImages - scannedImages
	switch {
	case scannedImages == 0:
		body.Coverage = "none"
	case scannedImages == totalImages:
		body.Coverage = "complete"
	default:
		body.Coverage = "partial"
	}
	slices.SortStableFunc(rows, compareFindingsRows)
	body.Total = len(rows)
	index := map[string]int{}
	for _, row := range rows {
		g, ok := index[row.body.EnvID]
		if !ok {
			body.Groups = append(body.Groups, VulnFindingsGroupBody{
				EnvID: row.body.EnvID, EnvName: row.body.EnvName, LastScanAt: instantPtr(lastScan[row.body.EnvID]), Images: []VulnFindingsImageBody{},
			})
			g = len(body.Groups) - 1
			index[row.body.EnvID] = g
		}
		body.Groups[g].Images = append(body.Groups[g].Images, row.body)
	}
	for _, notices := range [][]FailedEnvironmentBody{body.AgentNeeded, body.ScanOff, body.NotScanned, body.FailedEnvironments} {
		slices.SortStableFunc(notices, func(a, b FailedEnvironmentBody) int {
			return cmp.Or(compareText(a.EnvName, b.EnvName), cmp.Compare(a.EnvID, b.EnvID))
		})
	}
	slices.SortStableFunc(body.Groups, func(a, b VulnFindingsGroupBody) int {
		return cmp.Or(compareText(a.EnvName, b.EnvName), cmp.Compare(a.EnvID, b.EnvID))
	})
	return &VulnFindingsOutput{CacheControl: "no-store", Body: body}, nil
}

// readFindingsEnv reads one environment: its held images and the judged findings of each that has a result.
func (d VulnScanDeps) readFindingsEnv(ctx context.Context, env envs.Environment) (findingsEnvRead, error) {
	var out findingsEnvRead
	// A local environment is scanned only through an agent, so it adds nothing even when a shared result gives its images a verdict
	// (D-10). An environment whose scanning is off adds nothing either. Neither is read further.
	if env.Kind == envs.KindLocal {
		out.state = findingsEnvAgentNeeded
		return out, nil
	}
	if d.Policy != nil {
		pol, err := d.Policy.Effective(ctx, env.ID)
		if err != nil {
			return out, err
		}
		if !pol.Enabled {
			out.state = findingsEnvScanOff
			return out, nil
		}
	}
	held, err := d.Findings.Held(ctx, env.ID)
	if err != nil {
		return out, err
	}
	out.held = len(held.Images)
	rules, err := d.Findings.Rules(ctx, env.ID)
	if err != nil {
		return out, err
	}
	for _, img := range held.Images {
		// An image contributes when it has a result: the images that carry a verdict on the image list, revoked sources included.
		if !img.HasResult {
			continue
		}
		out.scanned++
		if img.ScannedAt.After(out.lastScan) {
			out.lastScan = img.ScannedAt
		}
		ev, fs, err := d.Findings.Evaluate(ctx, img, rules)
		if err != nil {
			return out, err
		}
		im := &findingsImage{env: env, img: img, lines: make([]findingLine, 0, len(fs))}
		for i, f := range fs {
			if i < len(ev.Verdicts) {
				im.lines = append(im.lines, findingLine{f: f, v: ev.Verdicts[i]})
			}
		}
		out.images = append(out.images, im)
	}
	if out.scanned > 0 && d.Alerts != nil {
		if out.mutes, err = d.Alerts.Mutes(ctx, env.ID); err != nil {
			return out, err
		}
	}
	return out, nil
}

// imageKeyOf is the content key token of an image, empty while it has none.
func imageKeyOf(img vulnscan.HeldImage) string {
	if img.Key == nil {
		return ""
	}
	return img.Key.Token()
}

// scoredRow is the image's row of scored lines, false when it has none.
func scoredRow(im *findingsImage, mutes map[string]bool) (findingsRow, bool) {
	row := findingsRow{image: im}
	b := &row.body
	b.EnvID, b.EnvName, b.Key, b.Platform = im.env.ID, im.env.Name, imageKeyOf(im.img), im.img.Platform
	b.Names, b.Repositories = nonNil(im.img.Names), nonNil(im.img.Repositories)
	b.Stacks, b.Used, b.ScannedAt = nonNil(im.img.Stacks), im.img.Used, instantPtr(im.img.ScannedAt)
	b.Services, b.Containers = findingsServices(im.img.Containers), findingsContainers(im.img.Containers)
	if len(b.Repositories) > 0 {
		b.Repository = b.Repositories[0]
		b.Muted = mutes[b.Repository]
	}
	n := 0
	for _, l := range im.lines {
		if !l.scored() || l.v.Ignore != nil {
			continue
		}
		n++
		switch l.v.Band {
		case vulns.BandCritical:
			b.Counts.Critical++
		case vulns.BandHigh:
			b.Counts.High++
		case vulns.BandMedium:
			b.Counts.Medium++
		case vulns.BandLow:
			b.Counts.Low++
		}
		if l.v.Fixable {
			b.Fixable++
		}
		row.worst = max(row.worst, l.v.Score.Tenths)
	}
	b.WorstScore = float64(row.worst) / 10
	return row, n > 0
}

// compareFindingsRows is the order of the rows: the worst effective score first, then image name, content key, environment name and ID,
// so the order never depends on how the environments answered.
func compareFindingsRows(a, b findingsRow) int {
	return cmp.Or(
		cmp.Compare(b.worst, a.worst),
		compareText(firstName(a.body.Names), firstName(b.body.Names)),
		cmp.Compare(a.body.Key, b.body.Key),
		compareText(a.body.EnvName, b.body.EnvName),
		cmp.Compare(a.body.EnvID, b.body.EnvID),
	)
}

func firstName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// findingsContainers are the containers that use an image, by name and then ID, never nil.
func findingsContainers(cs []vulnscan.HolderContainer) []VulnFindingsContainerBody {
	out := make([]VulnFindingsContainerBody, 0, len(cs))
	for _, c := range cs {
		out = append(out, VulnFindingsContainerBody{ID: c.ID, Name: c.Name, Service: c.Service, NodeID: c.NodeID})
	}
	slices.SortStableFunc(out, func(a, b VulnFindingsContainerBody) int {
		return cmp.Or(compareText(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// findingsServices are the swarm services of the containers, sorted and without repeats, never nil.
func findingsServices(cs []vulnscan.HolderContainer) []string {
	out := []string{}
	for _, c := range cs {
		if c.Service != "" {
			out = append(out, c.Service)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
