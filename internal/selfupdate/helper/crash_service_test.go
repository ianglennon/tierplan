// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The matrix of crash_test.go over a server that is a task of a swarm service (D-38): a whole update is run, the places
// it comes to are counted, and it is cut off at each of them, changed there by somebody else, or ended there by a
// server. The swarm is the fake that follows its service, and gets on with what it does by itself every few polls of the
// helper (swarmActs). What holds at every place: at most one container of the service runs, the files are moved only
// with no replica and no container that runs, and the snapshot is never gone without having been put back.

// The timing of the matrices, this one and that of crash_test.go. A run is made thousands of times in them, so its
// polls, health checks and signs are far apart: the places are the same, and a long wait has a handful of rounds instead
// of dozens.
const (
	matrixPoll  = 5 * time.Second
	matrixCheck = 30 * time.Second
	matrixBeat  = 30 * time.Second
)

// serviceOutage is one update of the matrix.
type serviceOutage struct {
	name string
	// outcome is how the update ends, and reasons what its result may say: none for updated.
	outcome selfupdatewire.Outcome
	reasons []selfupdatewire.Reason
	// unsettled says that the service keeps the update settings of the switch, and the result says so.
	unsettled bool
	// alter, when set, alters the scene before the engine starts, and begin the scene once it stands.
	alter func(serviceSetup)
	begin func(c *serviceCrash)
}

func wentBack(name string, reasons ...selfupdatewire.Reason) serviceOutage {
	return serviceOutage{name: name, outcome: selfupdatewire.OutcomeRolledBack, reasons: reasons}
}

func newImageIs(outcome dockertest.ServiceOutcome) func(serviceSetup) {
	return func(set serviceSetup) {
		set.options.Images[newPinned] = dockertest.ServiceImage{Outcome: outcome, ExitCode: 3}
	}
}

var serviceForward = serviceOutage{name: "forward", outcome: selfupdatewire.OutcomeUpdated}

// serviceBackOutages are the ways a new server fails. A watch that was cut off and taken up again cannot judge an
// unhealthy server as the first one did, and a task that exits may have been replaced more than once by then.
func serviceBackOutages() []serviceOutage {
	exited := wentBack("the task exits", selfupdatewire.ReasonExited, selfupdatewire.ReasonRestarted)
	exited.alter = newImageIs(dockertest.TaskExits)
	rejected := wentBack("the task is rejected", selfupdatewire.ReasonStartFailed)
	rejected.alter = newImageIs(dockertest.TaskRejected)
	pending := wentBack("the task stays pending", selfupdatewire.ReasonStartFailed)
	pending.alter = newImageIs(dockertest.TaskPending)
	second := wentBack("a second task", selfupdatewire.ReasonRestarted)
	second.begin = func(c *serviceCrash) {
		other := dockertest.FakeServiceTask{ID: "other", Node: "node-a", ContainerID: strings.Repeat("9", 64), State: "running"}
		before := c.each
		c.each = func() {
			before()
			switch j := c.journal(); {
			case slices.Contains(wayBackSteps, j.Step):
				c.fake.SetServiceTasks(svcName)
			case j.NewContainerID != "":
				first := dockertest.FakeServiceTask{ID: "first", Node: "node-a", ContainerID: j.NewContainerID, State: "running"}
				c.fake.SetServiceTasks(svcName, other, first)
			}
		}
	}
	unhealthy := wentBack("the server is unhealthy", selfupdatewire.ReasonUnhealthy, selfupdatewire.ReasonReadyTimeout)
	unhealthy.begin = func(c *serviceCrash) { c.newHealth = 1 }
	return []serviceOutage{exited, rejected, pending, second, unhealthy}
}

// exitsAnd is the outage whose task exits, with what else is wrong on the way back.
func exitsAnd(name string, outcome selfupdatewire.Outcome, reason selfupdatewire.Reason, begin func(*serviceCrash)) serviceOutage {
	o := serviceOutage{name: name, outcome: outcome, reasons: []selfupdatewire.Reason{reason}, begin: begin}
	o.alter = newImageIs(dockertest.TaskExits)
	return o
}

// refusesFrom has swarm refuse every write of the service from the first look of the helper at the step on.
func refusesFrom(step selfupdatewire.Step) func(*serviceCrash) {
	return func(c *serviceCrash) {
		c.beforeLook = func() {
			if c.journal().Step == step {
				c.fake.RefuseServiceUpdates(svcName, "invalid update config")
			}
		}
	}
}

// The ends that are neither of the two plain ones: the update settings stay behind, the data is not put back, the old
// server fails too, and somebody else changes the service once the data is back, where the helper says so with a flag
// and a second result.
var (
	settingsRefused = serviceOutage{
		name: "the settings are refused", outcome: selfupdatewire.OutcomeUpdated, unsettled: true,
		begin: refusesFrom(selfupdatewire.StepObserving),
	}
	serviceOtherBacks = func() []serviceOutage {
		refused := exitsAnd("the settings are refused on the way back", selfupdatewire.OutcomeRolledBack, "",
			refusesFrom(selfupdatewire.StepOldWatched))
		refused.reasons, refused.unsettled = []selfupdatewire.Reason{selfupdatewire.ReasonExited, selfupdatewire.ReasonRestarted}, true
		restore := exitsAnd("the data cannot be put back", selfupdatewire.OutcomeFailed, selfupdatewire.ReasonRestoreFailed,
			func(c *serviceCrash) {
				release, err := datadir.Lock(c.dataDir())
				if err != nil {
					c.t.Fatal(err)
				}
				c.t.Cleanup(func() { _ = release() })
			})
		unhealthy := exitsAnd("the old server is unhealthy too", selfupdatewire.OutcomeFailed, selfupdatewire.ReasonOldUnhealthy,
			func(c *serviceCrash) { c.healthEnds(1) })
		both := exitsAnd("the old server is unhealthy and the settings are refused", selfupdatewire.OutcomeFailed,
			selfupdatewire.ReasonOldUnhealthy, func(c *serviceCrash) {
				c.healthEnds(1)
				refusesFrom(selfupdatewire.StepOldWatched)(c)
			})
		both.unsettled = true
		changed := exitsAnd("a label once the data is back", selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStateChanged,
			func(c *serviceCrash) {
				c.beforeLook = func() {
					if c.journal().Step == selfupdatewire.StepOldWatched {
						c.changes(func() { c.elsewise(aLabel) })
					}
				}
			})
		changed.unsettled = true
		// The scale to 0 and the write of the old image each fail once: the run that meets the failure makes the write again,
		// and a helper that dies between goes on (A-WR-01).
		flaky := exitsAnd("the writes of the way back fail once", selfupdatewire.OutcomeRolledBack, "", nil)
		flaky.reasons = []selfupdatewire.Reason{selfupdatewire.ReasonExited, selfupdatewire.ReasonRestarted}
		flaky.alter = func(set serviceSetup) {
			newImageIs(dockertest.TaskExits)(set)
			var writes atomic.Int32
			set.cfg.WriteFault = func(_, path string) dockertest.Fault {
				if !strings.HasSuffix(path, "/services/"+svcID+"/update") {
					return dockertest.FaultNone
				}
				// The second write of the service is the scale to 0, and the one after its repeat that of the old image.
				if n := writes.Add(1); n == scaleWrite || n == backWrite+1 {
					return dockertest.FaultStatus(http.StatusInternalServerError)
				}
				return dockertest.FaultNone
			}
		}
		return []serviceOutage{refused, restore, unhealthy, both, changed, flaky}
	}()
)

// The outages whose service has, before the update, the failed tasks of an earlier deploy of the same version: a helper
// that is started again must still tell them from its own, by what it wrote down before its first write (B-CR-02).
var (
	afterFailedDeploy = serviceOutage{
		name: "after a failed deploy of the version", outcome: selfupdatewire.OutcomeUpdated,
		begin: func(c *serviceCrash) { c.failedDeployBefore() },
	}
	exitsAfterFailedDeploy = func() serviceOutage {
		o := exitsAnd("the task exits after a failed deploy", selfupdatewire.OutcomeRolledBack, "",
			func(c *serviceCrash) { c.failedDeployBefore() })
		o.reasons = []selfupdatewire.Reason{selfupdatewire.ReasonExited, selfupdatewire.ReasonRestarted}
		return o
	}()
)

func allServiceOutages() []serviceOutage {
	return append([]serviceOutage{serviceForward}, serviceBackOutages()...)
}

// serviceCrash is a scene of one outage, watched after every write of the engine.
type serviceCrash struct {
	*serviceScene
	o serviceOutage
	// boot is the host's boot that the next run of the helper is on.
	boot string
	// original is the spec and snapshot the database as they were before the update, and wrote the database once the new
	// server had written to it.
	original        json.RawMessage
	snapshot, wrote string
	// theirs is the spec as somebody else left it, nil while nobody has changed anything. resultThen is the result there
	// was at that moment, and writesThen how many writes of the service had gone through, theirs included.
	theirs     json.RawMessage
	resultThen *selfupdatewire.Result
	writesThen int
	// passed says that the new server had passed its watch by then, and half that the data was half put back.
	passed, half bool
	// changing says that the writes of this moment are somebody else's.
	changing atomic.Bool

	watching sync.Mutex
	// moved says that the files of the data are not where they were.
	moved bool
}

// serviceScene makes the scene of the outage. more, when set, alters it before the engine starts.
func (o serviceOutage) scene(t *testing.T, more func(serviceSetup)) *serviceCrash {
	t.Helper()
	c := &serviceCrash{o: o, boot: "boot-1"}
	ready := &atomic.Bool{}
	c.serviceScene = newServiceScene(t, func(set serviceSetup) {
		// A short soak and a short limit for the new server to be ready: the watch has the same places then, fewer times.
		set.plan.SoakSeconds, set.plan.ReadyLimitSeconds = 10, 30
		for _, change := range []func(serviceSetup){o.alter, more} {
			if change != nil {
				change(set)
			}
		}
		before := set.cfg.OnWrite
		set.cfg.OnWrite = func(write string) {
			if before != nil {
				before(write)
			}
			// What the write before this one did shows now.
			if ready.Load() && !isCheck(write) {
				c.check("write " + write)
			}
		}
	})
	c.clock.poll = matrixPoll
	c.original, c.snapshot = c.spec(), c.dataFiles()[2]
	c.onStart = func() { c.check("a container's start") }
	c.swarmActs()
	if o.begin != nil {
		o.begin(c)
	}
	ready.Store(true)
	return c
}

func (o serviceOutage) fresh(t *testing.T) *serviceCrash { return o.scene(t, nil) }

// shows is the spec of the service and how many containers of it run, false while the engine or the swarm cannot say.
// It fails no test by itself, since it is asked from the goroutines of the helper's calls and of the fake.
func (c *serviceCrash) shows() (spec json.RawMessage, running int, ok bool) {
	ctx := context.Background()
	_, raw, err := c.client.ServiceInspect(ctx, svcID)
	if err != nil {
		return nil, 0, false
	}
	var doc struct{ Spec json.RawMessage }
	if err := json.Unmarshal(raw, &doc); err != nil {
		c.t.Error(err)
		return nil, 0, false
	}
	rows, err := c.client.ContainersWithLabel(ctx, swarmServiceLabel, svcID)
	if err != nil {
		return nil, 0, false
	}
	for _, row := range rows {
		if row.State == "running" {
			running++
		}
	}
	return doc.Spec, running, true
}

// check is what holds at every place of every run. Once somebody else has changed the service, what runs is their
// doing: then only the snapshot is looked after.
func (c *serviceCrash) check(at string) {
	c.watching.Lock()
	defer c.watching.Unlock()
	data := c.dataFiles()
	gone := !exists(c.snapshotPath())
	moved := gone || !exists(c.live())
	moves := strings.HasPrefix(at, "files ") || moved && !c.moved
	c.moved = moved
	if gone && data[0] != c.snapshot {
		c.t.Errorf("at %q the snapshot is gone and was not put back\n%s", at, c.logs)
	}
	if !gone && data[2] != c.snapshot {
		c.t.Errorf("at %q the snapshot is not the one that was taken", at)
	}
	if c.wrote == "" && len(c.started()) > 0 && !moved {
		c.wrote = data[0]
	}
	spec, running, ok := c.shows()
	if !ok || c.theirs != nil {
		return
	}
	if running > 1 {
		c.t.Errorf("at %q %d containers of the service run\n%s", at, running, c.logs)
	}
	if !moves {
		return
	}
	if _, replicas, err := svcspec.Read(spec); err != nil || replicas != 0 || running != 0 {
		c.t.Errorf("at %q the database is moved with %d replicas and %d containers that run: %v\n%s",
			at, replicas, running, err, c.logs)
	}
}

// runTo runs the helper on the host's boot, with after told of every place, and returns what the run returned.
func (c *serviceCrash) runTo(after func(at string) error) error {
	o := c.options()
	o.BootID = c.boot
	o.Timing = Timing{Poll: matrixPoll, CheckEvery: matrixCheck, BeatEvery: matrixBeat}
	o.After = func(at string) error {
		c.check(at)
		if after != nil {
			return after(at)
		}
		return nil
	}
	return Run(testsupport.Context(c.t), o)
}

// changes is somebody else's change of the service, made once: change writes it. One that leaves the spec as it was is
// none that could be told from no change.
func (c *serviceCrash) changes(change func()) {
	if c.theirs != nil {
		return
	}
	before, _, ok := c.shows()
	if !ok {
		c.t.Error("the service cannot be read at the moment of the change")
		return
	}
	c.watching.Lock()
	c.theirs = before // the writes of the change itself are theirs
	c.watching.Unlock()
	res, there, err := c.folder.ReadResult()
	if err != nil {
		c.t.Error(err)
	}
	journal, _, err := c.folder.ReadJournal()
	if err != nil {
		c.t.Error(err)
	}
	// Read before the change: a server of theirs writes to what it finds.
	half := journal.RestoreState == backup.MarkerRollingBack && exists(c.snapshotPath())
	c.changing.Store(true)
	change()
	c.changing.Store(false)
	after, _, ok := c.shows()
	if !ok {
		c.t.Error("the service cannot be read after the change")
		return
	}
	c.watching.Lock()
	defer c.watching.Unlock()
	if svcspec.Same(before, after) {
		c.theirs = nil
		return
	}
	c.theirs, c.writesThen = after, len(c.fake.ServiceUpdates())
	c.passed, c.half = journal.Step == selfupdatewire.StepUpdated, half
	if there {
		c.resultThen = &res
	}
}

// ended asks that the update is in the state its outage ends in, or, when somebody else has changed the service, in one
// that such a change may end it in. err is what the last run returned.
func (c *serviceCrash) ended(err error) {
	t := c.t
	t.Helper()
	res, there := c.result()
	if !there {
		t.Fatalf("no result: %v\n%s", err, c.logs)
	}
	c.holdsNoSecret()
	if state := c.state(helperID); state != "" {
		t.Errorf("the helper is %s: %v", state, err)
	}
	if res.By != selfupdatewire.PartyHelper || !res.Service {
		t.Errorf("result %+v", res)
	}
	if c.theirs != nil && c.o.outcome != selfupdatewire.OutcomeFailed {
		c.endedAfterTheChange(res)
		return
	}
	// Swarm finishes what it does by itself, such as a replacement that waits.
	for range 2 {
		c.fake.StepService(svcName)
	}

	reasons := c.o.reasons
	if len(reasons) == 0 {
		reasons = []selfupdatewire.Reason{""}
	}
	if res.Outcome != c.o.outcome || !slices.Contains(reasons, res.Reason) {
		t.Fatalf("want %s %v: %v, result %+v\n%s", c.o.outcome, reasons, err, res, c.logs)
	}
	if res.Outcome == selfupdatewire.OutcomeUpdated && err != nil {
		t.Errorf("updated, and the run says %v", err)
	}
	if res.SettingsNotRestored != c.o.unsettled {
		t.Errorf("settings left behind %t, want %t\n%s", res.SettingsNotRestored, c.o.unsettled, c.logs)
	}

	image, replicas, running := oldPinned, uint64(1), 1
	data := c.dataFiles()
	switch {
	case res.Outcome == selfupdatewire.OutcomeUpdated:
		image = newPinned
		rows, version := c.database()
		if data[0] != c.wrote || c.wrote == "" || data[2] != c.snapshot || !slices.Equal(rows, []string{"before", "after"}) || version != 2 {
			t.Errorf("the database is not as the new server left it: %q, schema %d, a snapshot of %d bytes", rows, version, len(data[2]))
		}
	case res.Reason == selfupdatewire.ReasonRestoreFailed:
		image, replicas, running = newPinned, 0, 0
		if res.DataRestored || data[2] != c.snapshot || data[0] == c.snapshot || res.Snapshot != c.plan.Snapshot {
			t.Errorf("a file was touched, or the snapshot is not named: %+v", res)
		}
	default:
		if !res.DataRestored || data[0] != c.snapshot || data[1] != "" || data[2] != "" {
			t.Errorf("the database is not the snapshot: restored %t, %d and %d bytes, a snapshot of %d\n%s",
				res.DataRestored, len(data[0]), len(data[1]), len(data[2]), c.logs)
		}
	}

	spec, up, ok := c.shows()
	if !ok {
		t.Fatal("the service cannot be read")
	}
	if now, n, err := svcspec.Read(spec); err != nil || now != image || n != replicas || up != running {
		t.Errorf("the service has %s with %d replicas and %d that run, want %s, %d, %d: %v\n%s",
			now, n, up, image, replicas, running, err, c.logs)
	}
	settings := &ownersSettings
	if c.o.unsettled || res.Reason == selfupdatewire.ReasonRestoreFailed {
		settings = &switchSettings
	}
	if got := c.settings(); got == nil || *got != *settings {
		t.Errorf("update settings %+v, want %+v\n%s", got, settings, c.logs)
	}
	if c.theirs != nil {
		c.theirsStand()
	}
}

// theirsStand asks that the service is as somebody else left it, and that no write after theirs made it another.
func (c *serviceCrash) theirsStand() {
	c.t.Helper()
	spec, _, ok := c.shows()
	if !ok || !svcspec.Same(c.theirs, spec) {
		c.t.Errorf("the other change was written over\n%s", c.logs)
	}
	for _, u := range c.fake.ServiceUpdates()[c.writesThen:] {
		if !svcspec.Same(u.Raw, c.theirs) {
			c.t.Errorf("a write over the other change\n%s", c.logs)
		}
	}
}

// endedAfterTheChange is ended once somebody else has changed the service: failed with state_changed, or updated or
// rolled back where that was final already, or could not be told from what the helper writes itself. Their spec stands,
// and the snapshot is there or has been put back.
func (c *serviceCrash) endedAfterTheChange(res selfupdatewire.Result) {
	t := c.t
	t.Helper()
	final := selfupdatewire.Outcome("")
	if c.resultThen != nil {
		final = c.resultThen.Outcome
	}
	failed := res.Outcome == selfupdatewire.OutcomeFailed && res.Reason == selfupdatewire.ReasonStateChanged
	data := c.dataFiles()
	switch {
	case final == selfupdatewire.OutcomeUpdated:
		if res.Outcome != selfupdatewire.OutcomeUpdated {
			t.Errorf("the update was final, and is now %+v", res)
		}
	case failed:
	case c.passed && res.Outcome == selfupdatewire.OutcomeUpdated:
		// The watch was passed and written down: a helper that lived says so, one that was started again looks again.
	case c.half && res.Reason == selfupdatewire.ReasonRestoreFailed && res.Outcome == selfupdatewire.OutcomeFailed &&
		c.theirReplicas() > 0:
		// Their server runs, so the rest of the move cannot be made: said, with the snapshot named.
		if res.Snapshot != c.plan.Snapshot || data[2] != c.snapshot {
			t.Errorf("the snapshot is not there and named: %+v", res)
		}
	case res.Outcome == selfupdatewire.OutcomeRolledBack &&
		(final == selfupdatewire.OutcomeRolledBack || svcspec.Same(c.theirs, c.original)):
	default:
		t.Errorf("want failed state_changed, the result was %q then: %+v\n%s", final, res, c.logs)
	}
	// A move that was under way is finished, unless their server runs on the data.
	if c.half && !res.DataRestored && res.Reason != selfupdatewire.ReasonRestoreFailed {
		t.Errorf("the data was left half moved: %+v\n%s", res, c.logs)
	}
	if !c.half && !exists(c.live()) {
		t.Errorf("there is no database: %+v\n%s", res, c.logs)
	}
	switch {
	case res.DataRestored:
		if data[0] != c.snapshot || data[2] != "" {
			t.Errorf("the data is not the snapshot: %+v", res)
		}
	case data[2] != c.snapshot:
		t.Errorf("the snapshot is gone: %+v\n%s", res, c.logs)
	case failed && !res.NothingChanged && res.Snapshot != c.plan.Snapshot:
		t.Errorf("the snapshot is not named: %+v\n%s", res, c.logs)
	}
	c.theirsStand()
}

// theirReplicas is how many replicas somebody else's change left the service.
func (c *serviceCrash) theirReplicas() uint64 {
	_, replicas, err := svcspec.Read(c.theirs)
	if err != nil {
		c.t.Error(err)
	}
	return replicas
}

func TestCrashServiceForward(t *testing.T) {
	for _, o := range []serviceOutage{serviceForward, settingsRefused, afterFailedDeploy, exitsAfterFailedDeploy} {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			dieEverywhere(t, o.fresh, nil)
		})
	}
}

func TestCrashServiceBackward(t *testing.T) {
	for _, o := range append(serviceBackOutages(), serviceOtherBacks...) {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			dieEverywhere(t, o.fresh, nil)
		})
	}
}

// The helper dies a second time while it goes on, at each place of the second run. For each direction one outage is
// taken: the forward update, and the one whose server is unhealthy, whose way back has a server to stop and is the
// longest. With the first death at every place the package takes far more than the plan's 6 minutes under the race
// detector, so it is at every third of the run's places, each name counted once: the 1st, 4th, 7th and so on.
func TestCrashServiceTwice(t *testing.T) {
	for _, o := range []serviceOutage{serviceForward, serviceBackOutages()[4]} {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			seen := map[string]bool{}
			for i, place := range placesOf(t, o.fresh(t)) {
				if seen[place] {
					continue
				}
				seen[place] = true
				if len(seen)%(3*stride) != 1 {
					continue
				}
				t.Run(fmt.Sprintf("%03d %s", i+1, place), func(t *testing.T) {
					t.Parallel()
					for j := 1; ; j++ {
						c := o.fresh(t)
						if died, err := dieAt(c, i+1, nil); !died {
							t.Fatalf("the run did not come to its place: %v", err)
						}
						died, err := dieAt(c, j, nil)
						if !died {
							// The second run has no more places.
							c.ended(err)
							return
						}
						c.ended(c.runTo(nil))
						if t.Failed() {
							t.Fatalf("after the second death at place %d of the second run", j)
						}
					}
				})
			}
		})
	}
}

// The engine starts again at each place, which takes the helper with it: once with the same boot of the host, as after
// a restart of the engine alone, and once with another. Swarm makes a new task then, which after a reboot the watch
// waits for. A server whose task the engine's restart alone ended has exited, and that is rolled back like any exit
// (D-29).
func TestCrashServiceWithEngineRestart(t *testing.T) {
	ended := []selfupdatewire.Reason{selfupdatewire.ReasonExited, selfupdatewire.ReasonRestarted}
	for _, o := range allServiceOutages() {
		for how, c := range map[string]struct{ reboot, graceful bool }{
			"the engine":                   {},
			"the engine, shut down":        {graceful: true},
			"the host":                     {reboot: true},
			"the host, shut down in order": {reboot: true, graceful: true},
		} {
			// An engine that was shut down in order takes a running task's container with it, which changes what is there
			// only for the updates that have one running.
			if c.graceful && o.name != serviceForward.name && o.name != "the server is unhealthy" {
				continue
			}
			t.Run(o.name+", "+how, func(t *testing.T) {
				t.Parallel()
				fresh := func(t *testing.T) *serviceCrash {
					return o.scene(t, func(set serviceSetup) { set.options.GracefulRestart = c.graceful })
				}
				restart := func(s *serviceCrash) {
					s.fake.RestartEngine()
					if c.reboot {
						s.boot = "boot-2"
					}
					s.check("the engine's restart")
				}
				places := placesOf(t, fresh(t))
				for i, place := range places {
					if i%stride != 0 {
						continue
					}
					t.Run(fmt.Sprintf("%03d %s", i+1, place), func(t *testing.T) {
						t.Parallel()
						s := fresh(t)
						if died, err := dieAt(s, i+1, func() { restart(s) }); !died {
							t.Fatalf("the run did not come to its place: %v", err)
						}
						err := s.runTo(nil)
						res, _ := s.result()
						switch {
						case o.outcome == selfupdatewire.OutcomeRolledBack:
							s.o.reasons = append(slices.Clone(o.reasons), ended...)
							// The second task of this outage is one that only the list names: after a reboot the helper waits for a
							// task with a container of this boot, and the list has none.
							if c.reboot && o.name == "a second task" {
								s.o.reasons = append(s.o.reasons, selfupdatewire.ReasonStartFailed)
							}
						case !c.reboot && res.Outcome == selfupdatewire.OutcomeRolledBack:
							// The restart ended the new server.
							s.o.outcome, s.o.reasons = selfupdatewire.OutcomeRolledBack, ended
						}
						s.ended(err)
					})
				}
			})
		}
	}
}

// Somebody deploys the stack at each place, as the helper goes on and as it dies there: the unchanged file, a file with
// another image, a label more, or a label and no replica, or they scale the service to 1.
func TestCrashServiceForeignChange(t *testing.T) {
	deploys := map[string]func(c *serviceCrash){
		"the stack as it was": func(c *serviceCrash) { c.redeploy(c.original) },
		"another image":       func(c *serviceCrash) { c.deploy(anotherImage) },
		"a label":             func(c *serviceCrash) { c.deploy(aLabel) },
		"scaled to 1":         func(c *serviceCrash) { c.elsewise(scaledTo(1)) },
		"a label and no replica": func(c *serviceCrash) {
			c.deploy(func(spec map[string]any) { aLabel(spec); scaledTo(0)(spec) })
		},
	}
	for _, o := range []serviceOutage{serviceForward, serviceBackOutages()[4]} {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			places := placesOf(t, o.fresh(t))
			for name, deploy := range deploys {
				for i, place := range places {
					if i%stride != 0 {
						continue
					}
					for _, dies := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s at %03d %s, dies %v", name, i+1, place, dies), func(t *testing.T) {
							t.Parallel()
							c := o.fresh(t)
							seen := 0
							err := c.runTo(func(string) error {
								if seen++; seen != i+1 {
									return nil
								}
								c.changes(func() { deploy(c) })
								if dies {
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
				}
			}
		})
	}
}

// deploy is a docker stack deploy of the file the service came from, with change made to it.
func (c *serviceCrash) deploy(change func(map[string]any)) {
	var spec map[string]any
	if err := json.Unmarshal(c.original, &spec); err != nil {
		c.t.Error(err)
		return
	}
	change(spec)
	raw, err := json.Marshal(spec)
	if err != nil {
		c.t.Error(err)
		return
	}
	c.redeploy(raw)
}

// A server's result appears at each place where there is none yet: the helper changes nothing more (D-74). It appears
// while the helper goes on and as it dies. Between the two ends of the putting back of the data there is no such place
// to take, since a move that is out is not given up half-way: no server runs then, so none can have ended the update.
func TestCrashServiceEndedByTheServer(t *testing.T) {
	for _, o := range append(allServiceOutages(), serviceOtherBacks[1], serviceOtherBacks[2]) {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			moving := false
			for i, place := range placesOf(t, o.fresh(t)) {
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
				for _, dies := range []bool{false, true} {
					t.Run(fmt.Sprintf("%03d %s, dies %v", i+1, place, dies), func(t *testing.T) {
						t.Parallel()
						c := o.fresh(t)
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
						// A helper that was about to say that the data is not put back says so to nobody, and ends with it.
						if err != nil && o.outcome != selfupdatewire.OutcomeFailed {
							t.Errorf("%v", err)
						}
						c.unchanged(at, "")
					})
				}
			}
		})
	}
}

// The engine did a write and its answer is lost with the helper, or the write never reached it: the journal cannot say
// which. After every write of every run the invariants hold (check).
func TestCrashServiceInvariants(t *testing.T) {
	for _, o := range append(allServiceOutages(), serviceOtherBacks...) {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			// helpers says that the write is one of the helper's.
			helpers := func(c *serviceCrash, path string) bool {
				return !strings.HasPrefix(path, "/exec/") && !c.changing.Load()
			}
			var writes atomic.Int32
			var clean *serviceCrash
			clean = o.scene(t, func(set serviceSetup) {
				set.cfg.WriteFault = func(_, path string) dockertest.Fault {
					if helpers(clean, path) {
						writes.Add(1)
					}
					return dockertest.FaultNone
				}
			})
			clean.ended(clean.runTo(nil))
			for n := range int(writes.Load()) {
				for how, fault := range map[string]dockertest.Fault{"the answer": dockertest.FaultAfter, "the request": dockertest.FaultBefore} {
					t.Run(fmt.Sprintf("write %02d, %s is lost", n+1, how), func(t *testing.T) {
						t.Parallel()
						var sent atomic.Int32
						var lost atomic.Bool
						var c *serviceCrash
						c = o.scene(t, func(set serviceSetup) {
							set.cfg.WriteFault = func(_, path string) dockertest.Fault {
								if helpers(c, path) && sent.Add(1) == int32(n+1) { //nolint:gosec // G115: a test's count
									lost.Store(true)
									return fault
								}
								return dockertest.FaultNone
							}
						})
						died := false
						err := c.runTo(func(string) error {
							if lost.Load() && !died {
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
			}
		})
	}
}

// hung makes the nth write of the service one that never answers: the engine takes it, or not, meanwhile is run, and the
// helper waits for its limit. released says that the helper has gone on without an answer.
type hung struct {
	nth       int32
	taken     bool
	meanwhile func()
	sent      atomic.Int32
	held      atomic.Bool
	released  atomic.Bool
	let       chan struct{}
	scene     *serviceCrash
	onlyOnce  sync.Once
}

func (h *hung) release() { h.onlyOnce.Do(func() { close(h.let) }) }

func (h *hung) fault(_, path string) dockertest.Fault {
	if !strings.HasSuffix(path, "/services/"+svcID+"/update") || h.sent.Add(1) != h.nth {
		return dockertest.FaultNone
	}
	hold := func() {
		if h.meanwhile != nil {
			h.meanwhile()
		}
		h.held.Store(true)
		h.scene.clock.Advance(callTimeout + time.Second)
		<-h.let
	}
	if h.taken {
		return dockertest.FaultAfterHeld(hold)
	}
	return dockertest.FaultBeforeHeld(hold)
}

// A write of the service that never answers is waited for to its limit and then looked at again: what swarm has taken
// is not sent twice, and what it has not is. The same when the helper dies right after, and when somebody else takes
// the write back while it is out: it is not made a second time.
func TestCrashServiceWriteNeverAnswers(t *testing.T) {
	// takenBack is what somebody else does that undoes a write of the helper, by the image and replicas it leaves.
	takenBack := func(c *serviceCrash) {
		_, raw, err := c.client.ServiceInspect(context.Background(), svcID)
		if err != nil {
			c.t.Error(err)
			return
		}
		var doc struct {
			Spec, PreviousSpec json.RawMessage
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			c.t.Error(err)
			return
		}
		c.changes(func() { c.redeploy(doc.PreviousSpec) })
	}
	for _, o := range []serviceOutage{serviceForward, serviceBackOutages()[0]} {
		// The writes of the run, the owner's update settings last. Taking that one back leaves the spec the helper had
		// before it, which it cannot tell from its own, so it writes the settings again: that row is left out.
		writes := 2
		if o.outcome == selfupdatewire.OutcomeRolledBack {
			writes = 4
		}
		for nth := 1; nth <= writes; nth++ {
			for name, c := range map[string]struct{ taken, dies, takenBack bool }{
				"taken":                          {taken: true},
				"not taken":                      {},
				"taken, and the helper dies":     {taken: true, dies: true},
				"not taken, and the helper dies": {dies: true},
				"taken and taken back":           {taken: true, takenBack: true},
			} {
				if c.takenBack && nth == writes {
					continue
				}
				t.Run(fmt.Sprintf("%s, write %d %s", o.name, nth, name), func(t *testing.T) {
					t.Parallel()
					h := &hung{nth: int32(nth), taken: c.taken, let: make(chan struct{})} //nolint:gosec // G115: a test's count
					h.scene = o.scene(t, func(set serviceSetup) { set.cfg.WriteFault = h.fault })
					s := h.scene
					t.Cleanup(h.release)
					if c.takenBack {
						h.meanwhile = func() { takenBack(s) }
					}
					before := s.each
					s.each = func() {
						if h.held.Load() {
							h.release()
							h.released.Store(true)
						}
						before()
					}
					died := false
					err := s.runTo(func(string) error {
						if c.dies && !died && h.released.Load() {
							died = true
							return errDies
						}
						return nil
					})
					if errors.Is(err, errDies) {
						err = s.runTo(nil)
					}
					if !h.held.Load() {
						t.Fatalf("the write was not held: %v\n%s", err, s.logs)
					}
					if c.takenBack && s.theirs == nil {
						t.Fatal("nothing was taken back")
					}
					s.ended(err)
					if errors.Is(err, dockerx.ErrServiceChanged) {
						t.Errorf("the run ends with a stale write: %v", err)
					}
				})
			}
		}
	}
}
