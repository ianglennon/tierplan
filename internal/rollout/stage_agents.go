// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"time"
)

// agentStage is the driver of the agents.
type agentStage struct {
	agents AgentPort
	clock  Clock
	born   time.Time
}

func (d agentStage) PerHost(context.Context, string) (bool, error) { return false, nil }

func (d agentStage) Before(context.Context, part) (readiness, error) {
	return readiness{say: sayGo}, nil
}

func (d agentStage) Open(context.Context, part) error { return nil }

func (d agentStage) Look(context.Context, part) ([]observation, error) { return nil, nil }

func (d agentStage) PutBack(context.Context, part, bool) (Rollback, error) { return "", nil }
