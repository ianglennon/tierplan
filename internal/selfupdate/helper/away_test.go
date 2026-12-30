// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// An engine can go away and leave its containers running (live-restore), so that the helper lives through it. It has
// refused nothing then, and no update may end because of it. These tests take the engine away at every place of a run.

// withPolicy gives the old server the restart policy name.
func withPolicy(name string) func(*dockertest.FakeConfig, *selfupdatewire.Plan) {
	return func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		cfg.RestartPolicies = map[string]string{oldID: name}
		cfg.Containers[0].Inspect.Document.HostConfig.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyMode(name)}
		plan.Server.RestartPolicy = selfupdatewire.RestartPolicy{Name: name}
	}
}

// What a swarm that can decide nothing answers is no refusal, and what a manager refuses is one (D-50).
func TestSilentSwarm(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		silent bool
	}{
		"no leader":                   {fmt.Errorf("read the service: %w", dockerx.ErrNoLeader), true},
		"a list that ran out of time": {errors.New("rpc error: code = DeadlineExceeded desc = context deadline exceeded"), true},
		"not a manager":               {dockerx.ErrNotManager, false},
		"another version":             {dockerx.ErrServiceChanged, false},
	} {
		if got := silent(c.err); got != c.silent {
			t.Errorf("%s: silent %t", name, got)
		}
	}
}

// noReturn is an outage in which the helper that runs never reaches the engine again: a new socket file took the place
// of the one it has. Only one that is started again does.
const noReturn = 0

// loseEngine runs the helper, has the engine go away at the run's nth place and come back after d of the helper's time,
// and starts the helper again whenever it ended and is still there, as the engine does once it is back. The containers
// stay as they are. It returns what the last run returned.
func (c *crashing) loseEngine(n int, d time.Duration) error {
	c.t.Helper()
	var until time.Time
	back := func() {
		c.fake.Restart(c.t)
		c.away = false
	}
	onPoll := c.clock.onPoll
	c.clock.onPoll = func() {
		if onPoll != nil {
			onPoll()
		}
		if c.away && d != noReturn && !c.clock.Now().Before(until) {
			back()
		}
	}
	seen := 0
	err := c.runTo(func(string) error {
		if seen++; seen == n {
			c.fake.Stop()
			c.away, until = true, c.clock.Now().Add(d)
		}
		return nil
	})
	for runs := 0; c.away; runs++ {
		if runs > 0 {
			c.t.Fatal("the engine is away again")
		}
		// The engine starts a helper again that has ended and has not removed itself.
		if err == nil {
			c.t.Fatalf("the helper says that it is done\n%s", c.logs)
		}
		if waited := c.clock.Now().Sub(until.Add(-d)); waited > 2*answerLimit {
			c.t.Errorf("the helper gave up after %s", waited)
		}
		back()
		c.check("the engine's return")
		err = c.runTo(nil)
	}
	return err
}

// The engine is away at each place of an update, forward and on the way back: for less than the helper waits, for
// longer, and so that only a helper that is started again reaches it. The update ends as if nothing had happened.
func TestEngineAwayAnywhere(t *testing.T) {
	for _, policy := range []string{"unless-stopped", "always"} {
		for _, o := range allOutages() {
			o.more = withPolicy(policy)
			t.Run(policy+", "+o.name, func(t *testing.T) {
				t.Parallel()
				seen, touched := map[string]bool{}, false
				for i, place := range placesOf(t, o.fresh(t)) {
					// Before its first change the helper may give an update up: nothing was touched, and it says so.
					touched = touched || place == "journal restart_off"
					ends := touched
					if seen[place] {
						continue
					}
					seen[place] = true
					if (len(seen)-1)%stride != 0 {
						continue
					}
					for _, d := range []time.Duration{40 * time.Second, 6 * time.Minute, noReturn} {
						t.Run(fmt.Sprintf("%03d %s for %s", i+1, place, d), func(t *testing.T) {
							t.Parallel()
							c := o.scene(t, nil)
							err := c.loseEngine(i+1, d)
							if ends || d == 40*time.Second {
								c.ended(err)
								return
							}
							res, _ := c.result()
							if res.Outcome != selfupdatewire.OutcomeFailed || !res.NothingChanged || c.state(oldID) != "running" {
								t.Errorf("%v, result %+v, the old server %s\n%s", err, res, c.state(oldID), c.logs)
							}
							if state := c.state(helperID); state != "" {
								t.Errorf("the helper is %s", state)
							}
						})
					}
				}
			})
		}
	}
}

// The server that waits meanwhile counts the helper as at work for as long as it waits for the engine, and as lost once
// it has ended and nothing brings it back for LostAfter (D-74). What the server did then stays.
func TestEngineAwayAndTheServer(t *testing.T) {
	c := forwardOutage.scene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		cfg.Containers[1].Inspect.ImageID = oldImageID
	})
	ctx := testsupport.Context(t)
	var newID string
	var clock *acmetest.Clock
	var server *launch.Supervisor
	look := func() { _ = server.Check(ctx) }
	last := c.clock.Now()
	onPoll := c.clock.onPoll
	c.clock.onPoll = func() {
		if onPoll != nil {
			onPoll()
		}
		if gap := c.clock.Now().Sub(last); c.away && gap >= launch.SuperviseEvery {
			last = c.clock.Now()
			clock.Advance(gap)
			look()
			if server.Lost() {
				t.Error("a helper that waits for the engine is lost")
			}
		}
	}
	err := c.runTo(func(at string) error {
		if at == "journal observing" && !c.away {
			newID = c.inspect("tierplan").ID
			clock = acmetest.NewClock(c.clock.Now())
			server = &launch.Supervisor{Engine: c.client, Folder: c.folder, Plan: c.plan, Self: c.inspect(newID), Clock: clock}
			last = c.clock.Now()
			look()
			c.fake.Stop()
			c.away = true
		}
		return nil
	})
	if !errors.Is(err, errEngineAway) {
		t.Fatalf("%v\n%s", err, c.logs)
	}
	if _, there := c.result(); there {
		t.Fatal("the update ended because the engine is away")
	}

	waits := func(d time.Duration) {
		for range int(d / launch.SuperviseEvery) {
			clock.Advance(launch.SuperviseEvery)
			look()
		}
	}
	// A helper that is started again and does not reach the engine gives no sign, or the server would wait for ever.
	before := c.journal().BeatAt
	last = c.clock.Now()
	if err := c.runTo(nil); !errors.Is(err, errEngineAway) {
		t.Fatalf("%v", err)
	}
	if beat := c.journal().BeatAt; !beat.Equal(before) {
		t.Errorf("a sign at %s from a helper that has not heard from the engine", beat)
	}
	waits(launch.LostAfter - answerLimit - 2*launch.SuperviseEvery)
	if server.Lost() {
		t.Error("lost too early")
	}
	waits(5 * launch.SuperviseEvery)
	if !server.Lost() {
		t.Fatal("not lost")
	}
	res, err := server.EndLost(ctx)
	if err != nil || res.By != selfupdatewire.PartyServer {
		t.Fatalf("%+v, %v", res, err)
	}

	c.fake.Restart(t)
	c.away = false
	n := len(c.writes())
	if err := c.runTo(nil); err != nil {
		t.Errorf("%v", err)
	}
	if got := c.since(n); len(got) != 1 || !strings.HasPrefix(got[0], "DELETE /containers/"+helperID) {
		t.Errorf("after the server's result: %q", got)
	}
	if c.state(newID) != "running" || c.state(helperID) != "" {
		t.Errorf("the new server is %s, the helper %s", c.state(newID), c.state(helperID))
	}
}
