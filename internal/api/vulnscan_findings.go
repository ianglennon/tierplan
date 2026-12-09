// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"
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
	Group       string `query:"group" enum:"image,cve" default:"image" doc:"How the answer is grouped: image (the default) answers groups of image rows, cve one row for each vulnerability ID in cves. Every filter, the chips and the notices are the same for both"`
	Q           string `query:"q" maxLength:"200" doc:"Search: a case-insensitive substring of a vulnerability ID, a package, or an image repository or name (tag or digest), at most 200 characters. Applied before the 500-row cap"`
	Key         string `query:"key" maxLength:"200" doc:"One image's content key, as the images list gives it. It needs exactly one environment in env (else 422): the answer holds that image only, and with group image its rows carry the finding lines"`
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
	Stack   string `json:"stack" doc:"The stack it belongs to: its swarm stack namespace or compose project. Empty for a container in no stack"`
	NodeID  string `json:"nodeId" doc:"The node it runs on"`
}

// VulnFindingsImageBody is one image of one environment with its finding lines that pass the filters.
type VulnFindingsImageBody struct {
	EnvID            string                      `json:"envId" doc:"The environment that holds the image"`
	EnvName          string                      `json:"envName" doc:"Its name"`
	Key              string                      `json:"key" doc:"The image's content key, in the form the images routes take"`
	Platform         string                      `json:"platform" doc:"The image's platform. Empty when its identity could not be read"`
	ImageIDs         []string                    `json:"imageIds" doc:"The image IDs (sha256:...) its holders' engines list, sorted: what the images routes and a scan of one image take. Empty when no holder lists one"`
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

// VulnFindingAffectedBody is one image of one environment that a vulnerability is found in, with that vulnerability's lines in it.
type VulnFindingAffectedBody struct {
	EnvID        string            `json:"envId" doc:"The environment that holds the image"`
	EnvName      string            `json:"envName" doc:"Its name"`
	Key          string            `json:"key" doc:"The image's content key, in the form the images routes take"`
	Platform     string            `json:"platform" doc:"The image's platform. Empty when its identity could not be read"`
	ImageIDs     []string          `json:"imageIds" doc:"The image IDs (sha256:...) its holders' engines list, sorted: what the images routes take. Empty when no holder lists one"`
	Names        []string          `json:"names" doc:"The image's tags and digests, sorted"`
	Repositories []string          `json:"repositories" doc:"The repositories of those names, sorted"`
	WorstScore   float64           `json:"worstScore" doc:"The highest effective score among the lines. 0 for unscored lines"`
	Findings     []VulnFindingBody `json:"findings" doc:"The vulnerability's lines in the image that pass the filters, one for each package, highest score first, then package and installed version"`
}

// VulnFindingCVERow is one vulnerability across the environments the caller may read (group=cve).
type VulnFindingCVERow struct {
	VulnID       string                    `json:"vulnId" doc:"The advisory ID, for example CVE-2024-12345"`
	WorstScore   float64                   `json:"worstScore" doc:"The highest effective score among its lines. 0 in the unscored section"`
	Band         string                    `json:"band" enum:"critical,high,medium,low," doc:"The band of the worst score. Empty in the unscored section"`
	Fixable      int                       `json:"fixable" minimum:"0" doc:"How many of its lines have a fixed version"`
	Images       int                       `json:"images" minimum:"0" doc:"How many images it is found in, counting an image held in two environments twice, whatever the cap on affected"`
	Environments int                       `json:"environments" minimum:"0" doc:"How many environments hold those images"`
	Affected     []VulnFindingAffectedBody `json:"affected" doc:"The images it is found in, worst line score first, then environment name, then image name, content key and environment ID. At most 50"`
	MoreAffected int                       `json:"moreAffected" minimum:"0" doc:"How many affected images are left out of affected by its cap of 50"`
}

// VulnFindingsUnscoredBody is the findings that have no score and no usable severity, which are in no chip, count or worst score.
type VulnFindingsUnscoredBody struct {
	Images    []VulnFindingsImageBody `json:"images" doc:"With group image: the images with an unscored line that passes the filters other than the severity, by image name, content key, environment name and ID. Empty with group cve"`
	Cves      []VulnFindingCVERow     `json:"cves" doc:"With group cve: the vulnerabilities with an unscored line that passes the filters other than the severity, by vulnerability ID, at most 500. Empty with group image"`
	Total     int                     `json:"total" minimum:"0" doc:"How many such images (group image) or vulnerabilities (group cve) match, whatever the cap"`
	Truncated bool                    `json:"truncated" doc:"True when total is more than the rows returned"`
}

// VulnFindingsBody is the answer of GET /api/vulns/findings.
type VulnFindingsBody struct {
	Groups             []VulnFindingsGroupBody  `json:"groups" doc:"With group image: one group for each environment that has images among the rows returned, by environment name. An environment the caller holds no images.read on is absent. Empty with group cve"`
	Cves               []VulnFindingCVERow      `json:"cves" doc:"With group cve: one row for each vulnerability that has a scored line passing the filters. Empty with group image"`
	Total              int                      `json:"total" minimum:"0" doc:"How many image rows (group image) or vulnerability rows (group cve) match the filters, whatever the cap"`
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
		Description: "One group for each environment that has images with findings, by environment name, each image with its worst effective score, its lines by band, how many are fixable and where it runs (stacks, services, containers), " +
			"worst score first, then image name, content key, environment name and ID. An image held in two environments is listed once in each. " +
			"It needs images.read on each environment it answers: an environment the caller does not hold images.read on is left out, and so is its name, rows, counts and failures. " +
			"env chooses environments by ID; an ID the caller cannot read is ignored, as one that does not exist. " +
			"Filters run on the server before the 500-row cap, with total the number of rows that matched and truncated true when more matched: severity (the band floor, inclusive: high keeps 7.0), fixable, showIgnored (ignored lines are left out by default) and q (a plain, case-insensitive substring of a vulnerability ID, a package or a repository, at most 200 characters). " +
			"chips count the scored finding lines after every filter but the severity, so they do not move when a severity is chosen. " +
			"Findings with no score are answered in unscored only, by image, with their own total; they obey every filter but the severity and are in no chip, count or worst score. " +
			"A local environment is in agentNeeded and adds no row, chip or count; an environment with scanning off is in scanOff; one that holds images none of which has a result is in notScanned; one that could not be read is in failedEnvironments while the others are answered. " +
			"coverage (none, partial or complete) and unscannedImages say how far scanning reaches over the images of the environments that were read. " +
			"With key and exactly one environment in env (else 422) the answer holds that image only and its rows carry its finding lines (findings, unscoredFindings), each ignore with who made it and when. The route only reads: it never starts a scan or changes a result.",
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
	chosen := splitIDs(in.Env)
	flt := newFindingsFilter(in)
	if in.Key != "" {
		k, err := vulnscan.ParseToken(in.Key)
		if err != nil {
			return nil, httpx.Problem(http.StatusUnprocessableEntity, problemVulnImageBadKey,
				"That is not an image key. Use the key the list of images gives: the digest's 64 hex digits, then the platform parts, joined with underscores.")
		}
		if len(chosen) != 1 {
			return nil, httpx.Problem(http.StatusUnprocessableEntity, problemFindingsKeyNeedsEnv, "A key needs exactly one environment in env.")
		}
		flt.key = k.Token()
	}
	_, perEnv, err := d.Checker.EffectivePermissions(ctx, p)
	if err != nil {
		return nil, vulnScanFailure(d, "read the permissions", err)
	}
	all, err := d.Envs.List(ctx)
	if err != nil {
		return nil, vulnScanFailure(d, "list the environments", err)
	}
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
		Groups: []VulnFindingsGroupBody{}, Cves: []VulnFindingCVERow{}, Coverage: "none",
		Unscored:    VulnFindingsUnscoredBody{Images: []VulnFindingsImageBody{}, Cves: []VulnFindingCVERow{}},
		AgentNeeded: []FailedEnvironmentBody{}, ScanOff: []FailedEnvironmentBody{}, NotScanned: []FailedEnvironmentBody{}, FailedEnvironments: []FailedEnvironmentBody{},
	}
	byCVE := in.Group == "cve"
	cves, unscoredCVEs := cveSet{}, cveSet{}
	var rows, unscoredRows []findingsRow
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
			if flt.key != "" && imageKeyOf(im.img) != flt.key {
				continue
			}
			if byCVE {
				scoredLines, unscoredLines := flt.split(im, &body.Chips)
				cves.add(im, scoredLines)
				unscoredCVEs.add(im, unscoredLines)
				continue
			}
			scored, unscored := flt.rowsOf(im, r.Val.mutes, &body.Chips)
			if scored != nil {
				rows = append(rows, *scored)
			}
			if unscored != nil {
				unscoredRows = append(unscoredRows, *unscored)
			}
		}
	}
	body.UnscannedImages = totalImages - scannedImages
	switch scannedImages {
	case 0:
		body.Coverage = "none"
	case totalImages:
		body.Coverage = "complete"
	default:
		body.Coverage = "partial"
	}
	if byCVE {
		all, unscoredAll := cves.rows(), unscoredCVEs.rows()
		body.Total, body.Unscored.Total = len(all), len(unscoredAll)
		body.Truncated, body.Unscored.Truncated = len(all) > maxListRows, len(unscoredAll) > maxListRows
		body.Cves, body.Unscored.Cves = all[:min(len(all), maxListRows)], unscoredAll[:min(len(unscoredAll), maxListRows)]
		return &VulnFindingsOutput{CacheControl: "no-store", Body: sortedNotices(body)}, nil
	}
	slices.SortStableFunc(rows, compareFindingsRows)
	slices.SortStableFunc(unscoredRows, compareUnscoredRows)
	body.Total, body.Unscored.Total = len(rows), len(unscoredRows)
	body.Truncated, body.Unscored.Truncated = len(rows) > maxListRows, len(unscoredRows) > maxListRows
	rows, unscoredRows = rows[:min(len(rows), maxListRows)], unscoredRows[:min(len(unscoredRows), maxListRows)]
	if flt.key != "" {
		d.attachLines(ctx, chosen[0], flt, rows, unscoredRows)
	}
	for _, row := range unscoredRows {
		body.Unscored.Images = append(body.Unscored.Images, row.body)
	}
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
	slices.SortStableFunc(body.Groups, func(a, b VulnFindingsGroupBody) int {
		return cmp.Or(compareText(a.EnvName, b.EnvName), cmp.Compare(a.EnvID, b.EnvID))
	})
	return &VulnFindingsOutput{CacheControl: "no-store", Body: sortedNotices(body)}, nil
}

// sortedNotices puts each environment notice list in the answer's order, by environment name then ID, so both groupings say the same.
func sortedNotices(body VulnFindingsBody) VulnFindingsBody {
	for _, notices := range [][]FailedEnvironmentBody{body.AgentNeeded, body.ScanOff, body.NotScanned, body.FailedEnvironments} {
		slices.SortStableFunc(notices, func(a, b FailedEnvironmentBody) int {
			return cmp.Or(compareText(a.EnvName, b.EnvName), cmp.Compare(a.EnvID, b.EnvID))
		})
	}
	return body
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

// problemFindingsKeyNeedsEnv is the problem type of a key given with no or several environments.
const problemFindingsKeyNeedsEnv = "findings_key_needs_one_environment"

// findingsFilter is the filters of one request.
type findingsFilter struct {
	// floor is the lowest band rank a scored line may have: 0 for no severity filter.
	floor       int
	fixable     string
	showIgnored bool
	// q is the lower-cased search, empty for none.
	q string
	// key is the one image asked for, empty for every image.
	key string
}

func newFindingsFilter(in *VulnFindingsInput) findingsFilter {
	f := findingsFilter{fixable: in.Fixable, showIgnored: in.ShowIgnored, q: strings.ToLower(strings.TrimSpace(in.Q))}
	// low is every scored finding, so it is no filter at all.
	switch in.Severity {
	case "critical":
		f.floor = bandRank(vulns.BandCritical)
	case "high":
		f.floor = bandRank(vulns.BandHigh)
	case "medium":
		f.floor = bandRank(vulns.BandMedium)
	}
	return f
}

// bandRank orders the bands, the worst highest, and 0 for no band. A severity filter compares bands, never scores, so the band the
// server evaluated is the one filtered on.
func bandRank(b vulns.Band) int {
	switch b {
	case vulns.BandCritical:
		return 4
	case vulns.BandHigh:
		return 3
	case vulns.BandMedium:
		return 2
	case vulns.BandLow:
		return 1
	}
	return 0
}

// keeps says whether a line passes every filter but the severity: the ignore switch, the fixable filter and the search. The search
// matches a vulnerability ID, a package or one of the image's repositories as a plain substring.
func (f findingsFilter) keeps(im *findingsImage, l findingLine) bool {
	if l.v.Ignore != nil && !f.showIgnored {
		return false
	}
	switch f.fixable {
	case "fixable":
		if !l.v.Fixable {
			return false
		}
	case "nofix":
		if l.v.Fixable {
			return false
		}
	}
	if f.q == "" {
		return true
	}
	has := func(v string) bool { return strings.Contains(strings.ToLower(v), f.q) }
	// Names are the tags and digests, so "nginx:1.21" finds the image as the page shows it.
	return has(l.f.ID) || has(l.f.Pkg) || slices.ContainsFunc(im.img.Repositories, has) || slices.ContainsFunc(im.img.Names, has)
}

// severe says whether a scored line passes the severity filter.
func (f findingsFilter) severe(l findingLine) bool { return bandRank(l.v.Band) >= f.floor }

// rowAgg is the lines of one row.
type rowAgg struct {
	n, fixable, worst int
	counts            VulnFindingsBandsBody
}

func (a *rowAgg) add(l findingLine) {
	a.n++
	if l.v.Fixable {
		a.fixable++
	}
	a.worst = max(a.worst, l.v.Score.Tenths)
	switch l.v.Band {
	case vulns.BandCritical:
		a.counts.Critical++
	case vulns.BandHigh:
		a.counts.High++
	case vulns.BandMedium:
		a.counts.Medium++
	case vulns.BandLow:
		a.counts.Low++
	}
}

// split is the image's lines that pass the filters but the severity, counted in the chips when scored, as the scored lines that also
// pass the severity and the unscored lines. Every scored line that passes the filters but the severity is counted in the chips, so
// they do not move with the severity, and are the same for both groupings.
func (f findingsFilter) split(im *findingsImage, chips *VulnFindingsChipsBody) (scored, unscored []findingLine) {
	for _, l := range im.lines {
		if !f.keeps(im, l) {
			continue
		}
		if !l.scored() {
			unscored = append(unscored, l)
			continue
		}
		chips.All++
		if r := bandRank(l.v.Band); r >= bandRank(vulns.BandMedium) {
			chips.Medium++
			if r >= bandRank(vulns.BandHigh) {
				chips.High++
			}
			if r >= bandRank(vulns.BandCritical) {
				chips.Critical++
			}
		}
		if f.severe(l) {
			scored = append(scored, l)
		}
	}
	return scored, unscored
}

// rowsOf is the image's row among the scored ones and its row among the unscored ones, each nil when it has no line that passes.
func (f findingsFilter) rowsOf(im *findingsImage, mutes map[string]bool, chips *VulnFindingsChipsBody) (scored, unscored *findingsRow) {
	var sc, un rowAgg
	scoredLines, unscoredLines := f.split(im, chips)
	for _, l := range scoredLines {
		sc.add(l)
	}
	for _, l := range unscoredLines {
		un.add(l)
	}
	if sc.n > 0 {
		row := imageRow(im, mutes)
		row.worst = sc.worst
		row.body.WorstScore, row.body.Counts, row.body.Fixable = float64(sc.worst)/10, sc.counts, sc.fixable
		scored = &row
	}
	if un.n > 0 {
		row := imageRow(im, mutes)
		row.body.Unscored, row.body.Fixable = un.n, un.fixable
		unscored = &row
	}
	return scored, unscored
}

// imageRow is the row of an image with what is the same in both sections: where it is, what it is called and where it runs.
func imageRow(im *findingsImage, mutes map[string]bool) findingsRow {
	row := findingsRow{image: im}
	b := &row.body
	b.EnvID, b.EnvName, b.Key, b.Platform = im.env.ID, im.env.Name, imageKeyOf(im.img), im.img.Platform
	b.ImageIDs, b.Names, b.Repositories = nonNil(im.img.ImageIDs), nonNil(im.img.Names), nonNil(im.img.Repositories)
	b.Stacks, b.Used, b.ScannedAt = nonNil(im.img.Stacks), im.img.Used, instantPtr(im.img.ScannedAt)
	b.Services, b.Containers = findingsServices(im.img.Containers), findingsContainers(im.img.Containers)
	if len(b.Repositories) > 0 {
		b.Repository = b.Repositories[0]
	}
	// The unnamed images' repository is "", and muting them is valid, so the lookup runs for them too.
	b.Muted = mutes[b.Repository]
	return row
}

// lines are the image's lines that pass the filters, scored or unscored, highest score first, then by vulnerability ID and package.
func (f findingsFilter) lines(im *findingsImage, scored bool) []findingLine {
	var out []findingLine
	for _, l := range im.lines {
		if l.scored() != scored || !f.keeps(im, l) || scored && !f.severe(l) {
			continue
		}
		out = append(out, l)
	}
	slices.SortStableFunc(out, func(a, b findingLine) int {
		return cmp.Or(cmp.Compare(b.v.Score.Tenths, a.v.Score.Tenths), cmp.Compare(a.f.ID, b.f.ID), cmp.Compare(a.f.Pkg, b.f.Pkg))
	})
	return out
}

// attachLines puts the finding lines of the one image asked for on its rows, scored and unscored alike, with who made each ignore
// that applies.
func (d VulnScanDeps) attachLines(ctx context.Context, envID string, f findingsFilter, scored, unscored []findingsRow) {
	authors := d.ignoreAuthors(ctx, envID)
	for _, rows := range [][]findingsRow{scored, unscored} {
		for i := range rows {
			rows[i].body.Findings = authors.bodies(f.lines(rows[i].image, true))
			rows[i].body.UnscoredFindings = authors.bodies(f.lines(rows[i].image, false))
		}
	}
}

// findingIgnoreAuthors tells who made the ignores that apply to an environment's findings, by ignore ID.
type findingIgnoreAuthors struct {
	ctx     context.Context
	d       VulnScanDeps
	records map[string]vulnscan.IgnoreRecord
	names   map[string]string
}

// ignoreAuthors reads the ignores that can apply in envID once. An ignore store that cannot be read leaves the author out and
// never fails the lines.
func (d VulnScanDeps) ignoreAuthors(ctx context.Context, envID string) *findingIgnoreAuthors {
	a := &findingIgnoreAuthors{ctx: ctx, d: d, records: map[string]vulnscan.IgnoreRecord{}, names: map[string]string{}}
	if d.Ignores == nil {
		return a
	}
	recs, err := d.Ignores.ListForEnv(ctx, envID)
	if err != nil {
		d.log().Warn("the ignores of an environment could not be read for the finding lines", "environment", envID, "error", err)
		return a
	}
	for _, rec := range recs {
		a.records[rec.ID] = rec
	}
	return a
}

// bodies maps lines to their bodies, each ignore with who made it and when.
func (a *findingIgnoreAuthors) bodies(ls []findingLine) []VulnFindingBody {
	fs, vs := make([]scanwire.Finding, len(ls)), make([]vulns.Verdict, len(ls))
	for i, l := range ls {
		fs[i], vs[i] = l.f, l.v
	}
	out := vulnFindingBodies(fs, vs, true)
	for i := range out {
		ig := out[i].Ignore
		if ig == nil {
			continue
		}
		if rec, ok := a.records[ig.ID]; ok {
			ig.CreatedBy = userDisplayName(a.ctx, a.d.Store, a.names, rec.CreatedBy)
			if !rec.CreatedAt.IsZero() {
				at := rec.CreatedAt.UTC()
				ig.CreatedAt = &at
			}
		}
	}
	return out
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
		out = append(out, VulnFindingsContainerBody{ID: c.ID, Name: c.Name, Service: c.Service, Stack: c.Stack, NodeID: c.NodeID})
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

// compareUnscoredRows orders the unscored section: image name, content key, environment name and ID.
func compareUnscoredRows(a, b findingsRow) int {
	return cmp.Or(
		compareText(firstName(a.body.Names), firstName(b.body.Names)),
		cmp.Compare(a.body.Key, b.body.Key),
		compareText(a.body.EnvName, b.body.EnvName),
		cmp.Compare(a.body.EnvID, b.body.EnvID),
	)
}

// cveAgg is one vulnerability's lines across every image they are in.
type cveAgg struct {
	id      string
	worst   int
	band    vulns.Band
	fixable int
	entries map[*findingsImage]*cveEntry
}

// cveEntry is one image's lines of one vulnerability.
type cveEntry struct {
	image *findingsImage
	lines []findingLine
	worst int
}

// cveSet is the vulnerabilities found so far, by vulnerability ID.
type cveSet map[string]*cveAgg

// add puts an image's lines under their vulnerability IDs: the same ID in two packages is two lines under one row and one entry.
func (s cveSet) add(im *findingsImage, lines []findingLine) {
	for _, l := range lines {
		a := s[l.f.ID]
		if a == nil {
			a = &cveAgg{id: l.f.ID, entries: map[*findingsImage]*cveEntry{}}
			s[l.f.ID] = a
		}
		e := a.entries[im]
		if e == nil {
			e = &cveEntry{image: im}
			a.entries[im] = e
		}
		e.lines = append(e.lines, l)
		e.worst = max(e.worst, l.v.Score.Tenths)
		if l.v.Fixable {
			a.fixable++
		}
		if l.v.Score.Tenths > a.worst {
			a.worst, a.band = l.v.Score.Tenths, l.v.Band
		}
	}
}

// maxCVEAffected is how many affected images one vulnerability row lists; moreAffected counts the rest.
const maxCVEAffected = 50

// rows are the vulnerability rows in the answer's order: the worst score first, then the vulnerability ID, so the order never depends
// on how the environments answered. The unscored rows all score 0, so they are by ID.
func (s cveSet) rows() []VulnFindingCVERow {
	out := make([]VulnFindingCVERow, 0, len(s))
	for _, a := range s {
		out = append(out, a.row())
	}
	slices.SortStableFunc(out, func(a, b VulnFindingCVERow) int {
		return cmp.Or(cmp.Compare(b.WorstScore, a.WorstScore), cmp.Compare(a.VulnID, b.VulnID))
	})
	return out
}

func (a *cveAgg) row() VulnFindingCVERow {
	entries := make([]*cveEntry, 0, len(a.entries))
	envSet := map[string]bool{}
	for im, e := range a.entries {
		entries = append(entries, e)
		envSet[im.env.ID] = true
	}
	slices.SortStableFunc(entries, func(x, y *cveEntry) int {
		return cmp.Or(
			cmp.Compare(y.worst, x.worst),
			compareText(x.image.env.Name, y.image.env.Name),
			compareText(firstName(x.image.img.Names), firstName(y.image.img.Names)),
			cmp.Compare(imageKeyOf(x.image.img), imageKeyOf(y.image.img)),
			cmp.Compare(x.image.env.ID, y.image.env.ID),
		)
	})
	row := VulnFindingCVERow{
		VulnID: a.id, WorstScore: float64(a.worst) / 10, Band: string(a.band), Fixable: a.fixable,
		Images: len(entries), Environments: len(envSet), Affected: make([]VulnFindingAffectedBody, 0, min(len(entries), maxCVEAffected)),
		MoreAffected: max(0, len(entries)-maxCVEAffected),
	}
	for _, e := range entries[:min(len(entries), maxCVEAffected)] {
		row.Affected = append(row.Affected, e.body())
	}
	return row
}

func (e *cveEntry) body() VulnFindingAffectedBody {
	slices.SortStableFunc(e.lines, func(a, b findingLine) int {
		return cmp.Or(cmp.Compare(b.v.Score.Tenths, a.v.Score.Tenths), cmp.Compare(a.f.Pkg, b.f.Pkg), cmp.Compare(a.f.Installed, b.f.Installed))
	})
	fs, vs := make([]scanwire.Finding, len(e.lines)), make([]vulns.Verdict, len(e.lines))
	for i, l := range e.lines {
		fs[i], vs[i] = l.f, l.v
	}
	im := e.image
	return VulnFindingAffectedBody{
		EnvID: im.env.ID, EnvName: im.env.Name, Key: imageKeyOf(im.img), Platform: im.img.Platform,
		ImageIDs: nonNil(im.img.ImageIDs), Names: nonNil(im.img.Names), Repositories: nonNil(im.img.Repositories),
		WorstScore: float64(e.worst) / 10, Findings: vulnFindingBodies(fs, vs, true),
	}
}
