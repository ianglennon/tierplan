// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The writes of an update of a service whose new version fails, in their order.
const (
	scaleWrite = 2
	backWrite  = 3
)

// failingWrites is a scene whose new version exits, where the engine answers the writes of the service from the nth on
// with status for as long as broken says so.
func failingWrites(t *testing.T, n int, status int, only bool) (s *serviceScene, broken *atomic.Bool) {
	t.Helper()
	broken = &atomic.Bool{}
	broken.Store(true)
	var seen atomic.Int32
	s = newServiceScene(t, func(set serviceSetup) {
		exits(set)
		set.cfg.WriteFault = func(_, path string) dockertest.Fault {
			if !strings.HasSuffix(path, "/services/"+svcID+"/update") {
				return dockertest.FaultNone
			}
			at := int(seen.Add(1))
			if at < n || only && at != n || !broken.Load() {
				return dockertest.FaultNone
			}
			return dockertest.FaultStatus(status)
		}
	})
	return s, broken
}

// rolledBack asks that the run ends with the old server back and the data restored.
func (s *serviceScene) rolledBack(err error) selfupdatewire.Result {
	s.t.Helper()
	if err == nil {
		s.t.Fatalf("the update worked\n%s", s.logs)
	}
	res := s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
	if !res.DataRestored || s.replicas() != 1 || res.SettingsNotRestored {
		s.t.Errorf("%d replicas, result %+v\n%s", s.replicas(), res, s.logs)
	}
	return res
}

// One write of the way back that fails is made again (A-WR-01).
func TestServiceWayBackWriteFailsOnce(t *testing.T) {
	for name, write := range map[string]int{"the scale to 0": scaleWrite, "the old image": backWrite} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := failingWrites(t, write, http.StatusInternalServerError, true)

			s.rolledBack(s.run(testsupport.Context(t)))
		})
	}
}

// A write of the way back that goes on failing for a reason that may pass ends the run with no result that stands: the
// helper is not removed, and the one that is started again goes on. TierPlan is never left without a replica with a
// final result because of it.
func TestServiceWayBackWriteGoesOnFailing(t *testing.T) {
	for name, write := range map[string]int{"the scale to 0": scaleWrite, "the old image": backWrite} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, broken := failingWrites(t, write, http.StatusInternalServerError, false)

			if err := s.run(testsupport.Context(t)); err == nil {
				t.Fatalf("the update worked\n%s", s.logs)
			}

			if res, there := s.result(); there && res.Outcome != selfupdatewire.OutcomeRolledBack {
				t.Fatalf("a final result while the write fails: %+v\n%s", res, s.logs)
			}
			if s.state(helperID) == "" {
				t.Fatalf("the helper removed itself\n%s", s.logs)
			}
			broken.Store(false)
			s.rolledBack(s.runOn(""))
		})
	}
}

// A write that swarm refuses for a reason that does not go away is not tried for ever. The update ends, and says that
// TierPlan couldn't change its service: not that the data could not be put back, nor that the old server did not
// answer, which was never started.
func TestServiceWayBackWriteRefusedForGood(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
		t.Run("the scale to 0, "+http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			s, _ := failingWrites(t, scaleWrite, status, false)

			if err := s.run(testsupport.Context(t)); err == nil {
				t.Fatalf("the update worked\n%s", s.logs)
			}

			res := s.ended(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonCreateFailed)
			if res.DataRestored || res.NothingChanged || res.Snapshot == "" || s.replicas() != 1 {
				t.Errorf("%d replicas, result %+v\n%s", s.replicas(), res, s.logs)
			}
			if strings.Contains(s.logs.String(), "Leave the service without a replica") {
				t.Errorf("the log says to leave a service without a replica that has one\n%s", s.logs)
			}
		})
		t.Run("the old image, "+http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			s, _ := failingWrites(t, backWrite, status, false)

			if err := s.run(testsupport.Context(t)); err == nil {
				t.Fatalf("the update worked\n%s", s.logs)
			}

			res := s.ended(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonCreateFailed)
			if !res.DataRestored || s.replicas() != 0 || s.state(helperID) != "" {
				t.Errorf("%d replicas, result %+v\n%s", s.replicas(), res, s.logs)
			}
			if !strings.Contains(s.logs.String(), "docker service update --replicas 1") {
				t.Errorf("the log does not say how to start the old server\n%s", s.logs)
			}
		})
	}
}

// What cannot be read while the server is waited out, for a reason that may pass, is no more a final result than a
// write that fails.
func TestServiceWayBackReadGoesOnFailing(t *testing.T) {
	var broken atomic.Bool
	var s *serviceScene
	s = newServiceScene(t, func(set serviceSetup) {
		exits(set)
		set.cfg.FailRead = func(path string) string {
			if broken.Load() && strings.HasPrefix(path, "/tasks") {
				return "the daemon is unwell"
			}
			return ""
		}
	})
	s.at("journal "+string(selfupdatewire.StepNewRemoved), func() { broken.Store(true) })

	if err := s.run(testsupport.Context(t)); err == nil {
		t.Fatalf("the update worked\n%s", s.logs)
	}

	if res, there := s.result(); there {
		t.Fatalf("a result while the tasks cannot be read: %+v\n%s", res, s.logs)
	}
	broken.Store(false)
	s.rolledBack(s.runOn(""))
}

// A service that is removed while the data is half put back leaves no server that could run: the move is finished. A
// manager refuses the list of the tasks of a removed service, which is no task of it (A-WR-02).
func TestServiceRemovedWithTheDataHalfPutBack(t *testing.T) {
	s := newServiceScene(t, exits)
	s.cut("", func(step string) bool { return strings.HasPrefix(step, "files ") })
	if err := s.client.ServiceRemove(testsupport.Context(t), svcID); err != nil {
		t.Fatal(err)
	}

	if err := s.runOn(""); err == nil {
		t.Fatalf("the update worked\n%s", s.logs)
	}

	res := s.ended(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStateChanged)
	rows, version := s.database()
	if !res.DataRestored || version != 1 || len(rows) != 1 {
		t.Errorf("result %+v, the database has schema %d and %q\n%s", res, version, rows, s.logs)
	}
}
