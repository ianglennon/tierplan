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

// ownStackNotice is what the description of a route that changes what a stack runs says of the refusal.
const ownStackNotice = "The swarm stack or Compose project TierPlan itself runs in is 409 own_stack and nothing is stored: it is not changed from TierPlan, which is updated in Settings > About. "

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

// own says whether the stack of that name is the one TierPlan runs in, for the flag of the lists and pages. It is judged from
// what they read anyway, so none of them calls an engine for it; what changes a stack asks the engine itself (refuseOwnStack).
// An environment that could not be read flags nothing.
func (r *stackReads) own(target stacks.Target, name string) bool {
	own, err := r.d.Self.Identity().OwnsStack(r.ctx, cachedStackReads{r}, r.envID, target, name)
	return err == nil && own
}

// markOwn gives a stack found on the engine the owner mark of TierPlan's own where the identity says that it is that one, so
// that the lists and its page say that it is not adoptable on an environment of any kind. An agent's mark stays.
func (r *stackReads) markOwn(u stackops.Discovered) stackops.Discovered {
	if u.Owner == "" && r.own(u.Target, u.Name) {
		u.Owner = stackops.OwnerTierPlan
	}
	return u
}

// adoptMarks are the marks an adoption of the stack name, and its check, are judged by: selfMarks, and on a swarm of any kind
// the own namespace where the swarm answers that it holds the own service under it (D-55). An adopted own stack would be a
// managed one that nothing can be done with, so the engine is asked, and a question it did not answer is that failure's
// answer. A Compose project needs no question: it is known by the own container, which selfMarks holds everywhere.
func (d StacksDeps) adoptMarks(ctx context.Context, envID, envKind string, target stacks.Target, name string) (stackops.SelfMarks, error) {
	marks := d.selfMarks(envKind)
	if target != stacks.TargetSwarm {
		return marks, nil
	}
	own, err := d.Self.Identity().OwnsStack(ctx, engineStackReads{d}, envID, target, name)
	if err != nil {
		return marks, targetProblem(d, envID, err)
	}
	if own {
		marks.Namespace = name
	}
	return marks, nil
}

// cachedStackReads answers selfid's questions from the caches the lists are made from, for the one environment of the reads.
type cachedStackReads struct{ r *stackReads }

// ServiceStack implements selfid.StackReads.
func (c cachedStackReads) ServiceStack(_ context.Context, _, serviceID string) (string, error) {
	h := c.r.heldOf(true)
	for _, s := range h.held.Services {
		if s.ID == serviceID {
			return s.Stack, h.err
		}
	}
	return "", h.err
}

// ProjectContainers implements selfid.StackReads.
func (c cachedStackReads) ProjectContainers(_ context.Context, _, project string) ([]string, error) {
	h := c.r.heldOf(false)
	var ids []string
	for _, row := range h.held.Containers {
		if row.Labels[stacks.LabelComposeProject] == project {
			ids = append(ids, row.ID)
		}
	}
	return ids, h.err
}
