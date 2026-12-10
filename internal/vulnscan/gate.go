// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The scan-before-switch gate (phase 35): the vulnscan side of stackops.ScanGate. It says whether an environment is
// gated, finds the content key of each image a deploy is about to switch to on the nodes the deploy put it on, answers
// from a current stored result or waits on a gate-priority scan, judges each key with vulns.Evaluate and reports each
// image and platform as a sub-row of the deploy's scan step. It is advisory (D-26) until the environment turns blocking
// on: then a key with a finding at or above the threshold, or one that could not be checked, is refused, unless a
// permitted person's override names exactly that content (GATE-02 to GATE-04).

// GateBudget is how long one Judge call may take in all, every image's wait and any pull of it included (D-06). It is a
// constant and not a setting: it is longer than the longest scan an agent runs (see TestGateBudgetExceedsAgentBudget).
const GateBudget = 15 * time.Minute

// The phases of a scan sub-row (D-09).
const (
	gatePhaseWaiting  = "waiting"
	gatePhaseQueued   = "queued"
	gatePhasePulling  = "pulling"
	gatePhaseScanning = "scanning"
	gatePhaseDone     = "done"
)

// The result keys of a scan sub-row, which the deploy console reads. The sub-row's ID is "scan:<image>", or
// "scan:<image>|<platform>" when the image has more than one platform, and its parent is the scan step.
const (
	rkPhase        = "phase"
	rkNode         = "node"
	rkStartedAt    = "startedAt"
	rkQueuedBehind = "queuedBehind"
	rkSource       = "source"
	rkScannedAt    = "scannedAt"
	rkOutcome      = "outcome"
	rkBadge        = "badge"
	rkVerdict      = "verdict"
	rkBlockCount   = "blockCount"
	rkThreshold    = "threshold"
	rkFindings     = "findings"
	rkFindingsN    = "findingsTotal"
	rkReasonCode   = "reasonCode"
	rkKey          = "key"
	rkPlatform     = "platform"
	rkImage        = "image"
	rkRepository   = "repository"
	rkDBLevel      = "dbLevel"
	rkDBAgeDays    = "dbAgeDays"
)

// The values of a sub-row's source: the scan was made for this deploy, or a stored result was used.
const (
	gateSourceNew    = "new"
	gateSourceReused = "reused"
)

// The reason codes the gate ends a sub-row with besides the planner's, the wire's and the service's.
const (
	// CodeGateTimeout: the 15-minute budget ran out while the scan was still queued or running. The scan goes on and its
	// result still lands (D-07).
	CodeGateTimeout = "gate_timeout"
	// CodePullFailed: the image could not be pulled to the node to be scanned there.
	CodePullFailed = "pull_failed"
	// codeNoResult: the scan ended but no scanned result could be read for its key.
	codeNoResult = "no_result"
)

// maxGateFindings is how many findings a sub-row lists; findingsTotal says how many there are (D-10).
const maxGateFindings = 5

// verdictReadTimeout bounds the read of a finished scan's verdict, which is not tied to the job's own context: a deploy
// that was cancelled or timed out still reads the scan that finished.
const verdictReadTimeout = readTimeout

// GateNodes is what the gate asks of the environment's nodes; *envs.Aggregator is one.
type GateNodes interface {
	// SwarmNodeTargets maps each reachable swarm node ID to the node ID WriteOnNode takes, with its name.
	SwarmNodeTargets(ctx context.Context, envID string) (map[string]envs.NodeRef, error)
	// NodeNames maps the ID of every node, as WriteOnNode takes it, to its name: a swarm node or a standalone host.
	NodeNames(ctx context.Context, envID string) (map[string]string, error)
	// ManagerNodeID is the node WriteOnManager would use now.
	ManagerNodeID(ctx context.Context, envID string) (string, error)
}

// GateClusters is the cluster reader the swarm placement uses; *envs.Clusters is one.
type GateClusters interface {
	ClusterRead(ctx context.Context, envID string, fn func(*dockerx.Client) error) error
}

var (
	_ GateNodes         = (*envs.Aggregator)(nil)
	_ GateClusters      = (*envs.Clusters)(nil)
	_ stackops.ScanGate = (*Gate)(nil)
	_ GateChecker       = (*rbac.Checker)(nil)
)

// GateChecker is what the gate asks of the permission checker when it judges an override again at the lock;
// *rbac.Checker is one. It is an interface so the wiring can leave it out (nil: no override is honoured).
type GateChecker interface {
	Check(ctx context.Context, p *rbac.Principal, req rbac.Requirement, envID string) rbac.Decision
}

// Gate implements stackops.ScanGate. Every field is declared here so the wiring is done once: Audit and Checker are used
// by the blocking plans, Clusters and the placement half of Nodes by the swarm placement.
type Gate struct {
	Service *Service
	Store   *Store
	// Holders lists the holders of an environment's images.
	Holders HolderLister
	// Policies is the effective policy of each environment. (It is not called Policy: the gate's Policy method answers
	// the stackops.ScanGate question.)
	Policies *PolicyCache
	Viewer   *Viewer
	Nodes    GateNodes
	// Clusters reads the swarm's services and nodes to place an image that is not on any node yet.
	Clusters GateClusters
	// Kind answers the kind of an environment (envs.KindLocal, envs.KindAgent).
	Kind func(ctx context.Context, envID string) (string, error)
	// Audit receives the vuln.block_recorded and vuln.override_used rows. Nil records none.
	Audit AuditSink
	// Checker judges an override's vulns.override again at the lock. Nil honours no override.
	Checker GateChecker
	// Clock is the clock of the budget and of the times a sub-row shows; nil means the wall clock.
	Clock stackops.Clock
	Log   *slog.Logger
}

func (g *Gate) log() *slog.Logger {
	if g.Log != nil {
		return g.Log
	}
	return slog.Default()
}

func (g *Gate) clock() stackops.Clock {
	if g.Clock != nil {
		return g.Clock
	}
	return stackops.RealClock()
}

func (g *Gate) policy(envID string) Policy {
	if g.Policies == nil {
		return Effective(DefaultPolicy(), Overrides{})
	}
	return g.Policies.Effective(envID)
}

// Policy says whether the environment is gated (D-02, D-03). Scanning off is checked first: an environment that has it
// off is not gated whatever it is. A local-socket environment cannot scan without an agent, so it is not gated either.
// Blocking is the effective blocking (scanning on and block_enabled on, D-02) and OverrideAllowed the effective
// override_allowed, both only for a gated environment: the scanning-off and local answers carry neither (D-03).
// BlockMin is the effective threshold as a score.
func (g *Gate) Policy(ctx context.Context, envID string) stackops.GatePolicy {
	pol := g.policy(envID)
	if !pol.Enabled {
		return stackops.GatePolicy{Skip: stackops.SkipScanningOff}
	}
	if g.Kind != nil {
		kind, err := g.Kind(ctx, envID)
		switch {
		case err != nil:
			// The gate cannot say the environment needs an agent, so it goes on: a deploy to an environment it cannot
			// read fails on its own.
			g.log().Warn("the scan gate could not read the kind of an environment", "environment_id", envID, "err", err)
		case kind == envs.KindLocal:
			return stackops.GatePolicy{Skip: stackops.SkipAgentNeeded}
		}
	}
	return stackops.GatePolicy{
		Gated: true, Blocking: pol.Blocking(), OverrideAllowed: pol.OverrideAllowed,
		BlockMin: float64(pol.Thresholds.BlockMin) / 10,
	}
}

// gateRun is one Judge call.
type gateRun struct {
	g   *Gate
	req stackops.GateRequest
	r   *jobs.Reporter
	env string
	now func() time.Time

	// pol is the environment's effective policy, read once when the call starts: its blocking decides how every row ends.
	pol Policy

	share  bool
	rows   []*gateRow
	pulled []stackops.PulledImage
	// progress and outcomes carry what the scan service tells the waiters, from every wait to the one loop that follows
	// them. A progress frame that finds progress full is dropped, as the next one says the same and more; an outcome is
	// never dropped: outcomes has room for one from every wait.
	progress chan gateProgress
	outcomes chan gateOutcome
	// holders are the environment's holders as last read, and parent is the job's context: the gate's own context, which
	// the budget ends, is the one every read and pull of the run is given.
	holders  []Holder
	parent   context.Context
	timedOut atomic.Bool
	// hit is closed when the budget runs out.
	hit chan struct{}
	// nodeNames maps a node ID, as WriteOnNode takes it, to the node's name, swarm node or standalone host alike; read
	// once, nil when it cannot be.
	nodeNames map[string]string
	namesRead bool
	// placedOn counts the platforms this call has already put on each node (by the ID WriteOnNode takes), so two platforms
	// that could go to either of two nodes do not both go to the same one (gate_place.go).
	placedOn map[string]int
}

// gateRow is the sub-row of one image and platform and what it waits for.
type gateRow struct {
	id, image, platform string
	// service is the service the image is for, which a refused deploy names as the one it stopped at.
	service      string
	names        []string
	waits        []*gateWait
	res          map[string]string
	ended, added bool
	// outcome is how the row ended: stackops.GatePassed, GateWarned, or with blocking on rowBlocked, rowUnverified and,
	// once an override is honoured, GateOverridden.
	outcome string
	// held is the result of a row that ended blocked or unverified, which is not finished until the verdict says whether
	// an override covers it.
	held map[string]string
	// keys are the content keys the refusal is about: the blocked ones of a blocked row, every one of an unverified row.
	keys []Key
	// What the audit row says about the row: the findings counted, the highest ones, the threshold as text, the reason
	// code of an unverified row and the build time of the DB the judged result was made against.
	blockCount int
	findingIDs []string
	threshold  string
	code       string
	dbBuilt    time.Time
	hasDBBuilt bool
}

// The outcomes of a sub-row that blocking adds to plan 03's passed and warned.
const (
	rowBlocked    = "blocked"
	rowUnverified = "unverified"
)

// refused says the row ended in a way that refuses the switch unless an override covers it.
func (row *gateRow) refused() bool { return row.outcome == rowBlocked || row.outcome == rowUnverified }

// gateWait is one content of a row: a stored result it reuses, or a queue item it waits for.
type gateWait struct {
	row    *gateRow
	target Target
	// reused is true when a stored result answered without a scan.
	reused bool
	// keys are the keys whose results the row's verdict is read from.
	keys []Key
	// code is why the wait ended without a result, empty when it has one.
	code  string
	ended bool
	// qid and wid name the queue item and this wait's waiter on it, for the cancel. submitted is true once the request
	// is in the queue.
	qid       ItemID
	wid       uint64
	submitted bool
}

type gateProgress struct {
	w *gateWait
	p Progress
}

type gateOutcome struct {
	w *gateWait
	o Outcome
}

// Judge is stackops.ScanGate.Judge: it ends every sub-row it adds and returns the worst outcome across them.
func (g *Gate) Judge(ctx context.Context, req stackops.GateRequest, r *jobs.Reporter) stackops.GateVerdict {
	run := &gateRun{g: g, req: req, r: r, env: req.EnvID, now: g.clock().Now}
	return run.judge(ctx)
}

func (run *gateRun) judge(parent context.Context) stackops.GateVerdict {
	run.parent = parent
	run.pol = run.g.policy(run.env)
	run.share = run.pol.ShareResults

	// One budget for the whole call, on the injected clock, armed before anything is read or pulled (D-06). When it runs
	// out the context every read and pull was given ends, and the rows that are not done end with gate_timeout. The
	// queued scans are not cancelled (D-07): their results still land.
	budget := run.g.clock().After(GateBudget)
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	run.hit = make(chan struct{})
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-budget:
			run.timedOut.Store(true)
			close(run.hit)
			cancel()
		case <-stop:
		case <-parent.Done():
		}
	}()

	// An image the caller has already put on its nodes (an update's own pull, a standalone deploy's pre-pull) may be
	// newer than a cached snapshot, so it is read from the nodes themselves.
	holders, err := run.holdersOf(ctx, slices.ContainsFunc(run.req.Images, func(img stackops.GateImage) bool { return len(img.Nodes) > 0 }))
	if err != nil {
		if parent.Err() == nil && !run.timedOut.Load() {
			run.g.log().Warn("the scan gate could not list the holders of an environment", "environment_id", run.env, "err", err)
		}
		holders = nil
	}
	run.holders = holders
	for i, img := range run.req.Images {
		if parent.Err() != nil {
			return run.cancelled()
		}
		if run.timedOut.Load() {
			for _, rest := range run.req.Images[i:] {
				run.endImage(rest, "", CodeGateTimeout)
			}
			break
		}
		run.image(ctx, img)
	}
	if parent.Err() != nil {
		return run.cancelled()
	}
	if run.timedOut.Load() {
		return run.timeout(ctx)
	}
	pending := run.submit()
	run.addRows(ctx)
	switch run.await(ctx, pending) {
	case awaitCancelled:
		return run.cancelled()
	case awaitTimedOut:
		return run.timeout(ctx)
	}
	return run.verdict()
}

// submit queues a gate-priority full scan for every wait that has no current stored result, and returns how many
// there are. A request for a key that is already queued or running joins that item and raises its priority, so two
// deploys that need the same content share one scan (single-flight).
func (run *gateRun) submit() int {
	pending := 0
	for _, row := range run.rows {
		for _, w := range row.waits {
			if !w.ended {
				pending++
			}
		}
	}
	run.progress = make(chan gateProgress, 256)
	run.outcomes = make(chan gateOutcome, pending+8)
	scope := ScopeShared
	if !run.share {
		scope = Scope(run.env)
	}
	for _, row := range run.rows {
		for _, w := range row.waits {
			if w.ended {
				continue
			}
			req := Request{
				Target: w.target, Scope: scope, EnvID: run.env, Priority: PriorityGate, Mode: ModeScan,
				Waiter: Waiter{EnvID: run.env, Notify: run.notifier(w)},
			}
			w.qid = ItemIDOf(req)
			w.wid = run.g.Service.Submit(req)
			w.submitted = true
		}
	}
	return pending
}

// notifier is the waiter of a wait. It never blocks the scan service.
func (run *gateRun) notifier(w *gateWait) func(Event) {
	return func(e Event) {
		switch e.Kind {
		case EventProgress:
			select {
			case run.progress <- gateProgress{w: w, p: e.Progress}:
			default:
			}
		case EventOutcome:
			select {
			case run.outcomes <- gateOutcome{w: w, o: e.Outcome}:
			default:
			}
		}
	}
}

// addRows adds the sub-rows to the job, after the requests are queued, and ends the ones a stored result answered.
func (run *gateRun) addRows(ctx context.Context) {
	for _, row := range run.rows {
		if row.added {
			continue
		}
		run.addNow(row)
	}
	for _, row := range run.rows {
		if !row.ended && row.settled() {
			run.finishRow(ctx, row)
		}
	}
}

// settled reports whether every wait of the row has an answer.
func (row *gateRow) settled() bool {
	for _, w := range row.waits {
		if !w.ended {
			return false
		}
	}
	return true
}

// How await ended.
const (
	awaitDone = iota
	awaitCancelled
	awaitTimedOut
)

// await follows the queue items until every wait has ended, the job is cancelled or the budget runs out.
func (run *gateRun) await(ctx context.Context, pending int) int {
	for pending > 0 {
		select {
		case gp := <-run.progress:
			run.onProgress(ctx, gp.w, gp.p)
		case oc := <-run.outcomes:
			pending--
			run.onOutcome(ctx, oc.w, oc.o)
		case <-run.parent.Done():
			return awaitCancelled
		case <-run.hit:
			return awaitTimedOut
		}
	}
	return awaitDone
}

// timeout ends every row that has not ended with gate_timeout: the budget ran out while its scan was queued, running or
// not yet asked for. Nothing is taken off the queue (D-07): the scan goes on and its result is stored, and the badges
// show it when it lands. The rows end warned and the deploy goes on while the gate is advisory, and unverified (a refusal)
// under blocking, which leaves the queued scan in place all the same.
func (run *gateRun) timeout(ctx context.Context) stackops.GateVerdict {
	run.addRows(ctx)
	for _, row := range run.rows {
		run.fail(row, CodeGateTimeout)
	}
	return run.verdict()
}

// onProgress shows where a wait's scan is on its row (D-09): queued with what it waits behind, then scanning on a node
// since a time. Only the states the protocol names are shown, and a negative position reads as zero.
func (run *gateRun) onProgress(ctx context.Context, w *gateWait, p Progress) {
	row := w.row
	if row.ended {
		return
	}
	switch p.State {
	case ViewQueued:
		row.res[rkPhase] = gatePhaseQueued
		row.res[rkQueuedBehind] = strconv.Itoa(max(p.QueuePosition, 0))
		delete(row.res, rkNode)
		delete(row.res, rkStartedAt)
	case ProgressAssigned, scanwire.StateExporting, scanwire.StateScanning:
		row.res[rkPhase] = gatePhaseScanning
		delete(row.res, rkQueuedBehind)
		if name := run.nodeName(ctx, p.NodeID); name != "" {
			row.res[rkNode] = name
		}
		if row.res[rkStartedAt] == "" {
			row.res[rkStartedAt] = run.now().UTC().Format(time.RFC3339)
		}
	default:
		return
	}
	res := maps.Clone(row.res)
	running := row.res[rkPhase] == gatePhaseScanning
	run.r.Update(row.id, func(x *jobs.Item) {
		if running {
			x.State = jobs.ItemRunning
		}
		x.Result = res
	})
}

// onOutcome takes the end of a wait's queue item, and ends the row when it was the last one.
func (run *gateRun) onOutcome(ctx context.Context, w *gateWait, o Outcome) {
	if w.ended {
		return
	}
	w.ended = true
	switch o.State {
	case StateScanned:
		keys := o.Keys
		if len(keys) == 0 && o.Key != nil {
			keys = []Key{*o.Key}
		}
		if len(keys) == 0 {
			w.code = codeNoResult
		}
		w.keys = keys
	default:
		// A failed scan, an unscannable image and anything else that is not a result are only unverified: the row says why,
		// and the deploy goes on while the gate is advisory (D-04) and is refused when the environment blocks.
		w.code = o.Code
		if w.code == "" {
			w.code = o.State
		}
	}
	if w.row.settled() && !w.row.ended {
		run.finishRow(ctx, w.row)
	}
}

// cancelled takes this call's own waiters off the queue while their items wait there, ends the rows that did not end,
// and answers cancelled. A scan that already runs finishes and stores its result: the person cancelled the deploy, not
// the scan (D-20).
func (run *gateRun) cancelled() stackops.GateVerdict {
	for _, row := range run.rows {
		for _, w := range row.waits {
			if w.submitted && !w.ended {
				run.g.Service.CancelWaiting(w.qid, w.wid)
			}
		}
		if !row.ended || row.held != nil {
			row.ended, row.held = true, nil
			run.r.Finish(row.id, jobs.ItemCancelled, jobs.CodeCancelled, messageOf(jobs.CodeCancelled), nil)
		}
	}
	v := run.echo(stackops.GateVerdict{Outcome: stackops.GateCancelled, Pulled: run.pulled})
	return v
}

// nodesOf are the nodes the image is on: the ones the deploy put it on.
func (run *gateRun) nodesOf(img stackops.GateImage) []string { return img.Nodes }

// image finds the content of one incoming image on the nodes it is on, adds a sub-row for each platform, and takes the
// verdict of each from a current stored result. An image the deploy has not put on any node yet is placed first
// (gate_place.go).
func (run *gateRun) image(ctx context.Context, img stackops.GateImage) {
	nodes := run.nodesOf(img)
	if len(nodes) == 0 {
		run.placed(ctx, img)
		return
	}
	run.onNodes(ctx, img, nodes, true)
}

// onNodes is image for an image that is on nodes, or is to be: with mayPull the deploy's own pull is asked for when no
// node lists it.
func (run *gateRun) onNodes(ctx context.Context, img stackops.GateImage, nodes []string, mayPull bool) {
	match, err := holderMatcher(ScanScope{Image: img.Ref})
	if err != nil {
		run.endImage(img, "", CodeInvalidRequest)
		return
	}
	groups := run.group(ctx, match, nodes)
	if len(groups) == 0 && mayPull && run.req.Pull != nil && len(nodes) > 0 {
		// The nodes do not list the image, as when a snapshot is older than the deploy's pull: ask for it with the
		// deploy's own credential, which does nothing where it is, and read again.
		if !run.pullOn(ctx, img, nodes) {
			return
		}
		groups = run.group(ctx, match, nodes)
	}
	if len(groups) == 0 {
		run.endImage(img, "", ReasonNoCapableHolder)
		return
	}

	// One row for each platform; the platform is in the ID only when the image has more than one.
	var platforms []string
	byPlatform := map[string][]*group{}
	for _, gr := range groups {
		if _, ok := byPlatform[gr.platform]; !ok {
			platforms = append(platforms, gr.platform)
		}
		byPlatform[gr.platform] = append(byPlatform[gr.platform], gr)
	}
	slices.Sort(platforms)
	for _, platform := range platforms {
		row := run.newRow(img, platform, len(platforms) > 1)
		run.rows = append(run.rows, row)
		run.fillRow(ctx, row, byPlatform[platform], img.Ref)
	}
}

// fillRow gives a row the waits of its groups and takes the ones a current stored result answers.
func (run *gateRun) fillRow(ctx context.Context, row *gateRow, groups []*group, ref string) {
	for _, gr := range groups {
		row.names = append(row.names, namesOfHolders(gr.holders)...)
		row.waits = append(row.waits, &gateWait{row: row, target: gr.target})
	}
	row.names = append(row.names, ref)
	for _, w := range row.waits {
		run.reuse(ctx, w)
	}
}

// group is the content of the holders on nodes that pass match, by content.
func (run *gateRun) group(ctx context.Context, match func(Holder) bool, nodes []string) []*group {
	groups, err := groupHolders(ctx, run.g.Service, run.env, run.holders, func(h Holder) bool {
		return match(h) && slices.Contains(nodes, h.NodeID)
	})
	if err != nil {
		if ctx.Err() == nil {
			run.g.log().Warn("the scan gate could not resolve the holders of an image", "environment_id", run.env, "err", err)
		}
		return nil
	}
	return groups
}

// pullOn pulls the image on each node, records what it pulled for the deploy's cleanup, and reads the holders again. It
// ends the image's row and returns false when a pull fails or the budget ran out; a cancelled job ends nothing here.
func (run *gateRun) pullOn(ctx context.Context, img stackops.GateImage, nodes []string) bool {
	for _, node := range nodes {
		pulled, err := run.req.Pull(ctx, node, img.Ref)
		if pulled {
			run.pulled = append(run.pulled, stackops.PulledImage{NodeID: node, Ref: img.Ref})
		}
		switch {
		case err == nil:
		case run.parent.Err() != nil:
			return false
		case run.timedOut.Load():
			run.endImage(img, "", CodeGateTimeout)
			return false
		default:
			run.g.log().Warn("the scan gate could not pull an image to scan it", "environment_id", run.env, "node", node, "image", img.Ref, "err", err)
			run.endImage(img, "", CodePullFailed)
			return false
		}
	}
	// A pull just put the image on the nodes, so the nodes are asked again and a cached snapshot is not reused.
	if fresh, err := run.holdersOf(ctx, true); err == nil {
		run.holders = fresh
	}
	return true
}

// holdersOf lists the holders of the environment: from the nodes themselves when fresh and the source can, else as the
// source answers.
func (run *gateRun) holdersOf(ctx context.Context, fresh bool) ([]Holder, error) {
	if f, ok := run.g.Holders.(FreshHolderLister); ok && fresh {
		return f.HoldersFresh(ctx, run.env)
	}
	return run.g.Holders.Holders(ctx, run.env)
}

// namesOfHolders are the names of the holders, for the repositories an ignore of a repository is matched against.
func namesOfHolders(hs []Holder) []string {
	var out []string
	for _, h := range hs {
		out = append(out, h.Names...)
	}
	return out
}

func (run *gateRun) newRow(img stackops.GateImage, platform string, multi bool) *gateRow {
	id := stackops.ItemScan + ":" + img.Ref
	if multi {
		id += "|" + platform
	}
	repository := ""
	if repos := repositoriesOf([]string{img.Ref}); len(repos) > 0 {
		repository = repos[0]
	}
	return &gateRow{id: id, image: img.Ref, service: img.Service, platform: platform, res: map[string]string{
		rkPhase: gatePhaseWaiting, rkImage: img.Ref, rkPlatform: platform, rkRepository: repository,
	}}
}

// endImage adds a sub-row for an image the gate could not place and ends it warned with the reason.
func (run *gateRun) endImage(img stackops.GateImage, platform, code string) {
	run.endRow(img, platform, false, code)
}

// endRow adds the sub-row of one platform of an image and ends it warned with the reason.
func (run *gateRun) endRow(img stackops.GateImage, platform string, multi bool, code string) {
	row := run.newRow(img, platform, multi)
	run.rows = append(run.rows, row)
	run.fail(row, code)
}

// addNow adds a row to the job before the requests are queued, as a row that shows a pull or ends at once must be.
func (run *gateRun) addNow(row *gateRow) {
	if row.added {
		return
	}
	row.added = true
	run.r.Add(jobs.ItemSpec{ID: row.id, Label: row.image, Parent: stackops.ItemScan, Kind: stackops.KindStep})
	run.push(row)
}

// reuse answers a wait from a stored result when one is current (D-08): scanned, its source not revoked, and made or
// re-matched against a DB not older than the promoted one. The environment reads it as itself, so share_results holds.
// A wait that is not answered is left for the scan.
func (run *gateRun) reuse(ctx context.Context, w *gateWait) {
	if w.target.Key == nil {
		return
	}
	res, found, err := run.g.Store.ReadResult(ctx, *w.target.Key, run.env)
	if err != nil {
		run.g.log().Warn("the scan gate could not read a stored result", "environment_id", run.env, "err", err)
		return
	}
	if !found {
		return
	}
	if usable, dbCurrent := run.g.Service.currentResult(res); usable && dbCurrent {
		w.reused, w.keys, w.ended = true, []Key{*w.target.Key}, true
	}
}

// echo sets what a verdict carries for the console whatever it says: the effective blocking, whether an override is
// allowed and whether the request was automatic.
func (run *gateRun) echo(v stackops.GateVerdict) stackops.GateVerdict {
	v.Blocking = run.pol.Blocking()
	v.OverrideAllowed = run.g.policy(run.env).OverrideAllowed
	v.Automatic = run.req.Automatic
	return v
}

// verdict is the worst outcome across the rows, and what the gate pulled for the deploy's cleanup. A row that ended
// blocked or unverified makes it a refusal, which an honoured override turns into an overridden verdict (D-14, D-15,
// D-19); the audit rows are written before it returns (GATE-04).
func (run *gateRun) verdict() stackops.GateVerdict {
	out := stackops.GatePassed
	var refused []*gateRow
	for _, row := range run.rows {
		switch {
		case row.refused():
			refused = append(refused, row)
		case row.outcome == stackops.GateWarned:
			out = stackops.GateWarned
		}
	}
	if len(refused) == 0 {
		return run.echo(stackops.GateVerdict{Outcome: out, Pulled: run.pulled})
	}

	v := stackops.GateVerdict{Outcome: stackops.GateRefused, Code: stackops.CodeVulnUnverified, Pulled: run.pulled}
	first := refused[0]
	for _, row := range refused {
		if row.outcome == rowBlocked {
			v.Code, first = stackops.CodeVulnBlocked, row
			break
		}
	}
	v.Image, v.Service = first.image, first.service
	v.Message = refusalMessage(first, refused)
	seen := map[string]bool{}
	for _, row := range refused {
		for _, k := range row.keys {
			if !seen[k.String()] {
				seen[k.String()] = true
				v.Keys = append(v.Keys, k.String())
			}
		}
	}

	honoured, why := run.override(refused)
	if honoured {
		// An override that cannot be recorded is not honoured: the switch does not go past a block unrecorded.
		if err := run.record(refused, audit.ActionVulnOverrideUsed); err != nil {
			run.g.log().Warn("the scan gate could not record an override", "environment_id", run.env, "err", err)
			honoured, why = false, "The override could not be recorded, so it was not used."
		}
	}
	if honoured {
		run.settle(refused, true)
		v.Outcome = stackops.GateOverridden
		return run.echo(v)
	}
	if why != "" {
		v.Message += " " + why
	}
	run.settle(refused, false)
	if err := run.record(refused, audit.ActionVulnBlockRecorded); err != nil {
		run.g.log().Warn("the scan gate could not record a refusal", "environment_id", run.env, "err", err)
	}
	return run.echo(v)
}

// refusalMessage says which image is refused and why: the first one named, and how many more there are.
func refusalMessage(first *gateRow, refused []*gateRow) string {
	var msg string
	if first.outcome == rowBlocked {
		noun := "findings"
		if first.blockCount == 1 {
			noun = "finding"
		}
		msg = first.image + " has " + strconv.Itoa(first.blockCount) + " " + noun + " at or above " + first.threshold + "."
	} else {
		msg = first.image + " could not be checked (" + first.code + ")."
	}
	images := map[string]bool{}
	for _, row := range refused {
		images[row.image] = true
	}
	if n := len(images) - 1; n > 0 {
		msg += " " + strconv.Itoa(n) + " more image"
		if n > 1 {
			msg += "s are"
		} else {
			msg += " is"
		}
		msg += " refused too."
	}
	return msg
}

// override says whether the request's override covers the refusal, and when it carries one that is not honoured, why.
// It is judged here, for the caller, at the lock: the permission and the environment's override_allowed are read now
// and not taken from the request (D-15); an automatic request is never overridden (D-19); and every refused key must be
// one the override names, compared as a parsed Key and never by tag (D-14). An override must name at least one key
// that parses: one that names none is never honoured. A refused row that has no key at all (an image no node could be
// found for) has none to name, so it is covered by an override that is otherwise honoured and names a key.
func (run *gateRun) override(refused []*gateRow) (honoured bool, why string) {
	o := run.req.Override
	if o == nil {
		return false, ""
	}
	switch {
	case run.req.Automatic:
		return false, "Automatic deploys and updates are never overridden."
	case !run.g.policy(run.env).OverrideAllowed:
		return false, "Overrides are turned off in this environment."
	case !run.mayOverride():
		return false, "You no longer have permission to override vulnerability blocks in this environment."
	}
	named := map[Key]bool{}
	for _, text := range o.Keys {
		if k, err := parseOverrideKey(text); err == nil {
			named[k] = true
		}
	}
	if len(named) == 0 {
		return false, "The override names no image. Name each blocked or unverified image to override it."
	}
	for _, row := range refused {
		for _, k := range row.keys {
			if !named[k] {
				return false, "The override does not name every blocked or unverified image."
			}
		}
	}
	return true, ""
}

// mayOverride asks the checker whether the caller holds vulns.override on the environment now.
func (run *gateRun) mayOverride() bool {
	if run.g.Checker == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(run.parent), verdictReadTimeout)
	defer cancel()
	return run.g.Checker.Check(ctx, run.req.Caller.Principal, rbac.Require(rbac.PermVulnsOverride), run.env).Allowed
}

// parseOverrideKey reads a key as the refusal gave it ("digest platform", Key.String) or as its token.
func parseOverrideKey(text string) (Key, error) {
	if digest, platform, ok := strings.Cut(text, " "); ok {
		return ParseKey(digest, platform)
	}
	return ParseToken(text)
}

// settle finishes the rows that were held for the verdict: overridden when an override covers them, as they ended
// (blocked or unverified) when it does not.
func (run *gateRun) settle(rows []*gateRow, overridden bool) {
	for _, row := range rows {
		res := row.held
		row.held = nil
		if res == nil {
			continue
		}
		if overridden {
			row.outcome = stackops.GateOverridden
			res[rkOutcome] = stackops.GateOverridden
		}
		run.r.Finish(row.id, jobs.ItemDone, "", "", res)
	}
}

// auditBound bounds the write of the audit rows, which is not tied to the job's own context so that a cancelled job
// still records what it refused.
const auditBound = 10 * time.Second

// errNoAuditSink is why an override cannot be recorded when the gate has no audit writer.
var errNoAuditSink = errors.New("the scan gate has no audit writer")

// maxAuditFindings is how many finding IDs an audit row lists, the highest scores first.
const maxAuditFindings = 10

// record writes one audit row of the action for each refused image (GATE-04, D-16): vuln.block_recorded for a refusal
// that stands, vuln.override_used for one an override covered. It returns the first error and stops there.
func (run *gateRun) record(refused []*gateRow, action string) error {
	if run.g.Audit == nil {
		if action == audit.ActionVulnOverrideUsed {
			// An override is never honoured without its row, so a gate that has nowhere to write one refuses it.
			return errNoAuditSink
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(run.parent), auditBound)
	defer cancel()
	result := audit.ResultDenied
	if action == audit.ActionVulnOverrideUsed {
		result = audit.ResultSuccess
	}
	var order []string
	byImage := map[string][]*gateRow{}
	for _, row := range refused {
		if _, ok := byImage[row.image]; !ok {
			order = append(order, row.image)
		}
		byImage[row.image] = append(byImage[row.image], row)
	}
	for _, image := range order {
		details := run.auditDetails(image, byImage[image])
		if action == audit.ActionVulnOverrideUsed && run.req.Override != nil {
			// The typed reason goes in the audit row's reason detail and nowhere else (D-16).
			details["reason"] = run.req.Override.Reason
		}
		err := run.g.Audit.Record(ctx, audit.Entry{
			Actor: run.auditActor(), Action: action, TargetType: "environment", TargetID: run.env, EnvID: run.env,
			Result: result, Details: details,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// auditDetails are the details of the audit row of one refused image: what was deployed, which content, which findings
// against which DB build, or why it could not be checked. Every key stays clear of the writer's secret words, so the
// content keys are written as "digests".
func (run *gateRun) auditDetails(image string, rows []*gateRow) map[string]string {
	var (
		digests   []string
		ids       []string
		blocked   int
		isBlocked bool
		code      string
		threshold string
		dbBuilt   time.Time
		hasDB     bool
	)
	for _, row := range rows {
		for _, k := range row.keys {
			if !slices.Contains(digests, k.String()) {
				digests = append(digests, k.String())
			}
		}
		if row.blockCount > 0 {
			isBlocked = true
		}
		blocked += row.blockCount
		for _, id := range row.findingIDs {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if row.code != "" && code == "" {
			code = row.code
		}
		if threshold == "" {
			threshold = row.threshold
		}
		if row.hasDBBuilt && (!hasDB || row.dbBuilt.Before(dbBuilt)) {
			dbBuilt, hasDB = row.dbBuilt, true
		}
	}
	d := map[string]string{
		"subject_kind": run.req.SubjectKind, "subject": run.req.Subject, "image": image,
		"digests": strings.Join(digests, ","), "threshold": threshold,
	}
	if isBlocked {
		d["outcome"] = rowBlocked
		d["block_count"] = strconv.Itoa(blocked)
		if len(ids) > 0 {
			d["finding_ids"] = strings.Join(ids[:min(len(ids), maxAuditFindings)], ",")
		}
	} else {
		d["outcome"] = rowUnverified
	}
	if code != "" {
		d["reason_code"] = code
	}
	if hasDB {
		d["db_built"] = dbBuilt.UTC().Format(time.RFC3339)
	}
	return d
}

// auditActor is the caller, or the system actor for a request that no person started.
func (run *gateRun) auditActor() audit.Actor {
	if run.req.Automatic {
		return audit.SystemVulnScan
	}
	if p := run.req.Caller.Principal; p != nil {
		typ := audit.ActorUser
		if p.Type == rbac.PrincipalSystem {
			typ = audit.ActorSystem
		}
		return audit.Actor{Type: typ, ID: p.ID, Name: p.Name}
	}
	if a := run.req.Caller.AuditActor; a.ID != "" {
		return a
	}
	if run.req.Caller.Actor != "" {
		return audit.Actor{Type: audit.ActorUser, ID: run.req.Caller.Actor, Name: run.req.Caller.Actor}
	}
	return audit.SystemVulnScan
}

// push publishes the row's result as it is.
func (run *gateRun) push(row *gateRow) {
	res := maps.Clone(row.res)
	run.r.Update(row.id, func(x *jobs.Item) { x.Result = res })
}

// fail ends a row that could not be checked: warned, with the reason, while the gate is advisory, and unverified, which
// refuses the switch, when the environment blocks (D-04).
func (run *gateRun) fail(row *gateRow, code string) {
	if row.ended {
		return
	}
	run.addNow(row)
	outcome := stackops.GateWarned
	if run.pol.Blocking() {
		outcome = rowUnverified
		row.keys, row.code, row.threshold = row.waitKeys(), code, thresholdText(run.pol.Thresholds)
	}
	row.ended, row.outcome = true, outcome
	res := maps.Clone(row.res)
	res[rkPhase], res[rkOutcome], res[rkReasonCode] = gatePhaseDone, outcome, code
	delete(res, rkQueuedBehind)
	if badge := failBadge(code); badge != "" {
		res[rkBadge] = badge
	}
	run.end(row, res)
}

// end finishes a row with its result. A row that ended blocked or unverified is only shown, as ended, and finished when
// the verdict knows whether an override covers it.
func (run *gateRun) end(row *gateRow, res map[string]string) {
	if !row.refused() {
		run.r.Finish(row.id, jobs.ItemDone, "", "", res)
		return
	}
	row.held = res
	shown := maps.Clone(res)
	run.r.Update(row.id, func(x *jobs.Item) { x.Result = shown })
}

// waitKeys are the keys of the row's waits: the ones a result was read for, or the target's when none was.
func (row *gateRow) waitKeys() []Key {
	var out []Key
	for _, w := range row.waits {
		ks := w.keys
		if len(ks) == 0 && w.target.Key != nil {
			ks = []Key{*w.target.Key}
		}
		for _, k := range ks {
			if !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	return out
}

// thresholdText is the blocking threshold as a one-decimal score.
func thresholdText(t vulns.Thresholds) string {
	return strconv.FormatFloat(float64(t.BlockMin)/10, 'f', 1, 64)
}

// failBadge is the badge a sub-row that could not be checked draws.
func failBadge(code string) string {
	switch code {
	case ReasonNoCapableHolder, ReasonAgentNeedsUpdate, ReasonDisabledByHost, ReasonLocalSocketOnly:
		return BadgeUnscannable
	case CodeGateTimeout:
		return BadgeScanning
	case CodeInvalidRequest, CodePullFailed:
		return ""
	}
	return BadgeFailed
}

// gateFinding is one finding line of a sub-row.
type gateFinding struct {
	ID        string  `json:"id"`
	Package   string  `json:"package"`
	Installed string  `json:"installed"`
	Score     float64 `json:"score"`
}

// gateVerdictJSON is the verdict a sub-row carries, in the shape of the API's VulnVerdictBody so the badge draws it as
// it draws an image's.
type gateVerdictJSON struct {
	NotifyMin      float64 `json:"notifyMin"`
	BlockMin       float64 `json:"blockMin"`
	Critical       int     `json:"critical"`
	High           int     `json:"high"`
	Medium         int     `json:"medium"`
	Low            int     `json:"low"`
	Unscored       int     `json:"unscored"`
	Estimated      int     `json:"estimated"`
	Ignored        int     `json:"ignored"`
	Fixable        int     `json:"fixable"`
	NoFix          int     `json:"noFix"`
	Notify         int     `json:"notify"`
	NotifyCritical int     `json:"notifyCritical"`
	NotifyHigh     int     `json:"notifyHigh"`
	NotifyMedium   int     `json:"notifyMedium"`
	NotifyLow      int     `json:"notifyLow"`
	Block          int     `json:"block"`
	WorstScore     float64 `json:"worstScore"`
}

func verdictJSONOf(t vulns.Thresholds, s vulns.Summary) gateVerdictJSON {
	return gateVerdictJSON{
		NotifyMin: float64(t.NotifyMin) / 10, BlockMin: float64(t.BlockMin) / 10,
		Critical: s.Critical, High: s.High, Medium: s.Medium, Low: s.Low, Unscored: s.Unscored, Estimated: s.Estimated,
		Ignored: s.Ignored, Fixable: s.Fixable, NoFix: s.NoFix, Notify: s.Notify, Block: s.Block,
		NotifyCritical: s.NotifyCritical, NotifyHigh: s.NotifyHigh, NotifyMedium: s.NotifyMedium, NotifyLow: s.NotifyLow,
		WorstScore: float64(s.WorstTenths) / 10,
	}
}

// finishRow ends a row whose waits all have a result: it judges each key with the viewer, so the verdict is the one the
// Vulnerabilities page gives, and sums them. The row is passed with no blocking finding; with one it is warned while the
// gate is advisory (D-26) and blocked when the environment blocks (GATE-02).
func (run *gateRun) finishRow(ctx context.Context, row *gateRow) {
	for _, w := range row.waits {
		if w.code != "" {
			run.fail(row, w.code)
			return
		}
	}
	vctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), verdictReadTimeout)
	defer cancel()

	var (
		sum        vulns.Summary
		thresholds vulns.Thresholds
		blocking   []blockingFinding
		tokens     []string
		scannedAt  time.Time
		dbBuilt    time.Time
		node       string
		reusedAll  = true
		blockedKey []Key
	)
	for _, w := range row.waits {
		reusedAll = reusedAll && w.reused
		for _, k := range w.keys {
			kv, err := run.g.Viewer.VerdictFor(vctx, run.env, k, row.names)
			switch {
			case err != nil:
				run.g.log().Warn("the scan gate could not judge a stored result", "environment_id", run.env, "err", err)
				run.fail(row, CodeStoreError)
				return
			case !kv.Found:
				run.fail(row, codeNoResult)
				return
			}
			sum.Add(kv.Evaluation.Summary)
			if kv.Evaluation.Summary.Block > 0 {
				blockedKey = append(blockedKey, k)
			}
			thresholds = kv.Rules.Thresholds
			tokens = append(tokens, k.Token())
			if scannedAt.IsZero() || kv.Result.ScannedAt.Before(scannedAt) {
				scannedAt = kv.Result.ScannedAt
			}
			if dbBuilt.IsZero() || kv.Result.DBBuiltAt.Before(dbBuilt) {
				dbBuilt = kv.Result.DBBuiltAt
			}
			if node == "" {
				node = kv.Result.Source.NodeID
			}
			for i, v := range kv.Evaluation.Verdicts {
				if v.Block {
					f := kv.Findings[i]
					blocking = append(blocking, blockingFinding{tenths: v.Score.Tenths, gateFinding: gateFinding{
						ID: f.ID, Package: f.Pkg, Installed: f.Installed, Score: v.Score.Value(),
					}})
				}
			}
		}
	}
	now := run.now()
	img := ImageState{
		State: ImageScanned, Names: row.names, Verdict: &ImageVerdict{Thresholds: thresholds, Summary: sum},
		HasResult: true, DBBuiltAt: dbBuilt, ScannedAt: scannedAt,
	}
	badge := ImageBadge(img, false, now)

	slices.SortFunc(blocking, func(a, b blockingFinding) int {
		return cmp.Or(cmp.Compare(b.tenths, a.tenths), strings.Compare(a.ID, b.ID), strings.Compare(a.Package, b.Package))
	})
	lines := make([]gateFinding, 0, maxGateFindings)
	for _, b := range blocking[:min(len(blocking), maxGateFindings)] {
		lines = append(lines, b.gateFinding)
	}

	res := maps.Clone(row.res)
	res[rkPhase] = gatePhaseDone
	delete(res, rkQueuedBehind)
	if reusedAll {
		res[rkSource] = gateSourceReused
		if name := run.nodeName(ctx, node); name != "" {
			res[rkNode] = name
		}
	} else {
		res[rkSource] = gateSourceNew
	}
	res[rkScannedAt] = scannedAt.UTC().Format(time.RFC3339)
	res[rkKey] = strings.Join(tokens, ",")
	res[rkBadge] = badge.State
	res[rkBlockCount] = strconv.Itoa(sum.Block)
	res[rkThreshold] = strconv.FormatFloat(float64(thresholds.BlockMin)/10, 'f', 1, 64)
	res[rkDBLevel], res[rkDBAgeDays] = badge.DBLevel, strconv.Itoa(badge.DBAgeDays)
	if raw, err := json.Marshal(verdictJSONOf(thresholds, sum)); err == nil {
		res[rkVerdict] = string(raw)
	}
	if raw, err := json.Marshal(lines); err == nil {
		res[rkFindings] = string(raw)
	}
	res[rkFindingsN] = strconv.Itoa(len(blocking))
	row.ended, row.outcome = true, stackops.GatePassed
	if sum.Block > 0 {
		row.outcome = stackops.GateWarned
		if run.pol.Blocking() {
			row.outcome = rowBlocked
			row.keys, row.blockCount, row.threshold = blockedKey, sum.Block, res[rkThreshold]
			row.findingIDs = findingIDsOf(blocking, maxAuditFindings)
		}
	}
	row.dbBuilt, row.hasDBBuilt = dbBuilt, !dbBuilt.IsZero()
	res[rkOutcome] = row.outcome
	run.end(row, res)
}

// findingIDsOf are the IDs of the highest-scoring findings, each once, at most n; blocking is already ordered by score.
func findingIDsOf(blocking []blockingFinding, n int) []string {
	var ids []string
	for _, b := range blocking {
		if len(ids) == n {
			break
		}
		if !slices.Contains(ids, b.ID) {
			ids = append(ids, b.ID)
		}
	}
	return ids
}

// blockingFinding is a finding that counts for the gate, with the score the lines are ordered by.
type blockingFinding struct {
	tenths int
	gateFinding
}

// nodeName is the name of a node by the ID of its agent, or "" when the environment's nodes do not name it.
func (run *gateRun) nodeName(ctx context.Context, nodeID string) string {
	if nodeID == "" {
		return ""
	}
	if !run.namesRead {
		run.namesRead = true
		if run.g.Nodes != nil {
			if names, err := run.g.Nodes.NodeNames(context.WithoutCancel(ctx), run.env); err == nil {
				run.nodeNames = names
			}
		}
	}
	return run.nodeNames[nodeID]
}
