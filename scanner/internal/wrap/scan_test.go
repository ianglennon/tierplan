// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func TestMain(m *testing.M) {
	scantest.MaybeRunFake()
	maybeRunHelper()
	maybeRunIdleHelper()
	os.Exit(m.Run())
}

// fakeClock is a clock the test moves by hand.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// testEnv is an Env on temporary directories with the test binary as Trivy, a
// hand-moved clock, a hand-fired watchdog beat and a settable amount of free space.
type testEnv struct {
	Env
	clock  *fakeClock
	tick   chan time.Time
	after  chan time.Time
	events string // memory.events

	mu   sync.Mutex
	free uint64
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	te := &testEnv{
		clock: &fakeClock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)},
		tick:  make(chan time.Time),
		after: make(chan time.Time),
		free:  100 << 30,
	}
	cg := t.TempDir()
	te.events = filepath.Join(cg, "memory.events")
	if err := os.WriteFile(te.events, []byte("low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	te.Env = Env{
		Root:     t.TempDir(),
		Trivy:    os.Args[0],
		JavaDB:   t.TempDir(),
		Cgroup:   cg,
		TrivyEnv: []string{"TIERPLAN_FAKE_SCANNER=1"},
		Statfs: func(string) (uint64, error) {
			te.mu.Lock()
			defer te.mu.Unlock()
			return te.free, nil
		},
		Now:   te.clock.Now,
		After: func(time.Duration) <-chan time.Time { return te.after },
		Tick:  func() (<-chan time.Time, func()) { return te.tick, func() {} },
	}
	return te
}

func (te *testEnv) setFree(n uint64) {
	te.mu.Lock()
	defer te.mu.Unlock()
	te.free = n
}

// placeDB puts the fixture DB where the volume keeps it: Root/db/trivy for the
// vulnerability DB and the Java DB directory the image bakes in.
func placeDB(t *testing.T, te *testEnv) {
	t.Helper()
	src := t.TempDir()
	if err := scantest.WriteScannerCache(src); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(te.Root, "db", "trivy")
	if err := os.MkdirAll(dst, 0o755); err != nil { //nolint:gosec // G301: a test volume
		t.Fatal(err)
	}
	for _, name := range []string{"trivy.db", "metadata.json"} {
		copyFile(t, filepath.Join(src, "db", name), filepath.Join(dst, name))
	}
	for _, name := range []string{"trivy-java.db", "metadata.json"} {
		copyFile(t, filepath.Join(src, "java-db", name), filepath.Join(te.JavaDB, name))
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from) //nolint:gosec // G304: a path the test built
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o600); err != nil { //nolint:gosec // G703: a path the test built under its own temp directories
		t.Fatal(err)
	}
}

func defaultOptions() Options {
	return Options{
		Job:      "job-1",
		Budget:   time.Minute,
		MaxBytes: 1 << 30,
		Reserve:  1 << 20,
		DBSchema: scantest.TrivyDBSchemaVersion,
	}
}

// result is one finished Scan.
type result struct {
	code    int
	stdout  []byte
	stderr  string
	trailer scanwire.Trailer
	start   scanwire.Start
}

// scan runs Scan to the end with the beat idle.
func scan(t *testing.T, te *testEnv, opts Options, stdin []byte) result {
	t.Helper()
	return scanReader(t, te, opts, bytes.NewReader(stdin))
}

// scanReader is scan with the image on any reader.
func scanReader(t *testing.T, te *testEnv, opts Options, stdin io.Reader) result {
	t.Helper()
	var out, errb bytes.Buffer
	code := Scan(testsupport.Context(t), opts, te.Env, stdin, &out, &errb)
	return parse(t, code, out.Bytes(), errb.String())
}

// parse splits the stderr text into the diagnostics, the Start line and the
// Trailer, which must be the last line and the only one.
func parse(t *testing.T, code int, stdout []byte, stderr string) result {
	t.Helper()
	r := result{code: code, stdout: stdout, stderr: stderr}
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	if !strings.HasPrefix(lines[len(lines)-1], scanwire.TrailerPrefix) {
		t.Fatalf("the last stderr line is not the trailer:\n%s", stderr)
	}
	trailers := 0
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, scanwire.TrailerPrefix):
			trailers++
			if err := json.Unmarshal([]byte(strings.TrimPrefix(l, scanwire.TrailerPrefix)), &r.trailer); err != nil {
				t.Fatalf("trailer line %q: %v", l, err)
			}
		case strings.HasPrefix(l, scanwire.StartPrefix):
			if err := json.Unmarshal([]byte(strings.TrimPrefix(l, scanwire.StartPrefix)), &r.start); err != nil {
				t.Fatalf("start line %q: %v", l, err)
			}
		}
	}
	if trailers != 1 {
		t.Fatalf("%d trailer lines, want exactly one:\n%s", trailers, stderr)
	}
	return r
}

// noJobs fails the test when a job directory is left on the volume.
func noJobs(t *testing.T, te *testEnv) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(te.Root, "jobs"))
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("job directories left behind: %v", entries)
	}
}

func TestScanReturnsTheReportForTheFixture(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	tarball := scantest.FixtureTar()

	r := scan(t, te, defaultOptions(), tarball)

	want, ok := scantest.ReportFor(scantest.FixtureIdentity())
	if !ok {
		t.Fatal("no canned report for the fixture")
	}
	if r.code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", r.code, r.stderr)
	}
	if !bytes.Equal(r.stdout, want) {
		t.Fatalf("stdout is not the canned report (%d bytes, want %d)", len(r.stdout), len(want))
	}
	if r.trailer.Bytes != int64(len(tarball)) || r.trailer.Error != "" || r.trailer.Exit != 0 {
		t.Fatalf("trailer = %+v, want Bytes %d, no error, exit 0", r.trailer, len(tarball))
	}
	if r.start.OOMKill != 0 || r.trailer.OOMKillDelta != 0 {
		t.Fatalf("start = %+v, trailer delta %d, want 0 and 0", r.start, r.trailer.OOMKillDelta)
	}
	noJobs(t, te)
}

func TestTrivyArgsAreExactlyThePinnedFlags(t *testing.T) {
	got := trivyArgs("/data/jobs/j", "/data/cache", 10*time.Minute)
	want := []string{
		"image", "--input", "/data/jobs/j/in.tar",
		"--cache-dir", "/data/cache",
		"--cache-backend", "memory",
		"--skip-db-update", "--skip-java-db-update", "--offline-scan",
		"--scanners", "vuln",
		"--format", "json", "--quiet",
		"--disable-telemetry", "--skip-version-check",
		"--list-all-pkgs=false",
		"--timeout", "10m0s",
		"-c", "",
		"--ignorefile", "",
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") || len(got) != len(want) {
		t.Fatalf("trivyArgs =\n%q\nwant\n%q", got, want)
	}
}

func TestScanRefusesABadJobName(t *testing.T) {
	for _, name := range []string{"../x", "", strings.Repeat("a", 65), "A", "a/b", ".."} {
		te := newTestEnv(t)
		opts := defaultOptions()
		opts.Job = name
		r := scan(t, te, opts, scantest.FixtureTar())
		if r.code == 0 || r.trailer.Error != scanwire.ErrScannerError {
			t.Fatalf("job %q: exit %d, trailer %+v, want a refusal", name, r.code, r.trailer)
		}
		if _, err := os.Stat(filepath.Join(te.Root, "jobs")); !os.IsNotExist(err) {
			t.Fatalf("job %q: the volume was touched (%v)", name, err)
		}
	}
}
