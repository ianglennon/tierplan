// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// The machine decides one pass of a rollout: what is opened, what becomes of what is under way, and where the run goes
// (FLEET-01, FLEET-03). It is a plain function of its arguments, so that it says the same after every restart, and it
// writes and asks nothing.

// agentEnvironmentsAtOnce is how many environments have their agents updated at once (D-12). Proxies and keepalived go one
// environment at a time (D-11).
const agentEnvironmentsAtOnce = 2

// Limits are how long the machine waits for what can pass by itself; a zero field takes the default. There is no setting
// that goes on past a failed part (D-14).
type Limits struct {
	Busy, PutBackRetry time.Duration
	// ProxyStandalone is the limit of a standalone host's proxy, which the server takes back itself.
	ProxyStandalone time.Duration
}

func (l Limits) orDefaults() Limits {
	return Limits{
		Busy: cmp.Or(l.Busy, BusyFor), PutBackRetry: cmp.Or(l.PutBackRetry, PutBackRetryFor),
		ProxyStandalone: cmp.Or(l.ProxyStandalone, ProxyStandalone),
	}
}

// observations is what one pass read beside the rows.
type observations struct {
	// perHost are the environments whose agents are a part each.
	perHost map[string]bool
	// ready are the answers of Before, for the parts that may be opened.
	ready map[PartKey]readiness
	// looks are what Look saw of the parts under way.
	looks map[PartKey][]observation
	// waiting is since when a part has been told to wait.
	waiting map[PartKey]time.Time
	// more says that a stage is still to be opened, whose list may hold what is not in the rows yet.
	more bool
}

// rowChange is one row as a pass leaves it.
type rowChange struct {
	from RowState
	row  Row
	// moved says that the state, the reason, the note or the way back changed, and recorded that something of the host did.
	moved, recorded bool
}

// decision is what one pass changes, and whom it asks once that is written.
type decision struct {
	rows []rowChange
	// run is the state the run goes to, empty when it stays.
	run RunState
	// opened are the parts that were recorded as updating, and failed the parts that failed in this pass.
	opened, failed []part
	// back are the parts with a failed row whose way back has no answer yet.
	back []part
}

// writes says that the pass has something to record.
func (d decision) writes() bool { return len(d.rows) > 0 || d.run != "" }

// stageOf is 2 for the proxies and keepalived, 3 for the agents, and 0 for a kind that this version does not know.
func stageOf(k Kind) int {
	switch k {
	case KindProxy, KindKeepalived:
		return 2
	case KindAgent:
		return 3
	}
	return 0
}

// partsOf sorts the rows into their parts, in the order of work: stage 2 by environment, the proxies before keepalived,
// and stage 3 by environment and host. Environments go by name without regard to case, equal names by ID, and in stage 2
// the one that carries TierPlan's own route goes last, so that the page stays reachable as long as it can (D-11). rows are
// in the order of their ordinals.
func partsOf(run Run, rows []Row, perHost map[string]bool) []part {
	names, own := map[string]string{}, map[string]bool{}
	index := map[PartKey]int{}
	var parts []part
	for _, r := range rows {
		if _, ok := names[r.EnvID]; !ok {
			names[r.EnvID] = strings.ToLower(r.EnvName)
		}
		own[r.EnvID] = own[r.EnvID] || r.ServesTierPlan
		key := PartKey{RunID: run.ID, EnvID: r.EnvID, Kind: r.Kind}
		if r.Kind == KindAgent && perHost[r.EnvID] {
			key.NodeID = r.NodeID
		}
		i, ok := index[key]
		if !ok {
			i = len(parts)
			index[key] = i
			parts = append(parts, part{Key: key, Run: run})
		}
		parts[i].Rows = append(parts[i].Rows, r)
	}
	// last puts the environment of TierPlan's own route behind the others of stage 2.
	last := func(p part) int {
		if stageOf(p.Key.Kind) == 2 && own[p.Key.EnvID] {
			return 1
		}
		return 0
	}
	kinds := []Kind{KindProxy, KindKeepalived, KindAgent}
	slices.SortStableFunc(parts, func(a, b part) int {
		return cmp.Or(
			cmp.Compare(stageOf(a.Key.Kind), stageOf(b.Key.Kind)),
			cmp.Compare(last(a), last(b)),
			cmp.Compare(names[a.Key.EnvID], names[b.Key.EnvID]),
			cmp.Compare(a.Key.EnvID, b.Key.EnvID),
			cmp.Compare(slices.Index(kinds, a.Key.Kind), slices.Index(kinds, b.Key.Kind)),
		)
	})
	return parts
}

func (p part) has(state RowState) bool {
	return slices.ContainsFunc(p.Rows, func(r Row) bool { return r.State == state })
}

func (p part) underWay() bool { return p.has(StateUpdating) || p.has(StateVerifying) }

func (p part) failed() bool { return p.has(StateFailed) }

// awaitsPutBack says that the part failed and what came of its way back is not on record.
func (p part) awaitsPutBack() bool {
	return slices.ContainsFunc(p.Rows, func(r Row) bool { return r.State == StateFailed && r.Rollback == "" })
}

// claimed says that the way back of the part's failure is claimed.
func (p part) claimed() bool {
	return slices.ContainsFunc(p.Rows, func(r Row) bool { return r.State == StateFailed && !r.RollbackSentAt.IsZero() })
}

// failedAt is when the part failed.
func (p part) failedAt() time.Time {
	var at time.Time
	for _, r := range p.Rows {
		if r.State == StateFailed && (at.IsZero() || r.EndedAt.Before(at)) {
			at = r.EndedAt
		}
	}
	return at
}

// failure is the reason of the first failed row, which stands for the part.
func (p part) failure() Reason {
	for _, r := range p.Rows {
		if r.State == StateFailed {
			return r.Reason
		}
	}
	return ""
}

// queued says that the part waits to be opened.
func (p part) queued() bool { return p.has(StateQueued) && !p.underWay() && !p.failed() }

func anyFailed(parts []part) bool { return slices.ContainsFunc(parts, part.failed) }

// openable are the parts that may be opened now, in their order: only of a running run in which nothing has failed (D-13),
// only of the first stage that has something left (D-11), one part of an environment at a time, and no more environments
// than the stage takes at once.
func openable(run Run, parts []part) []part {
	if run.State != RunRunning || anyFailed(parts) {
		return nil
	}
	stage := 0
	for _, p := range parts {
		if s := stageOf(p.Key.Kind); s != 0 && (stage == 0 || s < stage) && (p.queued() || p.underWay()) {
			stage = s
		}
	}
	atOnce := 1
	if stage == 3 {
		atOnce = agentEnvironmentsAtOnce
	}
	taken := map[string]bool{}
	for _, p := range parts {
		if p.underWay() {
			taken[p.Key.EnvID] = true
		}
	}
	var next []part
	for _, p := range parts {
		if len(taken) >= atOnce {
			break
		}
		if stageOf(p.Key.Kind) == stage && p.queued() && !taken[p.Key.EnvID] {
			taken[p.Key.EnvID] = true
			next = append(next, p)
		}
	}
	return next
}

// decide is what one pass changes. It goes by the run, its rows in their order, what was read, the time and the limits.
// What may be opened is judged by the rows as they were read, so a part that finishes makes room in the next pass.
//
// A failure anywhere stops every opening; what is under way is followed to its end, and the run is halted once nothing is
// under way and no way back is without an answer (D-13).
func decide(run Run, rows []Row, seen observations, now time.Time, limits Limits) decision {
	limits = limits.orDefaults()
	parts := partsOf(run, rows, seen.perHost)
	leaveUnknown(parts, now)
	next := openable(run, parts)
	var d decision
	failedBefore := map[PartKey]bool{}
	for _, p := range parts {
		failedBefore[p.Key] = p.failed()
		if p.underWay() {
			follow(p, seen.looks[p.Key], now)
		}
	}

	// A part that fails before anything is written lets nothing else open in the same pass.
	failing := slices.ContainsFunc(next, func(p part) bool { return seen.ready[p.Key].say == sayFail })
	for _, p := range next {
		answer, asked := seen.ready[p.Key]
		if !asked || (answer.say == sayGo && (failing || anyFailed(parts))) {
			continue
		}
		i := slices.IndexFunc(parts, func(o part) bool { return o.Key == p.Key })
		busy := answer.say == sayWait && answer.reason == ReasonBusy
		if since, waited := seen.waiting[p.Key]; busy && waited && now.Sub(since) >= limits.Busy {
			answer = readiness{say: saySkip, reason: ReasonBusy, facts: answer.facts}
		}
		open(parts, parts[i], answer, now)
		if parts[i].underWay() {
			d.opened = append(d.opened, parts[i])
		}
	}

	failed := anyFailed(parts)
	for _, p := range parts {
		for i := range p.Rows {
			if r := &p.Rows[i]; failed && r.State == StateQueued {
				r.Note = ""
			}
		}
		if p.failed() && !failedBefore[p.Key] {
			d.failed = append(d.failed, p)
		}
		if p.awaitsPutBack() {
			d.back = append(d.back, p)
		}
	}
	d.rows = changes(rows, parts)
	if run.State != RunRunning {
		return d
	}
	switch {
	case !failed && !seen.more && finished(parts):
		d.run = RunDone
	case failed && len(d.back) == 0 && !slices.ContainsFunc(parts, part.underWay):
		d.run = RunHalted
	}
	return d
}

// leaveUnknown skips what is left of the parts of a kind that this version does not have: a newer release wrote their
// rows, nothing here can carry them out, and the run goes on without them (D-47).
func leaveUnknown(parts []part, now time.Time) {
	for _, p := range parts {
		for i := range p.Rows {
			r := &p.Rows[i]
			left := r.State == StateQueued || r.State == StateUpdating || r.State == StateVerifying
			if left && stageOf(p.Key.Kind) == 0 {
				set(r, StateSkipped, ReasonRemoved, "", now)
			}
		}
	}
}

// finished says that no row is left to do.
func finished(parts []part) bool {
	return !slices.ContainsFunc(parts, func(p part) bool { return p.has(StateQueued) || p.underWay() })
}

// set puts a row into a state, with the time that the state takes.
func set(r *Row, state RowState, reason Reason, note Note, now time.Time) {
	if r.State == state && r.Reason == reason && r.Note == note {
		return
	}
	r.State, r.Reason, r.Note = state, reason, note
	switch state {
	case StateUpdating:
		if r.StartedAt.IsZero() {
			r.StartedAt = now
		}
	case StateDone, StateFailed, StateSkipped, StateManual:
		r.EndedAt = now
	}
}

// record takes what a driver knows of a row's host from facts; the state and the claims of the row stay.
func record(r *Row, facts Row) {
	facts.State, facts.Reason, facts.Note, facts.Rollback = r.State, r.Reason, r.Note, r.Rollback
	facts.Attempt, facts.SentAt, facts.RollbackSentAt = r.Attempt, r.SentAt, r.RollbackSentAt
	facts.StartedAt, facts.EndedAt = r.StartedAt, r.EndedAt
	*r = facts
}

// follow puts what Look saw onto the rows of p that are under way. A part fails as a whole (D-49): once one of its rows
// has failed, the rows that were still under way get its reason, and the ones that are done stay done. Their way back is
// then due.
func follow(p part, seen []observation, now time.Time) {
	by := map[string]observation{}
	for _, o := range seen {
		by[o.rowID] = o
	}
	because, failed := p.failure(), p.failed()
	for _, r := range p.Rows {
		if o, ok := by[r.ID]; ok && !failed && o.state == StateFailed && (r.State == StateUpdating || r.State == StateVerifying) {
			because, failed = o.reason, true
		}
	}
	for i := range p.Rows {
		r := &p.Rows[i]
		if r.State != StateUpdating && r.State != StateVerifying {
			continue
		}
		o, ok := by[r.ID]
		if ok && o.facts != nil {
			record(r, *o.facts)
		}
		switch {
		case ok && o.state == StateDone:
			set(r, StateDone, "", "", now)
		case failed:
			set(r, StateFailed, because, NoteRollingBack, now)
		case ok && (o.state == StateUpdating || o.state == StateVerifying || o.state == StateSkipped || o.state == StateManual):
			set(r, o.state, o.reason, o.note, now)
		}
	}
}

// heldBack is the row of the environment's proxies that says why they did not come along: all of them are skipped or
// manual.
func heldBack(parts []part, envID string) (Row, bool) {
	for _, p := range parts {
		if p.Key.EnvID != envID || p.Key.Kind != KindProxy {
			continue
		}
		if slices.ContainsFunc(p.Rows, func(r Row) bool { return r.State != StateSkipped && r.State != StateManual }) {
			return Row{}, false
		}
		return p.Rows[0], true
	}
	return Row{}, false
}

// open puts the answer of Before onto the queued rows of p.
func open(parts []part, p part, answer readiness, now time.Time) {
	for _, facts := range answer.facts {
		if i := slices.IndexFunc(p.Rows, func(r Row) bool { return r.ID == facts.ID }); i >= 0 {
			record(&p.Rows[i], facts)
		}
	}
	// What a driver sorted out of a part that it lets go is not opened (D-10).
	if answer.say == sayGo {
		for _, o := range answer.apart {
			if i := slices.IndexFunc(p.Rows, func(r Row) bool { return r.ID == o.rowID }); i >= 0 && p.Rows[i].State == StateQueued {
				set(&p.Rows[i], o.state, o.reason, "", now)
			}
		}
	}
	// keepalived of an environment whose proxies did not come along goes on only when they answer on the version that it
	// needs, and is else left for the same reason.
	proxy, held := heldBack(parts, p.Key.EnvID)
	held = held && p.Key.Kind == KindKeepalived && !answer.proxiesAnswer && (answer.say == sayGo || answer.say == sayWait)
	// What is opened together is one attempt with one claim. A list made again after a restart can have put a row that was
	// never tried beside one that is tried again.
	var attempt int64
	for _, r := range p.Rows {
		attempt = max(attempt, r.Attempt)
	}
	for i := range p.Rows {
		r := &p.Rows[i]
		if r.State != StateQueued {
			continue
		}
		switch {
		case held:
			set(r, proxy.State, proxy.Reason, "", now)
		case answer.say == sayGo:
			set(r, StateUpdating, "", "", now)
			r.Attempt = attempt
		case answer.say == sayWait:
			set(r, StateQueued, "", answer.note, now)
		case answer.say == saySkip:
			set(r, StateSkipped, answer.reason, "", now)
		case answer.say == sayManual:
			set(r, StateManual, answer.reason, "", now)
		case answer.say == sayFail:
			// Nothing was written, so there is nothing to go back from.
			set(r, StateFailed, answer.reason, "", now)
			r.Rollback = cmp.Or(answer.rollback, RolledBackUnchanged)
		}
	}
}

// changes are the rows that parts leave different from rows.
func changes(rows []Row, parts []part) []rowChange {
	after := map[string]Row{}
	for _, p := range parts {
		for _, r := range p.Rows {
			after[r.ID] = r
		}
	}
	var out []rowChange
	for _, was := range rows {
		is := after[was.ID]
		moved := is.State != was.State || is.Reason != was.Reason || is.Note != was.Note || is.Rollback != was.Rollback
		host := is
		host.State, host.Reason, host.Note, host.Rollback = was.State, was.Reason, was.Note, was.Rollback
		host.StartedAt, host.EndedAt, host.Attempt = was.StartedAt, was.EndedAt, was.Attempt
		if recorded := host != was; moved || recorded {
			out = append(out, rowChange{from: was.State, row: is, moved: moved, recorded: recorded})
		}
	}
	return out
}
