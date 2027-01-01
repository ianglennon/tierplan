// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy

import (
	"context"
	"errors"
	"time"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// claimReleaseTimeout bounds the giving back of a claim.
const claimReleaseTimeout = 10 * time.Second

// held asks the gate of a rollout about one part of an environment. It is the one way the plan of a pass and the write
// both ask, so that the gate never stands beside the write. live is the image the live service names, empty when there is
// no service, and wanted the one this server would write. leave says that this server's image is not to be written: the
// image of a live service waits, or, for a service that is missing, the way back of a failure is under way.
func (s *Service) held(ctx context.Context, envID string, kind rollout.Kind, live, wanted string) (v rollout.Verdict, leave bool) {
	v = s.ask(ctx, envID, kind, "")
	if live == "" {
		return v, v.GoingBack
	}
	return v, v.HeldFor(rollout.SameImage(live, wanted))
}

// ask is the gate's answer about one part, an open gate for a deployer that has none. nodeID names the host of a
// standalone environment and is empty for a swarm.
func (s *Service) ask(ctx context.Context, envID string, kind rollout.Kind, nodeID string) rollout.Verdict {
	if s.d.Hold == nil {
		return rollout.Verdict{}
	}
	v, err := s.d.Hold.Held(ctx, envID, kind, nodeID)
	if err != nil {
		return rollout.Verdict{Held: true} // what cannot be read is held (D-44); the gate has logged it
	}
	return v
}

// standaloneWant is what the proxy project of a standalone host is to name, with the gate's answer it was made under.
type standaloneWant struct {
	image   string
	verdict rollout.Verdict
	// kept says that image is the one the container already has, which a redeploy then pins to what it runs (keptPins).
	kept bool
	// leave says that a loop brings nothing up, whatever is missing: the way back of a failure is under way. An enable made
	// by hand brings image up all the same (D-04).
	leave bool
}

// wantedStandaloneImage is the one place that decides which image a standalone proxy should run now, from the gate's answer
// and the host as it was read. While the part is held and the container exists it is the reference the container has, so
// that the plan sees no difference, and else the image of the running server. A Compose project has no live settings to
// write onto, so only the image is held and the rest of the project is the running server's (D-43).
func (s *Service) wantedStandaloneImage(v rollout.Verdict, live standaloneLive) standaloneWant {
	w := standaloneWant{image: IngressImage(s.d.ServerVersion), verdict: v, leave: v.GoingBack}
	if kept := keptImage(live); kept != "" && v.HeldFor(rollout.SameImage(kept, w.image)) {
		w.image, w.kept = kept, true
	}
	return w
}

// keptImage is the reference a held standalone proxy keeps: the one its container's label holds, when that names an image
// of TierPlan's proxy repository, and else nothing (T-54-20). Only TierPlan's own container is read into live.
func keptImage(live standaloneLive) string {
	ref := live.image()
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil || named.Name() != ImageRepository {
		return ""
	}
	return ref
}

// claimStandalone takes the one write of an "open once" verdict before the project is brought up from live, as claimWrite
// does for a service. A host has no service index, so the claim records 0. A held part has no write to take: it waits, or
// its one write was taken, and what is missing is made all the same (D-04).
func (s *Service) claimStandalone(ctx context.Context, w standaloneWant, live standaloneLive) (giveBack func(), ok bool, err error) {
	if w.verdict.Held {
		return func() {}, true, nil
	}
	return s.claimWrite(ctx, w.verdict, 0, live.image(), w.image)
}

// refusedWrite reports whether err of a service write says that certainly nothing was changed: the swarm's or the agent's
// own refusal. Any other error leaves it open whether the write was taken, so its claim stays; a write that was not taken is
// then told by the service's version (rollout.Verdict.Unmade).
func refusedWrite(err error) bool {
	var rejected *dockerx.SpecRejectedError
	return errors.Is(err, dockerx.ErrServiceChanged) || errors.Is(err, dockerx.ErrServiceNotFound) ||
		errors.Is(err, dockerx.ErrServiceSpecInvalid) || errors.As(err, &rejected) || dockerx.IsPolicyDenied(err)
}

// claimWrite takes the one write of an "open once" verdict, right before a live service is written at version. Only a
// write that changes the image is claimed. ok false says that the write was taken before or the part has moved on, so
// nothing is written. giveBack is for a write that certainly was not made (refusedWrite). A claim that was taken at this
// very version is of a write that was never made: it is made now, under the same claim once that is confirmed, which then
// stays whatever comes of it, as the first one may still be on its way.
func (s *Service) claimWrite(ctx context.Context, v rollout.Verdict, version uint64, live, wanted string) (giveBack func(), ok bool, err error) {
	if !v.Once || live == wanted {
		return func() {}, true, nil
	}
	ok, err = s.d.Hold.Claim(ctx, v, version)
	if err != nil || !ok {
		return nil, false, err
	}
	if v.Unmade(version) {
		return func() {}, true, nil
	}
	return func() {
		// Also after a cancel: a claim that stayed would hold the part for a write that was not made.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimReleaseTimeout)
		defer cancel()
		if err := s.d.Hold.Release(ctx, v); err != nil {
			s.log().Warn("could not give back the claim of a write that was refused", "error", err)
		}
	}, true, nil
}
