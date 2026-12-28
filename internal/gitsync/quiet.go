// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package gitsync

import "context"

// Quiet waits until no check runs and no trigger has a check still to come, the automatic deploys that follow the checks
// included: a deploy that a check starts has been handed to the Deployer, or given up, before the check is over. It
// answers nil then, at once when nothing runs, and ctx's error when ctx ends first, which touches none of the work.
//
// An update of TierPlan calls it once the router's gate is closed (SELF-08, D-54), and before job starts are held: a
// webhook's check runs apart from its request, so the gate does not see it, and its deploy would be lost in the closing.
// It is unlike Shutdown, which cannot be undone: Quiet stops nothing and refuses nothing, so a server whose update comes
// to nothing goes on as before. That also means work may begin again once it has returned: the gate keeps new webhooks
// out, but the poller may still begin a check, whose deploy the job hub then refuses, and a later check finds it again.
func (s *Service) Quiet(ctx context.Context) error {
	s.mu.Lock()
	if s.idleLocked() {
		s.mu.Unlock()
		return nil
	}
	if s.quiet == nil {
		s.quiet = make(chan struct{})
	}
	quiet := s.quiet
	s.mu.Unlock()
	select {
	case <-quiet:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// idleLocked says whether no check and no trigger runs. Both are asked for: between a triggered check and its trailing
// one only the trigger is there.
func (s *Service) idleLocked() bool { return len(s.checking) == 0 && len(s.triggers) == 0 }

// wakeQuietLocked lets the callers of Quiet go once nothing runs. It is called with mu held by whatever takes an entry
// out of checking or triggers.
func (s *Service) wakeQuietLocked() {
	if s.quiet != nil && s.idleLocked() {
		close(s.quiet)
		s.quiet = nil
	}
}
