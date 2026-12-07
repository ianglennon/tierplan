// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	// modeShared is a Trivy that says "ready", waits until the test opens the
	// FIFO named by gateEnv and closes it, then checks that what it reads is still
	// there and answers like the fake scanner. It refuses to run with Trivy's
	// default fs scan cache, which other jobs would share.
	modeShared = "shared"
	gateEnv    = "WRAP_TEST_GATE"
)

// argValue is the value that follows name in args, or "".
func argValue(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// runSharedHelper is the modeShared Trivy. Its exit status names what failed.
func runSharedHelper() int {
	args := os.Args[1:]
	if argValue(args, "--cache-backend") != "memory" {
		fmt.Fprintln(os.Stderr, "shared helper: this Trivy would open the volume's fs scan cache, which another job may hold or clear")
		return 4
	}
	cacheDir := argValue(args, "--cache-dir")
	// Only the first step of a full scan (the image's inventory) waits: it says
	// "ready" on stderr, as stdout of that step is discarded, and blocks on the
	// gate. The sbom step that follows answers at once.
	if args[0] != "sbom" {
		if _, err := os.Stderr.WriteString(helperReady); err != nil {
			return 3
		}
		// Opening a FIFO for reading blocks until the test opens its write end.
		gate, err := os.Open(os.Getenv(gateEnv)) //nolint:gosec // G703: a path the parent test passed in the environment
		if err != nil {
			return 3
		}
		_, _ = io.Copy(io.Discard, gate)
		_ = gate.Close()
	}

	// What this job reads must have survived the other jobs: the DB through the
	// cache directory's link, and its own scratch.
	for _, name := range []string{"trivy.db", "metadata.json"} {
		if _, err := os.ReadFile(filepath.Join(cacheDir, "db", name)); err != nil { //nolint:gosec // G304: the cache directory the wrapper passed
			fmt.Fprintf(os.Stderr, "shared helper: the DB is gone: %v\n", err)
			return 5
		}
	}
	if _, err := os.Stat(os.Getenv("TMPDIR")); err != nil { //nolint:gosec // G703: the job's TMPDIR the wrapper set
		fmt.Fprintf(os.Stderr, "shared helper: the job's TMPDIR is gone: %v\n", err)
		return 6
	}
	if args[0] == "sbom" {
		// The inventory the first step wrote must still be there.
		if _, err := os.Stat(args[1]); err != nil { //nolint:gosec // G703: the inventory path the wrapper passed
			fmt.Fprintf(os.Stderr, "shared helper: the job's inventory is gone: %v\n", err)
			return 7
		}
	}
	return scantest.Run(nil, args, os.Stdout, os.Stderr)
}

// oversizeCache leaves a scan cache over CacheCap on the volume, the way a
// scanner image that used Trivy's fs cache could.
func oversizeCache(t *testing.T, te *testEnv) string {
	t.Helper()
	dir := filepath.Join(te.Root, "cache", "fanal")
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: a test volume
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "fanal.db")) //nolint:gosec // G304: a path the test built
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(CacheCap + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestConcurrentJobsDoNotBreakEachOthersCache runs job A's Trivy and, while it
// is mid-scan, job B (which clears an over-cap cache) and job C (refused for
// space, which clears the cache again). A must still finish with its report.
// With Trivy's fs cache, A would hold the very file B and C delete.
func TestConcurrentJobsDoNotBreakEachOthersCache(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	if err := EnsureLayout(te.Root, te.JavaDB); err != nil {
		t.Fatal(err)
	}
	tarball := scantest.FixtureTar()
	want, ok := scantest.ReportFor(scantest.FixtureIdentity())
	if !ok {
		t.Fatal("no canned report for the fixture")
	}
	gate := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}

	envA := te.Env
	envA.TrivyEnv = []string{helperEnv + "=" + modeShared, gateEnv + "=" + gate}
	var outA bytes.Buffer
	errA := newReadyWriter()
	doneA := make(chan result, 1)
	ctx := testsupport.Context(t)
	go func() {
		code := Scan(ctx, defaultOptions(), envA, bytes.NewReader(tarball), &outA, errA)
		doneA <- parse(t, code, outA.Bytes(), errA.String())
	}()
	select {
	case <-errA.ready:
	case r := <-doneA:
		t.Fatalf("job A ended before its Trivy was ready: exit %d, trailer %+v\n%s", r.code, r.trailer, r.stderr)
	case <-ctx.Done():
		t.Fatal("job A's Trivy did not start")
	}

	fanal := oversizeCache(t, te)
	optsB := defaultOptions()
	optsB.Job = "job-2"
	if r := scan(t, te, optsB, tarball); r.code != 0 {
		t.Fatalf("job B: exit %d\n%s", r.code, r.stderr)
	}
	if _, err := os.Stat(fanal); !os.IsNotExist(err) {
		t.Fatalf("job B did not clear the over-cap cache: %v", err)
	}

	oversizeCache(t, te)
	optsC := defaultOptions()
	optsC.Job = "job-3"
	optsC.Estimate = 1 << 50
	if r := scan(t, te, optsC, tarball); r.trailer.Error != scanwire.ErrNoSpace {
		t.Fatalf("job C: trailer %+v, want no_space\n%s", r.trailer, r.stderr)
	}
	if _, err := os.Stat(fanal); !os.IsNotExist(err) {
		t.Fatalf("job C's no_space did not clear the cache: %v", err)
	}

	// Opening the write end blocks until A's Trivy opens the read end.
	w, err := os.OpenFile(gate, os.O_WRONLY, 0) //nolint:gosec // G304: the FIFO the test made
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	rA := testsupport.Await(t, "job A to end", doneA)
	if rA.code != 0 || rA.trailer.Error != "" {
		t.Fatalf("job A: exit %d, trailer %+v\n%s", rA.code, rA.trailer, rA.stderr)
	}
	if !bytes.HasSuffix(rA.stdout, want) {
		t.Fatalf("job A's stdout does not end with the canned report (%d bytes)", len(rA.stdout))
	}
	noJobs(t, te)
}
