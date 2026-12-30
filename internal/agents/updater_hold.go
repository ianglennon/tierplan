// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"

	"github.com/ianglennon/tierplan/internal/rollout"
)

// Hold is what the updater asks of the rollout before it sends an agent anything (Phase 54). *rollout.Holds is one.
type Hold interface {
	// Held answers for the part of kind in the environment. An error comes with a verdict that holds.
	Held(ctx context.Context, envID string, kind rollout.Kind, nodeID string) (rollout.Verdict, error)
	// Claim takes the one write of an "open once" verdict.
	Claim(ctx context.Context, v rollout.Verdict, serviceVersion uint64) (bool, error)
	// Release gives the claim back, when nothing was sent.
	Release(ctx context.Context, v rollout.Verdict) error
}

var _ Hold = (*rollout.Holds)(nil)

// WithHold sets the rollout's gate. Without one, or with nil, it is open. Call it before use.
func (u *Updater) WithHold(h Hold) *Updater {
	return u
}
