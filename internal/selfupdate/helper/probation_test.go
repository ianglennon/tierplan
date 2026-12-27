// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// madeID is the new container of a watch, started already.
var madeID = strings.Repeat("ef", 32)

// watched is a scene in which the new server has been started, so that the watch over it can be run alone. Time passes
// by the watch's own polls, and what happens to the server is set for a moment of the watch.
type watched struct {
	*scene
	r     *run
	begin time.Time
	// limit ends a watch that would not end.
	limit time.Duration
	later []moment
	// each, when set, is called at every poll.
	each func()

	mu sync.Mutex
	// health is how the health command ends, and checks when it was run, counted from the start of the watch.
	health func() int
	checks []time.Duration
}

type moment struct {
	at time.Duration
	do func()
}

func newWatched(t *testing.T, change func(*dockertest.FakeConfig, *selfupdatewire.Plan)) *watched {
	t.Helper()
	w := &watched{limit: 2 * time.Hour, health: func() int { return 0 }}
	w.scene = newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		cfg.Containers[0].Names = []string{"/tierplan-" + updateID}
		// A server takes the helper for its own only when it runs the old image.
		cfg.Containers[1].Inspect.ImageID = oldImageID
		cfg.Containers = append(cfg.Containers, dockertest.FakeContainer{
			ID: madeID, Names: []string{"/tierplan"}, Image: newRef, ImageID: newImageID, State: "running",
			Inspect: dockertest.FakeInspect{ImageID: newImageID, StartedAt: sceneStart.Format(time.RFC3339Nano)},
		})
		cfg.ExecResults = func(string, []string) (int, string) {
			w.mu.Lock()
			w.checks = append(w.checks, w.elapsed())
			health := w.health
			w.mu.Unlock()
			return health(), ""
		}
		if change != nil {
			change(cfg, plan)
		}
	})
	o := w.options()
	o.Timing = o.Timing.withDefaults()
	w.r = &run{Options: o, plan: w.plan}
	w.begin = w.clock.Now()
	w.clock.onPoll = func() {
		now := w.elapsed()
		if now > w.limit {
			t.Fatalf("the watch is still running after %s\n%s", now, w.logs)
		}
		for i, m := range w.later {
			if m.do != nil && now >= m.at {
				w.later[i].do = nil
				m.do()
			}
		}
		if w.each != nil {
			w.each()
		}
	}
	return w
}

func (w *watched) elapsed() time.Duration { return w.clock.Now().Sub(w.begin) }

// at has do happen once the watch has run for d.
func (w *watched) at(d time.Duration, do func()) { w.later = append(w.later, moment{d, do}) }

// healthIs has the health command end as f says, from now on.
func (w *watched) healthIs(f func() int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.health = f
}

func (w *watched) checked() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.checks)
}

// ready writes what the new server writes once it is up. change, when set, alters it.
func (w *watched) ready(change func(*selfupdatewire.Ready)) {
	w.t.Helper()
	ready := selfupdatewire.Ready{UpdateID: updateID, Version: w.plan.To.Version, ContainerID: madeID, At: w.clock.Now()}
	if change != nil {
		change(&ready)
	}
	if err := w.folder.WriteReady(ready); err != nil {
		w.t.Fatal(err)
	}
}

func (w *watched) readyAt(d time.Duration) { w.at(d, func() { w.ready(nil) }) }

func (w *watched) watch() (*Verdict, error) {
	w.t.Helper()
	return w.r.Observe(testsupport.Context(w.t), madeID)
}

// passes runs the watch and asks that the new server passed.
func (w *watched) passes() {
	w.t.Helper()
	if v, err := w.watch(); v != nil || err != nil {
		w.t.Fatalf("after %s: %+v, %v\n%s", w.elapsed(), v, err, w.logs)
	}
}

// ends runs the watch and asks for a verdict of that reason, reached between from and to.
func (w *watched) ends(reason selfupdatewire.Reason, from, to time.Duration) *Verdict {
	w.t.Helper()
	v, err := w.watch()
	if err != nil || v == nil || v.Reason != reason {
		w.t.Fatalf("after %s: %+v, %v, want %s\n%s", w.elapsed(), v, err, reason, w.logs)
	}
	if got := w.elapsed(); got < from || got > to {
		w.t.Errorf("%s after %s, want between %s and %s", reason, got, from, to)
	}
	return v
}

func seconds(n int) time.Duration { return time.Duration(n) * time.Second }

func TestReadyLimit(t *testing.T) {
	for bytes, want := range map[int64]time.Duration{
		0: seconds(180), 1: seconds(181), 5_000_000: seconds(181), 200 << 20: seconds(222), 1 << 40: seconds(1800),
		math.MaxInt64: seconds(1800), -1: seconds(180), math.MinInt64: seconds(180),
	} {
		if got := ReadyLimit(bytes); got != want {
			t.Errorf("ReadyLimit(%d) = %s, want %s", bytes, got, want)
		}
	}
	if Soak != seconds(30) {
		t.Errorf("Soak = %s", Soak)
	}
}

func TestObserveGood(t *testing.T) {
	t.Run("ready, then 30 seconds of checks", func(t *testing.T) {
		w := newWatched(t, nil)
		w.readyAt(seconds(10))
		w.passes()

		checks := w.checked()
		if len(checks) != 7 || checks[0] < seconds(10) || checks[0] > seconds(12) || checks[6]-checks[0] != Soak {
			t.Fatalf("checks at %v", checks)
		}
		for i := 1; i < len(checks); i++ {
			if checks[i]-checks[i-1] != seconds(5) {
				t.Errorf("checks at %v", checks)
			}
		}
		if got := w.elapsed(); got < checks[6] || got > checks[6]+seconds(2) {
			t.Errorf("passed after %s, the last check at %s", got, checks[6])
		}
		for _, body := range w.fake.ExecCreateBodies() {
			if !strings.Contains(body, `"Cmd":["/usr/local/bin/tierplan","healthcheck"]`) {
				t.Errorf("exec %s", body)
			}
		}
		if got := w.writes(); slices.ContainsFunc(got, func(w string) bool { return !isCheck(w) }) {
			t.Errorf("the watch changed %q", got)
		}
		if j := w.journal(); !j.StartedAt.Equal(sceneStart) || j.RestartCount != 0 {
			t.Errorf("baseline in the journal: %+v", j)
		}
	})
	for name, id := range map[string]string{"the short ID": madeID[:shortIDLen], "no ID": ""} {
		t.Run("ready with "+name, func(t *testing.T) {
			w := newWatched(t, nil)
			w.ready(func(r *selfupdatewire.Ready) { r.ContainerID = id })
			w.passes()
		})
	}
	for name, change := range map[string]func(*selfupdatewire.Ready){
		"another update":    func(r *selfupdatewire.Ready) { r.UpdateID = "0199b7c2-3333-7000-8000-000000000003" },
		"another version":   func(r *selfupdatewire.Ready) { r.Version = "v0.5.0" },
		"another container": func(r *selfupdatewire.Ready) { r.ContainerID = oldID },
	} {
		t.Run("ready of "+name, func(t *testing.T) {
			w := newWatched(t, nil)
			w.ready(change)
			w.ends(selfupdatewire.ReasonReadyTimeout, seconds(180), seconds(182))
			if checks := w.checked(); len(checks) != 0 {
				t.Errorf("checks at %v", checks)
			}
		})
	}
}

func TestObserveExit(t *testing.T) {
	for name, c := range map[string]struct {
		code       int
		exit       time.Duration
		readyFirst bool
	}{
		"code 1 before it is ready": {code: 1, exit: seconds(2)},
		"code 0 before it is ready": {code: 0, exit: seconds(2)},
		"code 1 in the soak":        {code: 1, exit: seconds(12), readyFirst: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWatched(t, nil)
			if c.readyFirst {
				w.readyAt(seconds(2))
			}
			w.at(c.exit, func() { w.fake.Exit(madeID, c.code) })
			v := w.ends(selfupdatewire.ReasonExited, c.exit, c.exit+seconds(2))
			if v.ExitCode == nil || *v.ExitCode != c.code {
				t.Errorf("exit code %v, want %d", v.ExitCode, c.code)
			}
		})
	}
}

func TestObserveRestart(t *testing.T) {
	for name, restart := range map[string]func(*watched){
		"by its policy, with a higher count": func(w *watched) { w.fake.Exit(madeID, 1) },
		"by a person, with another start":    func(w *watched) { w.fake.RestartContainer(madeID) },
	} {
		for phase, readyFirst := range map[string]bool{"before it is ready": false, "in the soak": true} {
			t.Run(name+" "+phase, func(t *testing.T) {
				w := newWatched(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
					cfg.RestartPolicies[madeID] = "unless-stopped"
				})
				if readyFirst {
					w.readyAt(seconds(2))
				}
				w.at(seconds(12), func() { restart(w) })
				w.ends(selfupdatewire.ReasonRestarted, seconds(12), seconds(14))
			})
		}
	}
	t.Run("before the first look", func(t *testing.T) {
		w := newWatched(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
			cfg.Containers[2].Inspect.RestartCount = 1
		})
		w.ready(nil)
		w.ends(selfupdatewire.ReasonRestarted, 0, seconds(1))
	})
}

func TestObserveSlowMigration(t *testing.T) {
	w := newWatched(t, func(_ *dockertest.FakeConfig, plan *selfupdatewire.Plan) { plan.ReadyLimitSeconds = 300 })
	// Docker says unhealthy after about 80 seconds of a migration, and goes on saying so for a while after it (D-53).
	for at := 80; at <= 320; at += 30 {
		w.at(seconds(at), func() {
			if at < 240 {
				w.fake.SetHealth(madeID, "unhealthy", w.clock.Now())
			}
		})
	}
	w.readyAt(seconds(240))
	w.passes()
	if got := w.elapsed(); got < seconds(270) || got > seconds(273) {
		t.Errorf("passed after %s", got)
	}
}

func TestObserveUnhealthy(t *testing.T) {
	for name, code := range map[string]int{"the command fails": 1, "the command is not there": 127} {
		t.Run(name, func(t *testing.T) {
			w := newWatched(t, nil)
			w.readyAt(seconds(2))
			w.at(seconds(9), func() { w.healthIs(func() int { return code }) })
			v := w.ends(selfupdatewire.ReasonUnhealthy, seconds(9), seconds(15))
			if v.ExitCode != nil {
				t.Errorf("an exit code of the server: %d", *v.ExitCode)
			}
		})
	}
	t.Run("Docker says so of a check begun after the server was ready", func(t *testing.T) {
		w := newWatched(t, nil)
		w.readyAt(seconds(2))
		w.at(seconds(14), func() { w.fake.SetHealth(madeID, "unhealthy", w.clock.Now()) })
		w.ends(selfupdatewire.ReasonUnhealthy, seconds(14), seconds(16))
	})
	t.Run("Docker says so of a check begun before", func(t *testing.T) {
		w := newWatched(t, nil)
		w.at(seconds(1), func() { w.fake.SetHealth(madeID, "unhealthy", w.clock.Now()) })
		w.readyAt(seconds(2))
		// The verdict of a check that began before the server was ready can arrive during the soak.
		w.at(seconds(14), func() { w.fake.SetHealth(madeID, "unhealthy", w.begin.Add(seconds(1))) })
		w.passes()
	})
}

func TestObserveTimeout(t *testing.T) {
	w := newWatched(t, nil)
	w.ends(selfupdatewire.ReasonReadyTimeout, seconds(180), seconds(181))
	if checks := w.checked(); len(checks) != 0 {
		t.Errorf("checked before the server was ready: %v", checks)
	}
}

// execRefused has the engine answer every new exec with a server error while refused says so.
func execRefused(refused *bool) func(*dockertest.FakeConfig, *selfupdatewire.Plan) {
	return func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		cfg.WriteFault = func(_, path string) dockertest.Fault {
			if strings.HasSuffix(path, "/exec") && *refused {
				return dockertest.FaultStatus(500)
			}
			return dockertest.FaultNone
		}
	}
}

func TestObserveEngineAway(t *testing.T) {
	away := func(w *watched, from, to time.Duration) {
		w.at(from, w.fake.Stop)
		w.at(to, func() { w.fake.Restart(w.t) })
	}
	t.Run("the time away is added to the limit", func(t *testing.T) {
		w := newWatched(t, nil)
		away(w, seconds(60), seconds(300))
		w.readyAt(seconds(400))
		w.passes()
		if got := w.elapsed(); got < seconds(430) {
			t.Errorf("passed after %s", got)
		}
	})
	t.Run("and no more than that", func(t *testing.T) {
		w := newWatched(t, nil)
		away(w, seconds(60), seconds(300))
		w.ends(selfupdatewire.ReasonReadyTimeout, seconds(419), seconds(423))
	})
	// A helper whose socket is of an engine that is gone never hears from it again: it ends undecided, and is started
	// again with a new mount.
	t.Run("and the watch ends undecided when it does not come back", func(t *testing.T) {
		w := newWatched(t, nil)
		w.readyAt(seconds(2))
		w.at(seconds(9), w.fake.Stop)
		v, err := w.watch()
		if v != nil || !errors.Is(err, errEngineAway) {
			t.Fatalf("%+v, %v\n%s", v, err, w.logs)
		}
		if got := w.elapsed(); got < seconds(8)+answerLimit || got > seconds(15)+answerLimit {
			t.Errorf("ended after %s", got)
		}
	})
	t.Run("a check that could not be asked has not failed", func(t *testing.T) {
		refused := false
		w := newWatched(t, execRefused(&refused))
		w.readyAt(seconds(2))
		w.at(seconds(9), func() { refused = true })
		w.at(seconds(90), func() { refused = false })
		w.passes()
		if checks := w.checked(); len(checks) == 0 || checks[len(checks)-1] < seconds(90) {
			t.Errorf("passed without an answered check at the end: %v", checks)
		}
	})
	t.Run("the soak ends only after an answered check", func(t *testing.T) {
		w := newWatched(t, nil)
		w.readyAt(seconds(2))
		away(w, seconds(9), seconds(280))
		w.passes()
		if checks := w.checked(); len(checks) == 0 || checks[len(checks)-1] < seconds(280) {
			t.Errorf("passed without an answered check after the engine came back: %v", checks)
		}
	})
	t.Run("an engine that answers and runs no check ends it in the end", func(t *testing.T) {
		refused := true
		w := newWatched(t, execRefused(&refused))
		w.readyAt(seconds(2))
		w.ends(selfupdatewire.ReasonStateChanged, seconds(2)+answerLimit, seconds(10)+answerLimit)
	})
}

// The server restarts a helper that gives no sign for BeatLimit, and ends an update whose helper is lost (D-74). A watch
// takes longer than either, so it has to give signs all the way.
func TestObserveBeats(t *testing.T) {
	supervisor := func(w *watched) (*launch.Supervisor, func()) {
		s := &launch.Supervisor{Engine: w.client, Folder: w.folder, Plan: w.plan, Clock: w.clock, Log: w.r.Log}
		last := -launch.SuperviseEvery
		return s, func() {
			if w.elapsed()-last < launch.SuperviseEvery {
				return
			}
			last = w.elapsed()
			// An engine that is away cannot be looked at, which is no sign for or against the helper.
			_ = s.Check(testsupport.Context(w.t))
		}
	}
	restarted := func(w *watched) bool {
		return slices.ContainsFunc(w.writes(), func(write string) bool { return strings.Contains(write, helperID+"/restart") })
	}
	fresh := func(w *watched) {
		t.Helper()
		if since := w.clock.Now().Sub(w.journal().BeatAt); since > testBeat {
			t.Fatalf("no sign for %s, %s into the watch", since, w.elapsed())
		}
	}

	t.Run("a supervisor restarts a helper that gives none", func(t *testing.T) {
		w := newWatched(t, nil)
		_, look := supervisor(w)
		for range 9 {
			look()
			w.clock.Advance(launch.SuperviseEvery)
		}
		if !restarted(w) {
			t.Fatalf("the harness would not notice a helper without a sign: %q", w.writes())
		}
	})
	t.Run("a long migration and an engine that is away for as long as the helper waits", func(t *testing.T) {
		w := newWatched(t, func(_ *dockertest.FakeConfig, plan *selfupdatewire.Plan) { plan.ReadyLimitSeconds = 600 })
		s, look := supervisor(w)
		polls := 0
		w.each = func() {
			polls++
			fresh(w)
			look()
		}
		w.at(seconds(300), w.fake.Stop)
		w.at(seconds(300)+answerLimit-seconds(5), func() { w.fake.Restart(t) })
		w.readyAt(seconds(850))
		w.passes()
		if polls < 850 || restarted(w) || s.Lost() {
			t.Errorf("%d polls, restarted %v, lost %v", polls, restarted(w), s.Lost())
		}
	})
	t.Run("a health command that does not come back", func(t *testing.T) {
		w := newWatched(t, nil)
		s, look := supervisor(w)
		w.each = func() { fresh(w); look() }
		reached, gate := make(chan struct{}, 1), make(chan struct{})
		t.Cleanup(func() { close(gate) })
		first := true
		w.healthIs(func() int {
			w.mu.Lock()
			held := first
			first = false
			w.mu.Unlock()
			if held {
				reached <- struct{}{}
				<-gate
			}
			return 0
		})
		w.readyAt(seconds(90))

		type outcome struct {
			v   *Verdict
			err error
		}
		done := make(chan outcome, 1)
		ctx := testsupport.Context(t)
		go func() {
			v, err := w.r.Observe(ctx, madeID)
			done <- outcome{v, err}
		}()
		testsupport.Await(t, "the health command", reached)
		drain(w.clock.beats)
		begun := w.elapsed()
		for range 5 {
			w.clock.Advance(testBeat)
			testsupport.Await(t, "the next beat", w.clock.beats)
			fresh(w)
			look()
		}
		// The call's limit: it is given up, which is no failed check, and the command is asked again.
		w.clock.Advance(testBeat)
		got := testsupport.Await(t, "the watch", done)
		if got.v != nil || got.err != nil {
			t.Fatalf("%+v, %v\n%s", got.v, got.err, w.logs)
		}
		if w.elapsed() < begun+callTimeout || len(w.checked()) < 2 || restarted(w) || s.Lost() {
			t.Errorf("passed after %s, checks at %v, restarted %v", w.elapsed(), w.checked(), restarted(w))
		}
	})
}

func TestObserveEndedByOther(t *testing.T) {
	for phase, readyFirst := range map[string]bool{"before it is ready": false, "in the soak": true} {
		t.Run(phase, func(t *testing.T) {
			w := newWatched(t, nil)
			if readyFirst {
				w.readyAt(seconds(2))
			}
			var sent, left []string
			w.at(seconds(12), func() {
				othersEnd["the server's result"](w.scene)
				sent, left = w.writes(), w.files()
			})
			v, err := w.watch()
			if v != nil || !errors.Is(err, errEnded) {
				t.Fatalf("after %s: %+v, %v\n%s", w.elapsed(), v, err, w.logs)
			}
			if got := w.elapsed(); got > seconds(17) {
				t.Errorf("ended after %s", got)
			}
			if got := w.writes(); !slices.Equal(got, sent) {
				t.Errorf("writes %q, %q at the end of the update", got, sent)
			}
			if got := w.files(); !slices.Equal(got, left) {
				t.Errorf("the folder was written: %q, was %q", got, left)
			}
		})
	}
	t.Run("a cancelled context", func(t *testing.T) {
		w := newWatched(t, nil)
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		w.at(seconds(5), cancel)
		v, err := w.r.Observe(ctx, madeID)
		if v != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("%+v, %v", v, err)
		}
	})
}
