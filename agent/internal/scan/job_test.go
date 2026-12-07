// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// fakeClock is a Clock whose waits never take real time. A wait for the exec poll
// interval fires at once; every other wait fires only when the test says so.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	pending []chan time.Time
	// pendingD is the duration each pending wait was asked for.
	pendingD []time.Duration
	asked    []time.Duration
	// watchers are told whenever a wait starts.
	watchers []chan struct{}
	// armed receives a value each time a wait that is not an exec poll starts.
	armed chan struct{}
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), armed: make(chan struct{}, 16)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, d)
	ch := make(chan time.Time, 1)
	if d == execPollInterval {
		ch <- c.now
		return ch
	}
	c.pending = append(c.pending, ch)
	c.pendingD = append(c.pendingD, d)
	select {
	case c.armed <- struct{}{}:
	default:
	}
	for _, w := range c.watchers {
		select {
		case w <- struct{}{}:
		default:
		}
	}
	return ch
}

// jobRig is a fake engine holding the fixture image and a running scanner
// container, with a Service on a fake clock.
type jobRig struct {
	eng         *fakeEngine
	svc         *Service
	clk         *fakeClock
	containerID string
	eff         Effective
}

func newJobRig(t *testing.T) *jobRig {
	t.Helper()
	eng := newFakeEngine()
	tar := scantest.FixtureTar()
	eng.images[scantest.FixtureRef] = ImageInfo{ID: scantest.FixtureIdentity(), Size: int64(len(tar)), Architecture: "amd64"}
	eng.saves[scantest.FixtureRef] = tar
	eng.saves[scantest.FixtureIdentity()] = tar
	clk := newFakeClock()
	svc := newTestService(t, eng, func(c *Config) { c.Clock = clk })
	eff := testLimits(t)
	eff.Budget = time.Minute
	return &jobRig{
		eng:         eng,
		svc:         svc,
		clk:         clk,
		containerID: eng.seed(containerSpec(testRef, eff), true),
		eff:         eff,
	}
}

func (r *jobRig) request(mod func(*scanwire.ScanRequest)) scanwire.ScanRequest {
	req := scanwire.ScanRequest{T: scanwire.TypeScanRequest, V: scanwire.ProtoVersion, JobID: "server-job-1", Image: scantest.FixtureRef}
	if mod != nil {
		mod(&req)
	}
	return req
}

// run runs one job and fails the test if it does not end before the shared deadline.
func (r *jobRig) run(t *testing.T, req scanwire.ScanRequest) jobResult {
	t.Helper()
	return r.runCtx(t, context.Background(), req, nil)
}

func (r *jobRig) runCtx(t *testing.T, ctx context.Context, req scanwire.ScanRequest, progress func(scanwire.ScanProgress)) jobResult {
	t.Helper()
	apiVersion, err := r.eng.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	out := make(chan jobResult, 1)
	go func() {
		out <- r.svc.runJob(ctx, r.containerID, apiVersion, job{req: req, eff: r.eff, progress: progress})
	}()
	return testsupport.Await(t, "the job to end", out)
}

// cannedScannerVersion is the Trivy version the canned report names.
func cannedScannerVersion(t *testing.T) string {
	t.Helper()
	raw, ok := scantest.ReportFor(scantest.FixtureIdentity())
	if !ok {
		t.Fatal("no canned report for the fixture")
	}
	var doc struct{ Trivy struct{ Version string } }
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse the canned report: %v", err)
	}
	return doc.Trivy.Version
}

func TestScanReportNamesImagePlatformScannerAndDB(t *testing.T) {
	r := newJobRig(t)
	r.eng.apiVersion = "1.56"

	res := r.run(t, r.request(func(q *scanwire.ScanRequest) { q.Platform = "linux/amd64" }))

	if res.ContainerKilled {
		t.Error("ContainerKilled is true for a job that finished")
	}
	if res.Result.Error != "" || res.Result.Report == nil {
		t.Fatalf("result = %+v, want a report", res.Result)
	}
	if res.Result.T != scanwire.TypeScanResult || res.Result.JobID != "server-job-1" {
		t.Errorf("result T=%q JobID=%q, want the type and the server's job ID echoed", res.Result.T, res.Result.JobID)
	}
	rep := res.Result.Report
	if rep.Image.Ref != scantest.FixtureRef {
		t.Errorf("Image.Ref = %q, want %q", rep.Image.Ref, scantest.FixtureRef)
	}
	if rep.Image.ConfigDigest != scantest.FixtureIdentity() {
		t.Errorf("Image.ConfigDigest = %q, want %q", rep.Image.ConfigDigest, scantest.FixtureIdentity())
	}
	if rep.Image.Platform != "linux/amd64" {
		t.Errorf("Image.Platform = %q, want the image config's linux/amd64", rep.Image.Platform)
	}
	if want := cannedScannerVersion(t); rep.Scanner.Version != want || rep.Scanner.Name != "trivy" {
		t.Errorf("Scanner = %+v, want trivy %s", rep.Scanner, want)
	}
	if rep.DB.Schema != 2 || !rep.DB.UpdatedAt.Equal(time.Date(2026, 11, 30, 18, 59, 40, 0, time.UTC)) {
		t.Errorf("DB = %+v, want schema 2 updated 2026-11-30T18:59:40Z", rep.DB)
	}
	if got, want := rep.Stats.BytesReceived, int64(len(scantest.FixtureTar())); got != want {
		t.Errorf("Stats.BytesReceived = %d, want %d", got, want)
	}
	if !rep.Analysable || len(rep.Findings) == 0 {
		t.Errorf("Analysable = %v with %d findings, want the fixture's findings", rep.Analysable, len(rep.Findings))
	}

	// The platform reached the engine on API 1.56, and the export went by the
	// request's reference.
	if len(r.eng.saveCalls) != 1 {
		t.Fatalf("ImageSave calls = %d, want 1", len(r.eng.saveCalls))
	}
	call := r.eng.saveCalls[0]
	if call.ref != scantest.FixtureRef || call.platform == nil || call.platform.Architecture != "amd64" || call.platform.OS != "linux" {
		t.Errorf("ImageSave(%q, %+v), want the reference and linux/amd64", call.ref, call.platform)
	}

	// The scanner's job name is the agent's own, never the server's job ID.
	if len(r.eng.execs) != 1 {
		t.Fatalf("execs = %d, want 1", len(r.eng.execs))
	}
	x := r.eng.execs[0]
	job := argAfter(x.cmd, "--job")
	if !strings.HasPrefix(job, "j-") || len(job) != len("j-")+16 || strings.Contains(strings.Join(x.cmd, " "), "server-job-1") {
		t.Errorf("--job = %q in %v, want j- and 16 hex characters and no trace of the server's job ID", job, x.cmd)
	}
	if argAfter(x.cmd, "--db-schema") != "2" || argAfter(x.cmd, "--budget") != "1m0s" {
		t.Errorf("cmd = %v, want the pin's DB schema and the budget", x.cmd)
	}
	if !slices.ContainsFunc(x.env, func(e string) bool { return strings.HasPrefix(e, "GOMEMLIMIT=") }) || !slices.Contains(x.env, "HOME=/home/nonroot") {
		t.Errorf("env = %v, want GOMEMLIMIT and HOME", x.env)
	}
}

func TestJobReportsProgressWhileExporting(t *testing.T) {
	r := newJobRig(t)
	var (
		mu     sync.Mutex
		states []string
	)
	res := r.runCtx(t, context.Background(), r.request(nil), func(p scanwire.ScanProgress) {
		mu.Lock()
		defer mu.Unlock()
		states = append(states, p.State)
	})
	if res.Result.Report == nil {
		t.Fatalf("result = %+v, want a report", res.Result)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(states) < 2 || states[0] != scanwire.StateExporting || states[len(states)-1] != scanwire.StateScanning {
		t.Errorf("progress states = %v, want exporting first and scanning last", states)
	}
}

// The agent cuts the export at the job's image cap (plus a little slack) even when
// the scanner keeps reading, and the job ends as too_large (IN-03).
func TestTheAgentCutsAnImageOverTheCap(t *testing.T) {
	r := newJobRig(t)
	const ref = "registry.example/huge:1"
	huge := make([]byte, 3<<20)
	r.eng.images[ref] = ImageInfo{ID: "sha256:" + strings.Repeat("7", 64), Size: int64(len(huge)), Architecture: "amd64"}
	r.eng.saves[ref] = huge
	r.eff.MaxImageBytes = 1 << 20
	var (
		mu       sync.Mutex
		consumed int64
	)
	// A scanner that enforces no cap: it reads all it is given and exits 0.
	r.eng.script = func(x *execRun) int {
		n, _ := io.Copy(io.Discard, x.Stdin)
		mu.Lock()
		consumed = n
		mu.Unlock()
		return 0
	}

	res := r.run(t, r.request(func(q *scanwire.ScanRequest) { q.Image = ref }))
	if res.Result.Error != scanwire.ErrTooLarge || res.Result.Report != nil {
		t.Fatalf("result = %+v, want too_large", res.Result)
	}
	mu.Lock()
	defer mu.Unlock()
	if limit := r.eff.MaxImageBytes + imageSlack; consumed > limit {
		t.Errorf("the scanner was given %d bytes, want at most the cap plus slack, %d", consumed, limit)
	}
}

// argAfter returns the argument that follows flag.
func argAfter(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// sbomReport is what the real `trivy sbom` prints for the fixture inventory: it
// names no image, config or platform (D-09a).
const sbomReport = `{"SchemaVersion":2,"ArtifactType":"cyclonedx","Trivy":{"Version":"0.76.2"},"Metadata":{"OS":{"Family":"alpine","Name":"3.12.12"}},"Results":[]}`

// patterned returns n bytes that do not compress, from a fixed seed. The inventory
// is opaque to the agent, so these stand in for the gzip bytes.
func patterned(n int) []byte {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: a fixed seed, test data that does not compress
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32() & 0xff)
	}
	return b
}

// headerFor is the wrapper's header line for inv.
func headerFor(inv []byte) []byte {
	sum := sha256.Sum256(inv)
	return scanwire.FormatInventoryHeader(scanwire.InventoryHeader{V: scanwire.InventoryHeaderVersion, Size: int64(len(inv)), SHA256: hex.EncodeToString(sum[:])})
}

// twoStepWrapper is the far side of a scan whose stdout is compose(report): the
// real wrapper's start line and trailer, the image read to its end, and the
// stdout the test chooses. Every other command is the default wrapper's.
func (f *fakeEngine) twoStepWrapper(compose func() []byte) func(*execRun) int {
	return func(x *execRun) int {
		if len(x.Cmd) < 2 || x.Cmd[1] != "scan" {
			return f.wrapper(x)
		}
		writeLine(x.Stderr, scanwire.StartPrefix, scanwire.Start{V: 1})
		in := &countReader{r: x.Stdin}
		_, _ = io.Copy(io.Discard, in)
		_, _ = x.Stdout.Write(compose())
		writeLine(x.Stderr, scanwire.TrailerPrefix, scanwire.Trailer{V: 1, Bytes: in.n, DBSchema: 2, DBUpdatedAt: "2026-11-30T18:59:40Z"})
		return 0
	}
}

// withInventory composes stdout as a two-step wrapper prints it: header, the
// bytes, the sbom report.
func withInventory(inv []byte) func() []byte {
	return func() []byte {
		var out bytes.Buffer
		out.Write(headerFor(inv))
		out.Write(inv)
		out.WriteString(sbomReport)
		return out.Bytes()
	}
}

func TestJobInventoryIsKeptAndTheReportKeyComesFromTheExport(t *testing.T) {
	r := newJobRig(t)
	inv := patterned(2 << 20)
	r.eng.script = r.eng.twoStepWrapper(withInventory(inv))

	res := r.run(t, r.request(nil))
	if res.Result.Error != "" || res.Result.Report == nil {
		t.Fatalf("result = %+v, want a report", res.Result)
	}
	if !bytes.Equal(res.Inventory, inv) {
		t.Errorf("Inventory is %d bytes, want the %d the wrapper printed", len(res.Inventory), len(inv))
	}
	// The sbom output names no image: the key and the platform are the export's.
	rep := res.Result.Report
	if rep.Image.ConfigDigest != scantest.FixtureIdentity() || rep.Image.Platform != "linux/amd64" {
		t.Errorf("Image = %+v, want the export's config digest and linux/amd64", rep.Image)
	}
	if !rep.Analysable || rep.OS == nil || rep.OS.Family != "alpine" {
		t.Errorf("report = %+v, want the OS the sbom output names", rep)
	}
}

func TestJobInventoryAbsentGivesNoInventory(t *testing.T) {
	r := newJobRig(t) // the default wrapper prints the report alone, as an older one does
	res := r.run(t, r.request(nil))
	if res.Result.Report == nil || res.Result.Error != "" {
		t.Fatalf("result = %+v, want a report", res.Result)
	}
	if res.Inventory != nil {
		t.Errorf("Inventory = %d bytes, want none", len(res.Inventory))
	}
}

func TestJobInventoryZeroSizeIsNoInventory(t *testing.T) {
	r := newJobRig(t)
	r.eng.script = r.eng.twoStepWrapper(withInventory(nil))
	res := r.run(t, r.request(nil))
	if res.Result.Report == nil || len(res.Inventory) != 0 {
		t.Fatalf("result = %+v with %d inventory bytes, want a report and none", res.Result, len(res.Inventory))
	}
}

func TestJobInventoryRefusals(t *testing.T) {
	inv := patterned(4096)
	good := headerFor(inv)
	otherSum := sha256.Sum256([]byte("other"))
	cases := map[string]struct {
		stdout func() []byte
		detail string
	}{
		"a sha256 that does not match": {
			stdout: func() []byte {
				h := scanwire.FormatInventoryHeader(scanwire.InventoryHeader{V: 1, Size: int64(len(inv)), SHA256: hex.EncodeToString(otherSum[:])})
				return slices.Concat(h, inv, []byte(sbomReport))
			},
			detail: "SHA-256",
		},
		"fewer bytes than the header declares": {
			stdout: func() []byte { return slices.Concat(good, inv[:100]) },
			detail: "ends before",
		},
		"a size over the cap": {
			stdout: func() []byte {
				h := scanwire.FormatInventoryHeader(scanwire.InventoryHeader{V: 1, Size: scanwire.MaxInventoryBytes + 1, SHA256: hex.EncodeToString(otherSum[:])})
				return slices.Concat(h, inv, []byte(sbomReport))
			},
			detail: "not valid",
		},
		"a header line with no end": {
			stdout: func() []byte { return slices.Concat([]byte(scanwire.InventoryPrefix), bytes.Repeat([]byte("x"), 4096)) },
			detail: "longer than 1 KiB",
		},
		"a header cut by the end of the output": {
			stdout: func() []byte { return []byte(scanwire.InventoryPrefix + `{"v":1`) },
			detail: "ends early",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newJobRig(t)
			r.eng.script = r.eng.twoStepWrapper(tc.stdout)
			res := r.run(t, r.request(nil))
			if res.Result.Error != scanwire.ErrScannerError || res.Result.Report != nil || res.Inventory != nil {
				t.Fatalf("result = %+v with %d inventory bytes, want scanner_error and no report", res.Result, len(res.Inventory))
			}
			if !strings.Contains(res.Result.Detail, tc.detail) {
				t.Errorf("detail = %q, want it to say %q", res.Result.Detail, tc.detail)
			}
		})
	}
}

// A two-step wrapper whose inventory was too big to send prints the sbom report
// alone, with no header ahead of it. Its report is still an sbom's, so the key
// comes from the export; and no inventory is reported.
func TestJobInventoryOverTheCapStillTakesTheKeyFromTheExport(t *testing.T) {
	stdout := func() []byte { return []byte(sbomReport) }

	r := newJobRig(t)
	r.eng.script = r.eng.twoStepWrapper(stdout)
	r.svc.pin.WrapperProto = 2 // the pinned wrapper scans in two steps
	res := r.run(t, r.request(nil))
	if res.Result.Report == nil || res.Result.Error != "" {
		t.Fatalf("result = %+v, want a report", res.Result)
	}
	if res.Inventory != nil {
		t.Errorf("Inventory = %d bytes, want none", len(res.Inventory))
	}
	if im := res.Result.Report.Image; im.ConfigDigest != scantest.FixtureIdentity() || im.Platform != "linux/amd64" {
		t.Errorf("Image = %+v, want the export's key", im)
	}

	// Without a two-step wrapper the same output is not an image report and is refused.
	r = newJobRig(t)
	r.eng.script = r.eng.twoStepWrapper(stdout)
	if res := r.run(t, r.request(nil)); res.Result.Report != nil || res.Result.Error != scanwire.ErrScannerError {
		t.Errorf("an older wrapper printing an sbom report: result = %+v, want scanner_error", res.Result)
	}
}
