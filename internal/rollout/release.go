// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"fmt"
	"slices"
)

// A rollout that an admin ended holds nothing any more (D-50), and one that is done only what was skipped after a failure,
// which the gate goes on holding (D-16). But what does the updating would not look by itself: the loop of an environment
// waits for its next round, and the agent updater has no round at all and looks at an agent when it connects. A host that
// was away at its turn and came back while it was held, or that joined since, would wait for its next connection. So the
// coordinator tells them. It goes by the database like everything it does, so a process that started later tells them too.

// releaser is a driver that can tell what does its work to look at an environment again.
type releaser interface {
	release(envID string)
}

func (d ingressStage) release(envID string) { d.ingress.Wake(envID) }

func (d agentStage) release(envID string) { d.agents.Sweep(envID) }

// releaseClosed tells the writers about every environment, once for the run and process. What they send then, they
// send as without a rollout: once, and after that they wait as ever.
func (c *Coordinator) releaseClosed(ctx context.Context, run Run) error {
	if run.ID == c.released {
		return nil
	}
	envs, err := c.environments(ctx, run.ID)
	if err != nil {
		return err
	}
	// The one driver of the proxies and keepalived stands for both.
	for _, kind := range []Kind{KindProxy, KindAgent} {
		if d, ok := c.drivers[kind].(releaser); ok {
			for _, envID := range envs {
				d.release(envID)
			}
		}
	}
	c.released = run.ID
	return nil
}

// environments are those of the run's rows and those of the fleet as it is now: one that joined after the run stopped has
// no row, and was held like every part without one.
func (c *Coordinator) environments(ctx context.Context, runID string) ([]string, error) {
	rows, err := c.store.Rows(ctx, nil, runID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.EnvID)
	}
	if c.planner != nil {
		envs, err := c.planner.Fleet.Environments(ctx)
		if err != nil {
			return nil, fmt.Errorf("rollout: list the environments: %w", err)
		}
		for _, e := range envs {
			out = append(out, e.ID)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
