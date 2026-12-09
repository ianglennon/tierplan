// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The read path of verdicts (D-12, D-19): thresholds and active ignores are applied to the stored findings at read time,
// so a new ignore or a threshold change shows at the next read with no rescan, and an ignore stops applying at the read
// where now reaches its expiry.

// IgnoreReader reads the ignores that apply to an environment at a moment; IgnoreStore is one.
type IgnoreReader interface {
	ActiveForEnv(ctx context.Context, envID string, now time.Time) ([]vulns.Ignore, error)
}

var _ IgnoreReader = IgnoreStore{}

// ImageVerdict is what the environment's policy says about one scanned image: the thresholds it was judged by and the
// summary of its findings under them and the active ignores (D-19).
type ImageVerdict struct {
	Thresholds vulns.Thresholds
	Summary    vulns.Summary
}

// Rules are the thresholds and active ignores of one environment at one moment, read once so that judging many images
// reads the policy and the ignores once (D-19).
type Rules struct {
	EnvID      string
	Thresholds vulns.Thresholds
	Now        time.Time
	set        vulns.IgnoreSet
}

// HeldImage is one image an environment holds now with what the ledger reconciler needs to judge it.
type HeldImage struct {
	ImageState
	// ResultID is the stored result of the image, 0 with none.
	ResultID int64
	// Usable is true when the result is a scanned one whose source is not revoked.
	Usable bool
	ver    findingsVersion
}

// Held is every image an environment holds now, and whether that is the whole of what it holds (D-16a).
type Held struct {
	Images   []HeldImage
	Complete bool
}

// now is the clock of the viewer.
func (v *Viewer) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Rules reads the effective thresholds of envID from the policy cache and its active ignores, once (D-19). A viewer
// with no policy follows the default thresholds, and one with no ignore reader applies none.
func (v *Viewer) Rules(ctx context.Context, envID string) (Rules, error) {
	r := Rules{EnvID: envID, Thresholds: vulns.DefaultThresholds(), Now: v.now()}
	if v.Policy != nil {
		r.Thresholds = v.Policy.Effective(envID).Thresholds
	}
	var ignores []vulns.Ignore
	if v.Ignores != nil {
		var err error
		if ignores, err = v.Ignores.ActiveForEnv(ctx, envID, r.Now); err != nil {
			return Rules{}, err
		}
	}
	r.set = vulns.NewIgnoreSet(ignores, envID, r.Now)
	return r, nil
}

// Held lists every image envID holds now, built like View from one holder read, with whether each has a usable result and
// whether the holder set is complete. Complete is false when the holder source cannot say.
func (v *Viewer) Held(ctx context.Context, envID string) (Held, error) {
	all, complete, err := v.build(ctx, envID, nil, true)
	if err != nil {
		return Held{}, err
	}
	out := Held{Images: make([]HeldImage, 0, len(all)), Complete: complete}
	for _, b := range all {
		out.Images = append(out.Images, HeldImage{
			ImageState: b.ImageState, ResultID: b.resultID, ver: b.ver,
			Usable: b.HasResult && b.State != ImageSourceRevoked,
		})
	}
	return out, nil
}

// Evaluate judges one held image under r, reading its findings from the cache (the store on a miss) and no policy. An
// image with no stored result has no findings.
func (v *Viewer) Evaluate(ctx context.Context, img HeldImage, r Rules) (vulns.Evaluation, []scanwire.Finding, error) {
	return v.evaluate(ctx, img.ResultID, img.ver, img.Repositories, r)
}

func (v *Viewer) evaluate(ctx context.Context, resultID int64, ver findingsVersion, repositories []string, r Rules) (vulns.Evaluation, []scanwire.Finding, error) {
	if resultID == 0 {
		return vulns.Evaluate(nil, vulns.Input{}), nil, nil
	}
	fs, err := v.findingsOf(ctx, resultID, ver)
	if err != nil {
		return vulns.Evaluation{}, nil, err
	}
	return vulns.Evaluate(fs, vulns.Input{Thresholds: r.Thresholds, Ignores: r.set, Repositories: repositories}), fs, nil
}

// KeyVerdict is how an environment judges the stored result of one content key: the result it may read, its findings,
// and the evaluation of them under the environment's thresholds and active ignores.
type KeyVerdict struct {
	// Result is the stored result, and Found says it exists and is a scanned one. With Found false nothing else is set
	// but the header Result may hold.
	Result Result
	Found  bool
	// Rules are the thresholds and ignores the findings were judged under.
	Rules      Rules
	Evaluation vulns.Evaluation
	Findings   []scanwire.Finding
}

// VerdictFor judges the stored result envID may read for k (D-03) under the environment's thresholds and active
// ignores, with the ignores of the repositories of names (D-10). It is the one verdict the deploy gate uses, so the gate
// and the Vulnerabilities page cannot differ: it counts and compares nothing itself, and every number is a
// vulns.Evaluate summary. A key with no scanned result gives Found false and no error.
func (v *Viewer) VerdictFor(ctx context.Context, envID string, k Key, names []string) (KeyVerdict, error) {
	res, found, err := v.Store.ReadResult(ctx, k, envID)
	if err != nil {
		return KeyVerdict{}, err
	}
	if !found || res.Status != StatusScanned {
		return KeyVerdict{Result: res}, nil
	}
	rules, err := v.Rules(ctx, envID)
	if err != nil {
		return KeyVerdict{}, err
	}
	ev, fs, err := v.evaluate(ctx, res.ID, versionOf(res), repositoriesOf(names), rules)
	if err != nil {
		return KeyVerdict{}, err
	}
	return KeyVerdict{Result: res, Found: true, Rules: rules, Evaluation: ev, Findings: fs}, nil
}

// verdictOf is the verdict of an evaluation under r.
func verdictOf(ev vulns.Evaluation, r Rules) *ImageVerdict {
	return &ImageVerdict{Thresholds: r.Thresholds, Summary: ev.Summary}
}

// repositoriesOf are the repositories of an image's names, sorted and without repeats: registry.ParseRef(name).Repo() of
// each, which is the form an ignore of a repository and the ledger identity hold (D-10). A name that does not parse is
// skipped. It is never nil.
func repositoriesOf(names []string) []string {
	out := []string{}
	for _, n := range names {
		ref, err := registry.ParseRef(n)
		if err != nil {
			continue
		}
		out = append(out, ref.Repo())
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// sortedFindings is a copy of the findings ordered by severity (critical first), then vulnerability ID, then package.
// The cached slice is shared and never modified.
func sortedFindings(fs []scanwire.Finding) []scanwire.Finding {
	out := slices.Clone(fs)
	if out == nil {
		out = []scanwire.Finding{}
	}
	slices.SortStableFunc(out, func(a, b scanwire.Finding) int {
		return cmp.Or(
			cmp.Compare(severityRank(a.Severity), severityRank(b.Severity)),
			cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.Pkg, b.Pkg),
		)
	})
	return out
}

// defaultMaxCachedFindings bounds the findings the cache holds in all (T-33-22).
const defaultMaxCachedFindings = 200_000

// findingsVersion says which state of a result a cached slice was read from: the result, its scan time, the DB it was
// matched against and its last re-match. A change of any of them makes the entry stale.
type findingsVersion struct {
	resultID                    int64
	scannedAt, dbBuilt, rematch int64
}

func versionOf(r Result) findingsVersion {
	return findingsVersion{resultID: r.ID, scannedAt: nanosOf(r.ScannedAt), dbBuilt: nanosOf(r.DBBuiltAt), rematch: nanosOf(r.LastRematchAt)}
}

func nanosOf(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

type cachedFindings struct {
	ver      findingsVersion
	findings []scanwire.Finding
}

// findingsCache keeps the findings of recently read results, so that listing an environment's images does not read
// 50,000-finding results from the store on every request (RESEARCH Pitfall 7). It holds at most max findings in all and
// drops the oldest result first.
type findingsCache struct {
	mu      sync.Mutex
	entries map[int64]cachedFindings
	order   []int64 // result IDs, oldest first
	total   int
	max     int
	// reads counts the reads of the store, for tests.
	reads atomic.Int64
}

func newFindingsCache() *findingsCache {
	return &findingsCache{entries: map[int64]cachedFindings{}, max: defaultMaxCachedFindings}
}

// cache is the viewer's findings cache, created on first use.
func (v *Viewer) cache() *findingsCache {
	if c := v.findings.Load(); c != nil {
		return c
	}
	v.findings.CompareAndSwap(nil, newFindingsCache())
	return v.findings.Load()
}

// findingsOf returns the findings of a result at a version, from the cache or else from the store. The slice is shared:
// callers do not modify it.
func (v *Viewer) findingsOf(ctx context.Context, resultID int64, ver findingsVersion) ([]scanwire.Finding, error) {
	c := v.cache()
	c.mu.Lock()
	if e, ok := c.entries[resultID]; ok && e.ver == ver {
		c.mu.Unlock()
		return e.findings, nil
	}
	c.mu.Unlock()

	c.reads.Add(1)
	fs, err := v.Store.Findings(ctx, resultID)
	if err != nil {
		return nil, err
	}
	c.put(resultID, ver, fs)
	return fs, nil
}

// put stores a result's findings and drops the oldest results while the cache holds more than its bound. A result larger
// than the bound is not kept.
func (c *findingsCache) put(id int64, ver findingsVersion, fs []scanwire.Finding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.entries[id]; ok {
		c.total -= len(old.findings)
		delete(c.entries, id)
		c.order = slices.DeleteFunc(c.order, func(x int64) bool { return x == id })
	}
	if len(fs) > c.max {
		return
	}
	c.entries[id] = cachedFindings{ver: ver, findings: fs}
	c.order = append(c.order, id)
	c.total += len(fs)
	for c.total > c.max && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		c.total -= len(c.entries[oldest].findings)
		delete(c.entries, oldest)
	}
}
