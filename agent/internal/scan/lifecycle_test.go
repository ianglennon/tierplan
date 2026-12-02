// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/agent/internal/selfmaint"
	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The scan service is what the uninstall stops before it removes the scanner.
var _ selfmaint.ScannerStopper = (*Service)(nil)

// offResult sends a scan_off on a new stream and reads the answer.
func (r *serveRig) offResult(t *testing.T, id string) scanwire.ScanOffResult {
	t.Helper()
	c := r.open(scanwire.ScanOff{T: scanwire.TypeScanOff, ID: id})
	f := c.next(t, "scan_off_result")
	if f.typ != scanwire.TypeScanOffResult {
		t.Fatalf("frame type = %q, want scan_off_result", f.typ)
	}
	var res scanwire.ScanOffResult
	if err := json.Unmarshal(f.raw, &res); err != nil {
		t.Fatalf("decode scan_off_result: %v", err)
	}
	return res
}

// state says how many containers the fake holds and whether the scanner volume is
// there.
func (f *fakeEngine) state() (containers int, volume bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, volume = f.volumes[scanwire.VolumeName]
	return len(f.containers), volume
}

// removalOrder returns the container and volume removals the fake saw, in order.
func (f *fakeEngine) removalOrder() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var order []string
	for _, e := range f.events {
		if e == "remove" || e == "volume-remove" {
			order = append(order, e)
		}
	}
	return order
}

func (f *fakeEngine) volumeRemoveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.volumeRemoves)
}

// leaveScanner runs one job to the end, so the host holds a scanner container and
// the scanner volume.
func (r *serveRig) leaveScanner(t *testing.T) {
	t.Helper()
	r.open(r.request("left-behind", scantest.FixtureRef)).resultOK(t, scantest.FixtureRef)
	if n, vol := r.eng.state(); n != 1 || !vol {
		t.Fatalf("after a scan the host holds %d containers and volume=%v, want 1 and true", n, vol)
	}
}

func TestScanOffRemovesContainerAndVolume(t *testing.T) {
	r := newServeRig(t, 0, nil)
	r.leaveScanner(t)

	res := r.offResult(t, "off-1")
	if res.ID != "off-1" || !res.Removed || res.Error != "" {
		t.Fatalf("scan_off_result = %+v, want off-1 removed with no error", res)
	}
	if n, vol := r.eng.state(); n != 0 || vol {
		t.Errorf("after scan_off the host holds %d containers and volume=%v, want none", n, vol)
	}
	if got, want := r.eng.removalOrder(), []string{"remove", "volume-remove"}; !slices.Equal(got, want) {
		t.Errorf("removals = %v, want %v: the container goes before the volume that it mounts", got, want)
	}
	if !r.svc.IsOff() {
		t.Error("the service does not report off after a scan_off")
	}
}

func TestScanOffEndsQueuedAndRunningJobsWithStopped(t *testing.T) {
	r := newServeRig(t, 1, nil)
	running := r.open(r.request("job-1", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	queued := r.open(r.request("job-2", r.image()))
	queued.accepted(t)

	res := r.offResult(t, "off-2")
	if !res.Removed {
		t.Fatalf("scan_off_result = %+v, want removed", res)
	}
	for name, c := range map[string]*scanClient{"running": running, "queued": queued} {
		got := c.result(t)
		if got.Error != scanwire.ErrStopped || got.Report != nil {
			t.Errorf("%s job result = %+v, want stopped", name, got)
		}
	}
	if n, vol := r.eng.state(); n != 0 || vol {
		t.Errorf("after scan_off the host holds %d containers and volume=%v, want none", n, vol)
	}
}

func TestScanOffWithNothingPresentIsRemoved(t *testing.T) {
	r := newServeRig(t, 0, nil)
	res := r.offResult(t, "off-3")
	if res.ID != "off-3" || !res.Removed || res.Error != "" {
		t.Fatalf("scan_off_result = %+v, want off-3 removed: nothing present counts as removed", res)
	}
	if n := r.eng.createCount(); n != 0 {
		t.Errorf("containers created = %d, want 0: turning off must not make the scanner", n)
	}
}

func TestScanOffRemoveFailure(t *testing.T) {
	r := newServeRig(t, 0, nil)
	r.leaveScanner(t)
	r.eng.mu.Lock()
	r.eng.errs["VolumeRemove"] = errors.New("409 Conflict: volume is in use")
	r.eng.mu.Unlock()

	res := r.offResult(t, "off-4")
	if res.Removed || res.Error != scanwire.OffErrRemoveFailed {
		t.Fatalf("scan_off_result = %+v, want removed false with remove_failed", res)
	}
	if n, vol := r.eng.state(); n != 0 || !vol {
		t.Errorf("host holds %d containers and volume=%v, want the container gone and the volume still there", n, vol)
	}

	// The engine recovers: the next scan_off finishes the job.
	r.eng.mu.Lock()
	delete(r.eng.errs, "VolumeRemove")
	r.eng.mu.Unlock()
	if res := r.offResult(t, "off-5"); !res.Removed || res.Error != "" {
		t.Fatalf("second scan_off = %+v, want removed", res)
	}
	if _, vol := r.eng.state(); vol {
		t.Error("the volume is still there after the second scan_off")
	}
}

func TestRequestAfterOffRecreatesLazily(t *testing.T) {
	r := newServeRig(t, 0, nil)
	r.leaveScanner(t)
	if res := r.offResult(t, "off-6"); !res.Removed {
		t.Fatalf("scan_off_result = %+v, want removed", res)
	}
	if n := r.eng.createCount(); n != 1 {
		t.Fatalf("containers created = %d before the next request, want 1: nothing is made until asked", n)
	}

	r.open(r.request("after-off", scantest.FixtureRef)).resultOK(t, scantest.FixtureRef)
	if n := r.eng.createCount(); n != 2 {
		t.Errorf("containers created = %d, want 2: the request makes the container again", n)
	}
	if n, vol := r.eng.state(); n != 1 || !vol {
		t.Errorf("host holds %d containers and volume=%v, want both made again", n, vol)
	}
	if r.svc.IsOff() {
		t.Error("the service still reports off after a request")
	}
}

// awaitRemoved waits for the engine to remove a container.
func (f *fakeEngine) awaitRemoved(t *testing.T) {
	t.Helper()
	testsupport.Await(t, "the agent to remove the scanner container", f.removed)
}

func TestIdleTimeoutRemovesContainerKeepsVolume(t *testing.T) {
	r := newServeRig(t, 0, nil)
	r.leaveScanner(t)
	r.clk.awaitHeld(t, IdleTimeout, 1)
	if n, _ := r.eng.state(); n != 1 {
		t.Fatalf("containers = %d before the idle timeout, want 1", n)
	}

	r.clk.fireFor(IdleTimeout)
	r.eng.awaitRemoved(t)
	if n, vol := r.eng.state(); n != 0 || !vol {
		t.Errorf("after the idle stop the host holds %d containers and volume=%v, want none and true", n, vol)
	}
	if n := r.eng.volumeRemoveCount(); n != 0 {
		t.Errorf("VolumeRemove was called %d times, want 0: an idle stop never removes the volume", n)
	}
	if r.svc.IsOff() {
		t.Error("an idle stop is not scanning off")
	}

	// The next request makes the container again and works.
	r.open(r.request("after-idle", scantest.FixtureRef)).resultOK(t, scantest.FixtureRef)
	if n := r.eng.createCount(); n != 2 {
		t.Errorf("containers created = %d, want 2", n)
	}
}

func TestNewJobCancelsIdleTimer(t *testing.T) {
	r := newServeRig(t, 0, nil)
	r.leaveScanner(t)
	r.clk.awaitHeld(t, IdleTimeout, 1)

	// The second scan is held, so it is running when the first timer fires.
	r.gate.mu.Lock()
	r.gate.block = 2
	r.gate.mu.Unlock()
	c := r.open(r.request("job-2", scantest.FixtureRef))
	testsupport.Await(t, "the first scan's start report", r.gate.started)
	testsupport.Await(t, "the second scan to start", r.gate.started)
	r.clk.fireFor(IdleTimeout)

	r.gate.open()
	c.resultOK(t, scantest.FixtureRef)
	// The timer was cancelled when the job started, so the end of the job arms a
	// new one; had the old one stayed, the scheduler would not.
	r.clk.awaitHeld(t, IdleTimeout, 1)
	r.eng.mu.Lock()
	removes := r.eng.removes
	r.eng.mu.Unlock()
	if removes != 0 {
		t.Errorf("containers removed = %d, want 0: a request cancels the idle timer", removes)
	}
	if n := r.eng.createCount(); n != 1 {
		t.Errorf("containers created = %d, want 1: the job used the container that was there", n)
	}
}

func TestLimitChangeDrainsAndRecreates(t *testing.T) {
	r := newServeRig(t, 1, func(c *Config) { c.Ceilings.Concurrency = 2 })
	first := r.open(r.request("job-1", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	r.eng.mu.Lock()
	firstMemory := r.eng.lastSpec.HostConfig.Memory
	r.eng.mu.Unlock()

	// Concurrency is 2, so only the different limits keep this job waiting.
	lower := r.request("job-2", scantest.FixtureRef)
	lower.Limits = &scanwire.Limits{MemoryBytes: 1 << 30}
	second := r.open(lower)
	second.accepted(t)

	r.gate.open()
	first.resultOK(t, scantest.FixtureRef)
	second.resultOK(t, scantest.FixtureRef)

	if n := r.gate.maxInflight(); n != 1 {
		t.Errorf("scans in flight at once = %d, want 1: the job with other limits waits until the container is empty", n)
	}
	if n := r.eng.createCount(); n != 2 {
		t.Fatalf("containers created = %d, want 2: the container is made again with the new limits", n)
	}
	r.eng.mu.Lock()
	secondMemory := r.eng.lastSpec.HostConfig.Memory
	r.eng.mu.Unlock()
	if want := int64(2) * (1 << 30); secondMemory != want || secondMemory >= firstMemory {
		t.Errorf("second container memory = %d (first %d), want %d: concurrency times the lower per-scan memory", secondMemory, firstMemory, want)
	}
}

func TestHardDeadlineStopsOtherRunningJobs(t *testing.T) {
	r := newServeRig(t, 0, func(c *Config) { c.Ceilings.Concurrency = 2 })
	// The first two scans hang until the container is killed and then die as the
	// kill makes them; later scans run normally.
	var (
		mu      sync.Mutex
		scans   int
		started = make(chan int, 8)
	)
	r.eng.script = func(x *execRun) int {
		if len(x.Cmd) < 2 || x.Cmd[1] != "scan" {
			return r.eng.wrapper(x)
		}
		mu.Lock()
		scans++
		n := scans
		mu.Unlock()
		started <- n
		if n <= 2 {
			<-x.Killed
			return 137
		}
		return r.eng.wrapper(x)
	}

	short := r.request("overran", scantest.FixtureRef)
	short.BudgetSeconds = 60
	a := r.open(short)
	other := r.open(r.request("bystander", r.image()))
	testsupport.Await(t, "the first scan to start", started)
	testsupport.Await(t, "the second scan to start", started)

	// Only the 60 s job's deadline (budget plus grace) fires.
	r.clk.awaitHeld(t, 60*time.Second+HardDeadlineGrace, 1)
	r.clk.fireFor(60*time.Second + HardDeadlineGrace)

	if res := a.result(t); res.Error != scanwire.ErrTimeout {
		t.Errorf("the job that overran: result = %+v, want timeout", res)
	}
	if res := other.result(t); res.Error != scanwire.ErrStopped || res.Report != nil {
		t.Errorf("the job in the same container: result = %+v, want stopped", res)
	}

	r.open(r.request("next", scantest.FixtureRef)).resultOK(t, scantest.FixtureRef)
	if n := r.eng.createCount(); n != 2 {
		t.Errorf("containers created = %d, want 2: the next job gets a fresh container", n)
	}
}

func TestStopEndsEverythingAndRefusesNew(t *testing.T) {
	r := newServeRig(t, 1, nil)
	running := r.open(r.request("job-1", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	queued := r.open(r.request("job-2", r.image()))
	queued.accepted(t)

	ctx, cancel := context.WithTimeout(t.Context(), testsupport.Deadline)
	defer cancel()
	r.svc.Stop(ctx)

	for name, c := range map[string]*scanClient{"running": running, "queued": queued} {
		if got := c.result(t); got.Error != scanwire.ErrStopped || got.Report != nil {
			t.Errorf("%s job result = %+v, want stopped", name, got)
		}
	}
	if n, vol := r.eng.state(); n != 0 || !vol {
		t.Errorf("after Stop the host holds %d containers and volume=%v, want none and true: the uninstall removes the volume", n, vol)
	}
	if n := r.eng.volumeRemoveCount(); n != 0 {
		t.Errorf("VolumeRemove was called %d times by Stop, want 0", n)
	}

	late := r.open(r.request("job-3", scantest.FixtureRef)).result(t)
	if late.Error != scanwire.ErrStopped {
		t.Errorf("request after Stop: result = %+v, want stopped", late)
	}
	if n := r.eng.createCount(); n != 1 {
		t.Errorf("containers created = %d, want 1: nothing is made after Stop", n)
	}
}

// While a deadline's kill and removal of the container are in flight, no job
// starts: it would reuse or race the dying container (AG-08). Once they are done
// the waiting job runs in a fresh container.
func TestNoJobStartsWhileTheContainerIsBeingKilled(t *testing.T) {
	r := newServeRig(t, 0, func(c *Config) { c.Ceilings.Concurrency = 2 })
	started := make(chan int, 8)
	var (
		mu    sync.Mutex
		scans int
	)
	r.eng.script = func(x *execRun) int {
		if len(x.Cmd) < 2 || x.Cmd[1] != "scan" {
			return r.eng.wrapper(x)
		}
		mu.Lock()
		scans++
		n := scans
		mu.Unlock()
		started <- n
		if n == 1 {
			<-x.Killed
			return 137
		}
		return r.eng.wrapper(x)
	}
	killing, releaseKill := make(chan struct{}, 1), make(chan struct{})
	held := make(chan struct{}, 8)
	r.eng.mu.Lock()
	r.eng.onKill = func() {
		killing <- struct{}{}
		<-releaseKill
	}
	r.eng.mu.Unlock()
	r.svc.mu.Lock()
	r.svc.onKillWait = func() {
		select {
		case held <- struct{}{}:
		default:
		}
	}
	r.svc.mu.Unlock()

	short := r.request("overran", scantest.FixtureRef)
	short.BudgetSeconds = 60
	a := r.open(short)
	testsupport.Await(t, "the first scan to start", started)
	r.clk.awaitHeld(t, 60*time.Second+HardDeadlineGrace, 1)
	r.clk.fireFor(60*time.Second + HardDeadlineGrace)
	testsupport.Await(t, "the kill to start", killing)

	// Concurrency is 2 and one slot is free, but the container is being killed.
	next := r.image()
	c := r.open(r.request("next", next))
	c.accepted(t)
	testsupport.Await(t, "the scheduler to hold the job back", held)
	if n := r.eng.execCount(); n != 1 {
		t.Fatalf("execs = %d while the kill is in flight, want 1", n)
	}
	if running, waiting := r.svc.counts(); running != 1 || waiting != 1 {
		t.Fatalf("running, waiting = %d, %d while the kill is in flight, want 1, 1", running, waiting)
	}

	close(releaseKill)
	if res := a.result(t); res.Error != scanwire.ErrTimeout {
		t.Errorf("the job that overran: result = %+v, want timeout", res)
	}
	c.resultOK(t, next)
	if n := r.eng.createCount(); n != 2 {
		t.Errorf("containers created = %d, want 2: the held job runs in a fresh container", n)
	}
}

// A read-only agent never removes Docker objects (IN-01): scan_off ends the scans
// but leaves the scanner's container and volume and says it did not remove them,
// and the start-up sweep removes nothing.
func TestAReadOnlyAgentRemovesNothing(t *testing.T) {
	r := newServeRig(t, 1, func(c *Config) { c.ReadOnly = true })
	running := r.open(r.request("job-1", scantest.FixtureRef))
	testsupport.Await(t, "the scan to start", r.gate.started)

	res := r.offResult(t, "off-ro")
	if res.Removed || res.Error != scanwire.OffErrRemoveFailed {
		t.Fatalf("scan_off_result = %+v, want removed false with remove_failed", res)
	}
	if got := running.result(t); got.Error != scanwire.ErrStopped {
		t.Errorf("the running job's result = %+v, want stopped", got)
	}
	if n, vol := r.eng.state(); n != 1 || !vol {
		t.Errorf("after a read-only scan_off the host holds %d containers and volume=%v, want both left", n, vol)
	}
	if order := r.eng.removalOrder(); len(order) != 0 {
		t.Errorf("a read-only scan_off removed %v", order)
	}

	eng := newFakeEngine()
	seedHost(eng)
	before := len(eng.containerNames())
	s := newTestService(t, eng, func(c *Config) { c.ReadOnly = true })
	if err := s.Sweep(testsupport.Context(t)); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if after := len(eng.containerNames()); after != before || eng.removes != 0 || len(eng.volumeRemoves) != 0 {
		t.Errorf("a read-only sweep removed objects: containers %d -> %d, volume removals %v", before, after, eng.volumeRemoves)
	}
}

// Resume undoes Stop after an uninstall that failed: the agent stays and scans
// again in a container made anew (AG-05).
func TestResumeAfterStopScansAgain(t *testing.T) {
	r := newServeRig(t, 0, nil)
	r.leaveScanner(t)
	ctx, cancel := context.WithTimeout(t.Context(), testsupport.Deadline)
	defer cancel()
	r.svc.Stop(ctx)
	if got := r.open(r.request("refused", scantest.FixtureRef)).result(t); got.Error != scanwire.ErrStopped {
		t.Fatalf("request after Stop: result = %+v, want stopped", got)
	}

	r.svc.Resume()
	r.open(r.request("after-resume", scantest.FixtureRef)).resultOK(t, scantest.FixtureRef)
	if n := r.eng.createCount(); n != 2 {
		t.Errorf("containers created = %d, want 2: Stop removed the first", n)
	}
}

// scan_off removes only what carries the scanner's label: a container or volume
// that merely holds the scanner's name is left, and the off says remove_failed
// (AG-04).
func TestScanOffLeavesForeignObjectsOfTheScannersNames(t *testing.T) {
	t.Run("container", func(t *testing.T) {
		r := newServeRig(t, 0, nil)
		foreign := r.eng.seed(foreignSpec(t), true)
		res := r.offResult(t, "off-foreign-c")
		if res.Removed || res.Error != scanwire.OffErrRemoveFailed {
			t.Fatalf("scan_off_result = %+v, want removed false with remove_failed", res)
		}
		r.eng.mu.Lock()
		_, kept := r.eng.containers[foreign]
		r.eng.mu.Unlock()
		if !kept {
			t.Error("scan_off removed a container that is not the scanner's")
		}
	})
	t.Run("volume", func(t *testing.T) {
		r := newServeRig(t, 0, nil)
		r.eng.mu.Lock()
		r.eng.volumes[scanwire.VolumeName] = map[string]string{"app": "someone-else"}
		r.eng.mu.Unlock()
		res := r.offResult(t, "off-foreign-v")
		if res.Removed || res.Error != scanwire.OffErrRemoveFailed {
			t.Fatalf("scan_off_result = %+v, want removed false with remove_failed", res)
		}
		if _, vol := r.eng.state(); !vol {
			t.Error("scan_off removed a volume that is not the scanner's")
		}
		if n := r.eng.volumeRemoveCount(); n != 0 {
			t.Errorf("VolumeRemove was called %d times, want 0", n)
		}
	})
}

// pullBlocks makes the scanner image missing from the rig's host and every pull
// of it hang until its context ends. pulling receives a value when a pull starts.
func (r *serveRig) pullBlocks() (pulling chan struct{}) {
	pulling = make(chan struct{}, 4)
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	delete(r.eng.images, testRef)
	r.eng.pullable[testRef] = pinnedImage()
	r.eng.onPull = func(ctx context.Context) error {
		pulling <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	return pulling
}

// A scan_off while the first job is still pulling the scanner image aborts the
// pull: the off answers removed at once, and no container appears after it (AG-02).
func TestScanOffAbortsAPullInProgress(t *testing.T) {
	r := newServeRig(t, 0, nil)
	pulling := r.pullBlocks()
	c := r.open(r.request("job-1", scantest.FixtureRef))
	c.accepted(t)
	testsupport.Await(t, "the scanner image pull to start", pulling)

	res := r.offResult(t, "off-pull")
	if !res.Removed || res.Error != "" {
		t.Fatalf("scan_off_result = %+v, want removed: the pull must not hold the off", res)
	}
	if got := c.result(t); got.Error != scanwire.ErrStopped {
		t.Errorf("the pulling job's result = %+v, want stopped", got)
	}
	if n := r.eng.createCount(); n != 0 {
		t.Errorf("containers created = %d, want 0: the aborted pull must not make a container", n)
	}
}

// Stop aborts a pull in progress the same way.
func TestStopAbortsAPullInProgress(t *testing.T) {
	r := newServeRig(t, 0, nil)
	pulling := r.pullBlocks()
	c := r.open(r.request("job-1", scantest.FixtureRef))
	c.accepted(t)
	testsupport.Await(t, "the scanner image pull to start", pulling)

	ctx, cancel := context.WithTimeout(t.Context(), testsupport.Deadline)
	defer cancel()
	r.svc.Stop(ctx)
	if ctx.Err() != nil {
		t.Fatal("Stop waited for the pull until its deadline")
	}
	if got := c.result(t); got.Error != scanwire.ErrStopped {
		t.Errorf("the pulling job's result = %+v, want stopped", got)
	}
	if n := r.eng.createCount(); n != 0 {
		t.Errorf("containers created = %d, want 0", n)
	}
}
