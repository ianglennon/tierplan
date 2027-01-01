// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ingressStage is the driver of the ingress proxies, of a swarm's service and of a standalone host's project, and of
// keepalived. The ensure loop does the updating (D-02): the driver opens its way, wakes it and judges what it did (D-18,
// D-19).
//
// A time limit is applied to a row as failed, skipped or manual, since a driver's error changes nothing. reach is since
// when hosts may connect: see SettleAfterStart.
type ingressStage struct {
	ingress IngressPort
	clock   Clock
	reach   *reach
	// standalone is Limits.ProxyStandalone, 0 for the default.
	standalone time.Duration
}

// waited reports whether limit has passed since since.
func (d ingressStage) waited(since time.Time, limit time.Duration) bool {
	return d.reach.limitPassed(d.clock.Now(), since, limit)
}

func (d ingressStage) PerHost(context.Context, string) (bool, error) { return false, nil }

func (d ingressStage) Open(_ context.Context, p part) error {
	d.ingress.Wake(p.Key.EnvID)
	return nil
}

func (d ingressStage) facts(ctx context.Context, p part) (ServiceFacts, error) {
	f, err := d.ingress.Facts(ctx, p.Key.EnvID, p.Key.Kind)
	if err != nil {
		return ServiceFacts{}, unreadable(p, err)
	}
	return f, nil
}

func unreadable(p part, err error) error {
	return fmt.Errorf("rollout: read the %s of environment %s: %w", p.Key.Kind, p.Key.EnvID, err)
}

// Before records what is there, and of keepalived asks whether the virtual IP has somewhere to go. A part whose
// environment does not answer is waited for, and then skipped, or left to the user when the host refuses.
func (d ingressStage) Before(ctx context.Context, p part) (readiness, error) {
	loop, err := d.ingress.LoopState(ctx, p.Key.EnvID, p.Key.Kind, time.Time{})
	if err != nil {
		return readiness{}, unreadable(p, err)
	}
	if loop == LoopOff {
		return readiness{say: saySkip, reason: ReasonRemoved}, nil
	}
	f, err := d.facts(ctx, p)
	if err != nil {
		return d.cannot(p, err)
	}
	alone, err := d.ingress.Standalone(ctx, p.Key.EnvID)
	if err != nil {
		return readiness{}, unreadable(p, err)
	}
	answer := readiness{say: sayGo}
	for _, r := range p.Rows {
		if r.State != StateQueued {
			continue
		}
		node, found := nodeOf(f, r.NodeID)
		r.ConnectedBefore = r.ConnectedBefore || (found && node.Connected)
		if !alone {
			r.ServiceName = f.Name
		}
		// Until something is written, what a standalone host has is read anew: only its own word names exactly that image.
		// Afterwards, and in a swarm, what is on record is what it had and stays.
		again := alone && r.Attempt == 0 && r.SentAt.IsZero()
		switch {
		case alone && (again || (r.FromImage == "" && !SameImage(f.Image, r.ToImage))):
			reference, digest, err := d.ingress.StandaloneImage(ctx, p.Key.EnvID, r.NodeID)
			if err != nil {
				return d.cannot(p, unreadable(p, err))
			}
			r.FromImage, r.FromDigest = reference, digest
		case !alone && r.FromImage == "":
			image := f.Image
			for _, t := range f.Tasks {
				if t.NodeID == r.NodeID && t.WantedRunning && t.Image != "" {
					image = t.Image
				}
			}
			r.FromImage = PinnedImage(image, digestOf(image, f))
			r.FromDigest = digestOf(r.FromImage, f)
		}
		if found && (r.FromVersion == "" || again) {
			r.FromVersion = node.Version
		}
		answer.facts = append(answer.facts, r)
	}
	if p.Key.Kind != KindKeepalived {
		return answer, nil
	}
	return d.standby(ctx, p, answer, proxiesAnswer(f, p.Run.ToVersion))
}

// standby is Before's answer for keepalived (D-19): it is written only while one node holds the address and another could
// take it over, which is waited for. With one possible node there is no other to wait for, and the address is away while it
// restarts.
func (d ingressStage) standby(ctx context.Context, p part, answer readiness, answering bool) (readiness, error) {
	v, err := d.ingress.VIPVerdict(ctx, p.Key.EnvID, time.Time{})
	switch {
	case err != nil:
		answer, err = d.cannot(p, unreadable(p, err))
	case v.Possible == 1 || (v.Known && v.Holder != "" && v.Standby != ""):
	case d.waited(p.Since, KeepalivedBefore):
		answer.say, answer.reason = sayFail, ReasonNoStandby
	default:
		answer = readiness{say: sayWait, note: NoteWaitingStandby}
	}
	answer.proxiesAnswer = answering
	return answer, err
}

// proxiesAnswer reports whether every proxy that could be asked is back on version and ready.
func proxiesAnswer(f ServiceFacts, version string) bool {
	answering := false
	for _, n := range f.Nodes {
		if n.Away {
			continue
		}
		if !n.Connected || n.Version != version || !n.Ready {
			return false
		}
		answering = true
	}
	return answering
}

// digestOf is the digest of an image of the service: the one it names, else the service's when it is the service's own.
func digestOf(image string, f ServiceFacts) string {
	if _, named, ok := strings.Cut(image, "@"); ok {
		return named
	}
	if image == f.Image {
		return f.Digest
	}
	return ""
}

// cannot is Before's answer for a part that could not be read.
func (d ingressStage) cannot(p part, err error) (readiness, error) {
	late := d.waited(p.Since, NotWrittenFor)
	switch {
	case errors.Is(err, ErrUnreachable):
		if late {
			return readiness{say: saySkip, reason: ReasonUnreachable}, nil
		}
	case errors.Is(err, ErrNotAllowed):
		if late {
			return readiness{say: sayManual, reason: ReasonNotAllowed}, nil
		}
	default:
		return readiness{}, err
	}
	return readiness{say: sayWait}, nil
}

// write is what is on record of the one write of a part's attempt.
type write struct {
	claimed bool
	// version is the service's version index when the write was claimed, 0 for one that creates.
	version uint64
	// since is when the write was claimed, or when the part was opened while nothing was.
	since time.Time
}

// writeOf is the write of the attempt under way, and of a part that failed of the one that failed. A row that an earlier
// attempt finished keeps the claim it had, which says nothing about this one: the gate goes by the attempt too (stateOf).
func writeOf(p part) write {
	of := func(r Row) bool { return r.State == StateUpdating || r.State == StateVerifying }
	if !p.underWay() {
		of = func(r Row) bool { return r.State == StateFailed }
	}
	var attempt int64
	for _, r := range p.Rows {
		if of(r) {
			attempt = max(attempt, r.Attempt)
		}
	}
	for _, r := range p.Rows {
		if r.Attempt == attempt && !r.SentAt.IsZero() {
			return write{claimed: true, version: r.ServiceVersion, since: r.SentAt}
		}
	}
	var w write
	for _, r := range p.Rows {
		if !of(r) || r.Attempt != attempt {
			continue
		}
		if !r.StartedAt.IsZero() && (w.since.IsZero() || r.StartedAt.Before(w.since)) {
			w.since = r.StartedAt
		}
	}
	return w
}

// limitOf is how long the part may take from its write, or from being opened while nothing was written.
func (d ingressStage) limitOf(p part, alone bool) time.Duration {
	switch {
	case p.Key.Kind == KindKeepalived:
		return KeepalivedAfter + time.Duration(len(p.Rows))*KeepalivedPerNode
	case alone:
		return cmp.Or(d.standalone, ProxyStandalone)
	}
	return ProxySwarm + time.Duration(len(p.Rows))*ProxyPerNode
}

// every gives every row under way the same observation.
func every(p part, state RowState, reason Reason) []observation {
	var seen []observation
	for _, r := range p.Rows {
		if r.State == StateUpdating || r.State == StateVerifying {
			seen = append(seen, observation{rowID: r.ID, state: state, reason: reason})
		}
	}
	return seen
}

// as gives every row under way the state it has, with note.
func as(p part, note Note) []observation {
	var seen []observation
	for _, r := range p.Rows {
		if r.State == StateUpdating || r.State == StateVerifying {
			seen = append(seen, observation{rowID: r.ID, state: r.State, note: note})
		}
	}
	return seen
}

// Look judges a part under way by what runs now. A row is verifying once the whole service is on the wanted image. A
// proxy's is done once its host, if it was connected before, is back on the wanted version and ready; keepalived's once
// the address has one settled holder and every node was heard since the write.
func (d ingressStage) Look(ctx context.Context, p part) ([]observation, error) {
	w := writeOf(p)
	loop, err := d.ingress.LoopState(ctx, p.Key.EnvID, p.Key.Kind, w.since)
	if err != nil {
		return nil, unreadable(p, err)
	}
	if loop == LoopOff {
		return every(p, StateSkipped, ReasonRemoved), nil
	}
	alone, err := d.ingress.Standalone(ctx, p.Key.EnvID)
	if err != nil {
		return nil, unreadable(p, err)
	}
	limit := d.limitOf(p, alone)
	if alone && w.claimed {
		w.since = d.deployed(p.Key.EnvID, w.since, limit)
	}
	f, err := d.facts(ctx, p)
	if err != nil {
		if seen := d.unread(p, w, limit, err); seen != nil {
			return seen, nil
		}
		return nil, err
	}
	to := p.Rows[0].ToImage
	switch {
	// Swarm took the write back. The version index alone is not proof of that: the service also changes without a write.
	case !SameImage(f.Image, to) && w.claimed && f.Version != w.version &&
		(f.Update == UpdateRollingBack || f.Update == UpdateRolledBack || f.Update == UpdatePaused || len(tasksOn(f, to)) > 0):
		// Swarm's way back is waited for, but not past the limit: a node that is down can keep it from ever ending, and an
		// admin can act only once the run has halted.
		if f.Update == UpdateRollingBack && !d.waited(w.since, limit) {
			return as(p, NoteRollingBack), nil
		}
		return every(p, StateFailed, failedReason(p.Key.Kind, tasksOn(f, to), true, false)), nil
	case !SameImage(f.Image, to):
		// A claim whose version the service still has is of a write that was not made: the loop makes it (Verdict.Unmade).
		sent := w.claimed && (w.version == 0 || f.Version != w.version)
		return d.notWritten(p, w, sent, loop, limit), nil
	case f.Update == UpdatePaused:
		return every(p, StateFailed, failedReason(p.Key.Kind, tasksOn(f, to), true, false)), nil
	}
	written := !alone && w.claimed && w.version != 0
	if p.Key.Kind == KindKeepalived {
		return d.heard(ctx, p, f, w, written, limit)
	}
	late := d.waited(w.since, limit)
	return judged(p, f, written, late, func(r Row, node NodeFact) (o observation) {
		here := node.Connected && node.Version == p.Run.ToVersion
		back := here && node.Ready
		switch {
		case late && !back && r.ConnectedBefore:
			o.state = StateFailed
			if here {
				o.reason = ReasonNotReady
			} else {
				o.reason = failedReason(p.Key.Kind, nil, false, node.Connected)
			}
		case r.State == StateUpdating:
			o.state = StateVerifying
		case back || !r.ConnectedBefore:
			o.state = StateDone
		default:
			o.state = StateVerifying
		}
		if o.state == StateVerifying && r.ConnectedBefore && !here {
			o.note = NoteWaitingReconnect
		}
		return o
	}), nil
}

// heard judges a keepalived that names the wanted image by what its helpers say (D-19).
func (d ingressStage) heard(ctx context.Context, p part, f ServiceFacts, w write, written bool, limit time.Duration) ([]observation, error) {
	late := d.waited(w.since, limit)
	settled := false
	if rolledOut(f, p.Rows[0].ToImage, written) {
		v, err := d.ingress.VIPVerdict(ctx, p.Key.EnvID, w.since)
		if err != nil {
			if late {
				return every(p, StateFailed, ReasonHolderUnsettled), nil
			}
			return nil, unreadable(p, err)
		}
		settled = v.Known && v.Holder != "" && v.HolderSettled && v.Heard
	}
	return judged(p, f, written, late, func(r Row, _ NodeFact) observation {
		switch {
		case late && !settled:
			return observation{state: StateFailed, reason: ReasonHolderUnsettled}
		case r.State == StateVerifying && settled:
			return observation{state: StateDone}
		}
		return observation{state: StateVerifying}
	}), nil
}

// deployed is since when the limit of a standalone host's proxy runs that was claimed at claimed: since its deploy ended,
// and not yet while that still runs. A deploy that is not over after the longest pull and the limit is not waited for, and
// neither is one after another.
func (d ingressStage) deployed(envID string, claimed time.Time, limit time.Duration) time.Time {
	now, ended := d.ingress.Deploying(envID)
	switch {
	case d.waited(claimed, ProxyPull+limit):
		return claimed
	case now:
		return d.clock.Now()
	case ended.After(claimed):
		return ended
	}
	return claimed
}

// unread is what a part that could not be read has come to, nil while nothing yet.
func (d ingressStage) unread(p part, w write, limit time.Duration, err error) []observation {
	if !w.claimed && d.waited(w.since, NotWrittenFor) {
		switch {
		case errors.Is(err, ErrUnreachable):
			return every(p, StateSkipped, ReasonUnreachable)
		case errors.Is(err, ErrNotAllowed):
			return every(p, StateManual, ReasonNotAllowed)
		}
	}
	if d.waited(w.since, limit) {
		return every(p, StateFailed, ReasonTimeout)
	}
	return nil
}

// notWritten is what a part whose service does not have the wanted image has come to: what the loop ran into says why.
// sent says that the one write may have reached the engine: then a refused or failed write is told at once, since the loop
// does not send a second one. Else the loop goes on trying, and has NotWrittenFor to get through. It can say that it does
// not reach the environment although the engine has just answered here: keepalived waits for every manager's agent. A part
// that is written after it was read is not skipped by this, since its row then has another claim (RowMove).
func (d ingressStage) notWritten(p part, w write, sent bool, loop LoopState, limit time.Duration) []observation {
	tried := sent || d.waited(w.since, NotWrittenFor)
	switch {
	case loop == LoopNotAllowed && tried:
		return every(p, StateManual, ReasonNotAllowed)
	case loop == LoopWriteFailed && tried:
		return every(p, StateFailed, ReasonWriteFailed)
	case loop == LoopBusy && !sent:
		if d.waited(w.since, BusyFor) {
			return every(p, StateSkipped, ReasonBusy)
		}
	case loop == LoopUnreachable && !sent && tried:
		return every(p, StateSkipped, ReasonUnreachable)
	case d.waited(w.since, limit):
		return every(p, StateFailed, ReasonTimeout)
	}
	return as(p, "")
}

// rolledOut reports whether the swarm is done with its update and every task that should run does, on image. The swarm's
// word alone is not enough: right after a write it can be missing or the one before. written says that a service that was
// there was written, and then the update has to read completed.
func rolledOut(f ServiceFacts, image string, written bool) bool {
	if f.Update != UpdateCompleted && (written || f.Update != UpdateNone) {
		return false
	}
	for _, t := range f.Tasks {
		if t.WantedRunning && (!t.Running || !SameImage(t.Image, image)) {
			return false
		}
	}
	return true
}

// judged gives each row under way of a service that names the wanted image its observation: failed when the service is not
// rolled out by its limit, skipped for a node that is away or gone, and else what judge says of a row whose node has its
// task.
func judged(p part, f ServiceFacts, written, late bool, judge func(Row, NodeFact) observation) []observation {
	to := p.Rows[0].ToImage
	rolled := rolledOut(f, to, written)
	var seen []observation
	for _, r := range p.Rows {
		if r.State != StateUpdating && r.State != StateVerifying {
			continue
		}
		o := observation{state: r.State}
		node, found := nodeOf(f, r.NodeID)
		switch {
		case !rolled:
			if late {
				o.state, o.reason = StateFailed, stuck(p.Key.Kind, tasksOn(f, to))
			}
		case node.Away:
			o.state, o.reason = StateSkipped, ReasonOffline
		case !found && !runsOn(f, r.NodeID):
			o.state, o.reason = StateSkipped, ReasonRemoved
		case !runsOn(f, r.NodeID):
			if late {
				o.state, o.reason = StateFailed, ReasonTimeout
			}
		default:
			o = judge(r, node)
			facts := r
			for _, t := range tasksOn(f, to) {
				if t.NodeID == r.NodeID && t.WantedRunning {
					if digest := digestOf(t.Image, f); digest != "" {
						facts.ToDigest = digest
					}
				}
			}
			o.facts = &facts
		}
		o.rowID = r.ID
		seen = append(seen, o)
	}
	return seen
}

// stuck names why a service is not rolled out at its limit: what a task that does not run says, else that time ran out.
func stuck(kind Kind, tasks []TaskFact) Reason {
	var idle []TaskFact
	for _, t := range tasks {
		if !t.Running {
			idle = append(idle, t)
		}
	}
	if len(idle) == 0 {
		return ReasonTimeout
	}
	return failedReason(kind, idle, false, false)
}

// PutBack puts a standalone host's proxy back on the image it had; bringing a project up on a recorded image is the same
// whether it is done once or twice, so again changes nothing. A swarm's proxy is put back by swarm itself: nothing is
// written here, and what runs then is read.
func (d ingressStage) PutBack(ctx context.Context, p part, _ bool) (Rollback, error) {
	w := writeOf(p)
	row := p.Rows[0]
	for _, r := range p.Rows {
		if r.State == StateFailed {
			row = r
			break
		}
	}
	alone, err := d.ingress.Standalone(ctx, p.Key.EnvID)
	if err != nil {
		return "", errors.Join(ErrNotSent, unreadable(p, err))
	}
	if alone {
		switch {
		case row.FromImage != "":
			return d.ingress.RollBackStandalone(ctx, p.Key.EnvID, row.NodeID, row.FromImage)
		case w.claimed:
			return RolledBackNotDone, nil // written, and nothing on record to go back to
		}
		return RolledBackUnchanged, nil
	}
	f, err := d.facts(ctx, p)
	switch {
	case err != nil:
		if d.clock.Now().Sub(d.reach.counted(p.failedAt())) >= PutBackRetryFor {
			return RolledBackUnknown, nil
		}
		return "", nil
	case f.Update == UpdateRollingBack: // waited for below
	case f.Update == UpdatePaused || SameImage(f.Image, row.ToImage):
		return RolledBackNotDone, nil
	case !w.claimed || f.Version == w.version:
		return RolledBackUnchanged, nil
	case !imageRuns(f, row.ToImage):
		return RolledBackDone, nil
	}
	if d.waited(p.failedAt(), d.limitOf(p, false)) {
		return RolledBackNotDone, nil
	}
	return "", nil
}
