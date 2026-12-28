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
	"time"

	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The way back of a service is where data can be lost: two servers on one database, or a server that swarm starts while
// the files are moved (D-04, D-50). These tests hold the order of the way back and each thing that keeps the files
// still.

// written is what one update of the service wrote.
type written struct {
	image    string
	replicas uint64
	settings selfupdatewire.UpdateSettings
}

var ownersSettings = selfupdatewire.UpdateSettings{Parallelism: 2, Order: "start-first", FailureAction: "rollback"}

// sent are the updates the service was sent, none of which asks swarm for a rollback of its own (D-04).
func (s *serviceScene) sent() []written {
	s.t.Helper()
	var out []written
	for _, u := range s.fake.ServiceUpdates() {
		if rollback := u.Query.Get("rollback"); rollback != "" {
			s.t.Errorf("swarm was asked for a rollback: %q", rollback)
		}
		image, replicas, err := svcspec.Read(u.Raw)
		if err != nil {
			s.t.Fatal(err)
		}
		settings, err := svcspec.Settings(u.Raw)
		if err != nil {
			s.t.Fatal(err)
		}
		w := written{image: image, replicas: replicas}
		if settings != nil {
			w.settings = *settings
		}
		out = append(out, w)
	}
	return out
}

// replicas is how many replicas the service has now.
func (s *serviceScene) replicas() uint64 {
	s.t.Helper()
	_, replicas, err := svcspec.Read(s.spec())
	if err != nil {
		s.t.Fatal(err)
	}
	return replicas
}

// exits makes the new image's process end at once.
func exits(set serviceSetup) {
	set.options.Images[newPinned] = dockertest.ServiceImage{Outcome: dockertest.TaskExits, ExitCode: 3}
}

// at calls do the first time the run comes to the point.
func (s *serviceScene) at(point string, do func()) {
	done := false
	before := s.after
	s.after = func(step string) error {
		if !done && step == point {
			done = true
			do()
		}
		if before != nil {
			return before(step)
		}
		return nil
	}
}

// fails runs the helper and asks that the update failed or was rolled back, with this reason.
func (s *serviceScene) fails(outcome selfupdatewire.Outcome, reason selfupdatewire.Reason) selfupdatewire.Result {
	s.t.Helper()
	if err := s.run(testsupport.Context(s.t)); err == nil {
		s.t.Fatalf("the update passed\n%s", s.logs)
	}
	return s.ended(outcome, reason)
}

func TestServiceBack(t *testing.T) {
	image := func(outcome dockertest.ServiceImage) func(serviceSetup) {
		return func(set serviceSetup) { set.options.Images[newPinned] = outcome }
	}
	other := dockertest.FakeServiceTask{ID: "other", Node: "node-a", ContainerID: strings.Repeat("9", 64), State: "running"}
	byID := func(set serviceSetup) {
		exits(set)
		set.spec.TaskTemplate.ContainerSpec.Image = oldRef
		set.plan.From.Image, set.plan.Server.Service.Image = oldRef, oldRef
	}
	for name, c := range map[string]struct {
		alter func(serviceSetup)
		begin func(s *serviceScene)
		poll  func(s *serviceScene)

		reason selfupdatewire.Reason
		exit   int
		// old is the image the way back writes, oldPinned when empty.
		old string
		// log says that the failed server left a log, and kept is what swarm said of the task.
		log  bool
		kept string
	}{
		"exits": {alter: exits, reason: selfupdatewire.ReasonExited, exit: 3, log: true, kept: "non-zero exit (3)"},
		"unhealthy": {
			begin: func(s *serviceScene) { s.newHealth = 1 }, reason: selfupdatewire.ReasonUnhealthy, log: true,
		},
		"never ready": {
			begin: func(s *serviceScene) { s.silent = true }, reason: selfupdatewire.ReasonReadyTimeout, log: true,
		},
		"rejected": {
			alter:  image(dockertest.ServiceImage{Outcome: dockertest.TaskRejected, Err: "No such image"}),
			reason: selfupdatewire.ReasonStartFailed, kept: "No such image",
		},
		"pending": {
			alter:  image(dockertest.ServiceImage{Outcome: dockertest.TaskPending, Err: "no suitable node"}),
			reason: selfupdatewire.ReasonStartFailed, kept: "no suitable node",
		},
		"a second task": {
			poll: func(s *serviceScene) {
				if id := s.journal().NewContainerID; id != "" {
					first := dockertest.FakeServiceTask{ID: "first", Node: "node-a", ContainerID: id, State: "running"}
					s.fake.SetServiceTasks(svcName, other, first)
				}
			},
			reason: selfupdatewire.ReasonRestarted, log: true,
		},
		"another node": {
			begin: func(s *serviceScene) {
				s.fake.SetServiceTasksWhileImage(svcName, ":0.5.1", dockertest.FakeServiceTask{Node: "node-b", State: "preparing"})
			},
			reason: selfupdatewire.ReasonConfigDiffers,
		},
		"another data source": {
			alter:  func(set serviceSetup) { set.plan.Server.Service.DataSource = "other_data" },
			reason: selfupdatewire.ReasonConfigDiffers, log: true,
		},
		"an old image without a digest": {
			alter: byID, reason: selfupdatewire.ReasonExited, exit: 3, old: oldImageID, log: true, kept: "non-zero exit (3)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServiceScene(t, c.alter)
			if c.begin != nil {
				c.begin(s)
			}
			if c.poll != nil {
				s.each = func() {
					if slices.Contains(wayBackSteps, s.journal().Step) {
						s.fake.SetServiceTasks(svcName)
						return
					}
					c.poll(s)
				}
			}
			old := c.old
			if old == "" {
				old = oldPinned
			}
			snapshot := s.dataFiles()[2]
			var points []string
			s.at("before new_removed", func() {
				points = append(points, "zero")
				_, _, log := s.savedLog()
				if log != c.log {
					t.Errorf("failed.log before the scale to 0: %t, want %t", log, c.log)
				}
				if got := s.dataFiles()[2]; got != snapshot {
					t.Error("the snapshot moved before the scale to 0")
				}
				word, _, err := s.folder.ReadOwn(taskErrorFile, maxTaskError)
				if err != nil || c.kept == "" && len(word) != 0 || !strings.Contains(string(word), c.kept) {
					t.Errorf("swarm's word on the task before the scale to 0: %q, %v", word, err)
				}
			})
			s.at("before db_restored", func() {
				points = append(points, "files")
				if n := s.replicas(); n != 0 {
					t.Errorf("the files are moved with %d replicas", n)
				}
				if !s.locked() {
					t.Error("the files are moved without the lock")
				}
			})
			s.at("before old_started", func() {
				points = append(points, "old")
				res, there := s.result()
				if !there || res.Outcome != selfupdatewire.OutcomeRolledBack || s.locked() {
					t.Errorf("before the old server: result %+v, lock held %t", res, s.locked())
				}
			})
			s.at("before old_watched", func() { points = append(points, "watched") })

			res := s.fails(selfupdatewire.OutcomeRolledBack, c.reason)
			if want := []string{"zero", "files", "old", "watched"}; !slices.Equal(points, want) {
				t.Errorf("points %q, want %q\n%s", points, want, s.logs)
			}
			if !res.DataRestored || res.NothingChanged || res.Snapshot != "" {
				t.Errorf("result %+v", res)
			}
			if c.exit != 0 && (res.ExitCode == nil || *res.ExitCode != c.exit) {
				t.Errorf("exit code %v, want %d", res.ExitCode, c.exit)
			}
			if c.kept == "" && res.TaskError != "" || !strings.Contains(res.TaskError, c.kept) {
				t.Errorf("task error %q, want %q in it", res.TaskError, c.kept)
			}
			// The database is the old one byte for byte, without a log of the new server beside it.
			if got := s.dataFiles(); got[0] != snapshot || got[1] != "" || got[2] != "" || snapshot == "" {
				t.Errorf("the database is not the snapshot: %d and %d bytes, snapshot %d left", len(got[0]), len(got[1]), len(got[2]))
			}
			want := []written{
				{newPinned, 1, switchSettings},
				{newPinned, 0, switchSettings},
				{old, 1, switchSettings},
			}
			if got := s.sent(); len(got) < 3 || !slices.Equal(got[:3], want) {
				t.Errorf("writes %+v, want %+v first", got, want)
			}
			if now, replicas, err := svcspec.Read(s.spec()); err != nil || now != old || replicas != 1 {
				t.Errorf("the service has %s with %d replicas: %v", now, replicas, err)
			}
			in, err := s.client.ContainerInspectFull(context.Background(), s.running())
			if err != nil || in.Config.Image != old {
				t.Errorf("the running server is not of the old image %s: %v", old, err)
			}
			if got := s.journal().Step; got != selfupdatewire.StepOldWatched {
				t.Errorf("the journal says %s", got)
			}
			if w := s.writes(); w[len(w)-1] != removeOwn {
				t.Errorf("the helper is still there: %q", last(w))
			}
		})
	}

	// A helper that is started again too often over a new server takes it for restarted (D-29).
	t.Run("taken up too often", func(t *testing.T) {
		s := newServiceScene(t, func(set serviceSetup) {})
		for range maxResumes + 1 {
			s.cut("", func(step string) bool { return step == "journal observing" && s.journal().NewContainerID != "" })
		}
		s.fails(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonRestarted)
	})
}

// savedLog is failed.log, and whether there is one.
func (s *serviceScene) savedLog() (string, int, bool) {
	s.t.Helper()
	raw, there, err := s.folder.ReadFailedLog()
	if err != nil {
		s.t.Fatal(err)
	}
	return string(raw), len(raw), there
}

// Nothing of the data is touched while a container of the service runs on this node, while swarm lists a task here
// that is not at its end, or while another holds the lock (D-50).
func TestServiceBackHoldsTheData(t *testing.T) {
	done := dockertest.FakeServiceTask{Node: "node-a", State: "shutdown", Desired: "shutdown"}
	busy := dockertest.FakeServiceTask{Node: "node-a", State: "running", Desired: "shutdown"}
	lock := func(s *serviceScene) func() {
		release, err := datadir.Lock(s.dataDir())
		if err != nil {
			s.t.Fatal(err)
		}
		s.t.Cleanup(func() { _ = release() })
		return func() { _ = release() }
	}
	// after calls do once the helper has waited d since now.
	after := func(s *serviceScene, d time.Duration, do func()) {
		from, done := s.clock.Now(), false
		s.each = func() {
			if !done && s.elapsed(from) >= d {
				done = true
				do()
			}
		}
	}
	for name, c := range map[string]struct {
		alter func(serviceSetup)
		// hold is called right before the scale to 0.
		hold func(s *serviceScene)
		// restored says that the way back goes through, and waits is how long the helper waits at least.
		restored bool
		waits    time.Duration
		// says is what the log says of the condition that did not hold.
		says string
	}{
		"a container of the service still runs": {
			hold: func(s *serviceScene) {
				s.fake.HoldServiceStops(svcName)
				s.fake.SetServiceTasks(svcName, done)
			},
			waits: 70 * time.Second, says: "of the service is running",
		},
		"for its stop grace period and a minute": {
			alter: func(set serviceSetup) {
				grace := 45 * time.Second
				set.spec.TaskTemplate.ContainerSpec.StopGracePeriod = &grace
			},
			hold: func(s *serviceScene) {
				s.fake.HoldServiceStops(svcName)
				s.fake.SetServiceTasks(svcName, done)
			},
			waits: 105 * time.Second, says: "may still run after 1m45s",
		},
		"a task here is not at its end": {
			hold: func(s *serviceScene) { s.fake.SetServiceTasks(svcName, busy) }, waits: 70 * time.Second,
			says: "-scripted-1 of the service is running",
		},
		"another holds the lock": {
			hold: func(s *serviceScene) { lock(s) }, waits: lockLimit, says: datadir.ErrLocked.Error(),
		},
		"a task shows while the helper waits for the lock": {
			hold: func(s *serviceScene) {
				release := lock(s)
				after(s, 20*time.Second, func() {
					s.fake.SetServiceTasks(svcName, busy)
					release()
				})
			},
			waits: 70 * time.Second, says: "-scripted-1 of the service is running",
		},
		"the container goes after a while": {
			hold: func(s *serviceScene) {
				s.fake.HoldServiceStops(svcName)
				after(s, 30*time.Second, func() { s.fake.LetServiceStops(svcName) })
			},
			restored: true, waits: 30 * time.Second,
		},
		"a task on another node, which cannot reach the data": {
			hold: func(s *serviceScene) {
				s.fake.SetServiceTasks(svcName, dockertest.FakeServiceTask{Node: "node-b", State: "running"})
				s.at("before old_started", func() { s.fake.SetServiceTasks(svcName) })
			},
			restored: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			// The new server runs and is unhealthy, so that its container is there to be held.
			s := newServiceScene(t, c.alter)
			s.newHealth = 1
			var before [3]string
			var from time.Time
			s.at("before new_removed", func() {
				before, from = s.dataFiles(), s.clock.Now()
				c.hold(s)
			})
			if c.restored {
				res := s.fails(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonUnhealthy)
				if got := res.FinishedAt.Sub(from); !res.DataRestored || got < c.waits {
					t.Errorf("data restored %t after %s", res.DataRestored, got)
				}
				return
			}
			res := s.fails(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonRestoreFailed)
			if got := s.dataFiles(); got != before || before[2] == "" || before[0] == before[2] {
				t.Error("a file was touched")
			}
			if res.DataRestored || res.NothingChanged || res.Step != selfupdatewire.StepDBRestored || res.Snapshot != s.plan.Snapshot {
				t.Errorf("result %+v", res)
			}
			if got := res.FinishedAt.Sub(from); got < c.waits || got > c.waits+2*time.Minute {
				t.Errorf("gave up after %s, want %s", got, c.waits)
			}
			if got := s.sent(); len(got) != 2 || got[1].replicas != 0 {
				t.Errorf("writes %+v: the old image was written, or the service is not left at 0", got)
			}
			if got := s.journal().Reason; got != selfupdatewire.ReasonRestoreFailed {
				t.Errorf("the journal says %s", got)
			}
			if logs := s.logs.String(); c.says == "" || !strings.Contains(logs, c.says) ||
				!strings.Contains(logs, "docker service scale "+svcName+"=0") {
				t.Errorf("the log does not say %q and how to hold the service still:\n%s", c.says, logs)
			}
		})
	}
}

// While the service cannot be read or written nothing is restored: swarm would start a task again when its leader is
// back. The helper waits as for an engine that is away (D-50).
func TestServiceBackWithoutLeader(t *testing.T) {
	// lose takes the leader away at the point and gives it back after d, never when d is 0.
	lose := func(s *serviceScene, point string, d time.Duration) (since *time.Time) {
		var lost time.Time
		back := false
		s.at(point, func() {
			lost = s.clock.Now()
			s.fake.LoseQuorum()
		})
		s.each = func() {
			if !back && !lost.IsZero() && d != 0 && s.elapsed(lost) >= d {
				back = true
				s.fake.RegainQuorum()
			}
		}
		return &lost
	}
	for name, point := range map[string]string{
		"before the scale to 0": "before new_removed", "after the scale to 0": "after new_removed",
	} {
		t.Run(name+", for a while", func(t *testing.T) {
			s := newServiceScene(t, exits)
			since := lose(s, point, 4*time.Minute)
			var moved time.Time
			s.at("before db_restored", func() { moved = s.clock.Now() })
			s.fails(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
			if since.IsZero() || moved.Sub(*since) < 4*time.Minute {
				t.Errorf("the files were moved %s after the leader was lost", moved.Sub(*since))
			}
		})
		t.Run(name+", for good", func(t *testing.T) {
			s := newServiceScene(t, exits)
			since := lose(s, point, 0)
			var before [3]string
			s.at("journal logs_saved", func() { before = s.dataFiles() })
			err := s.run(testsupport.Context(t))
			if !errors.Is(err, errEngineAway) || since.IsZero() {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			if res, there := s.result(); there {
				t.Errorf("result %+v", res)
			}
			if got := s.dataFiles(); got != before || before[2] == "" {
				t.Error("a file was touched while the service could not be written")
			}
			// The helper that is started again finds the leader back and goes on.
			s.fake.RegainQuorum()
			s.each = nil
			if err := s.run(testsupport.Context(t)); err == nil {
				t.Fatalf("the update passed\n%s", s.logs)
			}
			s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		})
	}
	t.Run("before the old image, for a while", func(t *testing.T) {
		s := newServiceScene(t, exits)
		since := lose(s, "before old_started", 4*time.Minute)
		s.fails(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		if since.IsZero() || s.elapsed(*since) < 4*time.Minute || s.replicas() != 1 {
			t.Errorf("done %s after the leader was lost, %d replicas", s.elapsed(*since), s.replicas())
		}
	})
	t.Run("before the old image, for good", func(t *testing.T) {
		s := newServiceScene(t, exits)
		lose(s, "before old_started", 0)
		if err := s.run(testsupport.Context(t)); !errors.Is(err, errEngineAway) {
			t.Fatalf("%v\n%s", err, s.logs)
		}
		// The data is back and the result says so. The old server has still to be started.
		s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		s.fake.RegainQuorum()
		s.each = nil
		if err := s.run(testsupport.Context(t)); err == nil {
			t.Fatalf("the update passed\n%s", s.logs)
		}
		s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		if s.replicas() != 1 {
			t.Errorf("%d replicas", s.replicas())
		}
	})
}

// Somebody else may deploy during the way back. What they wrote is theirs (D-07).
func TestServiceBackForeignChange(t *testing.T) {
	// run runs an update whose new server ends at once, with change made by someone else at the moment that begin
	// finds. theirs is the spec as they left it.
	run := func(t *testing.T, begin func(s *serviceScene, change func()), change func(map[string]any),
		outcome selfupdatewire.Outcome,
	) (s *serviceScene, res selfupdatewire.Result, before [3]string) {
		t.Helper()
		s = newServiceScene(t, exits)
		var theirs []byte
		s.at("journal logs_saved", func() { before = s.dataFiles() })
		begin(s, func() {
			if theirs == nil {
				theirs = []byte{} // so that this is not entered again while it writes
				s.elsewise(change)
				theirs = s.spec()
			}
		})
		res = s.fails(outcome, selfupdatewire.ReasonStateChanged)
		if len(theirs) == 0 {
			t.Fatalf("the moment never came\n%s", s.logs)
		}
		if !svcspec.Same(theirs, s.spec()) {
			t.Error("the other change was written over")
		}
		if w := s.writes(); w[len(w)-1] != removeOwn {
			t.Errorf("the helper is still there: %q", last(w))
		}
		return s, res, before
	}
	// look calls change before the helper's first change at the step.
	look := func(step selfupdatewire.Step) func(*serviceScene, func()) {
		return func(s *serviceScene, change func()) {
			s.beforeLook = func() {
				if s.journal().Step == step {
					change()
				}
			}
		}
	}
	for name, c := range map[string]struct {
		begin  func(*serviceScene, func())
		change func(map[string]any)
	}{
		"a deploy before the scale to 0": {look(selfupdatewire.StepNewRemoved), anotherImage},
		"a label while the helper waits for the task to go": {
			func(s *serviceScene, change func()) {
				s.at("before new_removed", func() {
					s.fake.SetServiceTasks(svcName, dockertest.FakeServiceTask{Node: "node-a", State: "running", Desired: "shutdown"})
				})
				s.each = func() {
					if s.journal().Step == selfupdatewire.StepNewRemoved {
						change()
					}
				}
			},
			aLabel,
		},
		"a deploy while the helper waits for the lock": {
			func(s *serviceScene, change func()) {
				release, err := datadir.Lock(s.dataDir())
				if err != nil {
					s.t.Fatal(err)
				}
				s.t.Cleanup(func() { _ = release() })
				s.each = func() {
					if s.journal().Step == selfupdatewire.StepDBRestored {
						change()
						_ = release()
					}
				}
			},
			anotherImage,
		},
	} {
		t.Run("before the files are moved: "+name, func(t *testing.T) {
			s, res, before := run(t, c.begin, c.change, selfupdatewire.OutcomeFailed)
			if got := s.dataFiles(); got != before || before[2] == "" {
				t.Error("a file was touched")
			}
			if res.DataRestored || res.NothingChanged || res.Snapshot != s.plan.Snapshot {
				t.Errorf("result %+v", res)
			}
			if !strings.Contains(s.logs.String(), "backups/"+s.plan.Snapshot) {
				t.Errorf("the log does not name the snapshot:\n%s", s.logs)
			}
		})
	}
	for name, c := range map[string]struct {
		begin  func(*serviceScene, func())
		change func(map[string]any)
	}{
		"a deploy before the old image":         {look(selfupdatewire.StepOldStarted), anotherImage},
		"a deploy while the old server watched": {look(selfupdatewire.StepOldWatched), anotherImage},
		"a label while the old server watched":  {look(selfupdatewire.StepOldWatched), aLabel},
	} {
		t.Run("after they were moved: "+name, func(t *testing.T) {
			s, res, before := run(t, c.begin, c.change, selfupdatewire.OutcomeFailed)
			if got := s.dataFiles(); got[0] != before[2] || got[1] != "" || before[2] == "" {
				t.Error("the database is not the snapshot")
			}
			if !res.DataRestored || res.NothingChanged || res.Snapshot != "" {
				t.Errorf("result %+v", res)
			}
			if !strings.Contains(s.logs.String(), "is put back and is the live database. The service was changed by someone else") {
				t.Errorf("the log does not say what is left:\n%s", s.logs)
			}
		})
	}
}

// A helper that is cut off anywhere on the way back goes on from there, and ends with the old server on the old data.
func TestServiceBackTakenUpAgain(t *testing.T) {
	// points runs an update that goes back and names every point of the way back.
	points := func() []string {
		s := newServiceScene(t, exits)
		var all []string
		s.after = func(step string) error {
			if len(all) > 0 || step == "journal "+string(selfupdatewire.StepLogsSaved) {
				all = append(all, step)
			}
			return nil
		}
		s.fails(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		return all
	}()
	if !slices.Contains(points, "files remove the restored database") || !slices.Contains(points, "after old_started") {
		t.Fatalf("the points of the way back: %q", points)
	}
	for i, point := range points {
		if point == "before remove helper" {
			continue
		}
		t.Run(fmt.Sprintf("%d %s", i, point), func(t *testing.T) {
			s := newServiceScene(t, exits)
			snapshot := s.dataFiles()[2]
			n := -1
			s.cut("", func(step string) bool {
				if n >= 0 || step == "journal "+string(selfupdatewire.StepLogsSaved) {
					n++
				}
				if n >= 0 && step == "before db_restored" && s.replicas() != 0 {
					t.Error("the files are moved while the service has a replica")
				}
				return n == i
			})
			if err := s.runOn(""); err == nil {
				t.Fatalf("the update passed\n%s", s.logs)
			}
			res := s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
			if !res.DataRestored || !strings.Contains(res.TaskError, "non-zero exit (3)") {
				t.Errorf("result %+v", res)
			}
			if got := s.dataFiles(); got[0] != snapshot || got[1] != "" || got[2] != "" {
				t.Errorf("the database is not the snapshot\n%s", s.logs)
			}
			if now, replicas, err := svcspec.Read(s.spec()); err != nil || now != oldPinned || replicas != 1 {
				t.Errorf("the service has %s with %d replicas: %v\n%s", now, replicas, err, s.logs)
			}
			if log, _, there := s.savedLog(); !there || !strings.Contains(log, "the new server is here") {
				t.Errorf("failed.log: %q", log)
			}
		})
	}
}

// An old server that does not answer either is left as it is, and nothing more is tried (D-36).
func TestServiceBackOldUnhealthy(t *testing.T) {
	s := newServiceScene(t, exits)
	s.healthEnds(1)
	var started time.Time
	s.at("before old_watched", func() { started = s.clock.Now() })
	res := s.fails(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonOldUnhealthy)
	if !res.DataRestored || res.NothingChanged || res.Step != selfupdatewire.StepOldWatched || !res.DeliveredAt.IsZero() {
		t.Errorf("result %+v", res)
	}
	if got := s.elapsed(started); got < oldLimit || got > oldLimit+10*time.Second {
		t.Errorf("waited %s", got)
	}
	if s.replicas() != 1 {
		t.Errorf("%d replicas", s.replicas())
	}
	// The owner's update settings go back all the same, and nothing else is written after them.
	want := written{oldPinned, 1, ownersSettings}
	if got := s.sent(); len(got) != 4 || got[2] != (written{oldPinned, 1, switchSettings}) || got[3] != want {
		t.Errorf("writes %+v, want the settings back with %+v", got, want)
	}
	if res.SettingsNotRestored {
		t.Error("the result says that the settings were left behind")
	}
}
