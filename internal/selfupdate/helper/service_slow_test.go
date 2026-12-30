// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// faultOnWrite gives the nth write of the service the fault, and every other write none.
func faultOnWrite(n int, fault dockertest.Fault) func(serviceSetup) {
	var seen atomic.Int32
	return func(set serviceSetup) {
		set.cfg.WriteFault = func(_, path string) dockertest.Fault {
			if strings.HasSuffix(path, "/services/"+svcID+"/update") && int(seen.Add(1)) == n {
				return fault
			}
			return dockertest.FaultNone
		}
	}
}

// A write whose answer does not come within the client's own limit is one the engine gave no answer to, like one that
// does not return within the helper's: the next look tells whether it was taken (A-CR-01). The helper's clock does not
// move meanwhile, so only the client's limit ends the call.
func TestServiceWriteOverTheClientsLimit(t *testing.T) {
	held := func(before bool) (dockertest.Fault, func()) {
		let := make(chan struct{})
		hold := func() { <-let }
		if before {
			return dockertest.FaultBeforeHeld(hold), func() { close(let) }
		}
		return dockertest.FaultAfterHeld(hold), func() { close(let) }
	}
	for name, tc := range map[string]struct {
		write  int
		before bool
		fails  bool
	}{
		"the switch, taken":             {write: 1},
		"the switch, not taken":         {write: 1, before: true},
		"the scale to 0, taken":         {write: 2, fails: true},
		"the old image, not taken":      {write: 3, before: true, fails: true},
		"the owner's settings, dropped": {write: 3, before: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fault, release := held(tc.before)
			s := newServiceScene(t, func(set serviceSetup) {
				if tc.fails {
					exits(set)
				}
				faultOnWrite(tc.write, fault)(set)
			})
			t.Cleanup(release)
			// wall-clock: the held write never answers, and every other answers at once
			dockerx.LimitServiceSpecUpdate(s.client, 2*time.Second)

			if !tc.fails {
				s.updated()
				return
			}
			if err := s.run(testsupport.Context(t)); err == nil {
				t.Fatalf("the update worked\n%s", s.logs)
			}
			res := s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
			if s.replicas() != 1 || res.SettingsNotRestored {
				t.Errorf("%d replicas, result %+v\n%s", s.replicas(), res, s.logs)
			}
		})
	}
}
