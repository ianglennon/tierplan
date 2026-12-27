// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

var errDies = errors.New("the helper dies here")

// dieAt runs the helper and ends it the nth time it comes to the point.
func (s *scene) dieAt(point string, nth int) {
	s.t.Helper()
	o := s.options()
	seen := 0
	o.After = func(p string) error {
		if p == point {
			if seen++; seen == nth {
				return errDies
			}
		}
		return nil
	}
	if err := Run(testsupport.Context(s.t), o); !errors.Is(err, errDies) {
		s.t.Fatalf("the helper did not die at %q: %v\n%s", point, err, s.logs)
	}
}

// standing is what a helper that starts now finds.
func (s *scene) standing() (standing, error) {
	o := s.options()
	o.Timing = o.Timing.withDefaults()
	return (&run{Options: o, plan: s.plan}).resume(testsupport.Context(s.t))
}

// since are the writes of the engine after the first n, without their queries.
func (s *scene) since(n int) []string {
	out := []string{}
	for _, w := range s.writes()[n:] {
		path, _, _ := strings.Cut(w, "?")
		out = append(out, path)
	}
	return out
}

func TestResumeTable(t *testing.T) {
	type row struct {
		point string
		nth   int
		want  selfupdatewire.Step
		// written says that the result of this update is there.
		written bool
	}
	forward := map[string]row{
		"claim: nothing done":        {"journal claim", 1, selfupdatewire.StepRestartOff, false},
		"restart_off: not done":      {"before restart_off", 1, selfupdatewire.StepRestartOff, false},
		"restart_off: done":          {"after restart_off", 1, selfupdatewire.StepStopped, false},
		"stopped: not done":          {"before stopped", 1, selfupdatewire.StepStopped, false},
		"stopped: done":              {"after stopped", 1, selfupdatewire.StepRenamed, false},
		"renamed: not done":          {"before renamed", 1, selfupdatewire.StepRenamed, false},
		"renamed: done":              {"after renamed", 1, selfupdatewire.StepCreated, false},
		"created: not done":          {"before created", 1, selfupdatewire.StepCreated, false},
		"created: done":              {"after created", 1, selfupdatewire.StepConnected, false},
		"connected: half done":       {"after connected", 1, selfupdatewire.StepConnected, false},
		"connected: done":            {"after connected", 2, selfupdatewire.StepCompared, false},
		"compared: done":             {"journal compared", 1, selfupdatewire.StepCompared, false},
		"started: not done":          {"before started", 1, selfupdatewire.StepCompared, false},
		"started: done":              {"after started", 1, selfupdatewire.StepObserving, false},
		"observing":                  {"journal observing", 1, selfupdatewire.StepObserving, false},
		"updated: no result yet":     {"journal updated", 1, selfupdatewire.StepUpdated, false},
		"updated: the result is out": {"after updated", 1, selfupdatewire.StepUpdated, true},
	}
	back := map[string]row{
		"logs_saved":              {"journal logs_saved", 1, selfupdatewire.StepLogsSaved, false},
		"new_removed: not done":   {"before new_removed", 1, selfupdatewire.StepNewRemoved, false},
		"new_removed: half done":  {"after new_removed", 1, selfupdatewire.StepNewRemoved, false},
		"new_removed: done":       {"after new_removed", 2, selfupdatewire.StepNewRemoved, false},
		"db_restored: not done":   {"journal db_restored", 1, selfupdatewire.StepDBRestored, false},
		"db_restored: half done":  {"files remove the restored database", 1, selfupdatewire.StepDBRestored, false},
		"db_restored: done":       {"after db_restored", 1, selfupdatewire.StepDBRestored, false},
		"the result is written":   {"journal old_renamed", 1, selfupdatewire.StepOldRenamed, true},
		"old_renamed: done":       {"after old_renamed", 1, selfupdatewire.StepOldRenamed, true},
		"old_policy: done":        {"after old_policy", 1, selfupdatewire.StepOldRenamed, true},
		"old_started: done":       {"after old_started", 1, selfupdatewire.StepOldRenamed, true},
		"old_watched: not judged": {"journal old_watched", 1, selfupdatewire.StepOldRenamed, true},
	}
	check := func(t *testing.T, s *scene, c row) {
		t.Helper()
		s.dieAt(c.point, c.nth)
		at, err := s.standing()
		if err != nil || at.next != c.want || (at.res != nil) != c.written {
			t.Fatalf("next %q, a result %v, %v; want %q, %v\n%s", at.next, at.res != nil, err, c.want, c.written, s.logs)
		}
	}
	for name, c := range forward {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, threeNetworks)
			check(t, s, c)
			s.updated()
		})
	}
	for name, c := range back {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBroken(t, selfupdatewire.ReasonConfigDiffers, nil)
			check(t, b.scene, c)
			b.rolledBack(selfupdatewire.ReasonConfigDiffers)
		})
	}
	t.Run("claim: the server has it", func(t *testing.T) {
		s := newScene(t, nil)
		othersEnd["the server's claim"](s)
		if _, err := s.standing(); !errors.Is(err, errEnded) {
			t.Errorf("%v", err)
		}
	})
}

// A container that has stopped no longer shows the MAC address that somebody chose for it (D-60), so a helper that
// starts once the old server is stopped has it from the plan alone.
func TestResumeKeepsTheChosenMAC(t *testing.T) {
	for _, point := range []string{"after stopped", "after renamed"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			s := newScene(t, nil)
			s.dieAt(point, 1)
			if es := s.inspect(oldID).NetworkSettings.Networks["front"]; len(es.MacAddress) != 0 {
				t.Fatalf("the stopped server still shows the MAC address %s", es.MacAddress)
			}
			s.updated()
			if front := s.newContainer().NetworkingConfig.EndpointsConfig["front"]; front.MacAddress.String() != "02:aa:00:00:00:01" {
				t.Errorf("the create asks for the MAC address %q", front.MacAddress)
			}
		})
	}
}

func TestResumeWatchesAgain(t *testing.T) {
	// watching is a scene whose helper died in the watch over the new server.
	watching := func(t *testing.T, change func(*dockertest.FakeConfig, *selfupdatewire.Plan)) *scene {
		t.Helper()
		s := newScene(t, change)
		s.withDatabase()
		s.dieAt("after observing", 1)
		return s
	}
	newStarts := func(s *scene, n int) int {
		return len(slices.DeleteFunc(s.since(n), func(w string) bool { return !isNewStart(w) }))
	}
	t.Run("the engine has restarted", func(t *testing.T) {
		var down atomic.Bool
		s := watching(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
			cfg.ExecResults = func(string, []string) (int, string) {
				if down.Load() {
					return 1, ""
				}
				return 0, ""
			}
		})
		s.fake.RestartEngine()
		// Longer than the limit of the first window, and the server does not answer for a while: a new window.
		s.clock.Advance(time.Hour)
		down.Store(true)
		back := s.clock.Now().Add(100 * time.Second)
		s.clock.onPoll = func() {
			if !s.clock.Now().Before(back) {
				down.Store(false)
			}
		}
		n := len(s.writes())
		o := s.options()
		o.BootID = "boot-2"
		if err := Run(testsupport.Context(t), o); err != nil {
			t.Fatalf("%v\n%s", err, s.logs)
		}
		j := s.journal()
		if res, _ := s.result(); res.Outcome != selfupdatewire.OutcomeUpdated || j.ResumeStarts != 1 || j.BootID != "boot-2" {
			t.Errorf("result %+v, journal %+v\n%s", res, j, s.logs)
		}
		if newStarts(s, n) != 0 {
			t.Errorf("a server that runs was started: %q", s.since(n))
		}
	})
	t.Run("the new server does not run", func(t *testing.T) {
		s := watching(t, policyOnFailure)
		s.fake.Exit("tierplan", 0)
		n := len(s.writes())
		s.updated()
		if newStarts(s, n) != 1 || s.journal().ResumeStarts != 1 || s.state("tierplan") != "running" {
			t.Errorf("writes %q, journal %+v", s.since(n), s.journal())
		}
	})
	t.Run("three times, and the fourth is restarted", func(t *testing.T) {
		s := watching(t, nil)
		for i := 1; i <= 3; i++ {
			s.fake.RestartEngine()
			s.dieAt("after observing", 1)
			if got := s.journal().ResumeStarts; got != i {
				t.Fatalf("counted %d, want %d\n%s", got, i, s.logs)
			}
		}
		s.fake.RestartEngine()
		s.rolledBack(selfupdatewire.ReasonRestarted)
	})
	t.Run("the new server was removed", func(t *testing.T) {
		s := watching(t, nil)
		s.fake.Remove("tierplan")
		s.rolledBack(selfupdatewire.ReasonStateChanged)
	})
	t.Run("the policy restarted it meanwhile", func(t *testing.T) {
		s := watching(t, nil)
		s.fake.Exit("tierplan", 1)
		s.rolledBack(selfupdatewire.ReasonRestarted)
	})
}

func TestResumeStateChanged(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		point string
		do    func(s *scene, newID string)
		// writes are what the engine may be asked to change, without the new container's ID.
		writes []string
	}{
		"the old container is gone, the new one runs": {"journal observing", func(s *scene, _ string) { s.fake.Remove(oldID) },
			[]string{"stop", "update", "remove helper"}},
		"the old container is gone, there is no new one": {"after renamed", func(s *scene, _ string) { s.fake.Remove(oldID) },
			[]string{"remove helper"}},
		"the old container has another name": {"after stopped", func(s *scene, _ string) {
			if err := s.client.ContainerRename(ctx, oldID, "mine"); err != nil {
				s.t.Fatal(err)
			}
		}, []string{"remove helper"}},
		"another container has the name": {"after renamed", func(s *scene, _ string) {
			if _, _, err := s.client.ContainerCreate(ctx, "tierplan", &container.Config{Image: oldRef}, nil, nil); err != nil {
				s.t.Fatal(err)
			}
		}, []string{"remove helper"}},
		"the new one has another name": {"journal compared", func(s *scene, newID string) {
			if err := s.client.ContainerRename(ctx, newID, "mine"); err != nil {
				s.t.Fatal(err)
			}
		}, []string{"remove helper"}},
		"the new one runs another image": {"journal compared", nil, []string{"remove helper"}},
	} {
		t.Run(name, func(t *testing.T) {
			var another atomic.Bool
			s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
				onNew(cfg, func(d *container.InspectResponse) {
					if another.Load() {
						d.Image = oldImageID
					}
				})
			})
			s.dieAt(c.point, 1)
			newID := s.journal().NewContainerID
			if c.do != nil {
				c.do(s, newID)
			} else {
				another.Store(true)
			}
			n := len(s.writes())
			res := s.failed(selfupdatewire.ReasonStateChanged)
			if res.NothingChanged || res.DataRestored {
				t.Errorf("result %+v", res)
			}
			got := []string{}
			for _, w := range s.since(n) {
				if strings.HasPrefix(w, "DELETE ") && strings.HasSuffix(w, helperID) {
					got = append(got, "remove helper")
					continue
				}
				got = append(got, w[strings.LastIndex(w, "/")+1:])
				if strings.Contains(w, oldID) {
					t.Errorf("the old container was touched: %s", w)
				}
			}
			if !slices.Equal(got, c.writes) {
				t.Errorf("writes %q, want %q\n%s", s.since(n), c.writes, s.logs)
			}
		})
	}
}

func TestResumeForeignResult(t *testing.T) {
	const other = "0199b7c2-3333-7000-8000-000000000003"
	for name, claimed := range map[string]bool{"before a claim": false, "after its claim": true} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, nil)
			if claimed {
				s.dieAt("after restart_off", 1)
			}
			s.put(selfupdatewire.ResultFile, selfupdatewire.Result{
				V: 1, UpdateID: other, Outcome: selfupdatewire.OutcomeRolledBack, By: selfupdatewire.PartyHelper,
			})
			n, result := len(s.writes()), s.rawResult()
			if err := s.run(testsupport.Context(t)); err != nil {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			if got, want := s.since(n), []string{"DELETE /containers/" + helperID}; !slices.Equal(got, want) || s.rawResult() != result {
				t.Errorf("writes %q, result %s", got, s.rawResult())
			}
		})
	}
}

func TestResumeServersClaim(t *testing.T) {
	for name, point := range map[string]string{"before a claim": "", "after the helper's first steps": "after restart_off"} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, nil)
			if point != "" {
				s.dieAt(point, 1)
			}
			othersEnd["the server's claim"](s)
			n := len(s.writes())
			if err := s.run(testsupport.Context(t)); err != nil {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			if got, want := s.since(n), []string{"DELETE /containers/" + helperID}; !slices.Equal(got, want) {
				t.Errorf("writes %q", got)
			}
			if res, there := s.result(); there {
				t.Errorf("result %+v", res)
			}
		})
	}
}

func TestTwoHelpers(t *testing.T) {
	var h *held
	s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) { h = hold(cfg, "/stop") })
	defer h.release()
	ctx := testsupport.Context(t)
	done := make(chan error, 1)
	go func() { done <- s.run(ctx) }()
	testsupport.Await(t, "the first helper's stop", h.reached)

	writes, files := s.writes(), s.files()
	second := make(chan error, 1)
	go func() { second <- s.run(ctx) }()
	if err := testsupport.Await(t, "the second helper", second); !errors.Is(err, ErrAnotherHelper) {
		t.Fatalf("the second: %v", err)
	}
	if !slices.Equal(s.writes(), writes) || !slices.Equal(s.files(), files) {
		t.Errorf("the second helper changed something: %q", s.writes())
	}
	h.release()
	if err := testsupport.Await(t, "the first helper", done); err != nil {
		t.Fatalf("%v\n%s", err, s.logs)
	}
	if res, _ := s.result(); res.Outcome != selfupdatewire.OutcomeUpdated {
		t.Errorf("result %+v", res)
	}
}

// breaks has an engine that answers every call with 500 from the moment broken is set.
func breaks(broken *atomic.Bool) func(*dockertest.FakeConfig, *selfupdatewire.Plan) {
	return func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		cfg.WriteFault = func(string, string) dockertest.Fault {
			if broken.Load() {
				return dockertest.FaultStatus(500)
			}
			return dockertest.FaultNone
		}
		cfg.FailRead = func(string) string {
			if broken.Load() {
				return "the engine is broken"
			}
			return ""
		}
	}
}

func TestEngineErrors(t *testing.T) {
	// breaksAt runs the scene with an engine that breaks at the point, and returns when each change of kind was sent.
	breaksAt := func(t *testing.T, s *scene, broken *atomic.Bool, point, kind string) []time.Time {
		t.Helper()
		var sent []time.Time
		s.onWrite = func(write string) {
			if path, _, _ := strings.Cut(write, "?"); broken.Load() && strings.HasSuffix(path, "/"+kind) {
				sent = append(sent, s.clock.Now())
			}
		}
		o := s.options()
		o.After = func(p string) error {
			if p == point {
				broken.Store(true)
			}
			return nil
		}
		if err := Run(testsupport.Context(t), o); err == nil {
			t.Fatalf("the run ended well\n%s", s.logs)
		}
		return sent
	}
	growing := func(t *testing.T, sent []time.Time) {
		t.Helper()
		if len(sent) != changeTries {
			t.Fatalf("%d tries, want %d", len(sent), changeTries)
		}
		for i := 2; i < len(sent); i++ {
			if sent[i].Sub(sent[i-1]) <= sent[i-1].Sub(sent[i-2]) {
				t.Errorf("the pause does not grow: %v", sent)
			}
		}
	}
	for name, c := range map[string]struct {
		point, kind string
		reason      selfupdatewire.Reason
	}{
		"before the old server is stopped": {"after restart_off", "stop", selfupdatewire.ReasonStopFailed},
		"once the old server is stopped":   {"after stopped", "rename", selfupdatewire.ReasonRestoreFailed},
	} {
		t.Run(name, func(t *testing.T) {
			var broken atomic.Bool
			s := newScene(t, breaks(&broken))
			s.withDatabase()
			growing(t, breaksAt(t, s, &broken, c.point, c.kind))
			if res, _ := s.result(); res.Outcome != selfupdatewire.OutcomeFailed || res.Reason != c.reason {
				t.Errorf("result %+v\n%s", res, s.logs)
			}
			if n := len(s.writes()); n > 30 {
				t.Errorf("%d writes", n)
			}
		})
	}
	t.Run("a helper that is started again beside it", func(t *testing.T) {
		var broken atomic.Bool
		s := newScene(t, breaks(&broken))
		s.withDatabase()
		s.dieAt("after renamed", 1)
		broken.Store(true)
		if err := s.run(testsupport.Context(t)); err == nil {
			t.Fatal("the run ended well")
		}
		if res, _ := s.result(); res.Outcome != selfupdatewire.OutcomeFailed || res.Reason != selfupdatewire.ReasonRestoreFailed {
			t.Errorf("result %+v\n%s", res, s.logs)
		}
		if waited := s.clock.Now().Sub(sceneStart); waited > time.Hour {
			t.Errorf("given up after %s", waited)
		}
	})
	t.Run("only one kind of change is refused", func(t *testing.T) {
		b := newBroken(t, selfupdatewire.ReasonCreateFailed, nil)
		var sent []time.Time
		migrate := b.onWrite
		b.onWrite = func(write string) {
			migrate(write)
			if strings.Contains(write, "/containers/create") {
				sent = append(sent, b.clock.Now())
			}
		}
		b.rolledBack(selfupdatewire.ReasonCreateFailed)
		growing(t, sent)
	})
	t.Run("an answer that is lost", func(t *testing.T) {
		lost := map[string]bool{}
		s := newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			threeNetworks(cfg, plan)
			cfg.WriteFault = func(method, path string) dockertest.Fault {
				kind := method + path[strings.LastIndex(path, "/"):]
				if method == "DELETE" || strings.HasPrefix(path, "/exec/") || strings.HasSuffix(path, "/exec") || lost[kind] {
					return dockertest.FaultNone
				}
				lost[kind] = true
				return dockertest.FaultAfter
			}
		})
		s.updated()
		want := []string{"update", "stop", "rename", "create", "connect", "connect", "start", "remove container", "remove helper"}
		if got := s.verbs(); !slices.Equal(got, want) || len(lost) != 6 {
			t.Errorf("writes %q, %d answers lost\n%s", got, len(lost), s.logs)
		}
	})
}

// A helper that an earlier update left behind finds the plan of a later one, or none. It has no part in either.
func TestAnotherUpdatesHelper(t *testing.T) {
	const earlier = "0199b7c2-1111-7000-8000-000000000001"
	leftID := strings.Repeat("9", 64)
	beside := func(t *testing.T) *scene {
		t.Helper()
		return newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
			left := cfg.Containers[1]
			left.ID, left.Names = leftID, []string{"/" + updatehelper.NamePrefix + earlier}
			cfg.Containers = append(cfg.Containers, left)
		})
	}
	run := func(t *testing.T, s *scene) {
		t.Helper()
		before := s.files()
		o := s.options()
		o.UpdateID = earlier
		if err := Run(testsupport.Context(t), o); err != nil {
			t.Fatalf("%v\n%s", err, s.logs)
		}
		if got, want := s.writes(), []string{"DELETE /containers/" + leftID + "?force=1"}; !slices.Equal(got, want) {
			t.Errorf("writes %q, want %q", got, want)
		}
		if after := s.files(); !slices.Equal(after, before) {
			t.Errorf("the folder changed: %q, was %q", after, before)
		}
	}
	t.Run("the plan of a later update", func(t *testing.T) {
		s := beside(t)
		run(t, s)
		// The rightful helper carries it out.
		o := s.options()
		o.UpdateID = updateID
		if err := Run(testsupport.Context(t), o); err != nil {
			t.Fatalf("%v\n%s", err, s.logs)
		}
		if res, _ := s.result(); res.Outcome != selfupdatewire.OutcomeUpdated {
			t.Errorf("result %+v", res)
		}
	})
	t.Run("no plan", func(t *testing.T) {
		s := beside(t)
		if err := os.Remove(s.folder.Path(selfupdatewire.PlanFile)); err != nil {
			t.Fatal(err)
		}
		run(t, s)
	})
}
