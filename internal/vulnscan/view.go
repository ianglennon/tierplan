// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The read model of the scan results (Phase 32, D-22, D-01): what one environment holds now, joined with the
// stored results it may read. Nothing about another environment's images is ever read here: the list starts from
// the environment's own live holders, and ReadResult never returns another environment's scoped row.

// The states of one image as the view gives them (D-22). They are the strings the API carries.
const (
	ImageNotScanned    = "not_scanned"
	ImageQueued        = "queued"
	ImageScanning      = "scanning"
	ImageScanned       = "scanned"
	ImageFailed        = "failed"
	ImageUnscannable   = "unscannable"
	ImageStaleDB       = "stale_db"
	ImageSourceRevoked = "source_revoked"
)

// The values of ImageState.Via (D-01, D-09): a re-match is never presented as a full scan.
const (
	ImageViaFull    = "full"
	ImageViaRematch = "rematch"
)

// Counts are findings by severity.
type Counts struct {
	Critical, High, Medium, Low, Unknown int
}

func countsOf(c scanwire.Counts) Counts {
	return Counts{Critical: c.Critical, High: c.High, Medium: c.Medium, Low: c.Low, Unknown: c.Unknown}
}

// SourceView is where a result came from (D-01). Whether a caller may see the environment and the IDs is the
// API's decision.
type SourceView struct {
	EnvID, AgentID, NodeID                     string
	ScannerName, ScannerVersion, ScannerDigest string
}

// ImageState is one image an environment holds now, with its scan state (D-22).
type ImageState struct {
	// Key is the content key, nil while the image's holders have none resolved yet.
	Key      *Key
	Platform string
	// Names are the image's RepoTags and RepoDigests, ImageIDs the IDs its holders' engines list, Stacks the
	// stacks that use it; all sorted and without repeats.
	Names, ImageIDs, Stacks []string
	// Nodes is how many nodes of the environment hold the image.
	Nodes int
	// Used is true when a container that is not dead uses the image on some node.
	Used bool
	// State is one of the Image constants.
	State string
	// Code is the failure code of a failed image; Reason is why an image is unscannable.
	Code, Reason string
	// NextRetry is the earliest next attempt of a failed image, the zero time when the next pass.
	NextRetry time.Time
	Counts    Counts
	// HasResult is true when a stored result has findings, so zero counts mean a clean image and not an
	// unscanned one.
	HasResult bool
	DBSchema  int
	DBBuiltAt time.Time
	ScannedAt time.Time
	// Via is ImageImageViaFull or ImageViaRematch, empty with no result.
	Via   string
	Scope Scope
	// Source is where the result came from; empty with no result.
	Source SourceView
	// Repositories are the repositories of the image's names, sorted and without repeats; never nil (D-10).
	Repositories []string
	// Containers are the live containers that use the image, on any node, sorted by name and then ID; never nil.
	Containers []HolderContainer
	// Verdict is how the environment's policy and active ignores judge the image's findings (D-19); nil with no
	// scanned result.
	Verdict *ImageVerdict
}

// Viewer builds the read model from the live holders, the queue and the stored results. Apart from the cache of the
// findings it has read, a Viewer holds no state of its own.
type Viewer struct {
	Service *Service
	Store   *Store
	// Policy gives the thresholds of an environment; nil reads the default thresholds.
	Policy *PolicyCache
	// Ignores gives the active ignores of an environment; nil reads none.
	Ignores IgnoreReader
	// Now is the clock of verdicts; nil reads time.Now.
	Now func() time.Time

	findings atomic.Pointer[findingsCache]
}

// imageGroup is the holders of one image of the environment: one content key, or one inspect ID and platform
// while the key is not known.
type imageGroup struct {
	key      *Key
	inspect  string
	platform string
	holders  []Holder
}

// built is an ImageState with what Detail needs besides it.
type built struct {
	ImageState
	resultID int64
	ver      findingsVersion
}

// View lists every image envID holds now, one entry per content key (or per unresolved image ID and platform),
// in the order of the first name, then the platform, then the key. An environment with no images gives an empty,
// non-nil slice.
func (v *Viewer) View(ctx context.Context, envID string) ([]ImageState, error) {
	rules, err := v.Rules(ctx, envID)
	if err != nil {
		return nil, err
	}
	return v.viewUnder(ctx, envID, rules)
}

// viewUnder is View judged by rules, which the caller has read once.
func (v *Viewer) viewUnder(ctx context.Context, envID string, rules Rules) ([]ImageState, error) {
	all, _, err := v.build(ctx, envID, nil, false)
	if err != nil {
		return nil, err
	}
	out := make([]ImageState, 0, len(all))
	for _, b := range all {
		// An image with no scanned result carries no verdict (D-19).
		if b.HasResult {
			ev, _, err := v.evaluate(ctx, b.resultID, b.ver, b.Repositories, rules)
			if err != nil {
				return nil, err
			}
			b.Verdict = verdictOf(ev, rules)
		}
		out = append(out, b.ImageState)
	}
	return out, nil
}

// Detail answers the state of one key and its findings, ordered by severity (critical first), then
// vulnerability ID, then package. ok is false when envID does not hold the key now, whoever else does.
func (v *Viewer) Detail(ctx context.Context, envID string, k Key) (ImageState, []scanwire.Finding, bool, error) {
	all, _, err := v.build(ctx, envID, &k, false)
	if err != nil || len(all) == 0 {
		return ImageState{}, nil, false, err
	}
	b := all[0]
	var fs []scanwire.Finding
	if b.resultID != 0 {
		if fs, err = v.findingsOf(ctx, b.resultID, b.ver); err != nil {
			return ImageState{}, nil, false, err
		}
	}
	return b.ImageState, sortedFindings(fs), true, nil
}

// DetailVerdicts is Detail with one verdict per finding, in the same order as the findings, and the image's own verdict
// (D-19).
func (v *Viewer) DetailVerdicts(ctx context.Context, envID string, k Key) (ImageState, []scanwire.Finding, []vulns.Verdict, bool, error) {
	all, _, err := v.build(ctx, envID, &k, false)
	if err != nil || len(all) == 0 {
		return ImageState{}, nil, nil, false, err
	}
	rules, err := v.Rules(ctx, envID)
	if err != nil {
		return ImageState{}, nil, nil, false, err
	}
	b := all[0]
	var fs []scanwire.Finding
	if b.resultID != 0 {
		if fs, err = v.findingsOf(ctx, b.resultID, b.ver); err != nil {
			return ImageState{}, nil, nil, false, err
		}
	}
	sorted := sortedFindings(fs)
	ev := vulns.Evaluate(sorted, vulns.Input{Thresholds: rules.Thresholds, Ignores: rules.set, Repositories: b.Repositories})
	if b.HasResult {
		b.Verdict = verdictOf(ev, rules)
	}
	return b.ImageState, sorted, ev.Verdicts, true, nil
}

// severityRank orders severities with the worst first; a severity the scanner invented comes last.
func severityRank(s string) int {
	switch strings.ToUpper(s) {
	case "CRITICAL":
		return 0
	case "HIGH":
		return 1
	case "MEDIUM":
		return 2
	case "LOW":
		return 3
	case "UNKNOWN":
		return 4
	}
	return 5
}

// build computes the entries of envID, only the one of key only when it is set. With wantComplete it also says
// whether the holders are a complete view of the environment, false when the holder source cannot say.
func (v *Viewer) build(ctx context.Context, envID string, only *Key, wantComplete bool) ([]built, bool, error) {
	var holders []Holder
	var err error
	complete := false
	if cl, ok := v.Service.Holders.(CompleteHolderLister); ok && wantComplete {
		holders, complete, err = cl.HoldersComplete(ctx, envID)
	} else {
		holders, err = v.Service.Holders.Holders(ctx, envID)
	}
	if err != nil {
		return nil, false, err
	}
	var order []*imageGroup
	byID := map[string]*imageGroup{}
	for _, h := range holders {
		k, ok, err := v.Service.ResolveHolder(ctx, envID, h)
		if err != nil {
			return nil, false, err
		}
		id := "u:" + h.InspectID + "|" + h.Platform
		if ok {
			id = "k:" + k.Token()
		}
		g := byID[id]
		if g == nil {
			g = &imageGroup{inspect: h.InspectID, platform: h.Platform}
			if ok {
				kk := k
				g.key, g.platform = &kk, k.Platform
			}
			byID[id] = g
			order = append(order, g)
		}
		g.holders = append(g.holders, h)
	}

	live := v.Service.Live(envID)
	out := make([]built, 0, len(order))
	for _, g := range order {
		if only != nil && (g.key == nil || *g.key != *only) {
			continue
		}
		b, err := v.entry(ctx, envID, g, live)
		if err != nil {
			return nil, false, err
		}
		out = append(out, b)
	}
	slices.SortStableFunc(out, func(a, b built) int {
		return cmp.Or(
			cmp.Compare(firstOf(a.Names), firstOf(b.Names)),
			cmp.Compare(a.Platform, b.Platform),
			cmp.Compare(tokenOf(a.Key), tokenOf(b.Key)),
			cmp.Compare(firstOf(a.ImageIDs), firstOf(b.ImageIDs)),
		)
	})
	return out, complete, nil
}

func firstOf(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

func tokenOf(k *Key) string {
	if k == nil {
		return ""
	}
	return k.Token()
}

// readResult reads the result envID may read for k (D-03): its own scope, then the shared one (a scanned result
// before a failed header). An environment with share_results off still reads the shared results of others, as the
// scan paths do: it is only its own results that others do not read.
func (v *Viewer) readResult(ctx context.Context, k Key, envID string) (Result, bool, error) {
	return v.Store.ReadResult(ctx, k, envID)
}

// entry computes the state of one group (D-22): a live queue entry first, then the stored result, then, for an
// image with no key, the failure row, then a live unscannable reason, otherwise not scanned.
func (v *Viewer) entry(ctx context.Context, envID string, g *imageGroup, live []ItemView) (built, error) {
	b := built{ImageState: ImageState{Key: g.key, Platform: g.platform, State: ImageNotScanned}}
	st := &b.ImageState
	nodes := map[string]bool{}
	for _, h := range g.holders {
		nodes[h.NodeID] = true
		st.Used = st.Used || h.Used
		st.Names = append(st.Names, h.Names...)
		st.Stacks = append(st.Stacks, h.Stacks...)
		st.Containers = append(st.Containers, h.Containers...)
		if h.InspectID != "" {
			st.ImageIDs = append(st.ImageIDs, h.InspectID)
		}
	}
	st.Nodes = len(nodes)
	st.Names, st.ImageIDs, st.Stacks = uniqueSorted(st.Names), uniqueSorted(st.ImageIDs), uniqueSorted(st.Stacks)
	if st.Names == nil {
		st.Names = []string{}
	}
	if st.ImageIDs == nil {
		st.ImageIDs = []string{}
	}
	if st.Stacks == nil {
		st.Stacks = []string{}
	}
	st.Repositories = repositoriesOf(st.Names)
	if st.Containers == nil {
		st.Containers = []HolderContainer{}
	}
	slices.SortStableFunc(st.Containers, func(a, b HolderContainer) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})

	var res Result
	have := false
	if g.key != nil {
		var err error
		if res, have, err = v.readResult(ctx, *g.key, envID); err != nil {
			return built{}, err
		}
	}
	if have {
		b.resultID = res.ID
		st.Scope, st.DBSchema, st.DBBuiltAt = res.Scope, res.DBSchema, res.DBBuiltAt
		if res.Status == StatusScanned {
			st.HasResult, st.Counts = true, countsOf(res.Counts)
			b.ver = versionOf(res)
			st.ScannedAt = res.ScannedAt
			st.Via = ImageViaFull
			if res.Via == ViaRematch {
				st.Via = ImageViaRematch
			}
			st.Source = SourceView{
				EnvID: res.Source.EnvID, AgentID: res.Source.AgentID, NodeID: res.Source.NodeID,
				ScannerName: res.Source.ScannerName, ScannerVersion: res.Source.ScannerVersion, ScannerDigest: res.Source.ScannerDigest,
			}
		} else {
			// A header with no findings says nothing about where an image was scanned.
			b.resultID, st.DBSchema, st.DBBuiltAt, st.Scope = 0, 0, time.Time{}, ""
		}
	}

	if s := liveState(g, live); s != "" {
		st.State = s
		return b, nil
	}
	if have {
		switch {
		case res.SourceRevoked && res.Status == StatusScanned:
			st.State = ImageSourceRevoked
		case res.StaleDB && res.Status == StatusScanned:
			st.State = ImageStaleDB
		case res.Status == StatusFailed:
			st.State, st.Code, st.NextRetry = ImageFailed, res.LastError, res.NextAttemptAt
		case res.Status == StatusUnscannable:
			st.State, st.Reason = ImageUnscannable, res.LastError
		default:
			st.State = ImageScanned
		}
		return b, nil
	}
	if g.key == nil {
		for _, scope := range readScopes(envID) {
			f, ok, err := v.Store.FailureFor(ctx, scope, g.inspect, g.platform)
			if err != nil {
				return built{}, err
			}
			if ok {
				st.State, st.Code, st.NextRetry = ImageFailed, f.Code, f.Next
				return b, nil
			}
		}
	}
	if reason, ok := UnscannableReason(g.holders, v.Service.factsOf); ok {
		st.State, st.Reason = ImageUnscannable, reason
	}
	return b, nil
}

// liveState is the state of the group's item in the environment's queue: scanning when an agent runs it,
// else queued, "" when none concerns it. An item is the group's by its key, or by the hint of one of its holders.
func liveState(g *imageGroup, live []ItemView) string {
	state := ""
	for _, it := range live {
		mine := it.Target.Key != nil && g.key != nil && *it.Target.Key == *g.key
		if !mine && it.Target.Hint != "" {
			mine = slices.ContainsFunc(g.holders, func(h Holder) bool { return h.Hint == it.Target.Hint })
		}
		switch {
		case !mine:
		case it.State == ViewScanning:
			return ImageScanning
		default:
			state = ImageQueued
		}
	}
	return state
}

// uniqueSorted returns the values sorted and without repeats; nil for none.
func uniqueSorted(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	out := slices.Clone(s)
	slices.Sort(out)
	return slices.Compact(out)
}
