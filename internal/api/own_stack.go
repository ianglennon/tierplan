// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// problemOwnStack is the type of the 409 an operation on the swarm stack or Compose project TierPlan runs in gets (D-55): a
// deploy of it from a page or a webhook replaces the server that runs it, without a snapshot and without a probation. It is
// the code an automatic deploy reads too. Reads, the draft and the git settings stay open: they change nothing that runs.
const problemOwnStack = "own_stack"

// The sentences of an own_stack refusal, by the kind of target the stack was made for.
const (
	ownStackMessage   = "This is the stack TierPlan itself runs in, so it isn't changed from here. To update TierPlan, open Settings > About. Nothing was changed."
	ownProjectMessage = "This is the compose project TierPlan itself runs in, so it isn't changed from here. To update TierPlan, open Settings > About. Nothing was changed."
)

// refuseOwnStack is the 409 own_stack for the stack TierPlan runs in, nil for any other and where the server does not know
// its own container. Every operation on a stack's engine asks it before anything is stored, and launchStackDeploy asks once
// more. A question the engine did not answer is that failure's answer, so the operation does not go on.
func refuseOwnStack(ctx context.Context, d StacksDeps, env *httpx.Env, st stackops.Stack) error {
	own, err := d.Self.Identity().OwnsStack(ctx, engineStackReads{d}, env.ID, st.Target, st.Name)
	switch {
	case err != nil:
		return targetProblem(d, env.ID, err)
	case !own:
		return nil
	case st.Target == stacks.TargetStandalone:
		return httpx.Problem(http.StatusConflict, problemOwnStack, ownProjectMessage)
	}
	return httpx.Problem(http.StatusConflict, problemOwnStack, ownStackMessage)
}

// engineStackReads answers selfid's questions from the engine itself: a change is never let through on what a cache holds.
type engineStackReads struct{ d StacksDeps }

// ServiceStack implements selfid.StackReads through a manager of the swarm.
func (r engineStackReads) ServiceStack(ctx context.Context, envID, serviceID string) (string, error) {
	if r.d.Clusters == nil {
		return "", errors.New("api: no cluster reader to ask the swarm with")
	}
	stack := ""
	err := r.d.Clusters.ClusterRead(ctx, envID, func(c *dockerx.Client) error {
		service, _, err := c.ServiceInspect(ctx, serviceID)
		if errors.Is(err, dockerx.ErrServiceNotFound) {
			return nil
		}
		stack = service.Stack
		return err
	})
	return stack, err
}

// ProjectContainers implements selfid.StackReads on the one host of a standalone environment.
func (r engineStackReads) ProjectContainers(ctx context.Context, envID, project string) ([]string, error) {
	node, err := r.d.ops().StandaloneNode(ctx, envID)
	if err != nil {
		return nil, err
	}
	var ids []string
	err = r.d.Aggregator.OnNode(ctx, envID, node, func(c *dockerx.Client) error {
		rows, err := c.ContainersWithLabel(ctx, stacks.LabelComposeProject, project)
		ids = ids[:0]
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		return err
	})
	return ids, err
}
