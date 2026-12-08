// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"sort"
	"time"
)

// The bell items of the findings policy (Phase 33, VPOL-02, D-16). Both are derived from the findings ledger on every
// request, like the rest of the bell, so there is nothing to dismiss: an item goes when its window does.
const (
	// WarnVulnFindingsNew is the item of the active, non-baseline identities that crossed in the last VulnFindingsWindow: one
	// per (environment, repository), collapsed into one per environment above VulnFindingsCollapseAbove repositories.
	WarnVulnFindingsNew = "vuln_findings_new"
	// WarnVulnFindingsBaseline is the one item per environment that says what its first scan found, while that baseline is
	// younger than VulnFindingsWindow (D-16a).
	WarnVulnFindingsBaseline = "vuln_findings_baseline"
)

const (
	// VulnFindingsWindow is how long a crossing keeps its item. The test is exclusive: an identity that crossed exactly this
	// long ago no longer raises it.
	VulnFindingsWindow = 7 * 24 * time.Hour
	// VulnFindingsCollapseAbove is the number of repositories with new findings above which they collapse into one item.
	VulnFindingsCollapseAbove = 5

	// The most vulnerability IDs an item lists and the longest repository and ID it carries, in characters. Both texts come
	// from agents and registries and are never trusted.
	maxVulnIDs         = 3
	maxRepositoryChars = 255
	maxVulnIDChars     = 128
)

// VulnFindingIdentity is one active, non-baseline identity of the findings ledger.
type VulnFindingIdentity struct {
	// Repository is the image's repository, empty for an image with no name.
	Repository string
	VulnID     string
	// Pkg is the identity's package (D-20): one CVE in two packages is two identities. It is read by the read-time ignore
	// filter and is never copied into an item.
	Pkg string
	// Tenths is the effective score in tenths, so 98 is 9.8 and no float rounds.
	Tenths  int
	Fixable bool
	// LastCrossedAt is when the identity last crossed the policy's threshold.
	LastCrossedAt time.Time
}

// VulnBaselineCounts is what an environment's first scan found, by severity band, and how many images it covered.
type VulnBaselineCounts struct {
	Critical, High, Medium, Low, Images int
}

// VulnFindingFacts is what the bell needs of one environment's findings.
type VulnFindingFacts struct {
	// New are the active, non-baseline identities.
	New []VulnFindingIdentity
	// Muted holds the repositories whose bell is muted (D-16b), by repository.
	Muted map[string]bool
	// BaselinedAt is when the environment finished its baseline, zero while it has not.
	BaselinedAt time.Time
	Baseline    VulnBaselineCounts
}

// VulnFindingsWarning holds the facts of a vuln_findings_* item that the other EnvWarning fields have no place for.
type VulnFindingsWarning struct {
	// Repository is the repository of a vuln_findings_new item, empty once the repositories collapse.
	Repository string
	// Repositories is how many repositories the item stands for.
	Repositories int
	// New is how many identities crossed and NoFix how many of those have no fix yet.
	New, NoFix int
	// WorstTenths is the highest effective score, in tenths.
	WorstTenths int
	// VulnIDs are at most three distinct IDs, highest score first and then by ID.
	VulnIDs []string
	// Baseline is set on a vuln_findings_baseline item.
	Baseline VulnBaselineCounts
}

// VulnFindingsWarnings derives the findings items of the bell: one vuln_findings_new item per repository whose identities
// crossed within VulnFindingsWindow of now (D-16), and the environment's vuln_findings_baseline item. It is pure: the caller
// reads the facts and the clock, and passes only environments the reader may see. An item's text is the repository, the
// environment name and vulnerability IDs and nothing else: never an ignore's reason, a credential or an environment value
// (D-16d).
func VulnFindingsWarnings(envID, envName string, f VulnFindingFacts, now time.Time) []EnvWarning {
	groups := map[string]*vulnGroup{}
	for _, id := range f.New {
		if now.Sub(id.LastCrossedAt) >= VulnFindingsWindow || f.Muted[id.Repository] {
			continue
		}
		g := groups[id.Repository]
		if g == nil {
			g = &vulnGroup{repository: cleanText(id.Repository, maxRepositoryChars), ids: map[string]int{}}
			groups[id.Repository] = g
		}
		g.add(id)
	}
	list := make([]*vulnGroup, 0, len(groups))
	for _, g := range groups {
		list = append(list, g)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].repository < list[j].repository })

	var out []EnvWarning
	if len(list) > VulnFindingsCollapseAbove {
		all := &vulnGroup{ids: map[string]int{}}
		for _, g := range list {
			all.merge(g)
		}
		out = append(out, all.item(envID, envName, len(list)))
	} else {
		for _, g := range list {
			out = append(out, g.item(envID, envName, 1))
		}
	}
	if w, ok := vulnBaselineItem(envID, envName, f, now); ok {
		out = append(out, w)
	}
	return out
}

// vulnBaselineItem is the environment's baseline summary (D-16a): raised while the baseline is younger than the window and
// found something. It names no repository, so a mute does not touch it.
func vulnBaselineItem(envID, envName string, f VulnFindingFacts, now time.Time) (EnvWarning, bool) {
	b := f.Baseline
	if f.BaselinedAt.IsZero() || now.Sub(f.BaselinedAt) >= VulnFindingsWindow || b.Critical+b.High+b.Medium+b.Low <= 0 {
		return EnvWarning{}, false
	}
	return EnvWarning{
		ID: WarnVulnFindingsBaseline, Severity: SeverityWarning, EnvID: envID, EnvName: envName, Since: f.BaselinedAt.UTC(),
		Count: b.Critical + b.High + b.Medium + b.Low, Vuln: &VulnFindingsWarning{Baseline: b},
	}, true
}

// vulnGroup collects the identities of one repository, or of all of them once they collapse.
type vulnGroup struct {
	repository string
	since      time.Time
	news       int
	noFix      int
	worst      int
	// ids maps a cleaned vulnerability ID to the highest score it was seen with.
	ids map[string]int
}

func (g *vulnGroup) add(id VulnFindingIdentity) {
	g.news++
	if !id.Fixable {
		g.noFix++
	}
	if id.LastCrossedAt.After(g.since) {
		g.since = id.LastCrossedAt
	}
	if id.Tenths > g.worst {
		g.worst = id.Tenths
	}
	g.noteID(cleanText(id.VulnID, maxVulnIDChars), id.Tenths)
}

func (g *vulnGroup) noteID(id string, tenths int) {
	if id == "" {
		return
	}
	if cur, ok := g.ids[id]; !ok || tenths > cur {
		g.ids[id] = tenths
	}
}

func (g *vulnGroup) merge(o *vulnGroup) {
	g.news += o.news
	g.noFix += o.noFix
	if o.since.After(g.since) {
		g.since = o.since
	}
	if o.worst > g.worst {
		g.worst = o.worst
	}
	for id, t := range o.ids {
		g.noteID(id, t)
	}
}

// item is the group's bell item. repositories is how many repositories it stands for.
func (g *vulnGroup) item(envID, envName string, repositories int) EnvWarning {
	ids := make([]string, 0, len(g.ids))
	for id := range g.ids {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if g.ids[ids[i]] != g.ids[ids[j]] {
			return g.ids[ids[i]] > g.ids[ids[j]]
		}
		return ids[i] < ids[j]
	})
	if len(ids) > maxVulnIDs {
		ids = ids[:maxVulnIDs]
	}
	return EnvWarning{
		ID: WarnVulnFindingsNew, Severity: SeverityWarning, EnvID: envID, EnvName: envName, Since: g.since.UTC(), Count: g.news,
		Vuln: &VulnFindingsWarning{
			Repository: g.repository, Repositories: repositories, New: g.news, NoFix: g.noFix, WorstTenths: g.worst, VulnIDs: ids,
		},
	}
}
