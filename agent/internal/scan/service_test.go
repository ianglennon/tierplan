// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"encoding/json"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func (f *fakeEngine) execCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.execs)
}

func (f *fakeEngine) createCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates
}

// saveRefs are the references the engine was asked to export, in order.
func (f *fakeEngine) saveRefs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var refs []string
	for _, c := range f.saveCalls {
		refs = append(refs, c.ref)
	}
	return refs
}

// wrapperJobName is the scanner wrapper's rule for a job directory name
// (scanner/internal/wrap): the agent must never pass it a name it refuses.
var wrapperJobName = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

// A job ID the wire allows but the wrapper's job-name rule refuses (upper case,
// '_', '.', "..") never reaches the wrapper: the agent names the job directory
// itself, a name unique per job, and echoes the server's ID on the wire (SV-04).
func TestAWireJobIDTheWrapperRefusesStillScans(t *testing.T) {
	r := newServeRig(t, 2, func(c *Config) { c.Ceilings.Concurrency = 2 })
	other := r.image()
	ids := map[string]string{"Job_1.x": scantest.FixtureRef, "..": other}
	clients := map[string]*scanClient{}
	for id, ref := range ids {
		clients[id] = r.open(r.request(id, ref))
	}
	for id, c := range clients {
		if acc := c.accepted(t); acc.JobID != id {
			t.Errorf("accepted JobID = %q, want %q echoed", acc.JobID, id)
		}
	}
	testsupport.Await(t, "the first scan to start", r.gate.started)
	testsupport.Await(t, "the second scan to start", r.gate.started)

	r.eng.mu.Lock()
	var names []string
	for _, x := range r.eng.execs {
		if len(x.cmd) > 1 && x.cmd[1] == "scan" {
			names = append(names, argAfter(x.cmd, "--job"))
		}
	}
	r.eng.mu.Unlock()
	if len(names) != 2 || names[0] == names[1] {
		t.Fatalf("job names = %v, want two different names for the two jobs in flight", names)
	}
	for _, n := range names {
		if !wrapperJobName.MatchString(n) {
			t.Errorf("job name %q breaks the wrapper's rule %s", n, wrapperJobName)
		}
	}

	r.gate.open()
	for id, c := range clients {
		if res := c.resultOK(t, ids[id]); res.JobID != id {
			t.Errorf("result JobID = %q, want %q echoed", res.JobID, id)
		}
	}
}

// execDone is the done channel of the i-th exec created.
func (f *fakeEngine) execDone(i int) <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.execs[i].done
}

// A cancelled job whose exec is still running at the hard deadline is ended as at
// a deadline: the container is killed and the next job gets a fresh one (AG-03).
func TestACancelledJobWhoseExecRunsOnIsKilledAtTheDeadline(t *testing.T) {
	r := newServeRig(t, 1, nil)
	c1 := r.open(r.request("job-1", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	next := r.image()
	c2 := r.open(r.request("job-2", next))
	c2.accepted(t)

	c1.closeAndWait(t)
	r.clk.awaitHeld(t, cancelPollInterval, 1)
	r.clk.fireFor(DefaultBudget + HardDeadlineGrace)

	testsupport.Await(t, "the second scan to start", r.gate.started)
	c2.resultOK(t, next)
	r.eng.mu.Lock()
	killed := slices.Contains(r.eng.events, "kill")
	r.eng.mu.Unlock()
	if !killed {
		t.Error("the container was not killed although the cancelled scan's exec ran past the deadline")
	}
	if n := r.eng.createCount(); n != 2 {
		t.Errorf("containers created = %d, want 2: the next job gets a fresh container", n)
	}
}

// counts says how many jobs run and how many wait.
func (s *Service) counts() (running, waiting int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.q.running), len(s.q.waiting)
}

// awaitHeld waits until at least n waits of duration d are held.
func (c *fakeClock) awaitHeld(t *testing.T, d time.Duration, n int) {
	t.Helper()
	w := make(chan struct{}, 1)
	c.mu.Lock()
	c.watchers = append(c.watchers, w)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		held := 0
		for _, x := range c.pendingD {
			if x == d {
				held++
			}
		}
		c.mu.Unlock()
		if held >= n {
			return
		}
		testsupport.Await(t, "the agent to start its waits", w)
	}
}

// fireFor releases the held waits of duration d and leaves the others.
func (c *fakeClock) fireFor(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var chans []chan time.Time
	var durs []time.Duration
	for i, ch := range c.pending {
		if c.pendingD[i] == d {
			ch <- c.now
			continue
		}
		chans = append(chans, ch)
		durs = append(durs, c.pendingD[i])
	}
	c.pending, c.pendingD = chans, durs
}

// resultOK reads the stream's result and fails unless it is a report for ref.
func (c *scanClient) resultOK(t *testing.T, ref string) scanwire.ScanResult {
	t.Helper()
	res := c.result(t)
	if res.Error != "" || res.Report == nil || res.Report.Image.Ref != ref {
		t.Fatalf("result = %+v, want a report for %s", res, ref)
	}
	return res
}

func TestQueuedJobsReuseOneContainer(t *testing.T) {
	r := newServeRig(t, 1, nil)
	c1 := r.open(r.request("job-1", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	c2 := r.open(r.request("job-2", scantest.FixtureRef))
	if acc := c2.accepted(t); acc.QueuePosition != 0 {
		t.Errorf("second job position = %d, want 0 (the first one runs)", acc.QueuePosition)
	}
	if running, waiting := r.svc.counts(); running != 1 || waiting != 1 {
		t.Errorf("running, waiting = %d, %d, want 1, 1", running, waiting)
	}

	r.gate.open()
	c1.resultOK(t, scantest.FixtureRef)
	c2.resultOK(t, scantest.FixtureRef)

	if n := r.eng.createCount(); n != 1 {
		t.Errorf("scanner containers created = %d, want 1: every queued job runs in the same one", n)
	}
	if n := r.eng.execCount(); n != 2 {
		t.Errorf("execs = %d, want 2, one per job", n)
	}
}

func TestQueueIsFIFO(t *testing.T) {
	r := newServeRig(t, 1, nil)
	a, b, c, d := r.image(), r.image(), r.image(), r.image()
	ca := r.open(r.request("job-a", a))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	// Each request is admitted before the next is sent, so arrival order is the
	// order of the requests.
	var waiting []*scanClient
	for i, p := range []struct{ id, ref string }{{"job-b", b}, {"job-c", c}, {"job-d", d}} {
		cl := r.open(r.request(p.id, p.ref))
		if acc := cl.accepted(t); acc.QueuePosition != i {
			t.Errorf("%s position = %d, want %d", p.id, acc.QueuePosition, i)
		}
		waiting = append(waiting, cl)
	}
	cb, cc, cd := waiting[0], waiting[1], waiting[2]

	r.gate.open()
	ca.resultOK(t, a)
	cb.resultOK(t, b)
	cc.resultOK(t, c)
	cd.resultOK(t, d)

	if got, want := r.eng.saveRefs(), []string{a, b, c, d}; !slices.Equal(got, want) {
		t.Errorf("images exported in the order %v, want the request order %v", got, want)
	}
}

func TestEqualRequestsJoinOneWaitingJob(t *testing.T) {
	r := newServeRig(t, 1, nil)
	x, b := r.image(), r.image()
	ca := r.open(r.request("job-a", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	cx := r.open(r.request("job-x", x))
	cx.accepted(t)
	cb := r.open(r.request("job-b", b))
	first := cb.accepted(t)
	cb2 := r.open(r.request("job-b2", b))
	second := cb2.accepted(t)

	if first.QueuePosition != 1 || second.QueuePosition != first.QueuePosition {
		t.Errorf("positions = %d and %d, want the joiner to get the joined job's position, 1", first.QueuePosition, second.QueuePosition)
	}
	if _, waiting := r.svc.counts(); waiting != 2 {
		t.Errorf("waiting jobs = %d, want 2: the equal request joined, it did not queue", waiting)
	}

	r.gate.open()
	ca.resultOK(t, scantest.FixtureRef)
	cx.resultOK(t, x)
	r1 := cb.resultOK(t, b)
	r2 := cb2.resultOK(t, b)

	if r1.JobID != "job-b" || r2.JobID != "job-b2" {
		t.Errorf("job IDs = %q and %q, want each stream to get its own", r1.JobID, r2.JobID)
	}
	if n := r.eng.execCount(); n != 3 {
		t.Errorf("execs = %d, want 3: the joined pair shares one scan", n)
	}
	if got := r.eng.saveRefs(); len(got) != 3 || got[2] != b {
		t.Errorf("exports = %v, want the joined image exported once, last", got)
	}
}

func TestARunningJobIsNotJoined(t *testing.T) {
	r := newServeRig(t, 1, nil)
	c1 := r.open(r.request("job-1", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	c2 := r.open(r.request("job-2", scantest.FixtureRef))
	c2.accepted(t)

	if running, waiting := r.svc.counts(); running != 1 || waiting != 1 {
		t.Errorf("running, waiting = %d, %d, want 1, 1: the request must queue behind the running job", running, waiting)
	}
	r.gate.open()
	c1.resultOK(t, scantest.FixtureRef)
	c2.resultOK(t, scantest.FixtureRef)
	if n := r.eng.execCount(); n != 2 {
		t.Errorf("execs = %d, want 2: a running job is never joined", n)
	}
}

func TestConcurrencyCap(t *testing.T) {
	r := newServeRig(t, 4, func(c *Config) { c.Ceilings.Concurrency = 2 })
	refs := []string{r.image(), r.image(), r.image(), r.image()}
	var cl []*scanClient
	for i, ref := range refs {
		cl = append(cl, r.open(r.request("job-"+string(rune('a'+i)), ref)))
	}
	for _, c := range cl {
		c.accepted(t)
	}
	testsupport.Await(t, "the first scan to start", r.gate.started)
	testsupport.Await(t, "the second scan to start", r.gate.started)
	if running, waiting := r.svc.counts(); running != 2 || waiting != 2 {
		t.Errorf("running, waiting = %d, %d, want 2, 2 at a concurrency of 2", running, waiting)
	}

	r.gate.open()
	for i, c := range cl {
		c.resultOK(t, refs[i])
	}
	if got := r.gate.maxInflight(); got != 2 {
		t.Errorf("most scans in flight at once = %d, want 2", got)
	}
}

func TestQueueFullIsBusy(t *testing.T) {
	r := newServeRig(t, 1, nil)
	r.open(r.request("job-run", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	for i := range scanwire.MaxQueued {
		c := r.open(r.request("job-w"+string(rune('a'+i)), r.image()))
		c.accepted(t)
	}
	if _, waiting := r.svc.counts(); waiting != scanwire.MaxQueued {
		t.Fatalf("waiting jobs = %d, want %d", waiting, scanwire.MaxQueued)
	}
	execs := r.eng.execCount()

	over := r.open(r.request("job-over", r.image()))
	f := over.next(t, "the busy answer")
	if f.typ != scanwire.TypeScanResult {
		t.Fatalf("first frame = %q, want a scan_result that says busy, not scan_accepted", f.typ)
	}
	var res scanwire.ScanResult
	if err := json.Unmarshal(f.raw, &res); err != nil {
		t.Fatalf("decode the result: %v", err)
	}
	if res.Error != scanwire.ErrBusy || res.JobID != "job-over" || res.Report != nil {
		t.Errorf("result = %+v, want busy for job-over", res)
	}
	if n := r.eng.execCount(); n != execs {
		t.Errorf("execs went from %d to %d: a busy request must run nothing", execs, n)
	}
}

func TestServerCloseDropsAWaitingJob(t *testing.T) {
	r := newServeRig(t, 1, nil)
	c1 := r.open(r.request("job-1", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	c2 := r.open(r.request("job-2", r.image()))
	c2.accepted(t)

	c2.closeAndWait(t)
	if _, waiting := r.svc.counts(); waiting != 0 {
		t.Errorf("waiting jobs = %d after its only listener went, want 0", waiting)
	}

	r.gate.open()
	c1.resultOK(t, scantest.FixtureRef)
	if running, waiting := r.svc.counts(); running != 0 || waiting != 0 {
		t.Errorf("running, waiting = %d, %d, want 0, 0: the dropped job must not run", running, waiting)
	}
	if n := r.eng.execCount(); n != 1 {
		t.Errorf("execs = %d, want 1", n)
	}
}

func TestServerCloseCancelsARunningJob(t *testing.T) {
	r := newServeRig(t, 1, nil)
	c1 := r.open(r.request("job-1", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	next := r.image()
	c2 := r.open(r.request("job-2", next))
	c2.accepted(t)

	// The first scan is held in the scanner; its only listener goes. The export is
	// cancelled, but the exec runs on, so the job keeps its slot and polls the exec
	// (AG-03): the waiting job does not start in the same container.
	c1.closeAndWait(t)
	r.clk.awaitHeld(t, cancelPollInterval, 1)
	if running, waiting := r.svc.counts(); running != 1 || waiting != 1 {
		t.Fatalf("running, waiting = %d, %d while the cancelled scan's exec runs, want 1, 1", running, waiting)
	}
	if n := r.eng.execCount(); n != 1 {
		t.Fatalf("execs = %d while the cancelled scan's exec runs, want 1", n)
	}

	// The exec ends; the next poll sees it, the slot frees and the waiting job runs
	// (the gate holds only the first scan).
	r.gate.open()
	testsupport.Await(t, "the cancelled scan's exec to end", r.eng.execDone(0))
	r.clk.fireFor(cancelPollInterval)
	testsupport.Await(t, "the second scan to start", r.gate.started)
	c2.resultOK(t, next)
	if n := r.eng.createCount(); n != 1 {
		t.Errorf("containers created = %d, want 1: an exec that ended leaves the container usable", n)
	}

	for _, f := range c1.drain(t) {
		if f.typ == scanwire.TypeScanResult {
			t.Errorf("the cancelled job's stream got a result: %s", f.raw)
		}
	}
}
