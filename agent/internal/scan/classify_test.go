// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/agent/internal/scan/normalise"
	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// fire releases every wait that is not an exec poll.
func (c *fakeClock) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.pending {
		ch <- c.now
	}
	c.pending, c.pendingD = nil, nil
}

// waits returns how many waits are held and what was asked for so far.
func (c *fakeClock) waits() (held int, asked []time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending), slices.Clone(c.asked)
}

// okReport is a report a clean run produces.
func okReport() *scanwire.Report {
	return &scanwire.Report{V: scanwire.ReportVersion, Analysable: true, Findings: []scanwire.Finding{}}
}

func okTrailer() *scanwire.Trailer {
	return &scanwire.Trailer{V: 1, DBSchema: 2, DBUpdatedAt: "2026-11-30T18:59:40Z"}
}

// TestClassify walks every way a job can end and checks it has exactly one
// outcome, and that no failure is ever a report.
func TestClassify(t *testing.T) {
	counts := scanwire.Counts{Critical: 3, High: 40000, Medium: 20000}
	cases := []struct {
		name       string
		in         classifyInput
		wantCode   string // empty means a report
		wantDetail string
		wantCounts *scanwire.Counts
	}{
		{name: "a clean run is the report", in: classifyInput{report: okReport(), trailer: okTrailer()}},

		{name: "the agent's deadline is a timeout", in: classifyInput{deadline: true, exit: 137}, wantCode: scanwire.ErrTimeout},
		{name: "the wrapper's own timeout", in: classifyInput{exit: 1, trailer: &scanwire.Trailer{Error: scanwire.ErrTimeout}}, wantCode: scanwire.ErrTimeout},
		{name: "an image over the size limit", in: classifyInput{exit: 1, trailer: &scanwire.Trailer{Error: scanwire.ErrTooLarge}}, wantCode: scanwire.ErrTooLarge},
		{name: "no space on the scanner volume", in: classifyInput{exit: 1, trailer: &scanwire.Trailer{Error: scanwire.ErrNoSpace}}, wantCode: scanwire.ErrNoSpace},
		{name: "no vulnerability DB", in: classifyInput{exit: 1, trailer: &scanwire.Trailer{Error: scanwire.ErrDBMissing}}, wantCode: scanwire.ErrDBMissing},
		{name: "a DB of another schema", in: classifyInput{exit: 1, trailer: &scanwire.Trailer{Error: scanwire.ErrDBSchema}}, wantCode: scanwire.ErrDBSchema},
		{name: "the wrapper's own scanner error", in: classifyInput{exit: 1, trailer: &scanwire.Trailer{Error: scanwire.ErrScannerError}, tail: "trivy: boom"}, wantCode: scanwire.ErrScannerError, wantDetail: "trivy: boom"},
		{name: "a trailer code the agent does not know", in: classifyInput{exit: 1, trailer: &scanwire.Trailer{Error: "made_up"}}, wantCode: scanwire.ErrScannerError},
		{name: "a trailer error wins over a report", in: classifyInput{exit: 0, report: okReport(), trailer: &scanwire.Trailer{Error: scanwire.ErrDBSchema}}, wantCode: scanwire.ErrDBSchema},

		{name: "the image is gone", in: classifyInput{exportErr: fmt.Errorf("%w: image x", ErrNotFound)}, wantCode: scanwire.ErrImageGone},
		{name: "the image is gone even when the scanner then failed", in: classifyInput{exportErr: ErrNotFound, exit: 1}, wantCode: scanwire.ErrImageGone},

		{name: "OOM seen by the wrapper", in: classifyInput{exit: 137, trailer: &scanwire.Trailer{Signal: "killed", OOMKillDelta: 1}}, wantCode: scanwire.ErrResourceLimit},
		{name: "a killed Trivy with a rising oom_kill and a plain exit code", in: classifyInput{exit: 1, trailer: &scanwire.Trailer{Signal: "killed", OOMKillDelta: 2}}, wantCode: scanwire.ErrResourceLimit},
		{name: "exit 137 with the trailer saying no OOM", in: classifyInput{exit: 137, trailer: &scanwire.Trailer{OOMKillDelta: 0}, tail: "terminated"}, wantCode: scanwire.ErrScannerError, wantDetail: "killed"},
		{name: "the wrapper itself was OOM killed", in: classifyInput{exit: 137, start: &scanwire.Start{OOMKill: 2}, oomNow: 3}, wantCode: scanwire.ErrResourceLimit},
		{name: "the wrapper was killed and the count did not move", in: classifyInput{exit: 137, start: &scanwire.Start{OOMKill: 3}, oomNow: 3}, wantCode: scanwire.ErrScannerError, wantDetail: "killed"},
		{name: "the wrapper was killed and the count could not be read afterwards", in: classifyInput{exit: 137, start: &scanwire.Start{OOMKill: 0}, oomNow: -1}, wantCode: scanwire.ErrScannerError, wantDetail: "OOM counter could not be read"},
		{name: "the wrapper was killed and its start line is missing", in: classifyInput{exit: 137, oomNow: 5}, wantCode: scanwire.ErrScannerError, wantDetail: "OOM counter could not be read"},
		{name: "cgroup v1: the trailer's delta is -1", in: classifyInput{exit: 137, trailer: &scanwire.Trailer{Signal: "killed", OOMKillDelta: -1}}, wantCode: scanwire.ErrScannerError, wantDetail: "OOM counter could not be read"},
		{name: "cgroup v1: the start count is -1", in: classifyInput{exit: 137, start: &scanwire.Start{OOMKill: -1}, oomNow: 4}, wantCode: scanwire.ErrScannerError, wantDetail: "OOM counter could not be read"},

		{name: "the export failed half way and the scanner took it for a whole image", in: classifyInput{exit: 0, copyErr: errors.New("broken pipe"), report: okReport(), trailer: okTrailer()}, wantCode: scanwire.ErrScannerError, wantDetail: "export did not complete"},
		{name: "the export call itself failed", in: classifyInput{exit: 0, exportErr: errors.New("engine refused"), report: okReport(), trailer: okTrailer()}, wantCode: scanwire.ErrScannerError, wantDetail: "engine refused"},

		{name: "more findings than a report carries", in: classifyInput{exit: 0, trailer: okTrailer(), normErr: &normalise.TooManyFindingsError{Counts: counts}}, wantCode: scanwire.ErrResultTooLarge, wantCounts: &counts},
		{name: "scanner output over the raw limit", in: classifyInput{exit: 0, trailer: okTrailer(), normErr: normalise.ErrRawTooLarge}, wantCode: scanwire.ErrResultTooLarge},
		{name: "a report about another image", in: classifyInput{exit: 0, trailer: okTrailer(), normErr: normalise.ErrImageMismatch, tail: "image id differs"}, wantCode: scanwire.ErrScannerError, wantDetail: "image id differs"},
		{name: "output that does not parse", in: classifyInput{exit: 0, trailer: okTrailer(), normErr: io.ErrUnexpectedEOF, tail: "trivy crashed"}, wantCode: scanwire.ErrScannerError, wantDetail: "trivy crashed"},
		{name: "a non-zero exit with no trailer error", in: classifyInput{exit: 3, tail: "fatal: no such file"}, wantCode: scanwire.ErrScannerError, wantDetail: "status 3: fatal: no such file"},
		{name: "an exit code that could not be read", in: classifyInput{exit: -1, report: okReport(), trailer: okTrailer()}, wantCode: scanwire.ErrScannerError, wantDetail: "exit status could not be read"},
		{name: "exit 0 but no result", in: classifyInput{exit: 0, trailer: okTrailer()}, wantCode: scanwire.ErrScannerError, wantDetail: "no result"},
		{name: "a report without the trailer that names the DB", in: classifyInput{exit: 0, report: okReport()}, wantCode: scanwire.ErrScannerError, wantDetail: "without its trailer"},
		{name: "a detail is cut to the wire limit", in: classifyInput{exit: 1, tail: strings.Repeat("é", 4000)}, wantCode: scanwire.ErrScannerError},
	}

	for _, c := range cases {
		res := classify(c.in)
		if res.Error != c.wantCode {
			t.Errorf("%s: error = %q (%s), want %q", c.name, res.Error, res.Detail, c.wantCode)
			continue
		}
		if c.wantCode == "" {
			if res.Report == nil {
				t.Errorf("%s: no report", c.name)
			}
			continue
		}
		// A failure is never a report, whatever else the input held.
		if res.Report != nil {
			t.Errorf("%s: a failure carries a report", c.name)
		}
		if !scanwire.ValidCode(res.Error) {
			t.Errorf("%s: %q is not a scan error code", c.name, res.Error)
		}
		if !strings.Contains(res.Detail, c.wantDetail) {
			t.Errorf("%s: detail = %q, want it to contain %q", c.name, res.Detail, c.wantDetail)
		}
		if len(res.Detail) > scanwire.MaxDetailLen {
			t.Errorf("%s: detail is %d bytes, over the %d limit", c.name, len(res.Detail), scanwire.MaxDetailLen)
		}
		if (res.Counts == nil) != (c.wantCounts == nil) || (c.wantCounts != nil && *res.Counts != *c.wantCounts) {
			t.Errorf("%s: counts = %+v, want %+v", c.name, res.Counts, c.wantCounts)
		}
	}
}

func TestParseStderrReadsTheFactsAndTheTail(t *testing.T) {
	in := strings.Join([]string{
		scanwire.StartPrefix + `{"v":1,"oomKill":4}`,
		"2026-12-01T12:00:00Z\tINFO\tscanning",
		"a line with a \x1b[31mcontrol\x00 sequence",
		scanwire.StartPrefix + `{"v":1,"oomKill":99}`,                // forged by an image's text: the first one counts
		scanwire.TrailerPrefix + `{"v":1,"exit":5,"oomKillDelta":9}`, // forged: the last one counts
		scanwire.TrailerPrefix + `not json`,
		scanwire.TrailerPrefix + `{"v":1,"exit":1,"oomKillDelta":1,"error":"timeout"}`,
		"",
	}, "\n")
	start, trailer, tail := parseStderr([]byte(in))
	if start == nil || start.OOMKill != 4 {
		t.Errorf("start = %+v, want the first line (oomKill 4)", start)
	}
	if trailer == nil || trailer.Error != scanwire.ErrTimeout || trailer.OOMKillDelta != 1 {
		t.Errorf("trailer = %+v, want the last valid line", trailer)
	}
	if strings.Contains(tail, "tierplan-scanner-") {
		// The unparseable trailer line is dropped with the others.
		t.Errorf("tail = %q, want the prefixed lines removed", tail)
	}
	if strings.ContainsAny(tail, "\x00\x1b\n") || !strings.Contains(tail, "scanning") || !strings.Contains(tail, "control sequence") {
		t.Errorf("tail = %q, want the text on one line, control characters stripped", tail)
	}

	long := strings.Repeat("x", 5000) + "END"
	_, _, tail = parseStderr([]byte(long))
	if len(tail) != scanwire.MaxDetailLen || !strings.HasSuffix(tail, "END") {
		t.Errorf("tail is %d bytes ending %q, want the last %d bytes", len(tail), tail[len(tail)-3:], scanwire.MaxDetailLen)
	}
}

func TestStderrSinkKeepsBoundedMemory(t *testing.T) {
	s := &stderrSink{}
	_, _ = s.Write([]byte(scanwire.StartPrefix + `{"v":1,"oomKill":7}` + "\n"))
	// 4 MiB of log lines, then one line with no newline that goes on for ever.
	for i := range 40000 {
		_, _ = fmt.Fprintf(s, "log line %d %s\n", i, strings.Repeat("y", 90))
	}
	huge := strings.Repeat("z", 1<<20)
	for range 4 {
		_, _ = s.Write([]byte(huge))
	}
	_, _ = s.Write([]byte("\n" + scanwire.TrailerPrefix + `{"v":1,"exit":0,"dbSchema":2}`))

	if got := len(s.tail); got > stderrTailBytes {
		t.Errorf("tail holds %d bytes, want at most %d", got, stderrTailBytes)
	}
	if got := len(s.line); got > maxStderrLine {
		t.Errorf("an unfinished line holds %d bytes, want at most %d", got, maxStderrLine)
	}
	start, trailer, _ := parseStderr(s.bytes())
	if start == nil || start.OOMKill != 7 {
		t.Errorf("start = %+v, want oomKill 7", start)
	}
	if trailer == nil || trailer.DBSchema != 2 {
		t.Errorf("trailer = %+v, want the unterminated last line kept", trailer)
	}
}

// emit is a far side that prints a Start line, then stdout, then a trailer built
// by tr, and returns exit. It reads its stdin to the end first, as the wrapper
// does before Trivy runs.
func emit(stdout string, exit int, tr scanwire.Trailer) func(*execRun) int {
	return func(x *execRun) int {
		writeLine(x.Stderr, scanwire.StartPrefix, scanwire.Start{V: 1, OOMKill: 0})
		_, _ = io.Copy(io.Discard, x.Stdin)
		_, _ = io.WriteString(x.Stdout, stdout)
		tr.V = 1
		writeLine(x.Stderr, scanwire.TrailerPrefix, tr)
		return exit
	}
}

// TestEmptyExportIsNotClean: an image with no OS and no packages is a report that
// says it was not analysable, never a clean one.
func TestEmptyExportIsNotClean(t *testing.T) {
	r := newJobRig(t)
	r.eng.script = emit(`{"Metadata":{"ImageID":"`+scantest.FixtureIdentity()+`"}}`, 0,
		scanwire.Trailer{DBSchema: 2, DBUpdatedAt: "2026-11-30T18:59:40Z"})

	res := r.run(t, r.request(nil))

	if res.Result.Error != "" || res.Result.Report == nil {
		t.Fatalf("result = %+v, want a report that is not analysable", res.Result)
	}
	rep := res.Result.Report
	if rep.Analysable {
		t.Error("Analysable = true for an image with nothing the scanner could analyse")
	}
	if len(rep.Findings) != 0 || rep.Counts != (scanwire.Counts{}) {
		t.Errorf("findings = %d, counts = %+v, want none", len(rep.Findings), rep.Counts)
	}
}

func TestHardDeadlineKillsAndRemovesTheContainer(t *testing.T) {
	r := newJobRig(t)
	// A scanner that never answers: it waits for the container to be killed.
	r.eng.script = func(x *execRun) int {
		<-x.Killed
		return 137
	}

	out := make(chan jobResult, 1)
	go func() { out <- r.svc.runJob(t.Context(), r.containerID, "1.56", job{req: r.request(nil), eff: r.eff}) }()

	// The job asks the clock for its deadline once it is running; wait for that
	// (bounded), then let it pass.
	select {
	case <-r.clk.armed:
	case <-time.After(20 * time.Second):
		t.Fatal("the job never asked for its deadline")
	}
	r.clk.fire()

	var res jobResult
	select {
	case res = <-out:
	case <-time.After(20 * time.Second):
		t.Fatal("the job did not end after its deadline")
	}

	if res.Result.Error != scanwire.ErrTimeout || res.Result.Report != nil {
		t.Errorf("result = %+v, want a timeout", res.Result)
	}
	if !res.ContainerKilled {
		t.Error("ContainerKilled = false, want true so the other jobs in the container are told")
	}
	if _, asked := r.clk.waits(); !slices.Contains(asked, r.eff.Budget+HardDeadlineGrace) {
		t.Errorf("clock waits = %v, want the budget plus %s", asked, HardDeadlineGrace)
	}
	// Kill, then read the exec (its record dies with the container), then remove.
	kill, inspect, remove := slices.Index(r.eng.events, "kill"), slices.Index(r.eng.events, "exec-inspect"), slices.Index(r.eng.events, "remove")
	if kill < 0 || inspect < kill || remove < inspect {
		t.Errorf("events = %v, want kill, then exec-inspect, then remove", r.eng.events)
	}
	if len(r.eng.containers) != 0 {
		t.Errorf("%d containers left, want the scanner container removed", len(r.eng.containers))
	}
}

func TestJobIsImageGoneWhenTheEngineHasNoSuchImage(t *testing.T) {
	r := newJobRig(t)
	res := r.run(t, r.request(func(q *scanwire.ScanRequest) { q.Image = "gone:1" }))
	if res.Result.Error != scanwire.ErrImageGone || res.Result.Report != nil {
		t.Errorf("result = %+v, want image_gone", res.Result)
	}
	if len(r.eng.execs) != 0 {
		t.Error("a scanner exec was started for an image that is not there")
	}
}

func TestJobIsImageGoneWhenTheExportReturns404(t *testing.T) {
	r := newJobRig(t)
	delete(r.eng.saves, scantest.FixtureRef) // inspect still finds it, the save does not
	res := r.run(t, r.request(nil))
	if res.Result.Error != scanwire.ErrImageGone || res.Result.Report != nil {
		t.Errorf("result = %+v, want image_gone", res.Result)
	}
}

func TestJobNeverAcceptsAnExportThatFailed(t *testing.T) {
	r := newJobRig(t)
	r.eng.errs["ImageSave"] = errInjected
	res := r.run(t, r.request(nil))
	if res.Result.Error != scanwire.ErrScannerError || res.Result.Report != nil {
		t.Errorf("result = %+v, want scanner_error and no report", res.Result)
	}
}

func TestJobTakesTheWrapperErrorWhenItStopsReadingEarly(t *testing.T) {
	r := newJobRig(t)
	// The wrapper refuses the image at once and never reads its stdin, so the copy
	// has to be released by the exec ending, not wait for it.
	r.eng.script = func(x *execRun) int {
		writeLine(x.Stderr, scanwire.StartPrefix, scanwire.Start{V: 1})
		writeLine(x.Stderr, scanwire.TrailerPrefix, scanwire.Trailer{V: 1, Exit: 1, Error: scanwire.ErrDBMissing})
		return 1
	}
	res := r.run(t, r.request(nil))
	if res.Result.Error != scanwire.ErrDBMissing || res.Result.Report != nil {
		t.Errorf("result = %+v, want db_missing", res.Result)
	}
}

func TestJobReadsTheOOMCounterWhenTheWrapperWasKilled(t *testing.T) {
	r := newJobRig(t)
	r.eng.oomKill = 3
	r.eng.script = func(x *execRun) int {
		if len(x.Cmd) > 1 && x.Cmd[1] == "stats" {
			return r.eng.wrapper(x)
		}
		// The start line says 2 kills so far; then the wrapper dies, no trailer.
		writeLine(x.Stderr, scanwire.StartPrefix, scanwire.Start{V: 1, OOMKill: 2})
		_, _ = io.Copy(io.Discard, x.Stdin)
		return 137
	}
	res := r.run(t, r.request(nil))
	if res.Result.Error != scanwire.ErrResourceLimit {
		t.Errorf("result = %+v, want resource_limit (oom_kill 2 then 3)", res.Result)
	}
	if res.ContainerKilled {
		t.Error("the agent did not kill the container; ContainerKilled must be false")
	}
	if len(r.eng.execs) != 2 || r.eng.execs[1].cmd[1] != "stats" {
		t.Errorf("execs = %d, want the scan and then one stats exec", len(r.eng.execs))
	}
}

func TestJobWaitsForTheExecToStopRunningBeforeReadingItsExit(t *testing.T) {
	r := newJobRig(t)
	// Until the engine has recorded the exit it reports "running, exit 0", which a
	// naive read takes for success.
	r.eng.stillRunning = 3
	r.eng.script = emit("", 1, scanwire.Trailer{})
	res := r.run(t, r.request(nil))
	if res.Result.Error != scanwire.ErrScannerError || !strings.Contains(res.Result.Detail, "status 1") {
		t.Errorf("result = %+v, want the real exit status 1 as scanner_error", res.Result)
	}
	if n := countOf(r.eng.events, "exec-inspect"); n < 4 {
		t.Errorf("exec inspects = %d, want at least 4 (three still running, then the answer)", n)
	}
}

func TestJobGivesUpOnAnExitThatNeverArrives(t *testing.T) {
	r := newJobRig(t)
	r.eng.stillRunning = 1000
	res := r.run(t, r.request(nil))
	if res.Result.Error != scanwire.ErrScannerError || res.Result.Report != nil ||
		!strings.Contains(res.Result.Detail, "exit status could not be read") {
		t.Errorf("result = %+v, want scanner_error, never a report", res.Result)
	}
	if n := countOf(r.eng.events, "exec-inspect"); n != execPollMax {
		t.Errorf("exec inspects = %d, want exactly %d (5 s of 50 ms)", n, execPollMax)
	}
}

func countOf(events []string, want string) int {
	n := 0
	for _, e := range events {
		if e == want {
			n++
		}
	}
	return n
}
