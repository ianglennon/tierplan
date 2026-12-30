// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// EngineReader is the way to an environment's engines for reading what the agents run.
type EngineReader interface {
	// ClusterRead runs a read-only fn on a manager.
	ClusterRead(ctx context.Context, envID string, fn func(*dockerx.Client) error) error
	// OnNode runs a read-only fn on one node, named by its agent ID.
	OnNode(ctx context.Context, envID, nodeID string, fn func(*dockerx.Client) error) error
}

// WithEngine sets the way to the engines. Call it before use.
func (u *Updater) WithEngine(e EngineReader) *Updater {
	u.engine = e
	return u
}

// AgentFacts is what a rollout reads of the agents of an environment.
func (u *Updater) AgentFacts(context.Context, string) (rollout.AgentFacts, error) {
	return rollout.AgentFacts{}, nil
}
