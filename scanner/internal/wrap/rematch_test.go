// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// gzipped is b as the agent would send it: gzip bytes and their SHA-256.
func gzipped(t *testing.T, b []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

// rematchOptions are the options of a rematch of gz.
func rematchOptions(gz []byte, sum string) RematchOptions {
	return RematchOptions{
		Job: "job-1", Budget: defaultOptions().Budget, Size: int64(len(gz)), SHA256: sum,
		DBSchema: scantest.TrivyDBSchemaVersion, Reserve: 1 << 20,
	}
}

// rematch runs Rematch to the end on a reader.
func rematch(t *testing.T, te *testEnv, opts RematchOptions, stdin io.Reader) result {
	t.Helper()
	var out, errb bytes.Buffer
	code := Rematch(testsupport.Context(t), opts, te.Env, stdin, &out, &errb)
	return parse(t, code, out.Bytes(), errb.String())
}

func TestRematch(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	// The Trivy of this test fails when the job directory holds an image or no
	// inventory, and logs its calls.
	log := filepath.Join(t.TempDir(), "calls")
	te.TrivyEnv = []string{helperEnv + "=" + modeJobDir, "TIERPLAN_FAKE_SCANNER_LOG=" + log}
	gz, sum := gzipped(t, scantest.FixtureInventory())

	r := rematch(t, te, rematchOptions(gz, sum), bytes.NewReader(gz))

	if r.code != 0 || r.trailer.Error != "" || r.trailer.Exit != 0 {
		t.Fatalf("exit %d, trailer %+v, stderr:\n%s", r.code, r.trailer, r.stderr)
	}
	want, ok := scantest.ReportForInventory(scantest.FixtureInventory())
	if !ok {
		t.Fatal("no canned report for the canned inventory")
	}
	if !bytes.Equal(r.stdout, want) {
		t.Fatalf("stdout is not the canned report alone (%d bytes, want %d)", len(r.stdout), len(want))
	}
	if r.trailer.Bytes != int64(len(gz)) || r.start.OOMKill != 0 || r.trailer.OOMKillDelta != 0 {
		t.Fatalf("trailer %+v, start %+v, want Bytes %d and no OOM kills", r.trailer, r.start, len(gz))
	}
	calls, err := os.ReadFile(log) //nolint:gosec // G304: a path the test built
	if err != nil {
		t.Fatal(err)
	}
	inv := filepath.Join(te.Root, "jobs", "job-1", "inventory.cdx.json")
	if lines := strings.Split(strings.TrimSpace(string(calls)), "\n"); len(lines) != 1 || !strings.HasPrefix(lines[0], "sbom "+inv+" ") {
		t.Fatalf("Trivy was called as %q, want exactly one sbom call on %s", calls, inv)
	}
	noJobs(t, te)
}

func TestRematchRefuses(t *testing.T) {
	inventory := scantest.FixtureInventory()
	gz, sum := gzipped(t, inventory)
	wrongSum := strings.Repeat("0", 64)
	notGzip := []byte("this is not a gzip stream")
	notGzipSum := sha256.Sum256(notGzip)

	cases := map[string]struct {
		mutate func(o *RematchOptions)
		stdin  []byte
		// untouched is whether the volume must not have been used at all: the
		// request was refused before stdin was read.
		untouched bool
	}{
		"size 0":             {func(o *RematchOptions) { o.Size = 0 }, gz, true},
		"size over the cap":  {func(o *RematchOptions) { o.Size = scanwire.MaxInventoryBytes + 1 }, gz, true},
		"a negative size":    {func(o *RematchOptions) { o.Size = -1 }, gz, true},
		"a bad job name":     {func(o *RematchOptions) { o.Job = "../x" }, gz, true},
		"a malformed sha256": {func(o *RematchOptions) { o.SHA256 = strings.ToUpper(sum) }, gz, true},
		"stdin shorter":      {nil, gz[:len(gz)-1], false},
		"stdin empty":        {nil, nil, false},
		"stdin longer":       {nil, append(bytes.Clone(gz), 'x'), false},
		"a wrong sha256":     {func(o *RematchOptions) { o.SHA256 = wrongSum }, gz, false},
		"bytes that are not gzip": {func(o *RematchOptions) {
			o.Size, o.SHA256 = int64(len(notGzip)), hex.EncodeToString(notGzipSum[:])
		}, notGzip, false},
		"a gzip cut short": {func(o *RematchOptions) {
			o.Size = int64(len(gz) - 8)
			s := sha256.Sum256(gz[:len(gz)-8])
			o.SHA256 = hex.EncodeToString(s[:])
		}, gz[:len(gz)-8], false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			te := newTestEnv(t)
			placeDB(t, te)
			log := filepath.Join(t.TempDir(), "calls")
			te.TrivyEnv = []string{"TIERPLAN_FAKE_SCANNER=1", "TIERPLAN_FAKE_SCANNER_LOG=" + log}
			opts := rematchOptions(gz, sum)
			if c.mutate != nil {
				c.mutate(&opts)
			}
			in := bytes.NewReader(c.stdin)

			r := rematch(t, te, opts, in)

			if r.code == 0 || r.trailer.Error != scanwire.ErrInvalidRequest {
				t.Fatalf("exit %d, trailer %+v, want invalid_request", r.code, r.trailer)
			}
			if len(r.stdout) != 0 || r.trailer.Exit != -1 {
				t.Fatalf("Trivy ran: stdout %q, exit %d", r.stdout, r.trailer.Exit)
			}
			if _, err := os.Stat(log); !os.IsNotExist(err) {
				t.Fatalf("the fake Trivy was called (%v)", err)
			}
			if c.untouched {
				if in.Len() != len(c.stdin) {
					t.Fatalf("stdin was read for a request refused up front (%d of %d bytes left)", in.Len(), len(c.stdin))
				}
				if _, err := os.Stat(filepath.Join(te.Root, "jobs")); !os.IsNotExist(err) {
					t.Fatalf("the volume was touched (%v)", err)
				}
			}
			noJobs(t, te)
		})
	}
}

func TestRematchInflatedCapAdjacency(t *testing.T) {
	inventory := scantest.FixtureInventory()
	gz, sum := gzipped(t, inventory)
	old := maxInflated
	t.Cleanup(func() { maxInflated = old })

	run := func(t *testing.T) result {
		t.Helper()
		te := newTestEnv(t)
		placeDB(t, te)
		return rematch(t, te, rematchOptions(gz, sum), bytes.NewReader(gz))
	}

	// Inflating to exactly the cap passes.
	maxInflated = int64(len(inventory))
	if r := run(t); r.code != 0 || r.trailer.Error != "" {
		t.Fatalf("at the cap: exit %d, trailer %+v, stderr:\n%s", r.code, r.trailer, r.stderr)
	}
	// One byte over is refused before Trivy runs.
	maxInflated = int64(len(inventory)) - 1
	r := run(t)
	if r.code == 0 || r.trailer.Error != scanwire.ErrInvalidRequest || r.trailer.Exit != -1 {
		t.Fatalf("over the cap: exit %d, trailer %+v, want invalid_request and no Trivy run", r.code, r.trailer)
	}
}

func TestRematchGates(t *testing.T) {
	gz, sum := gzipped(t, scantest.FixtureInventory())

	t.Run("no DB", func(t *testing.T) {
		te := newTestEnv(t)
		r := rematch(t, te, rematchOptions(gz, sum), bytes.NewReader(gz))
		if r.code == 0 || r.trailer.Error != scanwire.ErrDBMissing || r.trailer.Exit != -1 {
			t.Fatalf("exit %d, trailer %+v, want db_missing and no Trivy run", r.code, r.trailer)
		}
		noJobs(t, te)
	})
	t.Run("a DB of another schema", func(t *testing.T) {
		te := newTestEnv(t)
		placeDB(t, te)
		opts := rematchOptions(gz, sum)
		opts.DBSchema++
		r := rematch(t, te, opts, bytes.NewReader(gz))
		if r.code == 0 || r.trailer.Error != scanwire.ErrDBSchema || r.trailer.Exit != -1 {
			t.Fatalf("exit %d, trailer %+v, want db_schema and no Trivy run", r.code, r.trailer)
		}
		noJobs(t, te)
	})
	t.Run("no room", func(t *testing.T) {
		te := newTestEnv(t)
		placeDB(t, te)
		te.setFree(1 << 20)
		r := rematch(t, te, rematchOptions(gz, sum), bytes.NewReader(gz))
		if r.code == 0 || r.trailer.Error != scanwire.ErrNoSpace || r.trailer.Exit != -1 {
			t.Fatalf("exit %d, trailer %+v, want no_space and no Trivy run", r.code, r.trailer)
		}
		noJobs(t, te)
	})
	t.Run("the report step fails", func(t *testing.T) {
		te := newTestEnv(t)
		placeDB(t, te)
		te.TrivyEnv = []string{helperEnv + "=" + modeFail, failEnv + "=sbom"}
		r := rematch(t, te, rematchOptions(gz, sum), bytes.NewReader(gz))
		if r.code == 0 || r.trailer.Error != scanwire.ErrScannerError || r.trailer.Exit != 7 || len(r.stdout) != 0 {
			t.Fatalf("exit %d, trailer %+v, stdout %q, want scanner_error with exit 7 and no output", r.code, r.trailer, r.stdout)
		}
		noJobs(t, te)
	})
}
