// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"
	"errors"
	"fmt"

	"github.com/ianglennon/tierplan/internal/rollout"
)

// Hold is what the updater asks of the rollout before it sends an agent anything (Phase 54). *rollout.Holds is one.
type Hold interface {
	// Held answers for the part of kind in the environment. An error comes with a verdict that holds.
	Held(ctx context.Context, envID string, kind rollout.Kind, nodeID string) (rollout.Verdict, error)
	// HeldByHand says whether an update by hand is refused. An error comes with true.
	HeldByHand(ctx context.Context, envID, nodeID string) (bool, error)
	// Claim takes the one write of an "open once" verdict.
	Claim(ctx context.Context, v rollout.Verdict, serviceVersion uint64) (bool, error)
	// Release gives the claim back, when nothing was sent.
	Release(ctx context.Context, v rollout.Verdict) error
}

var _ Hold = (*rollout.Holds)(nil)

// ErrRolloutHolds means a rollout has not reached the agent yet, or waits for an
// admin's decision about it (D-07).
var ErrRolloutHolds = errors.New("agents: the rollout holds this agent back")

// WithHold sets the rollout's gate. Without one, or with nil, it is open. Call it before use.
func (u *Updater) WithHold(h Hold) *Updater {
	u.hold = h
	return u
}

// held is the gate's answer about the agents of a swarm (node empty) or about one
// standalone host. What cannot be read is held (D-44); the gate logs why.
func (u *Updater) held(ctx context.Context, envID, node string) rollout.Verdict {
	if u.hold == nil {
		return rollout.Verdict{}
	}
	v, err := u.hold.Held(ctx, envID, rollout.KindAgent, node)
	if err != nil {
		return rollout.Verdict{Held: true}
	}
	return v
}

// claimOpened takes the attempt's one write in the database, which stands in the
// place of the memory of tries: an earlier try under key does not stand in its way,
// and neither does the tracking of what an earlier attempt sent or took back, which
// is dropped. While an update by hand of key is running nothing is claimed.
//
// An earlier failure of the members is forgotten before the claim: from the claim
// on, a step of the rollout takes what the updater says as said of this attempt.
func (u *Updater) claimOpened(ctx context.Context, key, image string, v rollout.Verdict, members []Agent) bool {
	u.mu.Lock()
	byHand := u.pend[key] != nil && u.pend[key].mode == modeManual
	if !byHand {
		for _, m := range members {
			delete(u.failed, m.ID)
		}
	}
	u.mu.Unlock()
	if byHand {
		return false
	}
	claimed, err := u.hold.Claim(ctx, v, 0)
	if err != nil {
		u.log.Warn("could not record an agent update of the rollout, so it is not sent", "key", key, "error", err)
		return false
	}
	if claimed {
		u.mu.Lock()
		// The attempt had no write until now, so what is tracked under key is not of it.
		if old := u.pend[key]; old != nil {
			u.dropLocked(old)
		}
		u.tried[key] = attempt{image: image, opened: true}
		u.mu.Unlock()
	}
	return claimed
}

// giveBack gives the claim of an update that was not sent back. It has a time of its
// own: the caller's may be what ran out.
func (u *Updater) giveBack(v rollout.Verdict) {
	if !v.Once {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), auditTimeout)
	defer cancel()
	if err := u.hold.Release(ctx, v); err != nil {
		u.log.Warn("could not take back the record of an agent update that was not sent", "error", err)
	}
}

// forgetOpened forgets a try that was made under a rollout which an admin has ended
// since: the agent is updated by itself like every other (D-50).
func (u *Updater) forgetOpened(key string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.tried[key].opened {
		delete(u.tried, key)
	}
}

// swarmEnvironment says whether the environment's agents are those of a swarm, which
// a rollout takes as one part. A connected agent says so, and else the type the
// environment was given when its first host enrolled.
func (u *Updater) swarmEnvironment(ctx context.Context, envID string, connected []Agent) (bool, error) {
	if isSwarm(connected) {
		return true, nil
	}
	env, err := u.svc.st.RQ.GetEnvironment(ctx, envID)
	if err != nil {
		return false, fmt.Errorf("get the environment: %w", err)
	}
	return env.EnvType.String == EnvTypeSwarm, nil
}

// heldByHand is ErrRolloutHolds when the rollout refuses an update by hand of the
// agents of a swarm (node empty) or of one standalone host.
func (u *Updater) heldByHand(ctx context.Context, envID, node string) error {
	if u.hold == nil {
		return nil
	}
	held, err := u.hold.HeldByHand(ctx, envID, node)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", ErrRolloutHolds, err)
	case held:
		return ErrRolloutHolds
	}
	return nil
}

// allowedByHand are the standalone hosts among behind that may be updated by hand. It
// returns ErrRolloutHolds when there are hosts behind and none is allowed.
func (u *Updater) allowedByHand(ctx context.Context, envID string, behind []Agent) ([]Agent, error) {
	var allowed []Agent
	var refused error
	for _, a := range behind {
		if err := u.heldByHand(ctx, envID, a.ID); err != nil {
			refused = err
			continue
		}
		allowed = append(allowed, a)
	}
	if len(allowed) == 0 {
		return nil, refused
	}
	return allowed, nil
}

// noneConnected says why there is nobody to update in an environment without a
// connected agent: nil when it has no agent at all, ErrRolloutHolds when the rollout
// refuses every one of its standalone hosts, and else ErrAgentOffline. A swarm's
// gate was asked before.
func (u *Updater) noneConnected(ctx context.Context, envID string, swarm bool) error {
	rows, err := u.svc.st.RQ.ListAgentsByEnv(ctx, envID)
	if err != nil {
		return fmt.Errorf("list the agents: %w", err)
	}
	var refused error
	for _, r := range rows {
		if r.Status != "active" {
			continue
		}
		if !swarm {
			if refused = u.heldByHand(ctx, envID, r.ID); refused != nil {
				continue
			}
		}
		return ErrAgentOffline
	}
	return refused
}
