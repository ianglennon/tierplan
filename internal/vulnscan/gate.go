// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"encoding/json"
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
// image and platform as a sub-row of the deploy's scan step. It is advisory: it never refuses (D-26).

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
)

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
	Kind    func(ctx context.Context, envID string) (string, error)
	Audit   *audit.Writer
	Checker *rbac.Checker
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
	// nodeNames maps a node ID, as WriteOnNode takes it, to the node's name; read once, nil when it cannot be.
	nodeNames map[string]string
	namesRead bool
	// placedOn counts the platforms this call has already put on each node (by the ID WriteOnNode takes), so two platforms
	// that could go to either of two nodes do not both go to the same one (gate_place.go).
	placedOn map[string]int
}

// gateRow is the sub-row of one image and platform and what it waits for.
type gateRow struct {
	id, image, platform string
	names               []string
	waits               []*gateWait
	res                 map[string]string
	ended, added        bool
	// outcome is how the row ended: stackops.GatePassed or GateWarned.
	outcome string
}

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
	run.share = run.g.policy(run.env).ShareResults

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

	holders, err := run.g.Holders.Holders(ctx, run.env)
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
// show it when it lands. The deploy goes on, the gate being advisory.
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
		// A failed scan, an unscannable image and anything else that is not a result are only unverified: the gate is
		// advisory, so the row says why and the deploy goes on (D-04).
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
		if !row.ended {
			row.ended = true
			run.r.Finish(row.id, jobs.ItemCancelled, jobs.CodeCancelled, messageOf(jobs.CodeCancelled), nil)
		}
	}
	return stackops.GateVerdict{Outcome: stackops.GateCancelled, Automatic: run.req.Automatic, Pulled: run.pulled}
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
	if fresh, err := run.g.Holders.Holders(ctx, run.env); err == nil {
		run.holders = fresh
	}
	return true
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
	return &gateRow{id: id, image: img.Ref, platform: platform, res: map[string]string{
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

// verdict is the worst outcome across the rows, and what the gate pulled for the deploy's cleanup.
func (run *gateRun) verdict() stackops.GateVerdict {
	out := stackops.GatePassed
	for _, row := range run.rows {
		if row.outcome == stackops.GateWarned {
			out = stackops.GateWarned
		}
	}
	return stackops.GateVerdict{Outcome: out, Automatic: run.req.Automatic, Pulled: run.pulled}
}

// push publishes the row's result as it is.
func (run *gateRun) push(row *gateRow) {
	res := maps.Clone(row.res)
	run.r.Update(row.id, func(x *jobs.Item) { x.Result = res })
}

// fail ends a row that could not be checked: warned, with the reason (D-04, advisory).
func (run *gateRun) fail(row *gateRow, code string) {
	if row.ended {
		return
	}
	run.addNow(row)
	row.ended, row.outcome = true, stackops.GateWarned
	res := maps.Clone(row.res)
	res[rkPhase], res[rkOutcome], res[rkReasonCode] = gatePhaseDone, stackops.GateWarned, code
	delete(res, rkQueuedBehind)
	if badge := failBadge(code); badge != "" {
		res[rkBadge] = badge
	}
	run.r.Finish(row.id, jobs.ItemDone, "", "", res)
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
// Vulnerabilities page gives, and sums them. The row is passed with no blocking finding, and warned with one, because
// the gate is advisory (D-26).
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
	}
	res[rkOutcome] = row.outcome
	run.r.Finish(row.id, jobs.ItemDone, "", "", res)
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
			targets, err := run.g.Nodes.SwarmNodeTargets(context.WithoutCancel(ctx), run.env)
			if err == nil {
				run.nodeNames = map[string]string{}
				for _, ref := range targets {
					run.nodeNames[ref.ID] = ref.Name
				}
			}
		}
	}
	return run.nodeNames[nodeID]
}
