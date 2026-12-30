// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"
	"errors"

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
// place of the memory of tries: an earlier try under key does not stand in its way.
// While an update of key is running nothing is claimed.
func (u *Updater) claimOpened(ctx context.Context, key, image string, v rollout.Verdict) bool {
	u.mu.Lock()
	running := u.pend[key] != nil
	u.mu.Unlock()
	if running {
		return false
	}
	claimed, err := u.hold.Claim(ctx, v, 0)
	if err != nil {
		u.log.Warn("could not record an agent update of the rollout, so it is not sent", "key", key, "error", err)
		return false
	}
	if claimed {
		u.mu.Lock()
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
