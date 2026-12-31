// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// agentStage is the driver of the agents (D-20). The updater does the updating (D-02): the driver has it send once a part
// is open, and judges by what the agents say and by the swarm's agent service. The updater's own word only names a
// failure. reach is since when hosts may connect: see SettleAfterStart.
//
// A part is the agents of a swarm, which are one service, or the agent of one standalone host, whose key names it.
type agentStage struct {
	agents AgentPort
	clock  Clock
	reach  *reach
}

// The codes an agent refuses with that are about the image it was sent. Every other one says that nothing was written.
const (
	agentImageInvalid = "image_invalid"
	agentImageForeign = "image_not_own_repository"
)

// classifyAgent is what a rollout does with an agent as it stands (D-10): queued, or manual or skipped with the reason.
// outside is AgentPort.Outside of its version. An agent that is on the target already has nothing to be told and is only
// verified, so only whether it is there matters. Neither manual nor skipped is a failure.
func classifyAgent(a AgentFact, autoOff bool, outside Reason, target string) (RowState, Reason) {
	behind := !sameVersion(a.Version, target)
	switch {
	case behind && outside != "":
		return StateManual, outside
	case behind && a.Connected && !a.SelfUpdate: // an agent that is away does not say
		return StateManual, ReasonSelfUpdateOff
	case behind && autoOff:
		return StateSkipped, ReasonAutoOff
	case !a.Connected:
		return StateSkipped, ReasonOffline
	}
	return StateQueued, ""
}

// sameVersion compares the version an agent reports, without a v, with the one of a run or a row, with one.
func sameVersion(a, b string) bool { return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v") }

func agentOf(f AgentFacts, id string) (AgentFact, bool) {
	i := slices.IndexFunc(f.Agents, func(a AgentFact) bool { return a.ID == id })
	if i < 0 {
		return AgentFact{}, false
	}
	return f.Agents[i], true
}

// agentLimit is how long a part may take from its write.
func agentLimit(p part) time.Duration {
	if p.Key.NodeID != "" {
		return AgentStandalone
	}
	return AgentSwarm + time.Duration(len(p.Rows))*AgentPerNode
}

// agentBackLimit is how long the way back of a part may take from its claim.
func agentBackLimit(p part) time.Duration {
	if p.Key.NodeID != "" {
		return AgentStandaloneBack
	}
	return agentLimit(p)
}

func (d agentStage) waited(since time.Time, limit time.Duration) bool {
	return d.reach.limitPassed(d.clock.Now(), since, limit)
}

func (d agentStage) PerHost(ctx context.Context, envID string) (bool, error) {
	swarm, err := d.agents.Swarm(ctx, envID)
	return !swarm, err
}

func (d agentStage) Open(_ context.Context, p part) error {
	d.agents.Sweep(p.Key.EnvID)
	return nil
}

// Before sorts out what is not sent an update and records what there is. An agent that should be connected and is not yet,
// and a swarm that no manager answers for, are waited for and then skipped: right after the server's own update the agents
// connect one after another.
func (d agentStage) Before(ctx context.Context, p part) (readiness, error) {
	f, err := d.agents.AgentFacts(ctx, p.Key.EnvID)
	switch {
	case errors.Is(err, ErrRemoved):
		return readiness{say: saySkip, reason: ReasonRemoved}, nil
	case err != nil:
		return readiness{}, unreadable(p, err)
	}
	alone := p.Key.NodeID != ""
	late := d.waited(p.Since, NotWrittenFor)
	starting := !d.reach.settled(d.clock.Now())
	answer := readiness{say: sayGo}
	awaited, unread := false, false
	var behind []string // the rows of the agents that are to be written
	aside := func(rowID string, state RowState, reason Reason) {
		answer.apart = append(answer.apart, observation{rowID: rowID, state: state, reason: reason})
	}
	for _, r := range p.Rows {
		if r.State != StateQueued {
			continue
		}
		a, found := agentOf(f, r.NodeID)
		if !found {
			aside(r.ID, StateSkipped, ReasonRemoved)
			continue
		}
		r.ConnectedBefore = r.ConnectedBefore || a.Connected
		recordAgent(&r, a, f, alone)
		answer.facts = append(answer.facts, r)
		state, reason := classifyAgent(a, f.AutoUpdateOff, d.agents.Outside(p.Run.ToVersion, a.Version), p.Run.ToVersion)
		awaited = awaited || (reason == ReasonOffline && (r.ConnectedBefore || starting) && !late)
		switch {
		case state != StateQueued:
			aside(r.ID, state, reason)
		case !sameVersion(a.Version, p.Run.ToVersion):
			behind = append(behind, r.ID)
			unread = unread || (alone && a.Image == "") || (!alone && !f.ServiceKnown)
		}
	}
	switch {
	case awaited, unread && !late:
		return readiness{say: sayWait, facts: answer.facts}, nil
	case unread && !alone:
		for _, id := range behind {
			aside(id, StateSkipped, ReasonUnreachable)
		}
	}
	// A host whose container cannot be read is updated all the same: its own helper takes its agent back.
	return answer, nil
}

// recordAgent records what an agent has before anything is written. What is on record of the image and the version stays: a
// part that is tried again would else note the new image as what it had (D-28). The version index is read anew, since it
// tells whether this attempt wrote anything.
func recordAgent(r *Row, a AgentFact, f AgentFacts, alone bool) {
	r.FromVersion = cmp.Or(r.FromVersion, a.Version)
	image, digest := a.Image, a.Digest
	if !alone {
		if !f.ServiceKnown {
			return
		}
		r.ServiceName, r.ServiceVersion = f.Service.Name, f.Service.Version
		image, digest = f.Service.Image, f.Service.Digest
	}
	if r.FromImage == "" && image != "" && !SameImage(image, r.ToImage) {
		r.FromImage = PinnedImage(image, digest)
		_, r.FromDigest, _ = strings.Cut(r.FromImage, "@")
	}
}

// Look judges a part under way. A row is done once its agent is back on the target version and reports the pinned scanner,
// and, in a swarm, the swarm is through with its roll.
//
// While nothing is claimed no update has left: the updater is asked again, and after NotWrittenFor the part takes what
// stands in the way. What is evidence by itself, a swarm that takes the update back or stops it and an agent that refuses,
// is told at once. Everything else has the part's limit.
func (d agentStage) Look(ctx context.Context, p part) ([]observation, error) {
	w := writeOf(p)
	f, err := d.agents.AgentFacts(ctx, p.Key.EnvID)
	switch {
	case errors.Is(err, ErrRemoved):
		return every(p, StateSkipped, ReasonRemoved), nil
	case err != nil:
		if d.waited(w.since, agentLimit(p)) {
			return every(p, StateFailed, ReasonTimeout), nil
		}
		return nil, unreadable(p, err)
	}
	if !w.claimed && !current(p, f) && !nothingToSend(p, f) {
		running := updating(p, f) && !d.waited(w.since, agentLimit(p))
		switch {
		case f.AutoUpdateOff:
			return every(p, StateSkipped, ReasonAutoOff), nil
		case running || !d.waited(w.since, NotWrittenFor):
			d.agents.Sweep(p.Key.EnvID)
			return as(p, ""), nil
		case !updating(p, f):
			return unsent(p, f), nil
		}
	}
	if w.claimed {
		if seen := told(p, f, w, d.waited(w.since, agentLimit(p))); seen != nil {
			return seen, nil
		}
	}
	return d.judge(p, f, w), nil
}

// current reports whether every agent of the part that is under way has the target version, so that there is nothing to
// send.
func current(p part, f AgentFacts) bool {
	return !slices.ContainsFunc(p.Rows, func(r Row) bool {
		if r.State != StateUpdating && r.State != StateVerifying {
			return false
		}
		a, found := agentOf(f, r.NodeID)
		return found && (!a.Connected || !sameVersion(a.Version, p.Run.ToVersion))
	})
}

// nothingToSend reports whether the swarm's service has the wanted image already and no connected agent is behind it: what
// is missing is an agent that comes back, as after a Try again of a part that was through on the other nodes.
func nothingToSend(p part, f AgentFacts) bool {
	if p.Key.NodeID != "" || !f.ServiceKnown || !SameImage(f.Service.Image, p.Rows[0].ToImage) {
		return false
	}
	return !slices.ContainsFunc(f.Agents, func(a AgentFact) bool {
		return a.Connected && !sameVersion(a.Version, p.Run.ToVersion)
	})
}

// updating reports whether the updater still follows an update of an agent of the part.
func updating(p part, f AgentFacts) bool {
	return slices.ContainsFunc(f.Agents, func(a AgentFact) bool {
		return a.Update == AgentUpdating && (p.Key.NodeID == "" || a.ID == p.Key.NodeID)
	})
}

// unsent is what a part comes to of which no update could be sent.
func unsent(p part, f AgentFacts) []observation {
	if p.Key.NodeID != "" {
		switch a, found := agentOf(f, p.Key.NodeID); {
		case !found:
			return every(p, StateSkipped, ReasonRemoved)
		case !a.Connected:
			return every(p, StateSkipped, ReasonOffline)
		case !a.SelfUpdate:
			return every(p, StateManual, ReasonSelfUpdateOff)
		}
		return every(p, StateFailed, ReasonWriteFailed)
	}
	switch {
	case slices.ContainsFunc(f.Agents, func(a AgentFact) bool { return a.Connected && !a.SelfUpdate }):
		return every(p, StateManual, ReasonSelfUpdateOff)
	case !f.ServiceKnown:
		return every(p, StateSkipped, ReasonUnreachable)
	}
	return every(p, StateFailed, ReasonWriteFailed)
}

// told is what a part whose update was sent comes to before any limit, nil when nothing says it yet: what the swarm did
// with its service, and else what an agent answered. A version index that has not moved since the part was opened says
// that the service was not written, and what it shows is then of an earlier update. late says that the limit is over, up to
// which the swarm's own way back is waited for.
func told(p part, f AgentFacts, w write, late bool) []observation {
	to := p.Rows[0].ToImage
	svc := f.Service
	onTarget := f.ServiceKnown && SameImage(svc.Image, to)
	if f.ServiceKnown && svc.Version != w.version {
		on := tasksOn(svc, to)
		takenBack := !onTarget && (svc.Update == UpdateRollingBack || svc.Update == UpdateRolledBack || svc.Update == UpdatePaused || len(on) > 0)
		switch {
		case !onTarget && svc.Update == UpdateRollingBack && !late:
			return as(p, NoteRollingBack)
		case takenBack || (onTarget && svc.Update == UpdatePaused):
			return every(p, StateFailed, failedReason(KindAgent, on, true, false))
		}
	}
	if onTarget {
		return nil
	}
	for _, r := range p.Rows {
		a, found := agentOf(f, r.NodeID)
		if !found || a.Update != AgentFailed || sameVersion(a.Version, p.Run.ToVersion) {
			continue
		}
		switch a.UpdateReason {
		case "", AgentNoAnswer, AgentNoNewVersion: // silence: the limit decides
		case AgentRolledBack:
			return every(p, StateFailed, ReasonNotConnected) // the helper's: the new one did not connect
		case agentImageInvalid, agentImageForeign:
			return every(p, StateFailed, ReasonImageUnavailable)
		default:
			return every(p, StateFailed, ReasonWriteFailed)
		}
	}
	return nil
}

// judge gives each row under way its observation from what runs.
func (d agentStage) judge(p part, f AgentFacts, w write) []observation {
	alone := p.Key.NodeID != ""
	svc := f.Service
	to := p.Rows[0].ToImage
	// through says that nothing more rolls: a host is its own roll.
	through := alone
	switch {
	case alone:
	case !w.claimed: // every agent has the version
		through = !f.ServiceKnown || (svc.Update != UpdateUpdating && svc.Update != UpdateRollingBack)
	default:
		through = f.ServiceKnown && SameImage(svc.Image, to) && rolledOut(svc, to, w.version != 0)
	}
	late := d.waited(w.since, agentLimit(p))
	var seen []observation
	for _, r := range p.Rows {
		if r.State != StateUpdating && r.State != StateVerifying {
			continue
		}
		o := observation{rowID: r.ID, state: r.State}
		a, found := agentOf(f, r.NodeID)
		node, _ := nodeOf(svc, a.SwarmNodeID)
		switch {
		case !found:
			o.state, o.reason = StateSkipped, ReasonRemoved
		case node.Away:
			o.state, o.reason = StateSkipped, ReasonOffline
		default:
			back := a.Connected && sameVersion(a.Version, p.Run.ToVersion)
			facts := r
			image, digest := a.Image, a.Digest
			if !alone {
				image, digest = svc.Image, svc.Digest
			}
			if digest != "" && SameImage(image, to) {
				facts.ToDigest = digest
			}
			if back {
				facts.Scanner = a.ScannerDigest // what it says, also nothing, so that it is known what is there
			}
			switch {
			case through && back && scannerVerdict(p.Run.ToVersion, a.ScannerDigest) == pinDiffers:
				o.state, o.reason = StateFailed, ReasonScannerDiffers
			case through && back:
				o.state = StateDone
			case late:
				o.state, o.reason = StateFailed, lateReason(p, f, r, a, through)
			case (through && !alone) || (alone && (back || !a.Connected)):
				o.state = StateVerifying
			}
			if !a.Connected && (o.state == StateUpdating || o.state == StateVerifying) {
				o.note = NoteWaitingReconnect
			}
			o.facts = &facts
		}
		seen = append(seen, o)
	}
	return seen
}

// lateReason names why a row is not done at its limit: what the swarm's tasks say while it is not through, else what the
// agent shows.
func lateReason(p part, f AgentFacts, r Row, a AgentFact, through bool) Reason {
	switch {
	case p.Key.NodeID == "" && f.ServiceKnown && !through:
		return stuck(KindAgent, tasksOn(f.Service, r.ToImage))
	case !a.Connected:
		return ReasonNotConnected
	case sameVersion(a.Version, r.FromVersion) || sameVersion(a.Version, p.Run.ToVersion):
		return ReasonTimeout
	}
	return ReasonWrongVersion
}

// PutBack goes back after a failed part (D-40). A standalone host's own helper takes its agent back, so nothing is sent
// there and the host is only looked at. A swarm's service that stands paused or half done is sent the frozen update
// message with the image it had; one that the swarm took back is done, and one that rolled out with healthy agents is left
// where it is. After that, and when again is set, only what the service and the agents show counts.
func (d agentStage) PutBack(ctx context.Context, p part, again bool) (Rollback, error) {
	w := writeOf(p)
	if !w.claimed {
		return RolledBackUnchanged, nil
	}
	row := p.Rows[max(0, slices.IndexFunc(p.Rows, func(r Row) bool { return r.State == StateFailed }))]
	over := d.waited(cmp.Or(row.RollbackSentAt, p.failedAt()), agentBackLimit(p))
	// open is the answer while there is none: none yet, and not_done once the limit is over.
	open := func() (Rollback, error) {
		if over {
			return RolledBackNotDone, nil
		}
		return "", nil
	}
	f, err := d.agents.AgentFacts(ctx, p.Key.EnvID)
	switch {
	case errors.Is(err, ErrRemoved):
		return RolledBackUnknown, nil
	case err != nil && !again:
		return "", errors.Join(ErrNotSent, unreadable(p, err))
	case err != nil:
		return open()
	}
	if p.Key.NodeID != "" {
		a, found := agentOf(f, row.NodeID)
		switch {
		case !found || !a.Connected:
			return open()
		case !sameVersion(a.Version, row.FromVersion):
			return RolledBackNotDone, nil
		case a.Update == AgentFailed && a.UpdateReason != AgentRolledBack && a.UpdateReason != AgentNoNewVersion:
			return RolledBackUnchanged, nil // it refused, or never answered
		}
		return RolledBackDone, nil
	}
	svc := f.Service
	switch {
	case !f.ServiceKnown && !again:
		return "", fmt.Errorf("%w: rollout: the agent service of environment %s cannot be read", ErrNotSent, p.Key.EnvID)
	case !f.ServiceKnown:
		return open()
	case svc.Update == UpdateRollingBack:
		return open() // the swarm's own way back
	case !SameImage(svc.Image, row.ToImage) && svc.Update != UpdatePaused: // the service names what it had
		switch {
		case svc.Version == w.version:
			return RolledBackUnchanged, nil
		case imageRuns(svc, row.ToImage):
		case !again || svc.Update == UpdateRolledBack || (rolledOut(svc, svc.Image, true) && oldAgentsBack(p, f)):
			return RolledBackDone, nil
		}
		return open()
	case again:
		return open()
	case svc.Update != UpdatePaused && rolledOut(svc, row.ToImage, true):
		return RolledBackNotDone, nil // a healthy agent of the new version stays where the swarm has it
	case row.FromImage == "":
		return RolledBackNotDone, nil
	}
	return "", d.agents.PutBack(ctx, p.Key.EnvID, "", row.FromImage, versionBefore(p))
}

// oldAgentsBack reports whether every agent that was connected before the part was updated is connected on the version it
// had.
func oldAgentsBack(p part, f AgentFacts) bool {
	return !slices.ContainsFunc(p.Rows, func(r Row) bool {
		if !r.ConnectedBefore || (r.State != StateFailed && r.State != StateDone) {
			return false
		}
		a, found := agentOf(f, r.NodeID)
		return found && (!a.Connected || !sameVersion(a.Version, r.FromVersion))
	})
}

// versionBefore is the version the swarm's agents had: that of a row which was behind, since one that had the target
// already was not changed.
func versionBefore(p part) string {
	i := slices.IndexFunc(p.Rows, func(r Row) bool {
		return r.ConnectedBefore && r.FromVersion != "" && !sameVersion(r.FromVersion, p.Run.ToVersion)
	})
	return p.Rows[max(0, i)].FromVersion
}
