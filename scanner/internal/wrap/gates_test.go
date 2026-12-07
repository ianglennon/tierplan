// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The helper modes a gate test selects with WRAP_TEST_TRIVY, so the test binary
// can stand in for a Trivy that hangs or is killed.
const (
	helperEnv   = "WRAP_TEST_TRIVY"
	modeHang    = "hang"    // start a grandchild in the process group, say "ready", block
	modeSleeper = "sleeper" // the grandchild: block
	modeOOM     = "oom"     // raise oom_kill in memory.events, then kill itself with SIGKILL
	modeFail    = "fail"    // exit 7 in the step failEnv names ("image" or "sbom"), answer like the fake in the other
	failEnv     = "WRAP_TEST_FAIL_STEP"
	modeJobDir  = "jobdir" // exit 8 if its working directory holds in.tar or lacks the inventory, else answer like the fake
	pidFileEnv  = "WRAP_TEST_PIDFILE"
	eventsEnv   = "WRAP_TEST_EVENTS"
	helperReady = "ready\n"
)

// maybeRunHelper turns the test binary into a misbehaving Trivy when a gate test
// asks for one. It returns at once in a normal test run.
func maybeRunHelper() {
	switch os.Getenv(helperEnv) {
	case modeHang:
		cmd := exec.Command(os.Args[0]) //nolint:gosec // G204: re-runs this test binary as the sleeper
		cmd.Env = []string{helperEnv + "=" + modeSleeper}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			os.Exit(3)
		}
		pid := []byte(strconv.Itoa(cmd.Process.Pid))
		if err := os.WriteFile(os.Getenv(pidFileEnv), pid, 0o600); err != nil { //nolint:gosec // G703: a path the parent test passed in the environment
			os.Exit(3)
		}
		_, _ = os.Stderr.WriteString(helperReady)
		<-time.After(time.Hour)
		os.Exit(0)
	case modeSleeper:
		<-time.After(time.Hour)
		os.Exit(0)
	case modeJobDir:
		if _, err := os.Stat("in.tar"); err == nil {
			fmt.Fprintln(os.Stderr, "the job directory holds an image")
			os.Exit(8)
		}
		if _, err := os.Stat("inventory.cdx.json"); err != nil {
			fmt.Fprintf(os.Stderr, "the job directory holds no inventory: %v\n", err)
			os.Exit(8)
		}
		os.Exit(scantest.Run(os.Stdin, os.Args[1:], os.Stdout, os.Stderr))
	case modeFail:
		if len(os.Args) > 1 && os.Args[1] == os.Getenv(failEnv) {
			fmt.Fprintln(os.Stderr, "the failing step")
			os.Exit(7)
		}
		os.Exit(scantest.Run(os.Stdin, os.Args[1:], os.Stdout, os.Stderr))
	case modeShared:
		os.Exit(runSharedHelper())
	case modeOOM:
		if err := os.WriteFile(os.Getenv(eventsEnv), []byte("oom 1\noom_kill 1\n"), 0o600); err != nil { //nolint:gosec // G703: a path the parent test passed in the environment
			os.Exit(3)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		<-time.After(time.Hour)
		os.Exit(0)
	}
}

// readyWriter is a stderr that closes ready when the helper says "ready". The
// first step of a full scan has its stdout discarded, so a helper that hangs in
// it can only say so on stderr.
type readyWriter struct {
	once  sync.Once
	ready chan struct{}
	mu    sync.Mutex
	buf   bytes.Buffer
}

func newReadyWriter() *readyWriter { return &readyWriter{ready: make(chan struct{})} }

// String is what has been written so far.
func (w *readyWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *readyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf.Write(p)
	seen := strings.Contains(w.buf.String(), helperReady)
	w.mu.Unlock()
	if seen {
		w.once.Do(func() { close(w.ready) })
	}
	return len(p), nil
}

// hung is a Scan whose Trivy is the hanging helper, started and not yet ended.
type hung struct {
	te     *testEnv
	pid    int
	done   chan result
	stderr *readyWriter
}

// startHung runs Scan with the hanging Trivy in the background and returns once
// the helper is up with its grandchild.
func startHung(t *testing.T, te *testEnv, opts Options) *hung {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	te.TrivyEnv = []string{helperEnv + "=" + modeHang, pidFileEnv + "=" + pidFile}
	h := &hung{te: te, done: make(chan result, 1), stderr: newReadyWriter()}
	ctx := testsupport.Context(t)
	tarball := scantest.FixtureTar()
	go func() {
		var outb bytes.Buffer
		code := Scan(ctx, opts, te.Env, bytes.NewReader(tarball), &outb, h.stderr)
		h.done <- parse(t, code, nil, h.stderr.String())
	}()
	testsupport.Await(t, "the hanging Trivy to start", h.stderr.ready)
	raw, err := os.ReadFile(pidFile) //nolint:gosec // G304: the path the test built
	if err != nil {
		t.Fatal(err)
	}
	h.pid, err = strconv.Atoi(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// fire sends one watchdog beat.
func (h *hung) fire(t *testing.T) {
	t.Helper()
	ctx := testsupport.Context(t)
	select {
	case h.te.tick <- h.te.clock.Now():
	case <-ctx.Done():
		t.Fatal("the watchdog did not take its beat")
	}
}

func (h *hung) wait(t *testing.T) result {
	t.Helper()
	return testsupport.Await(t, "the scan to end", h.done)
}

// processGone is true when pid no longer runs: it is gone or a zombie awaiting
// its reaper.
func processGone(pid int) bool {
	if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
		return true
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat") //nolint:gosec // G304: a /proc path built from a pid
	if err != nil {
		return true
	}
	// The state is the field after the command name, which is in parentheses.
	if i := bytes.LastIndexByte(stat, ')'); i >= 0 && i+2 < len(stat) {
		return stat[i+2] == 'Z'
	}
	return false
}

func TestMaxBytesBoundary(t *testing.T) {
	tarball := scantest.FixtureTar()
	size := int64(len(tarball))

	t.Run("exactly the maximum is accepted", func(t *testing.T) {
		te := newTestEnv(t)
		placeDB(t, te)
		opts := defaultOptions()
		opts.MaxBytes = size
		r := scanReader(t, te, opts, iotest.OneByteReader(bytes.NewReader(tarball)))
		if r.code != 0 || r.trailer.Error != "" || r.trailer.Bytes != size {
			t.Fatalf("exit %d, trailer %+v, want an accepted image of %d bytes", r.code, r.trailer, size)
		}
		noJobs(t, te)
	})
	t.Run("one byte more is too large", func(t *testing.T) {
		te := newTestEnv(t)
		placeDB(t, te)
		opts := defaultOptions()
		opts.MaxBytes = size - 1
		r := scanReader(t, te, opts, iotest.OneByteReader(bytes.NewReader(tarball)))
		if r.code == 0 || r.trailer.Error != scanwire.ErrTooLarge {
			t.Fatalf("exit %d, trailer %+v, want too_large", r.code, r.trailer)
		}
		if r.trailer.Bytes != size {
			t.Fatalf("Bytes = %d, want %d, the byte that broke the cap", r.trailer.Bytes, size)
		}
		if len(r.stdout) != 0 {
			t.Fatalf("Trivy ran on an image over the cap: %q", r.stdout)
		}
		noJobs(t, te)
	})
}

func TestPreflightNoSpace(t *testing.T) {
	tarball := scantest.FixtureTar()
	const estimate, reserve = 1000, 4096
	needs := uint64(estimate*12/10 + reserve + BurstMargin)

	for _, tc := range []struct {
		name    string
		free    uint64
		wantErr string
	}{
		{"one byte short is refused", needs - 1, scanwire.ErrNoSpace},
		{"exactly the need is accepted", needs, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := newTestEnv(t)
			placeDB(t, te)
			te.setFree(tc.free)
			opts := defaultOptions()
			opts.Estimate, opts.Reserve = estimate, reserve
			in := bytes.NewReader(tarball)
			r := scanReader(t, te, opts, in)
			if r.trailer.Error != tc.wantErr {
				t.Fatalf("Error = %q, want %q (exit %d)\n%s", r.trailer.Error, tc.wantErr, r.code, r.stderr)
			}
			if tc.wantErr != "" {
				if len(r.stdout) != 0 || r.trailer.Exit != -1 {
					t.Fatalf("Trivy ran for a refused job: stdout %q, exit %d", r.stdout, r.trailer.Exit)
				}
				if in.Len() != 0 {
					t.Fatalf("%d bytes of the refused image were left unread, the agent's copy would break", in.Len())
				}
				if uint64(r.trailer.FreeBytes) != tc.free { //nolint:gosec // G115: a small test value
					t.Fatalf("FreeBytes = %d, want %d", r.trailer.FreeBytes, tc.free)
				}
			}
			noJobs(t, te)
		})
	}
}

func TestStreamingNoSpace(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	te.CheckEvery = 1
	var calls atomic.Int32
	te.Statfs = func(string) (uint64, error) {
		if calls.Add(1) == 1 {
			return 100 << 30, nil // the preflight
		}
		return 0, nil // the first re-check while streaming
	}
	r := scan(t, te, defaultOptions(), scantest.FixtureTar())
	if r.code == 0 || r.trailer.Error != scanwire.ErrNoSpace {
		t.Fatalf("exit %d, trailer %+v, want no_space", r.code, r.trailer)
	}
	if r.trailer.Bytes == 0 || len(r.stdout) != 0 {
		t.Fatalf("Bytes = %d, stdout %q: want a stream that stopped before Trivy", r.trailer.Bytes, r.stdout)
	}
	noJobs(t, te)
}

func TestWatchdogNoSpaceKillsTheGroupAndClearsTheCacheOnce(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	fanal := filepath.Join(te.Root, "cache", "fanal")
	if err := os.MkdirAll(filepath.Join(fanal, "blobs"), 0o755); err != nil { //nolint:gosec // G301: a test volume
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fanal, "blobs", "x"), []byte("cached"), 0o600); err != nil {
		t.Fatal(err)
	}

	h := startHung(t, te, defaultOptions())
	te.setFree(0) // the bomb filled the volume after the stream gate
	h.fire(t)
	r := h.wait(t)

	if r.code == 0 || r.trailer.Error != scanwire.ErrNoSpace || r.trailer.Signal != "killed" {
		t.Fatalf("exit %d, trailer %+v, want no_space with Trivy killed", r.code, r.trailer)
	}
	// testsupport: external, the grandchild is a separate OS process; its exit reaches the test only as the kernel dropping its pid, with no channel to receive on
	testsupport.WaitFor(t, "the grandchild in Trivy's process group to be gone", func() bool { return processGone(h.pid) })
	if _, err := os.Stat(fanal); !os.IsNotExist(err) {
		t.Fatalf("the scan cache was not cleared: %v", err)
	}
	if n := strings.Count(r.stderr, "cleared the Trivy scan cache"); n != 1 {
		t.Fatalf("the cache was cleared %d times, want once:\n%s", n, r.stderr)
	}
	for _, f := range []string{"trivy.db", "metadata.json"} {
		if _, err := os.Stat(filepath.Join(te.Root, "db", "trivy", f)); err != nil {
			t.Fatalf("the DB was touched: %v", err)
		}
	}
	noJobs(t, te)
}

// TestWatchdogFloorIsTheReservePlusTheBurstMargin: the watchdog beats every
// 100 ms and stops Trivy below the reserve plus 256 MiB, so a write that lands
// between two beats eats the margin before the reserve (SC-04). Exactly the floor
// passes a beat; one byte under it is no_space.
func TestWatchdogFloorIsTheReservePlusTheBurstMargin(t *testing.T) {
	if WatchdogEvery != 100*time.Millisecond || BurstMargin != 256<<20 {
		t.Fatalf("WatchdogEvery %v, BurstMargin %d: want 100ms and 256 MiB, or update docs/threat-model.md with them", WatchdogEvery, BurstMargin)
	}
	te := newTestEnv(t)
	placeDB(t, te)
	opts := defaultOptions()
	floor := uint64(opts.Reserve + BurstMargin) //nolint:gosec // G115: small positive test values

	h := startHung(t, te, opts)
	te.setFree(floor)
	h.fire(t)
	te.setFree(floor - 1)
	h.fire(t)
	r := h.wait(t)

	if r.trailer.Error != scanwire.ErrNoSpace || r.trailer.Signal != "killed" {
		t.Fatalf("trailer %+v, want no_space with Trivy killed", r.trailer)
	}
	// The kill came on the second beat: a kill on the first would have kept
	// the first beat's reading.
	if uint64(r.trailer.FreeBytes) != floor-1 { //nolint:gosec // G115: a small test value
		t.Fatalf("FreeBytes = %d, want %d: the beat at exactly the floor must not stop Trivy", r.trailer.FreeBytes, floor-1)
	}
	// testsupport: external, the grandchild is a separate OS process; its exit reaches the test only as the kernel dropping its pid, with no channel to receive on
	testsupport.WaitFor(t, "the grandchild in Trivy's process group to be gone", func() bool { return processGone(h.pid) })
	noJobs(t, te)
}

func TestBudgetKillsTheProcessGroup(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	for name, content := range map[string]string{
		"memory.current": "1000\n",
		"memory.stat":    "anon 700\nfile 100\n",
		"memory.peak":    "2000\n",
	} {
		if err := os.WriteFile(filepath.Join(te.Cgroup, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	opts := defaultOptions()
	opts.Budget = 10 * time.Minute

	h := startHung(t, te, opts)
	te.clock.Advance(opts.Budget)
	h.fire(t)
	r := h.wait(t)

	if r.code == 0 || r.trailer.Error != scanwire.ErrTimeout || r.trailer.Signal != "killed" {
		t.Fatalf("exit %d, trailer %+v, want timeout with Trivy killed", r.code, r.trailer)
	}
	// testsupport: external, the grandchild is a separate OS process; its exit reaches the test only as the kernel dropping its pid, with no channel to receive on
	testsupport.WaitFor(t, "the grandchild in Trivy's process group to be gone", func() bool { return processGone(h.pid) })
	if r.trailer.PeakMemoryBytes != 1000 || r.trailer.PeakAnonBytes != 700 || r.trailer.ContainerPeakBytes != 2000 {
		t.Fatalf("memory = %d / %d / %d, want 1000 / 700 / 2000", r.trailer.PeakMemoryBytes, r.trailer.PeakAnonBytes, r.trailer.ContainerPeakBytes)
	}
	if r.trailer.DurationMs != opts.Budget.Milliseconds() {
		t.Fatalf("DurationMs = %d, want %d on the test clock", r.trailer.DurationMs, opts.Budget.Milliseconds())
	}
	noJobs(t, te)
}

func TestBudgetTimerEndsTheWaitWhenNoBeatComes(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	h := startHung(t, te, defaultOptions())
	ctx := testsupport.Context(t)
	select {
	case te.after <- te.clock.Now():
	case <-ctx.Done():
		t.Fatal("the watchdog did not take the budget timer")
	}
	r := h.wait(t)
	if r.trailer.Error != scanwire.ErrTimeout {
		t.Fatalf("trailer %+v, want timeout", r.trailer)
	}
	// testsupport: external, the grandchild is a separate OS process; its exit reaches the test only as the kernel dropping its pid, with no channel to receive on
	testsupport.WaitFor(t, "the grandchild to be gone", func() bool { return processGone(h.pid) })
	noJobs(t, te)
}

func TestDBMissing(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, te *testEnv){
		"no DB at all": func(*testing.T, *testEnv) {},
		"metadata without the DB file": func(t *testing.T, te *testEnv) {
			placeDB(t, te)
			if err := os.Remove(filepath.Join(te.Root, "db", "trivy", "trivy.db")); err != nil {
				t.Fatal(err)
			}
		},
		"an empty DB file": func(t *testing.T, te *testEnv) {
			placeDB(t, te)
			if err := os.Truncate(filepath.Join(te.Root, "db", "trivy", "trivy.db"), 0); err != nil {
				t.Fatal(err)
			}
		},
		"metadata that does not parse": func(t *testing.T, te *testEnv) {
			placeDB(t, te)
			if err := os.WriteFile(filepath.Join(te.Root, "db", "trivy", "metadata.json"), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"empty metadata": func(t *testing.T, te *testEnv) {
			placeDB(t, te)
			if err := os.WriteFile(filepath.Join(te.Root, "db", "trivy", "metadata.json"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			te := newTestEnv(t)
			if err := EnsureLayout(te.Root, te.JavaDB); err != nil {
				t.Fatal(err)
			}
			setup(t, te)
			in := bytes.NewReader(scantest.FixtureTar())
			r := scanReader(t, te, defaultOptions(), in)
			if r.code == 0 || r.trailer.Error != scanwire.ErrDBMissing {
				t.Fatalf("exit %d, trailer %+v, want db_missing", r.code, r.trailer)
			}
			if len(r.stdout) != 0 || r.trailer.Exit != -1 {
				t.Fatalf("Trivy started without a DB: stdout %q, exit %d", r.stdout, r.trailer.Exit)
			}
			if in.Len() != 0 {
				t.Fatalf("%d bytes were left unread", in.Len())
			}
			noJobs(t, te)
		})
	}
}

func TestDBSchemaMismatch(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	meta := `{"Version":3,"NextUpdate":"2026-12-01T18:59:40Z","UpdatedAt":"2026-11-30T18:59:40Z"}`
	if err := os.WriteFile(filepath.Join(te.Root, "db", "trivy", "metadata.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	r := scan(t, te, defaultOptions(), scantest.FixtureTar())
	if r.code == 0 || r.trailer.Error != scanwire.ErrDBSchema {
		t.Fatalf("exit %d, trailer %+v, want db_schema", r.code, r.trailer)
	}
	if r.trailer.DBSchema != 3 || len(r.stdout) != 0 {
		t.Fatalf("DBSchema = %d, stdout %q: want the schema found and no Trivy run", r.trailer.DBSchema, r.stdout)
	}
	noJobs(t, te)
}

func TestScanReportsTheDBBuildTime(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	r := scan(t, te, defaultOptions(), scantest.FixtureTar())
	meta, err := scantest.FixtureDBMetadata()
	if err != nil {
		t.Fatal(err)
	}
	if r.trailer.DBSchema != meta.Version || r.trailer.DBUpdatedAt != meta.UpdatedAt.UTC().Format(time.RFC3339) {
		t.Fatalf("trailer DB = %d at %q, want %d at %s", r.trailer.DBSchema, r.trailer.DBUpdatedAt, meta.Version, meta.UpdatedAt.UTC().Format(time.RFC3339))
	}
}

func TestCacheCapClearsOnlyFanal(t *testing.T) {
	sparse := func(t *testing.T, te *testEnv, size int64) string {
		t.Helper()
		if err := EnsureLayout(te.Root, te.JavaDB); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(te.Root, "cache", "fanal")
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: a test volume
			t.Fatal(err)
		}
		f, err := os.Create(filepath.Join(dir, "big")) //nolint:gosec // G304: a path the test built
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("over the cap it is cleared and the DB stays", func(t *testing.T) {
		te := newTestEnv(t)
		dir := sparse(t, te, CacheCap+1)
		placeDB(t, te)
		r := scan(t, te, defaultOptions(), scantest.FixtureTar())
		if r.code != 0 {
			t.Fatalf("exit %d\n%s", r.code, r.stderr)
		}
		if _, err := os.Stat(filepath.Join(dir, "big")); !os.IsNotExist(err) {
			t.Fatalf("the oversized cache survived: %v", err)
		}
		for _, f := range []string{"trivy.db", "metadata.json"} {
			if _, err := os.Stat(filepath.Join(te.Root, "db", "trivy", f)); err != nil {
				t.Fatalf("the DB was touched: %v", err)
			}
		}
	})
	t.Run("exactly the cap is kept", func(t *testing.T) {
		te := newTestEnv(t)
		dir := sparse(t, te, CacheCap)
		placeDB(t, te)
		r := scan(t, te, defaultOptions(), scantest.FixtureTar())
		if r.code != 0 {
			t.Fatalf("exit %d\n%s", r.code, r.stderr)
		}
		if _, err := os.Stat(filepath.Join(dir, "big")); err != nil {
			t.Fatalf("a cache at the cap was cleared: %v", err)
		}
	})
}

func TestTruncatedTarIsScannerError(t *testing.T) {
	tarball := scantest.FixtureTar()
	for name, in := range map[string][]byte{
		"cut inside the content": tarball[:len(tarball)-600],
		"missing the marker":     tarball[:len(tarball)-1024],
		"empty":                  nil,
	} {
		t.Run(name, func(t *testing.T) {
			te := newTestEnv(t)
			placeDB(t, te)
			r := scan(t, te, defaultOptions(), in)
			if r.code == 0 || r.trailer.Error != scanwire.ErrScannerError {
				t.Fatalf("exit %d, trailer %+v, want scanner_error", r.code, r.trailer)
			}
			if len(r.stdout) != 0 || r.trailer.Exit != -1 {
				t.Fatalf("Trivy ran on a truncated export: stdout %q, exit %d", r.stdout, r.trailer.Exit)
			}
			if !strings.Contains(r.stderr, "tierplan-scanner: the export ended before the end-of-archive marker") {
				t.Fatalf("stderr lacks the marker line:\n%s", r.stderr)
			}
			noJobs(t, te)
		})
	}
}

func TestKilledBySignalLeavesClassificationToTheAgent(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	te.TrivyEnv = []string{helperEnv + "=" + modeOOM, eventsEnv + "=" + te.events}
	r := scan(t, te, defaultOptions(), scantest.FixtureTar())
	if r.code == 0 {
		t.Fatal("a killed Trivy exited 0")
	}
	if r.trailer.Signal != "killed" || r.trailer.OOMKillDelta != 1 || r.trailer.Error != "" {
		t.Fatalf("trailer %+v, want Signal killed, delta 1 and no error of the wrapper's", r.trailer)
	}
	if r.start.OOMKill != 0 {
		t.Fatalf("start oom_kill = %d, want the count from before the job, 0", r.start.OOMKill)
	}
	noJobs(t, te)
}

func TestInterruptedScanIsScannerError(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	te.TrivyEnv = []string{helperEnv + "=" + modeHang, pidFileEnv + "=" + pidFile}
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	errw := newReadyWriter()
	done := make(chan result, 1)
	tarball := scantest.FixtureTar()
	go func() {
		var outb bytes.Buffer
		code := Scan(ctx, defaultOptions(), te.Env, bytes.NewReader(tarball), &outb, errw)
		done <- parse(t, code, nil, errw.String())
	}()
	testsupport.Await(t, "Trivy to start", errw.ready)
	cancel()
	r := testsupport.Await(t, "the scan to end", done)
	if r.code == 0 || r.trailer.Error != scanwire.ErrScannerError {
		t.Fatalf("exit %d, trailer %+v, want scanner_error", r.code, r.trailer)
	}
	raw, err := os.ReadFile(pidFile) //nolint:gosec // G304: the path the test built
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	// testsupport: external, the grandchild is a separate OS process; its exit reaches the test only as the kernel dropping its pid, with no channel to receive on
	testsupport.WaitFor(t, "the grandchild to be gone", func() bool { return processGone(pid) })
	noJobs(t, te)
}
