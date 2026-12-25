// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
)

// seenWrites records, for each write the daemon gets, how many changes of several steps were counted at that moment.
type seenWrites struct {
	mu     sync.Mutex
	f      *envFix
	counts []int
}

func (s *seenWrites) tune(c *dockertest.FakeConfig) {
	c.OnWrite = func(string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.counts = append(s.counts, s.f.inflight.Count())
	}
}

func (s *seenWrites) want(t *testing.T, writes int) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if want := slices.Repeat([]int{1}, writes); !slices.Equal(s.counts, want) {
		t.Errorf("changes counted at each write = %v, want %v", s.counts, want)
	}
	if n := s.f.inflight.Count(); n != 0 {
		t.Errorf("changes counted after the answer = %d, want none", n)
	}
}

// A rotation and a service written with its objects hold no lock and are no job, and are seen through when the browser
// goes away, so each counts as work in progress from its first write to its last (D-19).
func TestChangesOfSeveralStepsCountWhileTheyRun(t *testing.T) {
	t.Parallel()
	t.Run("rotate a secret", func(t *testing.T) {
		t.Parallel()
		seen := &seenWrites{}
		f, e := actionsEnv(t, func(c *dockertest.FakeConfig) { rotateObjects(c); seen.tune(c) }, rotateServices()...)
		seen.f = f
		if rec := f.rotateCall(t, e, "secrets", "sec-db", "rotate", rotateBody(rotateValue, "")); rec.code != http.StatusOK {
			t.Fatalf("rotate: %d %s", rec.code, rec.body)
		}
		seen.want(t, 3)
	})
	t.Run("rotate a config", func(t *testing.T) {
		t.Parallel()
		seen := &seenWrites{}
		f, e := actionsEnv(t, func(c *dockertest.FakeConfig) { rotateObjects(c); seen.tune(c) }, rotateServices()...)
		seen.f = f
		if rec := f.rotateCall(t, e, "configs", "cfg-app", "rotate", rotateBody("level=debug", "")); rec.code != http.StatusOK {
			t.Fatalf("rotate: %d %s", rec.code, rec.body)
		}
		seen.want(t, 3)
	})
	t.Run("create a service with its objects", func(t *testing.T) {
		t.Parallel()
		seen := &seenWrites{}
		f, e := actionsEnv(t, seen.tune, editableService(nil))
		seen.f = f
		admin := f.caller(t, e, "envadmin-1", "admin")
		if rec := admin.create(chatBody(t, refsStaged, stagedObjects())); rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		seen.want(t, 4)
	})
	t.Run("change a service and add its objects", func(t *testing.T) {
		t.Parallel()
		seen := &seenWrites{}
		f, e := actionsEnv(t, seen.tune, editableService(nil))
		seen.f = f
		admin := f.caller(t, e, "envadmin-1", "admin")
		_, body := admin.maskedSpec("svc-api", refsStaged)
		if rec := admin.apply("svc-api", withObjects(t, body, stagedObjects())); rec.Code != http.StatusAccepted {
			t.Fatalf("apply: %d %s", rec.Code, rec.Body)
		}
		seen.want(t, 4)
	})
}

// A drain that moves the virtual IP stops the holder's keepalived before it writes the node, so it counts from the
// handoff to the write (D-19).
func TestDrainWithAHandoffCountsWhileItRuns(t *testing.T) {
	t.Parallel()
	vip := &fakeVIP{holder: "node-4", result: ingressdeploy.VIPHandoff{Outcome: ingressdeploy.VIPHandoffMoved, Holder: "wrk-2", HolderNodeID: "node-5"}}
	f, e := naEnvVIP(t, vip)
	var during []int
	vip.atHandoff = func() { during = append(during, f.inflight.Count()) }

	if rec := f.setAvailability(t, e, "node-4", `{"availability":"drain","version":3}`); rec.code != http.StatusOK {
		t.Fatalf("drain: %d %s", rec.code, rec.body)
	}
	if !slices.Equal(during, []int{1}) {
		t.Errorf("changes counted during the handoff = %v, want [1]", during)
	}
	if n := f.inflight.Count(); n != 0 {
		t.Errorf("changes counted after the drain = %d, want none", n)
	}
}
