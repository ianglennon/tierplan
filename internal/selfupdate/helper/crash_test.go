// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The helper may be cut off anywhere and is then started again (D-21, D-22, D-48). These tests run whole updates, count
// the places a run comes to (Options.After: every write of the journal, before and after every change of a container or
// of the data, and between the moves of the data's files), and then cut the run off at each of them. A place "after" a
// change is the one where the engine has done it and the journal does not say so yet.

// outage is one update of the matrix.
type outage struct {
	name string
	// reasons are what a rolled back result may say, none when the update ends as updated. A watch that was cut off and
	// taken up again cannot judge an unhealthy server as the first one did: the server never counts as ready again.
	reasons []selfupdatewire.Reason
	// reason is how the failure is made to happen on every try.
	reason selfupdatewire.Reason
	// more, when set, alters the scene.
	more func(*dockertest.FakeConfig, *selfupdatewire.Plan)
	// coarse says that the run has the timing of the matrices (matrixPoll). The tests of an engine that goes away and of a
	// late helper time what they do by the helper's own intervals and do not have it.
	coarse bool
}

// inMatrix is the outage as the matrices of this file run it.
func (o outage) inMatrix() outage {
	o.coarse = true
	return o
}

// matrixOutages are the forward update and every way back, as the matrices run them.
func matrixOutages() []outage {
	all := allOutages()
	for i := range all {
		all[i] = all[i].inMatrix()
	}
	return all
}

var (
	forwardOutage = outage{name: "forward"}
	backOutages   = []outage{
		{name: "create fails", reasons: []selfupdatewire.Reason{selfupdatewire.ReasonCreateFailed}, reason: selfupdatewire.ReasonCreateFailed},
		{name: "the comparison fails", reasons: []selfupdatewire.Reason{selfupdatewire.ReasonConfigDiffers}, reason: selfupdatewire.ReasonConfigDiffers},
		{name: "the start fails", reasons: []selfupdatewire.Reason{selfupdatewire.ReasonStartFailed}, reason: selfupdatewire.ReasonStartFailed},
		{
			name: "the watch fails", reasons: []selfupdatewire.Reason{selfupdatewire.ReasonUnhealthy, selfupdatewire.ReasonReadyTimeout},
			reason: selfupdatewire.ReasonUnhealthy,
		},
	}
)

func allOutages() []outage { return append([]outage{forwardOutage}, backOutages...) }

// crashing is a scene of one outage, watched after every write.
type crashing struct {
	*scene
	o outage
	// updatedAt is the number of writes there were when the result updated was first seen, -1 before.
	updatedAt int
	// away says that the engine is away, so that nothing can be asked of it.
	away bool
}

func (o outage) scene(t *testing.T, more func(*dockertest.FakeConfig, *selfupdatewire.Plan)) *crashing {
	t.Helper()
	c := &crashing{o: o, updatedAt: -1}
	// A short soak and a short limit for the new server to be ready: the watch has the same places then, fewer times.
	extra := func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		plan.SoakSeconds, plan.ReadyLimitSeconds = 10, 30
		for _, change := range []func(*dockertest.FakeConfig, *selfupdatewire.Plan){o.more, more} {
			if change != nil {
				change(cfg, plan)
			}
		}
	}
	if o.reason != "" {
		// The new server changes the schema once there is room for it.
		c.scene = newBroken(t, o.reason, extra).scene
	} else {
		c.forward(t, extra)
	}
	if o.coarse {
		c.clock.poll = matrixPoll
	}
	return c
}

// forward is the scene of an update that nothing fails.
func (c *crashing) forward(t *testing.T, extra func(*dockertest.FakeConfig, *selfupdatewire.Plan)) {
	t.Helper()
	c.scene = newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		threeNetworks(cfg, plan)
		extra(cfg, plan)
	})
	c.withDatabase()
	wrote := false
	c.onWrite = func(write string) {
		if isNewStart(write) && !wrote {
			wrote = true
			c.wrote(true)
		}
	}
}

// servers are the IDs of the containers that run, without the helper's.
func (c *crashing) servers() []string {
	c.t.Helper()
	rows, err := c.client.RunningContainers(context.Background())
	if err != nil {
		c.t.Error(err)
	}
	out := []string{}
	for _, row := range rows {
		if row.ID != helperID {
			out = append(out, row.ID)
		}
	}
	return out
}

// check is what holds at every place of every run.
func (c *crashing) check(at string) {
	c.t.Helper()
	if c.away {
		return
	}
	running := c.servers()
	if len(running) > 1 {
		c.t.Errorf("at %q two servers run: %v\n%s", at, running, c.logs)
	}
	if strings.HasPrefix(at, "files ") && len(running) > 0 {
		c.t.Errorf("at %q a file is moved while a server runs: %v", at, running)
	}
	for _, write := range c.writes() {
		if strings.HasPrefix(write, "DELETE ") && (strings.Contains(write, "v=1") || strings.Contains(write, "v=true")) {
			c.t.Errorf("at %q a removal asked for the volumes: %s", at, write)
		}
	}
	if res, there := c.result(); there && res.Outcome == selfupdatewire.OutcomeUpdated && c.updatedAt < 0 {
		c.updatedAt = len(c.writes())
	}
}

// runTo runs the helper with after told of every place, and returns what the run returned.
func (c *crashing) runTo(after func(at string) error) error {
	o := c.options()
	if c.o.coarse {
		o.Timing = Timing{Poll: matrixPoll, CheckEvery: matrixCheck, BeatEvery: matrixBeat}
	}
	o.After = func(at string) error {
		c.check(at)
		if after != nil {
			return after(at)
		}
		return nil
	}
	return Run(testsupport.Context(c.t), o)
}

// cuttable is a scene of a matrix, of a server's own container (crashing) or of one that is a task of a service
// (serviceCrash). The matrix asks it which containers run and whether the data is the old one or the new one, at every
// place (check), and whether the update ended as it should (ended).
type cuttable interface {
	// runTo runs the helper, with check and then after told of every place, and returns what the run returned.
	runTo(after func(at string) error) error
	// check is what holds at every place of every run.
	check(at string)
	// ended asks that the update is in a state it may end in. err is what the last run returned.
	ended(err error)
}

// dieAt cuts a run off at its nth place. died is false when the run ended before it, with err what it returned.
func dieAt(c cuttable, n int, meanwhile func()) (died bool, err error) {
	seen := 0
	err = c.runTo(func(string) error {
		if seen++; seen != n {
			return nil
		}
		if meanwhile != nil {
			meanwhile()
		}
		return errDies
	})
	return errors.Is(err, errDies), err
}

// fresh is a new scene of the outage.
func (o outage) fresh(t *testing.T) *crashing { return o.scene(t, nil) }

// placesOf are the places of a run of the scene that nothing cuts off.
func placesOf(t *testing.T, c cuttable) []string {
	t.Helper()
	var places []string
	err := c.runTo(func(at string) error {
		places = append(places, at)
		return nil
	})
	c.ended(err)
	if t.Failed() {
		t.Fatalf("the run that nothing cuts off failed: %v", err)
	}
	return places
}

// ended asks that the update is in one of the two states it may end in: the new server alone and final, or the old one
// alone on the snapshot. err is what the last run returned.
func (c *crashing) ended(err error) {
	t := c.t
	t.Helper()
	res, there := c.result()
	if !there {
		t.Fatalf("no result: %v\n%s", err, c.logs)
	}
	running := c.servers()
	rows, version := c.database()
	if c.o.reason == "" {
		if err != nil || res.Outcome != selfupdatewire.OutcomeUpdated || res.By != selfupdatewire.PartyHelper {
			t.Fatalf("not updated: %v, %+v\n%s", err, res, c.logs)
		}
		made := c.inspect("tierplan")
		if made.ID == oldID || made.Image != newImageID || !made.State.Running || !slices.Equal(running, []string{made.ID}) {
			t.Errorf("the new server: %s, image %s, running %v\n%s", made.ID[:12], made.Image, running, c.logs)
		}
		if policy := string(made.HostConfig.RestartPolicy.Name); policy != c.plan.Server.RestartPolicy.Name {
			t.Errorf("its policy is %q", policy)
		}
		if !slices.ContainsFunc(made.HostConfig.Binds, func(b string) bool { return strings.HasPrefix(b, "tierplan-data:/data") }) &&
			!slices.ContainsFunc(made.Mounts, func(m container.MountPoint) bool { return m.Name == "tierplan-data" }) {
			t.Errorf("the data is not mounted: %v, %v", made.HostConfig.Binds, made.Mounts)
		}
		if state := c.state(oldID); state != "" {
			t.Errorf("the old container is %s", state)
		}
		if !slices.Equal(rows, []string{"before", "after"}) || version != 2 {
			t.Errorf("the database holds %q, schema %d", rows, version)
		}
		for _, write := range c.writes()[max(c.updatedAt, 0):] {
			if !strings.HasPrefix(write, "DELETE ") && !isNewStart(write) {
				t.Errorf("after the result updated: %s", write)
			}
		}
	} else {
		if res.Outcome != selfupdatewire.OutcomeRolledBack || res.By != selfupdatewire.PartyHelper ||
			!res.DataRestored || !slices.Contains(c.o.reasons, res.Reason) {
			t.Fatalf("not rolled back: %v, %+v\n%s", err, res, c.logs)
		}
		c.oldIsBack()
		if !slices.Equal(running, []string{oldID}) {
			t.Errorf("running %v", running)
		}
		if !slices.Equal(rows, []string{"before"}) || version != 1 {
			t.Errorf("the database holds %q, schema %d", rows, version)
		}
		if exists(c.snapshotPath()) {
			t.Error("the snapshot was not used")
		}
	}
	if state := c.state(helperID); state != "" {
		t.Errorf("the helper is %s", state)
	}
}

// dieEverywhere cuts the run of a fresh scene off at each of its places, once, with meanwhile run at that moment, and
// then lets the helper run again.
func dieEverywhere[S cuttable](t *testing.T, fresh func(*testing.T) S, meanwhile func(S)) {
	t.Helper()
	places := placesOf(t, fresh(t))
	for i, place := range places {
		if i%stride != 0 {
			continue
		}
		t.Run(fmt.Sprintf("%03d %s", i+1, place), func(t *testing.T) {
			t.Parallel()
			c := fresh(t)
			var then func()
			if meanwhile != nil {
				then = func() { meanwhile(c) }
			}
			if died, err := dieAt(c, i+1, then); !died {
				t.Fatalf("the run did not come to its place: %v", err)
			}
			c.check("the start again")
			c.ended(c.runTo(nil))
		})
	}
}

func TestCrashForward(t *testing.T) {
	dieEverywhere(t, forwardOutage.inMatrix().fresh, nil)
}

func TestCrashBackward(t *testing.T) {
	for _, o := range matrixOutages()[1:] {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			dieEverywhere(t, o.fresh, nil)
		})
	}
}

// The helper dies a second time while it goes on. Every pair of two deaths of all the outages would be some ten thousand
// runs, many minutes with the race detector, so these are taken: the forward update and the one whose watch fails, whose
// way back is the longest and covers the others'; the first death at each place of the run once by name; and the second
// at one of the next two places of the run that follows, its neighbours, or at a far one.
func TestCrashTwice(t *testing.T) {
	second := []int{1, 2, 12}
	for _, o := range []outage{forwardOutage.inMatrix(), backOutages[3].inMatrix()} {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			places := placesOf(t, o.fresh(t))
			seen := map[string]bool{}
			for i, place := range places {
				if seen[place] {
					continue
				}
				seen[place] = true
				if (len(seen)-1)%stride != 0 {
					continue
				}
				for _, j := range second {
					t.Run(fmt.Sprintf("%03d %s then %d", i+1, place, j), func(t *testing.T) {
						t.Parallel()
						c := o.scene(t, nil)
						if died, err := dieAt(c, i+1, nil); !died {
							t.Fatalf("the run did not come to its place: %v", err)
						}
						died, err := dieAt(c, j, nil)
						if died {
							err = c.runTo(nil)
						}
						c.ended(err)
					})
				}
			}
		})
	}
}

// The engine restarts at each place, which takes the helper with it and brings back what has a restart policy. An always
// container is brought back even when it was stopped.
func TestCrashWithEngineRestart(t *testing.T) {
	for _, policy := range []string{"unless-stopped", "always"} {
		for _, o := range matrixOutages() {
			o.more = withPolicy(policy)
			t.Run(policy+", "+o.name, func(t *testing.T) {
				t.Parallel()
				dieEverywhere(t, o.fresh, func(c *crashing) {
					c.fake.RestartEngine()
					c.check("the engine's restart")
				})
			})
		}
	}
}

// An engine that did a change and whose answer is lost with the helper: the journal cannot say so.
func TestCrashInvariants(t *testing.T) {
	for _, o := range matrixOutages() {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			clean := o.scene(t, nil)
			clean.ended(clean.runTo(nil))
			for n := range len(clean.writes()) {
				t.Run(fmt.Sprintf("write %02d", n+1), func(t *testing.T) {
					t.Parallel()
					sent, lost := 0, false
					c := o.scene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
						before := cfg.WriteFault
						cfg.WriteFault = func(method, path string) dockertest.Fault {
							fault := dockertest.FaultNone
							if before != nil {
								fault = before(method, path)
							}
							if !strings.HasPrefix(path, "/exec/") {
								if sent++; sent == n+1 && fault == dockertest.FaultNone {
									lost = true
									return dockertest.FaultAfter
								}
							}
							return fault
						}
					})
					died := false
					err := c.runTo(func(string) error {
						if lost && !died {
							died = true
							return errDies
						}
						return nil
					})
					if errors.Is(err, errDies) {
						err = c.runTo(nil)
					}
					c.ended(err)
				})
			}
		})
	}
}

// serversResult is how a server ends an update whose helper it has given up.
func (c *scene) serversResult() {
	if _, err := c.folder.WriteFirstResult(selfupdatewire.Result{
		UpdateID: updateID, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyServer,
		Step: selfupdatewire.StepObserving, Reason: selfupdatewire.ReasonStateChanged, From: c.plan.From, To: c.plan.To,
	}); err != nil {
		c.t.Error(err)
	}
}

// folderFiles are the files of the folder that a helper which has seen a server's result leaves alone: all but the
// journal, where its signs go, the room it held and its own lock.
func (c *scene) folderFiles() []string {
	return slices.DeleteFunc(c.files(), func(f string) bool {
		name, _, _ := strings.Cut(f, " ")
		return name == selfupdatewire.JournalFile || name == "reserve" || name == ".tierplan.lock"
	})
}

// frozen is what there was when a server ended the update.
type frozen struct {
	writes int
	folder []string
	data   [3]string
}

func (c *scene) freeze() frozen { return frozen{len(c.writes()), c.folderFiles(), c.dataFiles()} }

// unchanged asks that since then the engine was asked for nothing but the helper's own removal and, first, the start
// that takes back a stop which was already on its way, and that no file of the folder or of the data was touched.
func (c *scene) unchanged(at frozen, stopped string) {
	c.t.Helper()
	got := c.since(at.writes)
	want := []string{"DELETE /containers/" + helperID}
	if stopped != "" {
		want = append([]string{"POST /containers/" + stopped + "/start"}, want...)
	}
	if !slices.EqualFunc(got, want, func(g, w string) bool { return strings.HasSuffix(g, w[strings.LastIndex(w, "/containers/"):]) }) {
		c.t.Errorf("after the server's result: %q, want %q\n%s", got, want, c.logs)
	}
	if folder := c.folderFiles(); !slices.Equal(folder, at.folder) {
		c.t.Errorf("the folder changed: %q, was %q", folder, at.folder)
	}
	if c.dataFiles() != at.data {
		c.t.Error("a file of the data was touched")
	}
}

// A server's result appears at each place where there is none yet: the helper changes nothing more (D-74). It appears once
// while the helper goes on and, once for each name of a place, as the helper dies. Between the two ends of the putting
// back of the data there is no such place to take, since a move that is out is not given up half-way: no server runs
// then, so none can have ended the update.
func TestCrashEndedByTheServer(t *testing.T) {
	for _, o := range matrixOutages() {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			places := placesOf(t, o.fresh(t))
			moving, seen := false, map[string]bool{}
			for i, place := range places {
				inMove := moving
				switch place {
				case "before db_restored":
					moving = true
				case "after db_restored":
					moving, inMove = false, false
				}
				if inMove || i%stride != 0 {
					continue
				}
				ways := []bool{false}
				if !seen[place] {
					seen[place], ways = true, []bool{false, true}
				}
				for _, dies := range ways {
					t.Run(fmt.Sprintf("%03d %s, dies %v", i+1, place, dies), func(t *testing.T) {
						t.Parallel()
						c := o.scene(t, nil)
						var at frozen
						seen, ended := 0, false
						err := c.runTo(func(string) error {
							if seen++; seen != i+1 {
								return nil
							}
							if _, there := c.result(); there {
								return nil
							}
							c.serversResult()
							at, ended = c.freeze(), true
							if dies {
								return errDies
							}
							return nil
						})
						if !ended {
							return
						}
						if dies {
							err = c.runTo(nil)
						}
						if err != nil {
							t.Errorf("%v", err)
						}
						c.unchanged(at, "")
					})
				}
			}
		})
		t.Run(o.name+", with a change on its way", func(t *testing.T) {
			t.Parallel()
			clean := o.scene(t, nil)
			var writes []string
			then := clean.onWrite
			clean.onWrite = func(write string) {
				then(write)
				writes = append(writes, write)
			}
			clean.ended(clean.runTo(nil))
			for n := range writes {
				t.Run(fmt.Sprintf("write %02d", n+1), func(t *testing.T) {
					t.Parallel()
					c := o.scene(t, nil)
					var at frozen
					seen, ended, stopped := 0, false, ""
					// up are the servers that ran when the change was about to be sent.
					var up []string
					then := c.onWrite
					c.onWrite = func(write string) {
						then(write)
						if seen++; seen != n+1 {
							return
						}
						if _, there := c.result(); there {
							return
						}
						c.serversResult()
						at, ended = c.freeze(), true
						// The change that is on its way is one of the writes that are there already.
						if path, _, _ := strings.Cut(write, "?"); strings.HasSuffix(path, "/stop") {
							parts := strings.Split(path, "/")
							// Only a server that runs is stopped, and so started again.
							if id := parts[len(parts)-2]; slices.Contains(up, id) {
								stopped = id
							}
						}
					}
					err := c.runTo(func(at string) error {
						if strings.HasPrefix(at, "before ") {
							up = c.servers()
						}
						return nil
					})
					if !ended {
						return
					}
					if err != nil {
						t.Errorf("%v", err)
					}
					c.unchanged(at, stopped)
					if stopped != "" && c.state(stopped) != "running" {
						t.Errorf("the stopped server is %s", c.state(stopped))
					}
				})
			}
		})
	}
}

// A helper that was silent for so long that the server ended the update goes on afterwards: what the server did since
// stays (D-74).
func TestLateHelper(t *testing.T) {
	for name, c := range map[string]struct {
		o outage
		// at is the place where the helper is held, or empty when the stop of the new server is held on its way.
		at string
	}{
		"in the watch":                        {forwardOutage, "journal observing"},
		"before the stop of the new server":   {backOutages[3], "before new_removed"},
		"with the stop of the new server out": {backOutages[3], ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reached, gate := make(chan struct{}, 1), make(chan struct{})
			held := false
			holdOnce := func() {
				if !held {
					held = true
					reached <- struct{}{}
					<-gate
				}
			}
			extra := func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
				// The supervisor knows the helper by its image.
				cfg.Containers[1].Inspect.ImageID = oldImageID
				before := cfg.WriteFault
				cfg.WriteFault = func(method, path string) dockertest.Fault {
					if c.at == "" && strings.HasSuffix(path, "/stop") && !strings.Contains(path, oldID) {
						holdOnce()
					}
					if before != nil {
						return before(method, path)
					}
					return dockertest.FaultNone
				}
			}
			s := c.o.scene(t, extra)
			ctx := testsupport.Context(t)
			done := make(chan error, 1)
			go func() {
				done <- s.runTo(func(at string) error {
					if at == c.at {
						holdOnce()
					}
					return nil
				})
			}()
			testsupport.Await(t, "the helper to be held", reached)

			newID := s.inspect("tierplan").ID
			clock := acmetest.NewClock(s.clock.Now())
			server := &launch.Supervisor{Engine: s.client, Folder: s.folder, Plan: s.plan, Self: s.inspect(newID), Clock: clock}
			for looks := 0; !server.Lost(); looks++ {
				if looks > 100 {
					t.Fatal("the helper is not lost after 100 looks")
				}
				if err := server.Check(ctx); err != nil {
					t.Fatal(err)
				}
				clock.Advance(launch.SuperviseEvery)
			}
			if waited := clock.Now().Sub(s.clock.Now()); waited < launch.LostAfter {
				t.Fatalf("lost after %s", waited)
			}
			// The helper does not run while it is silent, so the server does not wait for it.
			s.fake.Exit(helperID, 137)
			res, err := server.EndLost(ctx)
			if err != nil || res.By != selfupdatewire.PartyServer {
				t.Fatalf("%+v, %v", res, err)
			}
			// The server accepts changes now.
			if err := s.sqlite(s.live(), "", "INSERT INTO things (name) VALUES ('later')").Close(); err != nil {
				t.Fatal(err)
			}
			kept := exists(s.snapshotPath())
			n := len(s.writes())

			close(gate)
			if err := testsupport.Await(t, "the helper", done); err != nil {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			if rows, _ := s.database(); !slices.Contains(rows, "later") {
				t.Errorf("the row written after the update was ended is gone: %q", rows)
			}
			if !kept || !exists(s.snapshotPath()) {
				t.Error("the snapshot is gone")
			}
			if s.state(newID) != "running" || s.state(oldID) == "running" {
				t.Errorf("the new server is %s, the old one %s", s.state(newID), s.state(oldID))
			}
			if state := s.state(helperID); state != "" {
				t.Errorf("the helper is %s", state)
			}
			// Nothing but the helper's own removal, and before it, where its stop was out already, that stop (which the fake
			// records when it lets it through) and the start that takes it back.
			want := []string{"DELETE /containers/" + helperID}
			if c.at == "" {
				want = []string{"POST /containers/" + newID + "/stop", "POST /containers/" + newID + "/start", want[0]}
			}
			got := s.since(n)
			if len(got) != len(want) {
				t.Fatalf("after the server's result: %q, want %q", got, want)
			}
			for i, w := range want {
				if !strings.HasSuffix(got[i], w[strings.Index(w, "/containers/"):]) {
					t.Errorf("after the server's result: %q, want %q", got, want)
				}
			}
			if final, _ := s.result(); final.By != selfupdatewire.PartyServer {
				t.Errorf("the result is %+v", final)
			}
		})
	}
}
