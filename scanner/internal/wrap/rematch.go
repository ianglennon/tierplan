// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// maxInflated is the most bytes a rematch's inventory may decompress to (T-32-15).
// It is a variable only so a test can lower it.
var maxInflated int64 = 256 << 20

// sha256Hex is what a rematch's --sha256 must look like.
var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// RematchOptions are the arguments of one rematch, all decided by the agent.
type RematchOptions struct {
	// Job names the job directory under Root/jobs.
	Job string
	// Budget is the scanner run time allowed; Trivy's own --timeout equals it.
	Budget time.Duration
	// Size is the number of gzip bytes of inventory on stdin, 1 to
	// scanwire.MaxInventoryBytes.
	Size int64
	// SHA256 is the lower-case hex SHA-256 those bytes must have.
	SHA256 string
	// DBSchema is the DB schema version the scanner reads.
	DBSchema int
	// Reserve is the free space that must stay on the volume; the watchdog stops
	// Trivy below it, as in a full scan.
	Reserve int64
}

// validate is the checks on the arguments that need neither the volume nor stdin.
func (o RematchOptions) validate() *gateError {
	switch {
	case !jobName.MatchString(o.Job):
		return &gateError{scanwire.ErrInvalidRequest, fmt.Sprintf("the job name %q is not allowed", o.Job)}
	case o.Size < 1 || o.Size > scanwire.MaxInventoryBytes:
		return &gateError{scanwire.ErrInvalidRequest, fmt.Sprintf("the inventory size %d is outside 1..%d", o.Size, scanwire.MaxInventoryBytes)}
	case !sha256Hex.MatchString(o.SHA256):
		return &gateError{scanwire.ErrInvalidRequest, "the inventory sha256 is not 64 lower-case hex characters"}
	}
	return nil
}

// Rematch matches a stored inventory against the DB again, offline (D-08): exactly
// Size gzip bytes of CycloneDX inventory arrive on stdin and Trivy's JSON report
// leaves on stdout. It runs only the sbom step of a full scan, from the same flags
// and under the same budget, gates and cgroup watch, and it never creates an image
// file and never reads an image. Diagnostics and the Start and Trailer lines go to
// stderr. It returns 0 when Trivy produced a report and 1 otherwise.
//
// Stdin that is shorter or longer than Size, a wrong SHA256, bytes that are not
// gzip and a stream that inflates past maxInflated all end with the trailer error
// scanwire.ErrInvalidRequest and no Trivy run (T-32-15).
func Rematch(ctx context.Context, opts RematchOptions, env Env, stdin io.Reader, stdout, stderr io.Writer) int {
	errw := &lineWriter{w: stderr}
	j := newJob(env, errw, opts.Job)
	defer j.finish()

	// A request that is wrong in itself is refused before the volume is touched
	// and before stdin is read.
	if g := opts.validate(); g != nil {
		return j.fail(g)
	}
	sopts := Options{Job: opts.Job, Budget: opts.Budget, Reserve: opts.Reserve, DBSchema: opts.DBSchema}
	// refuse ends a job turned away before its input was read; what the agent
	// still sends is drained as in Scan.
	refuse := func(g *gateError) int {
		drain(env, stdin, opts.Size)
		if g.code == scanwire.ErrNoSpace {
			return j.noSpace(g)
		}
		return j.fail(g)
	}

	if g := j.open(); g != nil {
		return j.fail(g)
	}
	free, err := env.free()
	if err != nil {
		return j.fail(&gateError{scanwire.ErrScannerError, fmt.Sprintf("read the free space: %v", err)})
	}
	j.tr.FreeBytes = free
	if free < sopts.floor() {
		return refuse(&gateError{scanwire.ErrNoSpace, fmt.Sprintf("the volume has %d bytes free, the job needs %d", free, sopts.floor())})
	}
	db, gerr := checkDB(env.Root, opts.DBSchema)
	if db.schema != 0 {
		j.tr.DBSchema, j.tr.DBUpdatedAt = db.schema, db.updatedAt.UTC().Format(time.RFC3339)
	}
	if gerr != nil {
		return refuse(gerr)
	}

	gz, gerr := j.readInventory(opts, stdin)
	if gerr != nil {
		return j.fail(gerr)
	}
	if gerr := j.inflate(gz); gerr != nil {
		if gerr.code == scanwire.ErrNoSpace {
			return j.noSpace(gerr)
		}
		return j.fail(gerr)
	}

	cache := filepath.Join(env.Root, cacheDir)
	if code, ok := j.step(ctx, sopts, func(b time.Duration) []string { return sbomArgs(j.dir, cache, b) }, stdout); !ok {
		return code
	}
	return 0
}

// readInventory reads exactly opts.Size bytes from stdin and checks their SHA-256.
// One byte more than Size is a stream that is too long.
func (j *job) readInventory(opts RematchOptions, stdin io.Reader) ([]byte, *gateError) {
	gz := make([]byte, opts.Size)
	n, err := io.ReadFull(stdin, gz)
	j.tr.Bytes = int64(n)
	if err != nil {
		return nil, &gateError{scanwire.ErrInvalidRequest, fmt.Sprintf("the input ended after %d bytes, --size says %d", n, opts.Size)}
	}
	var probe [1]byte
	switch m, err := io.ReadFull(stdin, probe[:]); {
	case m > 0:
		drain(j.env, stdin, scanwire.MaxInventoryBytes)
		return nil, &gateError{scanwire.ErrInvalidRequest, fmt.Sprintf("the input is longer than --size %d", opts.Size)}
	case err != io.EOF:
		return nil, &gateError{scanwire.ErrScannerError, fmt.Sprintf("read the inventory: %v", err)}
	}
	if sum := sha256.Sum256(gz); hex.EncodeToString(sum[:]) != opts.SHA256 {
		return nil, &gateError{scanwire.ErrInvalidRequest, "the inventory does not match --sha256"}
	}
	return gz, nil
}

// inflate decompresses gz into the job directory's inventory file, refusing a
// stream that is not gzip, is corrupt, is empty or inflates past maxInflated.
func (j *job) inflate(gz []byte) *gateError {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return &gateError{scanwire.ErrInvalidRequest, fmt.Sprintf("the inventory is not gzip: %v", err)}
	}
	f, err := os.OpenFile(filepath.Join(j.dir, inventoryFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: a fixed name under the validated job directory
	if err != nil {
		return &gateError{scanwire.ErrScannerError, fmt.Sprintf("create the inventory file: %v", err)}
	}
	defer func() { _ = f.Close() }()
	n, err := io.Copy(f, io.LimitReader(zr, maxInflated+1))
	switch {
	case isNoSpace(err):
		return &gateError{scanwire.ErrNoSpace, "the volume is full"}
	case err != nil:
		return &gateError{scanwire.ErrInvalidRequest, fmt.Sprintf("the inventory does not decompress: %v", err)}
	case n > maxInflated:
		return &gateError{scanwire.ErrInvalidRequest, fmt.Sprintf("the inventory inflates to more than %d bytes", maxInflated)}
	case n == 0:
		return &gateError{scanwire.ErrInvalidRequest, "the inventory is empty"}
	}
	if err := f.Close(); err != nil {
		return &gateError{scanwire.ErrScannerError, fmt.Sprintf("close the inventory file: %v", err)}
	}
	return nil
}
