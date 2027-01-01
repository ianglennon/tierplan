// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy

import (
	"context"
	"errors"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/ingress/ingressstore"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// RolloutPort is the deployer as the rollout's coordinator asks it.
func (s *Service) RolloutPort() rollout.IngressPort { return rolloutPort{s} }

type rolloutPort struct{ s *Service }

func (p rolloutPort) Facts(ctx context.Context, envID string, kind rollout.Kind) (rollout.ServiceFacts, error) {
	return p.s.RolloutFacts(ctx, envID, kind)
}

// Wake takes a whole round: the loop has no pass of one environment alone.
func (p rolloutPort) Wake(string) { p.s.Wake() }

func (p rolloutPort) Standalone(ctx context.Context, envID string) (bool, error) {
	info, err := p.s.d.Envs.Info(ctx, envID)
	if err != nil {
		return false, err
	}
	return !info.Swarm, nil
}

func (p rolloutPort) LoopState(ctx context.Context, envID string, kind rollout.Kind, since time.Time) (rollout.LoopState, error) {
	state, err := p.s.d.Store.DeployState(ctx, envID)
	if err != nil {
		return "", err
	}
	// The loop passes over no environment whose ingress is off, the virtual IP's leg included.
	if !state.Enabled {
		return rollout.LoopOff, nil
	}
	at, class := state.EnsureAt, state.EnsureError
	if kind == rollout.KindKeepalived {
		cfg, err := p.s.d.Store.GetVIP(ctx, envID)
		if errors.Is(err, ingressstore.ErrVIPNotFound) {
			return rollout.LoopOff, nil
		}
		if err != nil {
			return "", err
		}
		if !cfg.Enabled {
			return rollout.LoopOff, nil
		}
		at, class = cfg.EnsureAt, cfg.EnsureError
	}
	switch {
	case state.Paused:
		return rollout.LoopBusy, nil
	case at.Before(since): // a pass that ended before says nothing of this part
		return rollout.LoopQuiet, nil
	}
	switch class {
	case EnsureOK:
		return rollout.LoopQuiet, nil
	case EnsureUnreachable:
		return rollout.LoopUnreachable, nil
	case EnsureLocked, EnsurePaused:
		return rollout.LoopBusy, nil
	case EnsurePrivilegedLost:
		return rollout.LoopNotAllowed, nil
	}
	if _, refused := p.s.readOnly.Load(envID); refused && class == EnsureWriteFailed {
		return rollout.LoopNotAllowed, nil
	}
	return rollout.LoopWriteFailed, nil
}

// noteWrite remembers whether the loop's last write to an environment was refused because the host is read-only, which its
// class does not say.
func (s *Service) noteWrite(envID string, err error) {
	if errors.Is(err, envs.ErrHostReadOnly) {
		s.readOnly.Store(envID, true)
		return
	}
	s.readOnly.Delete(envID)
}

func (p rolloutPort) Deploying(envID string) (bool, time.Time) {
	p.s.deploysMu.Lock()
	defer p.s.deploysMu.Unlock()
	d := p.s.deploys[envID]
	return d.running > 0, d.ended
}

// systemDeploy is what is known of the deploys of a standalone host's proxy: how many run, and when the last one ended.
type systemDeploy struct {
	running int
	ended   time.Time
}

// deploying notes that the proxy of a standalone host is being brought up, until the returned function is called.
func (s *Service) deploying(envID string) (ended func()) {
	s.deploysMu.Lock()
	defer s.deploysMu.Unlock()
	if s.deploys == nil {
		s.deploys = map[string]systemDeploy{}
	}
	d := s.deploys[envID]
	d.running++
	s.deploys[envID] = d
	return func() {
		s.deploysMu.Lock()
		defer s.deploysMu.Unlock()
		d := s.deploys[envID]
		d.running, d.ended = d.running-1, s.d.Clock.Now()
		s.deploys[envID] = d
	}
}

func (p rolloutPort) VIPVerdict(ctx context.Context, envID string, since time.Time) (rollout.VIPState, error) {
	return p.s.VIPVerdict(ctx, envID, since)
}

func (p rolloutPort) StandaloneImage(ctx context.Context, envID, nodeID string) (string, string, error) {
	read, cancel := context.WithTimeout(ctx, rolloutReadLimit)
	defer cancel()
	image, err := p.s.StandaloneImage(read, envID, nodeID)
	if err != nil {
		return "", "", p.s.rolloutReadError(ctx, envID, rollout.KindProxy, err)
	}
	return image.Reference, image.Digest, nil
}

// RollBackStandalone ends after rollBackLimit at the latest: the coordinator waits for it, and no admin can act before it
// has an answer.
func (p rolloutPort) RollBackStandalone(ctx context.Context, envID, nodeID, previous string) (rollout.Rollback, error) {
	limited, cancel := context.WithTimeout(ctx, p.s.rollBackTimeout)
	defer cancel()
	answer, err := p.s.RollBackStandalone(limited, envID, nodeID, previous)
	if limited.Err() != nil && ctx.Err() == nil && err != nil {
		p.s.log().Warn("the way back of a standalone proxy did not end in time", "environment", envID, "waited", p.s.rollBackTimeout)
		return rollout.RolledBackUnknown, nil
	}
	return answer, err
}
