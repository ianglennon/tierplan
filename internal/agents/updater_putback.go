// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/wire"
)

// ErrImageRefused means the image is not one an agent can be sent: it is not of the agent's repository, or names
// neither a tag nor a digest.
var ErrImageRefused = errors.New("agents: the image is not the agent's with a tag or a digest")

// PutBack sends the agents of a swarm, or the agent of one standalone host, back to image, the one the rollout recorded
// before it changed anything; version is the one the agents had then (D-40). nodeID names a standalone host's agent and
// is not looked at for a swarm, whose one message goes through a manager's agent. It is the same frozen update message
// as forward, so every agent of 0.x understands it, and an agent's own check of the image and its host's refusal of
// self-update hold as they do forward (D-41).
//
// It asks no gate and keeps no memory that would stop or repeat it: the caller has recorded the failure and claimed the
// way back before. An update that is still pending is dropped from the tracking, and this one is finished when the
// agents run exactly version.
//
// An error says that nothing was sent, and is rollout.ErrNotSent: the caller may give its claim back. ErrNoManager and
// ErrAgentOffline can pass by themselves; ErrSelfUpdateOff and ErrImageRefused cannot, and are rollout.ErrRefused too.
// With no error the message was sent or may have been.
func (u *Updater) PutBack(ctx context.Context, envID, nodeID, image, version string) error {
	if err := u.putBack(ctx, envID, nodeID, image, version); err != nil {
		return fmt.Errorf("agents: put the agents of environment %s back: %w: %w", envID, rollout.ErrNotSent, err)
	}
	return nil
}

// putBack is PutBack; every error it returns was made before anything was written.
func (u *Updater) putBack(ctx context.Context, envID, nodeID, image, version string) error {
	if !agentImageRef(image) {
		return fmt.Errorf("%w: %w", rollout.ErrRefused, ErrImageRefused)
	}
	connected := u.hub.Connected(envID)
	swarm, err := u.swarmEnvironment(ctx, envID, connected)
	if err != nil {
		return err
	}
	var via Agent
	var members []Agent
	if swarm {
		var ok bool
		if via, ok = u.pickManager(envID, connected); !ok {
			return ErrNoManager
		}
		members = connected
	} else {
		i := slices.IndexFunc(connected, func(a Agent) bool { return a.ID == nodeID })
		if i < 0 {
			return ErrAgentOffline
		}
		via, members = connected[i], connected[i:i+1]
	}
	if !via.SelfUpdate {
		return fmt.Errorf("%w: %w", rollout.ErrRefused, ErrSelfUpdateOff)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p := newPending(rbac.System(updateActor).AuditActor(), "", "", modeRollback, image, via, swarm)
	p.back = strings.TrimPrefix(version, "v")
	// An agent that runs the version already does not connect again for this.
	members = slices.DeleteFunc(slices.Clone(members), func(a Agent) bool { return p.reached(a.Version) })
	return u.send(p, members)
}

// agentImageRef reports whether image is one an agent takes: of the agent's repository, with a tag, a digest or both.
// A bare repository would mean :latest. The agent checks the same again.
func agentImageRef(image string) bool {
	if len(image) > wire.MaxImageLen {
		return false
	}
	ref, err := reference.ParseNormalizedNamed(image)
	return err == nil && !reference.IsNameOnly(ref) && ref.Name() == ImageRepository
}
