// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

// On-demand scans as jobs (D-20). A person asks for one image, one stack or a whole environment to be scanned; the
// request is resolved against what the environment holds now into one job item per distinct content, and each item
// is queued at on-demand priority and followed to its end. The jobs hub gives the person the progress; the scan
// service does the work.

// JobKind is the Kind of the jobs an on-demand scan starts.
const JobKind = "vuln_scan"

// The codes an on-demand item ends with besides the scan service's.
const (
	// CodeUpToDate is the code of an item that ended done at once: its stored result is current.
	CodeUpToDate = "up_to_date"
	// codeCancelled is the code of an item the person's cancel ended.
	codeCancelled = jobs.CodeCancelled
)

// Errors Start gives.
var (
	// ErrScanningOff means scanning is off for the environment.
	ErrScanningOff = errors.New("vulnscan: scanning is off for the environment")
	// ErrNothingToScan means no image the environment holds is in the scope.
	ErrNothingToScan = errors.New("vulnscan: no held image is in the scope")
	// ErrBadScope means the scope names no image, stack or environment, or more than one, or a platform with no
	// image, or an image that is neither an image ID nor a reference.
	ErrBadScope = errors.New("vulnscan: the scan scope is not one image, one stack or the whole environment")
)

const (
	// maxScopeText bounds the image reference and the stack name a scope may carry.
	maxScopeText = 512
	// readTimeout bounds the read of a finished item's counts, which is not tied to the job's own context: a job
	// that was cancelled still reports the scan that finished.
	readTimeout = 10 * time.Second
)

// ScanScope says what to scan: one image (by image ID or by a reference, optionally one platform), one stack, or
// every image the environment holds. Exactly one of Image, Stack and All is set.
type ScanScope struct {
	// Image is an image ID (sha256:<64 hex>) or an image reference, which matches a held image by its names.
	Image string
	// Platform narrows an image to one os/arch[/variant]; empty means every platform it is held as.
	Platform string
	// Stack is a stack name: the images of the containers carrying that stack label.
	Stack string
	// All is the whole environment.
	All bool
}

func (s ScanScope) kind() string {
	switch {
	case s.Image != "":
		return "image"
	case s.Stack != "":
		return "stack"
	}
	return "environment"
}

// StartRequest is one on-demand scan.
type StartRequest struct {
	EnvID string
	Scope ScanScope
	// Force always runs a full scan, even when a stored result is current (D-03a).
	Force bool
	// Owner owns the job: the audit actor of the caller, "user:<id>".
	Owner string
	// Actor, IP and UserAgent are written to the audit row.
	Actor     audit.Actor
	IP        string
	UserAgent string
}

// OnDemand starts on-demand scans as jobs.
type OnDemand struct {
	// Service takes the items and reads the agents' facts and the mirror.
	Service *Service
	// Store is where results are read.
	Store *Store
	// Holders lists the holders of an environment's images.
	Holders HolderLister
	// Policy says whether scanning is on for an environment and whether it shares its results.
	Policy *PolicyCache
	// Jobs runs the jobs.
	Jobs *jobs.Hub
	// Audit receives the vuln.scan_started row. Nil records none.
	Audit AuditSink
	// Log receives what the job could not do. Nil means slog.Default().
	Log *slog.Logger
}

func (od *OnDemand) log() *slog.Logger {
	if od.Log != nil {
		return od.Log
	}
	return slog.Default()
}

func (od *OnDemand) policy(envID string) Policy {
	if od.Policy == nil {
		return Effective(DefaultPolicy(), Overrides{})
	}
	return od.Policy.Effective(envID)
}

// idPattern is an image ID as an engine prints it.
var idPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// holderMatcher turns the scope into the test a holder must pass.
func holderMatcher(s ScanScope) (func(Holder) bool, error) {
	n := 0
	for _, set := range []bool{s.Image != "", s.Stack != "", s.All} {
		if set {
			n++
		}
	}
	if n != 1 || len(s.Image) > maxScopeText || len(s.Stack) > maxScopeText || len(s.Platform) > maxScopeText {
		return nil, ErrBadScope
	}
	if s.Platform != "" && s.Image == "" {
		return nil, fmt.Errorf("%w: a platform needs an image", ErrBadScope)
	}
	switch {
	case s.All:
		return func(Holder) bool { return true }, nil
	case s.Stack != "":
		return func(h Holder) bool { return slices.Contains(h.Stacks, s.Stack) }, nil
	}
	onPlatform := func(h Holder) bool { return s.Platform == "" || h.Platform == s.Platform }
	if idPattern.MatchString(s.Image) {
		return func(h Holder) bool { return h.InspectID == s.Image && onPlatform(h) }, nil
	}
	named, err := reference.ParseNormalizedNamed(s.Image)
	if err != nil {
		return nil, fmt.Errorf("%w: not an image ID or reference", ErrBadScope)
	}
	want := canonicalRef(named)
	return func(h Holder) bool {
		if !onPlatform(h) {
			return false
		}
		for _, name := range h.Names {
			if got, err := reference.ParseNormalizedNamed(name); err == nil && canonicalRef(got) == want {
				return true
			}
		}
		return false
	}, nil
}

// canonicalRef is the form two references are compared in: the full name with its domain, and the digest alone
// when there is one (the digest says which image it is, so a tag beside it is dropped), else the tag, which is
// latest when there is none.
func canonicalRef(n reference.Named) string {
	if d, ok := n.(reference.Digested); ok {
		return reference.TrimNamed(n).String() + "@" + d.Digest().String()
	}
	return reference.TagNameOnly(n).String()
}

// group is the holders in the scope that hold one content: a known key, or the hint of content whose key is not
// known yet.
type group struct {
	target  Target
	holders []Holder
	name    string
	// platform is the platform every holder of the group holds the content as.
	platform string
}

// displayName is what the group is called in a job: the smallest tag its holders carry, else the smallest name,
// else the short form of the image ID.
func displayName(hs []Holder) string {
	var tags, others []string
	for _, h := range hs {
		for _, n := range h.Names {
			switch {
			case n == "" || strings.HasPrefix(n, "<none>"):
			case strings.Contains(n, "@"):
				others = append(others, n)
			default:
				tags = append(tags, n)
			}
		}
	}
	switch {
	case len(tags) > 0:
		return slices.Min(tags)
	case len(others) > 0:
		return slices.Min(others)
	}
	id := strings.TrimPrefix(hs[0].InspectID, "sha256:")
	return id[:min(len(id), 12)]
}

// resolve groups the holders of the environment that are in the scope by content, in image-name order and then
// platform. A holder whose identity could not be read has nothing to scan by and is left out.
func (od *OnDemand) resolve(ctx context.Context, envID string, match func(Holder) bool) ([]*group, error) {
	holders, err := od.Holders.Holders(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("vulnscan: list the holders: %w", err)
	}
	return groupHolders(ctx, od.Service, envID, holders, match)
}

// groupHolders is resolve over holders already listed: the ones that pass match, grouped by content. The deploy gate
// shares it, so it finds an image's content as an on-demand scan does.
func groupHolders(ctx context.Context, svc *Service, envID string, holders []Holder, match func(Holder) bool) ([]*group, error) {
	byContent := map[string]*group{}
	var groups []*group
	for _, h := range holders {
		if !match(h) {
			continue
		}
		k, known, err := svc.ResolveHolder(ctx, envID, h)
		if err != nil {
			return nil, fmt.Errorf("vulnscan: resolve a holder: %w", err)
		}
		var t Target
		switch {
		case known:
			t = Target{Key: &k}
		case h.Hint != "":
			t = Target{Hint: h.Hint}
		default:
			continue
		}
		id := t.Content()
		g := byContent[id]
		if g == nil {
			g = &group{target: t, platform: h.Platform}
			byContent[id] = g
			groups = append(groups, g)
		}
		g.holders = append(g.holders, h)
	}
	for _, g := range groups {
		g.name = displayName(g.holders)
	}
	slices.SortFunc(groups, func(a, b *group) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.platform, b.platform), cmp.Compare(a.target.Content(), b.target.Content()))
	})
	return groups, nil
}

// Start resolves the scope against what the environment holds now and starts the job that scans it. The job has
// one item per distinct content, created now, in image-name order. It writes the vuln.scan_started row before any
// item is queued, and a row that cannot be written ends the job: nothing is scanned unaudited. It returns
// ErrScanningOff, ErrNothingToScan and ErrBadScope as they are, and the jobs hub's errors (ErrTooMany) as they are.
func (od *OnDemand) Start(ctx context.Context, req StartRequest) (jobs.Job, error) {
	match, err := holderMatcher(req.Scope)
	if err != nil {
		return jobs.Job{}, err
	}
	pol := od.policy(req.EnvID)
	if !pol.Enabled {
		return jobs.Job{}, ErrScanningOff
	}
	groups, err := od.resolve(ctx, req.EnvID, match)
	if err != nil {
		return jobs.Job{}, err
	}
	if len(groups) == 0 {
		return jobs.Job{}, ErrNothingToScan
	}

	scope := ScopeShared
	if !pol.ShareResults {
		scope = Scope(req.EnvID)
	}
	items := make([]*odItem, len(groups))
	specs := make([]jobs.ItemSpec, len(groups))
	for i, g := range groups {
		items[i] = newODItem(strconv.Itoa(i+1), g)
		specs[i] = jobs.ItemSpec{ID: items[i].id, Label: g.name + " (" + g.platform + ")", Kind: "image"}
	}
	spec := jobs.Spec{
		Kind: JobKind, EnvID: req.EnvID, Owner: req.Owner, Items: specs,
		Meta: map[string]string{
			"scope": req.Scope.kind(), "image": req.Scope.Image, "platform": req.Scope.Platform,
			"stack": req.Scope.Stack, "force": strconv.FormatBool(req.Force),
		},
	}

	// The run waits for the audit row: nothing is queued until it is written.
	ready := make(chan bool, 1)
	job, err := od.Jobs.StartFor(ctx, spec, func(ctx context.Context, r *jobs.Reporter) {
		select {
		case ok := <-ready:
			if !ok {
				return
			}
		case <-ctx.Done():
			return
		}
		od.run(ctx, r, req, scope, items)
	})
	if err != nil {
		return jobs.Job{}, err
	}
	if err := od.audit(ctx, req, job.ID, len(items)); err != nil {
		// Cancel before releasing the run: a run that returned first would end the job with its items unfinished,
		// which reads as failed, and the cancel would then find it finished.
		_ = od.Jobs.Cancel(job.ID)
		ready <- false
		return jobs.Job{}, fmt.Errorf("vulnscan: audit the scan start: %w", err)
	}
	ready <- true
	return job, nil
}

// audit writes the vuln.scan_started row (D-23).
func (od *OnDemand) audit(ctx context.Context, req StartRequest, jobID string, items int) error {
	if od.Audit == nil {
		return nil
	}
	return od.Audit.Record(ctx, audit.Entry{
		Actor: req.Actor, Action: audit.ActionVulnScanStarted, TargetType: "environment", TargetID: req.EnvID,
		EnvID: req.EnvID, Result: audit.ResultSuccess, IP: req.IP, UserAgent: req.UserAgent,
		Details: map[string]string{
			"scope": req.Scope.kind(), "image": req.Scope.Image, "platform": req.Scope.Platform, "stack": req.Scope.Stack,
			"force": strconv.FormatBool(req.Force), "items": strconv.Itoa(items), "job": jobID,
		},
	})
}

// odItem is one job item: a content, the waiter that follows its queue item, and where the two meet.
type odItem struct {
	id string
	g  *group
	// events carries the progress of the queue item. A frame that finds it full is dropped: the next one says the
	// same and more. outcome carries how it ended; it never drops one.
	events  chan Progress
	outcome chan Outcome
	// qid and waiterID name the queue item and this item's waiter on it, for Cancel. Only the driver of the item
	// changes them after the submission.
	qid      ItemID
	waiterID uint64
	// rematch is true while the queue item is a re-match, which falls back to a full scan when no holder can do it.
	rematch bool
	// scope and force are what a fallback full scan is submitted with.
	scope Scope
	env   string
	force bool
}

func newODItem(id string, g *group) *odItem {
	return &odItem{id: id, g: g, events: make(chan Progress, 64), outcome: make(chan Outcome, 4)}
}

// notify is the waiter of the queue item. It never blocks the scan service.
func (it *odItem) notify(e Event) {
	switch e.Kind {
	case EventProgress:
		select {
		case it.events <- e.Progress:
		default:
		}
	case EventOutcome:
		select {
		case it.outcome <- e.Outcome:
		default:
		}
	}
}

// submit queues the request for the item, with its waiter.
func (od *OnDemand) submit(it *odItem, req Request) {
	req.Waiter = Waiter{EnvID: it.env, Notify: it.notify}
	it.qid = ItemIDOf(req)
	it.waiterID = od.Service.Submit(req)
	it.rematch = req.Mode == ModeRematch
}

// action is what an item's stored result says to do.
type action int

const (
	actScan action = iota
	actRematch
	actUpToDate
)

// decide chooses between up to date, a re-match and a full scan for a content whose key is known (D-20). A force,
// a hint, a missing, failed or revoked result, and anything unreadable is a full scan.
func (od *OnDemand) decide(ctx context.Context, env string, scope Scope, force bool, g *group) (action, Result) {
	if force || g.target.Key == nil {
		return actScan, Result{}
	}
	res, found, err := od.Store.ReadResult(ctx, *g.target.Key, env)
	if err != nil {
		if ctx.Err() == nil {
			od.log().Warn("an on-demand scan could not read the stored result", "environment_id", env, "err", err)
		}
		return actScan, Result{}
	}
	if !found {
		return actScan, Result{}
	}
	usable, dbCurrent := od.Service.currentResult(res)
	if !usable {
		return actScan, Result{}
	}
	facts, haveFacts := od.agentFacts(g.holders)
	if !haveFacts {
		// The planner says why no agent can take it.
		return actScan, Result{}
	}
	if dbCurrent {
		if res.Source.ScannerVersion == facts.Facts.ScannerVersion {
			return actUpToDate, res
		}
		return actScan, Result{}
	}
	if res.Scope != scope || !od.canRematch(g.holders) {
		return actScan, Result{}
	}
	if _, _, has, err := od.Store.Inventory(ctx, res.ID); err != nil || !has {
		return actScan, Result{}
	}
	return actRematch, res
}

// currentResult says whether a stored result can answer without a new scan, which an on-demand scan and the deploy
// gate both ask (GATE-01, D-08). usable is true for a scanned result whose source was not revoked; dbCurrent is true
// when the DB it was made or last re-matched against is not older than the build of the DB the mirror holds for its
// schema, or when the mirror holds none. A result that is usable but not dbCurrent is the one a re-match refreshes.
func (s *Service) currentResult(res Result) (usable, dbCurrent bool) {
	if res.Status != StatusScanned || res.SourceRevoked {
		return false, false
	}
	dbCurrent = true
	if s.Mirror != nil {
		if built, ok := s.Mirror(res.DBSchema); ok {
			dbCurrent = !BuildTime(res.DBBuiltAt).Before(BuildTime(built))
		}
	}
	return true, dbCurrent
}

// agentFacts are the facts of the first holder whose agent can take work and has reported any.
func (od *OnDemand) agentFacts(hs []Holder) (AgentFacts, bool) {
	for _, h := range hs {
		if h.AgentID == "" || h.Local || h.Revoked || !h.Connected {
			continue
		}
		if f, ok := od.Service.factsOf(h.AgentID); ok && f.Facts != nil {
			return f, true
		}
	}
	return AgentFacts{}, false
}

// canRematch reports whether any holder's agent speaks the re-match mode.
func (od *OnDemand) canRematch(hs []Holder) bool {
	for _, h := range hs {
		if h.AgentID == "" || h.Local || h.Revoked || !h.Connected {
			continue
		}
		if f, ok := od.Service.factsOf(h.AgentID); ok && f.Facts != nil && f.Facts.V >= wire.ScanProtoRematch {
			return true
		}
	}
	return false
}

// run decides and submits every item in order, then follows each to its end. It returns when every item has ended;
// the job's context ends the ones still waiting.
func (od *OnDemand) run(ctx context.Context, r *jobs.Reporter, req StartRequest, scope Scope, items []*odItem) {
	var wg sync.WaitGroup
	for i, it := range items {
		if ctx.Err() != nil {
			// The job was cancelled before the rest were queued. They never will be, so they end now: left to the
			// job's end, they would show as waiting until the scans already running had finished.
			for _, rest := range items[i:] {
				r.Finish(rest.id, jobs.ItemCancelled, codeCancelled, messageOf(codeCancelled), nil)
			}
			break
		}
		it.env, it.scope, it.force = req.EnvID, scope, req.Force
		act, res := od.decide(ctx, req.EnvID, scope, req.Force, it.g)
		switch act {
		case actUpToDate:
			r.Finish(it.id, jobs.ItemDone, CodeUpToDate, "The stored result is current.", resultMap(res.Counts, 1, res.Analysable))
			continue
		case actRematch:
			k := *it.g.target.Key
			od.submit(it, Request{
				Target: Target{Key: &k}, Scope: res.Scope, EnvID: req.EnvID, Priority: PriorityOnDemand, Mode: ModeRematch,
			})
		default:
			od.submit(it, od.scanRequest(it))
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			od.drive(ctx, r, it)
		}()
	}
	wg.Wait()
}

// scanRequest is the full scan of an item's content.
func (od *OnDemand) scanRequest(it *odItem) Request {
	return Request{Target: it.g.target, Scope: it.scope, EnvID: it.env, Priority: PriorityOnDemand, Mode: ModeScan, Force: it.force}
}

// drive follows one queue item until it ends, reporting its progress, and ends the job item.
func (od *OnDemand) drive(ctx context.Context, r *jobs.Reporter, it *odItem) {
	done := ctx.Done()
	for {
		select {
		case p := <-it.events:
			od.progress(r, it, p)
			if done == nil && p.State == ViewQueued && od.cancelWaiting(it) {
				r.Finish(it.id, jobs.ItemCancelled, codeCancelled, messageOf(codeCancelled), nil)
				return
			}
		case o := <-it.outcome:
			if !od.finish(ctx, r, it, o) {
				continue
			}
			return
		case <-done:
			done = nil
			if jobs.Closing(ctx) {
				// The server is stopping: nothing more is done for the item.
				r.Finish(it.id, jobs.ItemCancelled, codeCancelled, messageOf(codeCancelled), nil)
				return
			}
			if od.cancelWaiting(it) {
				r.Finish(it.id, jobs.ItemCancelled, codeCancelled, messageOf(codeCancelled), nil)
				return
			}
			// The scan is running on an agent, or has just ended. It finishes and its result is stored (D-20), so the
			// item waits for its outcome, which may be on the channel already.
		}
	}
}

// cancelWaiting takes the item's waiter off the queue while the item is still waiting there, and reports whether it
// did. False means the item is running or has ended, not that it is cancelled: its outcome is on the way, or on the
// channel already, and the item waits for it (D-20). The queue does the look and the removal in one step; an item that
// is not shown as scanning may be one that ended a moment ago, or one that starts a moment from now.
func (od *OnDemand) cancelWaiting(it *odItem) bool {
	return od.Service.CancelWaiting(it.qid, it.waiterID)
}

// progress puts an agent's progress frame on the item. Only the states the protocol names are shown, and a
// negative number is shown as zero.
func (od *OnDemand) progress(r *jobs.Reporter, it *odItem, p Progress) {
	switch p.State {
	case ProgressAssigned, ViewQueued, scanwire.StateExporting, scanwire.StateScanning:
	default:
		return
	}
	pos, bytes := max(p.QueuePosition, 0), max(p.Bytes, 0)
	r.Update(it.id, func(x *jobs.Item) {
		if p.State != ViewQueued {
			x.State = jobs.ItemRunning
		}
		x.Detail, x.Unit = p.State, "bytes"
		if bytes > 0 {
			x.Current = bytes
		}
		x.Result = map[string]string{}
		if p.State == ViewQueued {
			x.Result["queue_position"] = strconv.Itoa(pos)
		}
	})
}

// finish ends the job item with the queue item's outcome. It returns false when the item goes on: a re-match no
// holder could do becomes a full scan.
func (od *OnDemand) finish(ctx context.Context, r *jobs.Reporter, it *odItem, o Outcome) bool {
	switch o.State {
	case StateScanned:
		keys := o.Keys
		if len(keys) == 0 && o.Key != nil {
			keys = []Key{*o.Key}
		}
		c, analysable := od.counts(ctx, it.env, it.id, keys)
		r.Finish(it.id, jobs.ItemDone, "", "", resultMap(c, len(keys), analysable))
	case StateSkipped:
		if o.Code == ReasonRematchUnsupported && it.rematch {
			od.submit(it, od.scanRequest(it))
			return false
		}
		msg := messageOf(o.Code)
		if o.Code == scanwire.ErrImageGone {
			msg = "image removed"
		}
		r.Finish(it.id, jobs.ItemSkipped, o.Code, msg, nil)
	case StateCancelled:
		r.Finish(it.id, jobs.ItemCancelled, codeCancelled, messageOf(codeCancelled), nil)
	default:
		code := o.Code
		if code == "" {
			code = StateFailed
		}
		r.Finish(it.id, jobs.ItemFailed, code, messageOf(code), nil)
	}
	return true
}

// counts sums the counts of the keys' results as the environment reads them. A job that was cancelled still reads
// the scan that finished, so the read has a context of its own. analysable is false when any result found nothing
// it could analyse.
func (od *OnDemand) counts(ctx context.Context, env, item string, keys []Key) (scanwire.Counts, bool) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	var sum scanwire.Counts
	analysable := true
	for _, k := range keys {
		res, found, err := od.Store.ReadResult(rctx, k, env)
		if err != nil || !found {
			od.log().Warn("an on-demand scan could not read the result it stored", "environment_id", env, "item", item, "err", err)
			continue
		}
		sum.Critical += res.Counts.Critical
		sum.High += res.Counts.High
		sum.Medium += res.Counts.Medium
		sum.Low += res.Counts.Low
		sum.Unknown += res.Counts.Unknown
		analysable = analysable && res.Analysable
	}
	return sum, analysable
}

// resultMap is the result of a finished item: the counts by severity, the number of keys when there is more than
// one, and analysable when a result found nothing it could analyse.
func resultMap(c scanwire.Counts, keys int, analysable bool) map[string]string {
	m := map[string]string{
		"critical": strconv.Itoa(c.Critical), "high": strconv.Itoa(c.High), "medium": strconv.Itoa(c.Medium),
		"low": strconv.Itoa(c.Low), "unknown": strconv.Itoa(c.Unknown),
	}
	if keys > 1 {
		m["keys"] = strconv.Itoa(keys)
	}
	if !analysable {
		m["analysable"] = "false"
	}
	return m
}

// messageOf is the sentence for a code. It is built here and never from an agent's own words.
func messageOf(code string) string {
	switch code {
	case codeCancelled:
		return "Cancelled before it finished."
	case scanwire.ErrImageGone:
		return "image removed"
	case scanwire.ErrTooLarge:
		return "The image is larger than the scan limit."
	case scanwire.ErrResourceLimit:
		return "The scan ran out of the memory or CPU it is allowed."
	case scanwire.ErrTimeout:
		return "The scan took longer than its time budget."
	case scanwire.ErrNoSpace:
		return "The node has no room to export the image."
	case scanwire.ErrResultTooLarge:
		return "The scan result is larger than can be stored."
	case scanwire.ErrDBMissing, scanwire.ErrDBSchema, CodeStaleDB:
		return "The node does not have a usable vulnerability database yet."
	case scanwire.ErrScannerError:
		return "The scanner failed."
	case CodeAgentGone:
		return "The agent went away during the scan."
	case CodeBadReport:
		return "The agent's report was refused."
	case CodeStoreError:
		return "The result could not be stored."
	case ReasonNoCapableHolder:
		return "No node that holds the image can scan it now."
	case ReasonAgentNeedsUpdate:
		return "The agent is too old to scan. Update it."
	case ReasonDisabledByHost:
		return "Scanning is turned off on the host."
	case ReasonLocalSocketOnly:
		return "The image is only reachable through the local socket, which cannot scan."
	case ReasonRematchUnsupported:
		return "No agent can re-match the stored result."
	case ReasonResolved:
		return "Nothing was left to scan."
	}
	return "The scan did not complete."
}
