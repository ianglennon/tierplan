// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A helper that starts on a half-done update of a service says what is left from the result, from the journal's step
// and from what swarm shows: the journal says what was about to be done, swarm what was done. These tests hold that
// reading, step by step. crash_service_test.go cuts the helper off everywhere.

// standing is what a helper that starts now finds.
func (s *serviceScene) standing() (standing, error) {
	o := s.options()
	o.Timing = o.Timing.withDefaults()
	return (&run{Options: o, plan: s.plan}).resume(testsupport.Context(s.t))
}

// atPoint is a cut at the first time the run comes to the point.
func atPoint(point string) func(*serviceScene) func(string) bool {
	return func(*serviceScene) func(string) bool { return func(step string) bool { return step == point } }
}

// atPointWhen is a cut at the point, once when says so too.
func atPointWhen(point string, when func(*serviceScene) bool) func(*serviceScene) func(string) bool {
	return func(s *serviceScene) func(string) bool {
		return func(step string) bool { return step == point && when(s) }
	}
}

// replicasAre is how many replicas the service has now, without failing a test from a goroutine that is not its own.
func replicasAre(n uint64) func(*serviceScene) bool {
	return func(s *serviceScene) bool { return s.replicas() == n }
}

// ownersAgain says that the service has its owner's update settings.
func ownersAgain(s *serviceScene) bool { return reflect.DeepEqual(s.settings(), &ownersSettings) }

func TestServiceResumeTable(t *testing.T) {
	type row struct {
		// back makes the new server exit, so that the update goes back.
		back bool
		// cut is where the first helper ends.
		cut func(*serviceScene) func(string) bool
		// reboot says that the host starts again before the helper does.
		reboot bool
		want   selfupdatewire.Step
		// written says that the result of this update is there.
		written bool
		// writes is how many writes of the service the next helper sends.
		writes int
	}
	watching := func(s *serviceScene) bool { return s.journal().NewContainerID != "" }
	for name, c := range map[string]row{
		"claim, nothing written: write forward": {cut: atPoint("journal claim"), want: selfupdatewire.StepClaim, writes: 2},
		"started, and the spec as it was: write forward": {
			cut: atPoint("before started"), want: selfupdatewire.StepStarted, writes: 2,
		},
		"started, and forward already: watch": {cut: atPoint("after started"), want: selfupdatewire.StepObserving, writes: 1},
		"observing: watch":                    {cut: atPoint("journal observing"), want: selfupdatewire.StepObserving, writes: 1},
		"observing, the task gone after a reboot: wait for the next one": {
			cut: atPointWhen("journal observing", watching), reboot: true, want: selfupdatewire.StepObserving, writes: 1,
		},
		"started, and a reboot before the new task was seen: wait for the next one": {
			cut: atPoint("after started"), reboot: true, want: selfupdatewire.StepObserving, writes: 1,
		},
		"updated, no result yet: the result": {cut: atPoint("journal updated"), want: selfupdatewire.StepUpdated, writes: 1},
		"a result updated, and the settings not back: the settings": {
			cut: atPoint("before updated"), want: selfupdatewire.StepUpdated, written: true, writes: 1,
		},
		"a result updated, and the settings back: nothing": {
			cut: atPoint("after updated"), want: selfupdatewire.StepUpdated, written: true,
		},
		"logs_saved, and forward: to zero": {
			back: true, cut: atPoint("journal logs_saved"), want: selfupdatewire.StepNewRemoved, writes: 3,
		},
		"new_removed, and forward: to zero": {
			back: true, cut: atPoint("before new_removed"), want: selfupdatewire.StepNewRemoved, writes: 3,
		},
		"new_removed, and zero: the files": {
			back: true, cut: atPoint("after new_removed"), want: selfupdatewire.StepDBRestored, writes: 2,
		},
		"db_restored, the files not moved: the files": {
			back: true, cut: atPoint("journal db_restored"), want: selfupdatewire.StepDBRestored, writes: 2,
		},
		"db_restored, and zero: old image": {
			back: true, cut: atPoint("after db_restored"), want: selfupdatewire.StepDBRestored, writes: 2,
		},
		"a result rolled_back, and zero: old image and one replica": {
			back: true, cut: atPointWhen("journal old_started", replicasAre(0)), want: selfupdatewire.StepOldStarted,
			written: true, writes: 2,
		},
		"old_started, and back: watch the old one": {
			back: true, cut: atPoint("after old_started"), want: selfupdatewire.StepOldWatched, written: true, writes: 1,
		},
		"old_watched: watch the old one": {
			back: true, cut: atPoint("journal old_watched"), want: selfupdatewire.StepOldWatched, written: true, writes: 1,
		},
		"old_watched, the settings back: nothing to write": {
			back: true, cut: atPointWhen("after old_watched", ownersAgain), want: selfupdatewire.StepOldWatched, written: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			alter := func(serviceSetup) {}
			if c.back {
				alter = exits
			}
			s := newServiceScene(t, alter)
			s.cut("boot-1", c.cut(s))
			watched, boot := s.journal().NewContainerID, "boot-1"
			if c.reboot {
				s.fake.RestartEngine()
				s.swarmActs()
				boot = "boot-2"
			}
			at, err := s.standing()
			if err != nil || at.next != c.want || (at.res != nil) != c.written || at.changed != nil || at.unread != nil {
				t.Fatalf("next %q, a result %v, changed %v, unread %v, %v; want %q, %v\n%s",
					at.next, at.res != nil, at.changed, at.unread, err, c.want, c.written, s.logs)
			}
			sent := s.helperWrites()
			err = s.runOn(boot)
			if (err != nil) != c.back {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			if got := s.helperWrites() - sent; got != c.writes {
				t.Errorf("%d writes of the service, want %d\n%s", got, c.writes, s.logs)
			}
			if c.back {
				s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
			} else {
				s.ended(selfupdatewire.OutcomeUpdated, "")
			}
			if c.reboot && s.journal().NewContainerID == watched {
				t.Error("the watch was not of a task made since the reboot")
			}
		})
	}
}

// redeploy is a docker stack deploy of a file that says spec: the whole spec is replaced by it.
func (s *serviceScene) redeploy(spec json.RawMessage) {
	s.t.Helper()
	_, raw, err := s.client.ServiceInspect(testsupport.Context(s.t), svcID)
	if err != nil {
		s.t.Fatal(err)
	}
	var doc struct{ Version struct{ Index uint64 } }
	if err := json.Unmarshal(raw, &doc); err != nil {
		s.t.Fatal(err)
	}
	if err := s.client.ServiceSpecUpdate(testsupport.Context(s.t), svcID, doc.Version.Index, spec); err != nil {
		s.t.Fatal(err)
	}
}

// scaledTo is docker service scale by somebody else.
func scaledTo(n uint64) func(map[string]any) {
	return func(spec map[string]any) {
		spec["Mode"] = map[string]any{"Replicated": map[string]any{"Replicas": n}}
	}
}

func TestServiceResumeForeign(t *testing.T) {
	type row struct {
		back bool
		cut  func(*serviceScene) func(string) bool
		// change is what somebody else does while the helper is away, and original the stack deployed as it was.
		change   func(map[string]any)
		original bool
		// restored says that the data is put back, final that the update had its result and keeps it, and unsent that the
		// helper had not begun to write.
		restored, final, unsent bool
	}
	rows := map[string]row{
		"the stack as it was, after the switch": {cut: atPoint("after started"), original: true},
		"the stack as it was, in the watch":     {cut: atPoint("journal observing"), original: true},
		"scaled up again after the scale to 0":  {back: true, cut: atPoint("after new_removed"), change: scaledTo(1)},
		"scaled up again before the files":      {back: true, cut: atPoint("journal db_restored"), change: scaledTo(1)},
		"scaled up again after the files":       {back: true, cut: atPoint("after db_restored"), change: scaledTo(1), restored: true},
		"scaled to 0 again after the old image": {back: true, cut: atPoint("after old_started"), change: scaledTo(0), restored: true},
	}
	// Each step with a spec that is none of the update's.
	for name, c := range map[string]row{
		"claim":       {cut: atPoint("journal claim"), unsent: true},
		"started":     {cut: atPoint("before started")},
		"the switch":  {cut: atPoint("after started")},
		"observing":   {cut: atPoint("journal observing")},
		"updated":     {cut: atPoint("journal updated")},
		"logs_saved":  {back: true, cut: atPoint("journal logs_saved")},
		"new_removed": {back: true, cut: atPoint("before new_removed")},
		"zero":        {back: true, cut: atPoint("after new_removed")},
		"db_restored": {back: true, cut: atPoint("journal db_restored")},
		"the files":   {back: true, cut: atPoint("after db_restored"), restored: true},
		"old_started": {back: true, cut: atPoint("journal old_started"), restored: true},
		"old_watched": {back: true, cut: atPoint("journal old_watched"), restored: true},
		"a result updated": {
			cut: atPoint("before updated"), final: true,
		},
	} {
		c.change = anotherImage
		rows["another image, "+name] = c
	}
	for name, c := range rows {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			alter := func(serviceSetup) {}
			if c.back {
				alter = exits
			}
			s := newServiceScene(t, alter)
			original, snapshot := s.spec(), s.dataFiles()[2]
			s.cut("", c.cut(s))
			if c.original {
				s.redeploy(original)
			} else {
				s.elsewise(c.change)
			}
			theirs, sent, data := s.spec(), s.helperWrites(), s.dataFiles()
			err := s.runOn("")

			if !svcspec.Same(theirs, s.spec()) || s.helperWrites() != sent {
				t.Errorf("the other change was written over: %d writes\n%s", s.helperWrites()-sent, s.logs)
			}
			var res selfupdatewire.Result
			switch {
			case c.final:
				if err != nil {
					t.Fatalf("%v\n%s", err, s.logs)
				}
				res = s.ended(selfupdatewire.OutcomeUpdated, "")
				if !res.SettingsNotRestored {
					t.Error("the result does not say that the settings were left behind")
				}
			default:
				if err == nil {
					t.Fatalf("the update passed\n%s", s.logs)
				}
				res = s.ended(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStateChanged)
			}
			got := s.dataFiles()
			switch {
			case c.restored:
				if !res.DataRestored || got[0] != snapshot || got[2] != "" {
					t.Errorf("the data is not the snapshot: restored %t\n%s", res.DataRestored, s.logs)
				}
			default:
				if res.DataRestored || got != data || got[2] != snapshot {
					t.Errorf("a file was touched: restored %t\n%s", res.DataRestored, s.logs)
				}
				if !c.final && (res.NothingChanged != c.unsent || (res.Snapshot == s.plan.Snapshot) == c.unsent) {
					t.Errorf("result %+v", res)
				}
			}
			if w := s.writes(); w[len(w)-1] != removeOwn {
				t.Errorf("the helper is still there: %q", last(w))
			}
		})
	}
}

func TestServiceResumeWatchesAgain(t *testing.T) {
	inTheSoak := func(s *serviceScene) bool { return s.journal().NewContainerID != "" }
	t.Run("a new first look and a new soak", func(t *testing.T) {
		s := newServiceScene(t, nil)
		s.cut("", atPointWhen("after observing", inTheSoak)(s))
		// Longer than the limits of the first window.
		s.clock.Advance(20 * time.Minute)
		from := s.clock.Now()
		s.updated()
		if got := s.journal().ResumeStarts; got != 1 {
			t.Errorf("counted %d", got)
		}
		if res, _ := s.result(); res.FinishedAt.Sub(from) < Soak {
			t.Errorf("done after %s", res.FinishedAt.Sub(from))
		}
		if n := len(s.started()); n != 1 {
			t.Errorf("%d servers were started", n)
		}
	})
	t.Run("after the switch, without a word of the watch in the journal", func(t *testing.T) {
		s := newServiceScene(t, nil)
		s.cut("", func(step string) bool { return step == "after started" })
		s.cut("", func(step string) bool { return step == "journal observing" })
		if got := s.journal().Step; got != selfupdatewire.StepObserving {
			t.Errorf("the journal says %s", got)
		}
		s.updated()
	})
	t.Run("too often", func(t *testing.T) {
		s := newServiceScene(t, nil)
		s.cut("", atPointWhen("journal observing", inTheSoak)(s))
		for i := 1; i <= maxResumes; i++ {
			s.cut("", func(step string) bool { return strings.HasSuffix(step, "observing") && s.journal().ResumeStarts == i })
			if got := s.journal().ResumeStarts; got != i {
				t.Fatalf("counted %d, want %d\n%s", got, i, s.logs)
			}
		}
		s.fails(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonRestarted)
	})
}

// An engine that is away, and a swarm without a leader, at the first look of a helper that is started again: it decides
// nothing, ends, and goes on when it is started once more.
func TestServiceResumeAway(t *testing.T) {
	outages := map[string]struct{ lose, back func(*serviceScene) }{
		"the engine is away": {
			lose: func(s *serviceScene) { s.fake.Stop() }, back: func(s *serviceScene) { s.fake.Restart(s.t) },
		},
		"the swarm has no leader": {
			lose: func(s *serviceScene) { s.fake.LoseQuorum() }, back: func(s *serviceScene) { s.fake.RegainQuorum() },
		},
	}
	for name, c := range map[string]struct {
		back bool
		cut  func(*serviceScene) func(string) bool
	}{
		"claim":                {cut: atPoint("journal claim")},
		"after the switch":     {cut: atPoint("after started")},
		"observing":            {cut: atPoint("journal observing")},
		"updated":              {cut: atPoint("journal updated")},
		"a result updated":     {cut: atPoint("before updated")},
		"logs_saved":           {back: true, cut: atPoint("journal logs_saved")},
		"zero":                 {back: true, cut: atPoint("after new_removed")},
		"db_restored":          {back: true, cut: atPoint("after db_restored")},
		"a result rolled_back": {back: true, cut: atPoint("journal old_started")},
		"old_watched":          {back: true, cut: atPoint("journal old_watched")},
	} {
		for how, outage := range outages {
			t.Run(name+", "+how, func(t *testing.T) {
				t.Parallel()
				alter := func(serviceSetup) {}
				if c.back {
					alter = exits
				}
				s := newServiceScene(t, alter)
				s.cut("", c.cut(s))
				before, result := s.writes(), s.files()
				outage.lose(s)
				from := s.clock.Now()
				if err := s.runOn(""); !errors.Is(err, errEngineAway) {
					t.Fatalf("%v\n%s", err, s.logs)
				}
				if waited := s.elapsed(from); waited < answerLimit || waited > 2*answerLimit {
					t.Errorf("given up after %s", waited)
				}
				resultOf := func(files []string) []string {
					return slices.DeleteFunc(slices.Clone(files), func(f string) bool {
						return !strings.HasPrefix(f, selfupdatewire.ResultFile)
					})
				}
				if !slices.Equal(s.writes(), before) || !slices.Equal(resultOf(s.files()), resultOf(result)) {
					t.Errorf("something was changed or decided\n%s", s.logs)
				}
				outage.back(s)
				if err := s.runOn(""); (err != nil) != c.back {
					t.Fatalf("%v\n%s", err, s.logs)
				}
				if c.back {
					s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
				} else {
					s.ended(selfupdatewire.OutcomeUpdated, "")
				}
			})
		}
	}
}
