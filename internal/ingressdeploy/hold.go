// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy

import (
	"context"
	"time"

	"github.com/ianglennon/tierplan/internal/rollout"
)

// claimReleaseTimeout bounds the giving back of a claim.
const claimReleaseTimeout = 10 * time.Second

// held asks the gate of a rollout about one part of an environment. It is the one way the plan of a pass and the write
// both ask, so that the gate never stands beside the write. live is the image the live service names, empty when there is
// no service, and wanted the one this server would write. leave says that this server's image is not to be written: the
// image of a live service waits, or, for a service that is missing, the way back of a failure is under way.
func (s *Service) held(ctx context.Context, envID string, kind rollout.Kind, live, wanted string) (v rollout.Verdict, leave bool) {
	if s.d.Hold == nil {
		return rollout.Verdict{}, false
	}
	v, err := s.d.Hold.Held(ctx, envID, kind, "")
	if err != nil {
		v = rollout.Verdict{Held: true} // what cannot be read is held (D-44); the gate has logged it
	}
	if live == "" {
		return v, v.GoingBack
	}
	return v, v.HeldFor(rollout.SameImage(live, wanted))
}

// claimWrite takes the one write of an "open once" verdict, right before a live service is written at version. Only a
// write that changes the image is claimed. ok false says that the write was taken before or the part has moved on, so
// nothing is written. giveBack is for a write that failed.
func (s *Service) claimWrite(ctx context.Context, v rollout.Verdict, version uint64, live, wanted string) (giveBack func(), ok bool, err error) {
	if !v.Once || live == wanted {
		return func() {}, true, nil
	}
	ok, err = s.d.Hold.Claim(ctx, v, version)
	if err != nil || !ok {
		return nil, false, err
	}
	return func() {
		// Also after a cancel: a claim that stayed would hold the part for a write that was not made.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimReleaseTimeout)
		defer cancel()
		if err := s.d.Hold.Release(ctx, v); err != nil {
			s.log().Warn("could not give back the claim of a write that failed", "error", err)
		}
	}, true, nil
}
