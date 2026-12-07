// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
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
	if _, _, report := splitStdout(t, r.stdout); !bytes.Equal(report, want) {
		t.Fatalf("stdout does not end with the canned report (%d bytes, want %d)", len(report), len(want))
	}
	if r.trailer.Bytes != int64(len(tarball)) || r.trailer.Error != "" || r.trailer.Exit != 0 {
		t.Fatalf("trailer = %+v, want Bytes %d, no error, exit 0", r.trailer, len(tarball))
	}
	if r.start.OOMKill != 0 || r.trailer.OOMKillDelta != 0 {
		t.Fatalf("start = %+v, trailer delta %d, want 0 and 0", r.start, r.trailer.OOMKillDelta)
	}
	noJobs(t, te)
}

func TestInventoryArgsAreExactlyThePinnedFlags(t *testing.T) {
	got := inventoryArgs("/data/jobs/j", "/data/cache", 10*time.Minute)
	want := []string{
		"image", "--input", "/data/jobs/j/in.tar",
		"--cache-dir", "/data/cache",
		"--cache-backend", "memory",
		"--skip-db-update", "--skip-java-db-update", "--offline-scan",
		"--scanners", "vuln",
		"--format", "cyclonedx", "--output", "/data/jobs/j/inventory.cdx.json",
		"--quiet",
		"--disable-telemetry", "--skip-version-check",
		"--list-all-pkgs=false",
		"--timeout", "10m0s",
		"-c", "",
		"--ignorefile", "",
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") || len(got) != len(want) {
		t.Fatalf("inventoryArgs =\n%q\nwant\n%q", got, want)
	}
}

func TestSBOMArgsAreExactlyThePinnedFlags(t *testing.T) {
	got := sbomArgs("/data/jobs/j", "/data/cache", 90*time.Second)
	want := []string{
		"sbom", "/data/jobs/j/inventory.cdx.json",
		"--cache-dir", "/data/cache",
		"--cache-backend", "memory",
		"--skip-db-update", "--skip-java-db-update", "--offline-scan",
		"--scanners", "vuln",
		"--format", "json",
		"--quiet",
		"--disable-telemetry", "--skip-version-check",
		"--list-all-pkgs=false",
		"--timeout", "1m30s",
		"-c", "",
		"--ignorefile", "",
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") || len(got) != len(want) {
		t.Fatalf("sbomArgs =\n%q\nwant\n%q", got, want)
	}
}

// splitStdout cuts a full scan's stdout into the inventory section and the report:
// the header line, exactly Size bytes, then the rest. A stdout that carries no
// header comes back whole as the report, with a nil header.
func splitStdout(t *testing.T, out []byte) (*scanwire.InventoryHeader, []byte, []byte) {
	t.Helper()
	if !bytes.HasPrefix(out, []byte(scanwire.InventoryPrefix)) {
		return nil, nil, out
	}
	nl := bytes.IndexByte(out, '\n')
	if nl < 0 {
		t.Fatalf("the inventory header has no end of line: %q", out)
	}
	h, err := scanwire.ParseInventoryHeader(out[:nl+1])
	if err != nil {
		t.Fatalf("inventory header: %v", err)
	}
	rest := out[nl+1:]
	if int64(len(rest)) < h.Size {
		t.Fatalf("stdout holds %d bytes after the header, the header says %d", len(rest), h.Size)
	}
	return &h, rest[:h.Size], rest[h.Size:]
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestScanTwoStep(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	// The fake Trivy logs each call it answers, so the two steps can be told apart.
	log := filepath.Join(t.TempDir(), "calls")
	te.TrivyEnv = append(te.TrivyEnv, "TIERPLAN_FAKE_SCANNER_LOG="+log)

	r := scan(t, te, defaultOptions(), scantest.FixtureTar())

	if r.code != 0 || r.trailer.Error != "" || r.trailer.Exit != 0 {
		t.Fatalf("exit %d, trailer %+v, stderr:\n%s", r.code, r.trailer, r.stderr)
	}
	// The inventory header comes first, then exactly Size bytes, then the report.
	h, gz, report := splitStdout(t, r.stdout)
	if h == nil {
		t.Fatalf("stdout has no inventory header: %.80q", r.stdout)
	}
	if sum := sha256.Sum256(gz); hex.EncodeToString(sum[:]) != h.SHA256 {
		t.Fatalf("the inventory bytes do not match the header's sha256")
	}
	if got := gunzip(t, gz); !bytes.Equal(got, scantest.FixtureInventory()) {
		t.Fatalf("the inventory is not the canned one (%d bytes, want %d)", len(got), len(scantest.FixtureInventory()))
	}
	want, ok := scantest.ReportFor(scantest.FixtureIdentity())
	if !ok {
		t.Fatal("no canned report for the fixture")
	}
	if !bytes.Equal(report, want) {
		t.Fatalf("what follows the inventory is not the canned report (%d bytes, want %d)", len(report), len(want))
	}
	noJobs(t, te)

	calls, err := os.ReadFile(log) //nolint:gosec // G304: a path the test built
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 2 {
		t.Fatalf("the fake Trivy was called %d times, want 2:\n%s", len(lines), calls)
	}
	inv := filepath.Join(te.Root, "jobs", "job-1", "inventory.cdx.json")
	if !strings.HasPrefix(lines[0], "image ") || !strings.Contains(lines[0], "--format cyclonedx --output "+inv) {
		t.Fatalf("first call %q, want the cyclonedx step", lines[0])
	}
	if !strings.HasPrefix(lines[1], "sbom "+inv+" ") || !strings.Contains(lines[1], "--format json") {
		t.Fatalf("second call %q, want the sbom step on %s", lines[1], inv)
	}
}

// withMaxInventory lowers the inventory cap for the test.
func withMaxInventory(t *testing.T, n int64) {
	t.Helper()
	old := maxInventory
	maxInventory = n
	t.Cleanup(func() { maxInventory = old })
}

func TestScanInventoryAtCap(t *testing.T) {
	want, ok := scantest.ReportFor(scantest.FixtureIdentity())
	if !ok {
		t.Fatal("no canned report for the fixture")
	}
	run := func(t *testing.T) result {
		t.Helper()
		te := newTestEnv(t)
		placeDB(t, te)
		r := scan(t, te, defaultOptions(), scantest.FixtureTar())
		if r.code != 0 || r.trailer.Error != "" {
			t.Fatalf("exit %d, trailer %+v, stderr:\n%s", r.code, r.trailer, r.stderr)
		}
		return r
	}

	// What the inventory gzips to, under the real cap.
	h, _, _ := splitStdout(t, run(t).stdout)
	if h == nil {
		t.Fatal("a small inventory got no header under the real cap")
	}
	size := h.Size

	// Exactly at the cap it is sent, with its report after it.
	withMaxInventory(t, size)
	at := run(t)
	hAt, gz, report := splitStdout(t, at.stdout)
	if hAt == nil || hAt.Size != size || int64(len(gz)) != size || !bytes.Equal(report, want) {
		t.Fatalf("at the cap: header %+v, %d inventory bytes, report ok %v; want a header of %d and the report", hAt, len(gz), bytes.Equal(report, want), size)
	}

	// One byte over, neither the header nor the bytes: the report alone.
	withMaxInventory(t, size-1)
	over := run(t)
	if hOver, _, _ := splitStdout(t, over.stdout); hOver != nil || !bytes.Equal(over.stdout, want) {
		t.Fatalf("over the cap: stdout has a header (%v) or is not the report alone (%d bytes, want %d)", hOver, len(over.stdout), len(want))
	}
	if !strings.Contains(over.stderr, "is not sent") {
		t.Fatalf("the dropped inventory was not mentioned on stderr:\n%s", over.stderr)
	}
}

func TestScanInventoryStepFails(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	te.TrivyEnv = []string{helperEnv + "=" + modeFail, failEnv + "=image"}

	r := scan(t, te, defaultOptions(), scantest.FixtureTar())

	if r.code == 0 || r.trailer.Error != scanwire.ErrScannerError || r.trailer.Exit != 7 {
		t.Fatalf("exit %d, trailer %+v, want scanner_error with Trivy's exit 7", r.code, r.trailer)
	}
	if len(r.stdout) != 0 {
		t.Fatalf("a failed inventory step still wrote %d bytes to stdout", len(r.stdout))
	}
	noJobs(t, te)
}

func TestScanSBOMStepFails(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	te.TrivyEnv = []string{helperEnv + "=" + modeFail, failEnv + "=sbom"}

	r := scan(t, te, defaultOptions(), scantest.FixtureTar())

	if r.code == 0 || r.trailer.Error != scanwire.ErrScannerError || r.trailer.Exit != 7 {
		t.Fatalf("exit %d, trailer %+v, want scanner_error with Trivy's exit 7", r.code, r.trailer)
	}
	// The inventory was already sent; the report never follows it.
	h, gz, report := splitStdout(t, r.stdout)
	if h == nil || int64(len(gz)) != h.Size || len(report) != 0 {
		t.Fatalf("stdout: header %+v, %d inventory bytes, %d report bytes; want the inventory and no report", h, len(gz), len(report))
	}
	noJobs(t, te)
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
