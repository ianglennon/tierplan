// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

const (
	// CacheCap is the size Trivy's scan cache may reach before the next job clears
	// it (D-13). The DB is never part of it. Trivy keeps its scan cache in memory
	// (trivyArgs), so no job writes cache/fanal: the cap and the clears remove
	// what a scanner image from before that change left on the volume, and they
	// are safe while other jobs run because none of them has it open.
	CacheCap = 1 << 30

	// WatchdogEvery is the watchdog's beat while Trivy runs. A beat is one
	// statfs and two small cgroup reads, so it is cheap, and a short one bounds
	// how far a fast write gets between two readings of the free space.
	WatchdogEvery = 100 * time.Millisecond
	// BurstMargin is the free space the gates keep above the agent's reserve, so
	// that a write that lands between two readings eats into the margin and not
	// into the reserve, which the engine and the host's other containers share
	// (the volume is on the engine's file system). 256 MiB is one beat of
	// WatchdogEvery at 2.5 GB/s, faster than Trivy unpacks a layer on hardware
	// TierPlan targets. A faster write can still pass it: docs/threat-model.md
	// names that residual risk.
	BurstMargin = 256 << 20

	// tarEndLen is how many trailing bytes must be zero: a tar ends with two
	// empty 512-byte blocks.
	tarEndLen = 1024
	// defaultCheckEvery is the streamed bytes between free-space checks.
	defaultCheckEvery = 64 << 20
	// maxMetadata bounds how much of the DB's metadata.json is read.
	maxMetadata = 64 << 10
	// memoryHeadroom is the share of the container's memory limit Trivy's Go
	// runtime is asked to stay under (D-06).
	memoryHeadroomNum, memoryHeadroomDen = 3, 4
)

// free returns the free space of the volume as the Statfs seam reports it.
func (e Env) free() (int64, error) {
	n, err := e.Statfs(e.Root)
	if err != nil {
		return 0, err
	}
	if n > math.MaxInt64 {
		return math.MaxInt64, nil
	}
	return int64(n), nil
}

// needsSpace is the free space a job needs before its tar is accepted: the
// image's on-disk estimate times 1.2 plus the floor (D-13).
func (o Options) needsSpace() int64 {
	return o.Estimate*12/10 + o.floor()
}

// floor is the free space below which a job stops with no_space while its image
// streams in and while Trivy runs: the reserve plus BurstMargin.
func (o Options) floor() int64 {
	if o.Reserve > math.MaxInt64-BurstMargin {
		return math.MaxInt64
	}
	return o.Reserve + BurstMargin
}

// gateError is a failure a gate decided, with the trailer code and the line
// the wrapper prints for it.
type gateError struct {
	code string
	msg  string
}

// dbInfo is what the DB's metadata.json says.
type dbInfo struct {
	schema    int
	updatedAt time.Time
}

// checkDB reads the vulnerability DB's metadata.json and stats trivy.db before
// Trivy starts, so db_missing and db_schema never depend on Trivy's message text
// (D-09). A DB that is absent, empty or unparseable is db_missing; one of another
// schema than the scanner reads is db_schema, and then still reports what it found.
func checkDB(root string, schema int) (dbInfo, *gateError) {
	info, gerr := readDBInfo(root)
	if gerr != nil {
		return dbInfo{}, gerr
	}
	if info.schema != schema {
		return info, &gateError{scanwire.ErrDBSchema, fmt.Sprintf("the vulnerability DB has schema %d, the scanner reads %d", info.schema, schema)}
	}
	return info, nil
}

// readDBInfo reads what the DB on the volume says about itself, with no opinion on
// which schema the reader needs. A DB that is absent, empty or unparseable is
// db_missing.
func readDBInfo(root string) (dbInfo, *gateError) {
	dir := filepath.Join(root, dbDir)
	f, err := os.Open(filepath.Join(dir, "metadata.json")) //nolint:gosec // G304: a fixed name under the volume's DB directory
	if err != nil {
		return dbInfo{}, &gateError{scanwire.ErrDBMissing, fmt.Sprintf("the vulnerability DB metadata is not readable: %v", err)}
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxMetadata))
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return dbInfo{}, &gateError{scanwire.ErrDBMissing, "the vulnerability DB metadata is empty or unreadable"}
	}
	var meta struct {
		Version   int       `json:"Version"`
		UpdatedAt time.Time `json:"UpdatedAt"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil || meta.Version == 0 || meta.UpdatedAt.IsZero() {
		return dbInfo{}, &gateError{scanwire.ErrDBMissing, "the vulnerability DB metadata does not parse or lacks its version or build time"}
	}
	st, err := os.Stat(filepath.Join(dir, "trivy.db"))
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return dbInfo{}, &gateError{scanwire.ErrDBMissing, "the vulnerability DB file is missing or empty"}
	}
	return dbInfo{schema: meta.Version, updatedAt: meta.UpdatedAt}, nil
}

// capCache removes Trivy's scan cache when it has grown past CacheCap and says
// whether it did. Nothing under the DB directory is touched.
func capCache(root string) (bool, error) {
	dir := filepath.Join(root, fanalDir)
	var size int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.Type().IsRegular() {
			info, ierr := d.Info()
			if ierr != nil {
				if os.IsNotExist(ierr) {
					return nil
				}
				return ierr
			}
			size += info.Size()
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if size <= CacheCap {
		return false, nil
	}
	return true, clearCache(root)
}

// clearCache removes Trivy's scan cache and nothing else: the DB under
// Root/db and the links under Root/cache stay.
func clearCache(root string) error {
	return os.RemoveAll(filepath.Join(root, fanalDir))
}

// receive copies the image from r to path and applies the stream gates: more than
// MaxBytes bytes is too_large (exactly MaxBytes passes), free space under the
// reserve, checked every CheckEvery bytes, is no_space, and a stream that does
// not end with the tar end-of-archive marker is scanner_error. It returns the
// bytes received and the first gate that tripped. free is updated with every
// reading of the volume.
func receive(env Env, opts Options, path string, r io.Reader, free *int64) (int64, *gateError) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: a path under the validated job directory
	if err != nil {
		return 0, &gateError{scanwire.ErrScannerError, fmt.Sprintf("create the image file: %v", err)}
	}
	defer func() { _ = f.Close() }()

	every := env.CheckEvery
	if every <= 0 {
		every = defaultCheckEvery
	}
	buf := make([]byte, copyBuf)
	tail := make([]byte, 0, tarEndLen+copyBuf)
	var total, sinceCheck int64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > opts.MaxBytes {
				return total, &gateError{scanwire.ErrTooLarge, fmt.Sprintf("the image is larger than the %d bytes allowed", opts.MaxBytes)}
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				if isNoSpace(werr) {
					return total, &gateError{scanwire.ErrNoSpace, "the volume is full"}
				}
				return total, &gateError{scanwire.ErrScannerError, fmt.Sprintf("write the image file: %v", werr)}
			}
			tail = append(tail, buf[:n]...)
			if len(tail) > tarEndLen {
				tail = append(tail[:0], tail[len(tail)-tarEndLen:]...)
			}
			if sinceCheck += int64(n); sinceCheck >= every {
				sinceCheck = 0
				left, ferr := env.free()
				if ferr != nil {
					return total, &gateError{scanwire.ErrScannerError, fmt.Sprintf("read the free space: %v", ferr)}
				}
				*free = left
				if left < opts.floor() {
					return total, &gateError{scanwire.ErrNoSpace, "the volume ran below its free-space reserve while the image streamed in"}
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return total, &gateError{scanwire.ErrScannerError, fmt.Sprintf("receive the image: %v", rerr)}
		}
	}
	if err := f.Close(); err != nil {
		return total, &gateError{scanwire.ErrScannerError, fmt.Sprintf("close the image file: %v", err)}
	}
	if len(tail) < tarEndLen || !allZero(tail) {
		return total, &gateError{scanwire.ErrScannerError, "the export ended before the end-of-archive marker"}
	}
	return total, nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func isNoSpace(err error) bool {
	return err != nil && (errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT))
}

// watched is what the watchdog learned while Trivy ran.
type watched struct {
	// code is the gate that made it kill Trivy: timeout or no_space, else empty.
	code string
	// peakMemory and peakAnon are the highest memory.current and anon sampled
	// during the run, -1 when never readable.
	peakMemory, peakAnon int64
	// free is the last free space read.
	free int64
	// cleared is whether the watchdog removed the scan cache.
	cleared bool
}

// watch runs the watchdog for one Trivy process until done is closed. On every
// beat it samples memory, kills the process group at the budget, and kills it
// when free space falls below the floor, the reserve plus BurstMargin (D-13a); a
// decompression bomb unpacks after the stream gate and this is what stops it.
// The check is sampled, once per beat: a write faster than BurstMargin per beat
// can still reach into the reserve before the kill. After(Budget) ends the wait
// even if no beat comes. The scan cache is cleared once after a no_space kill and
// the DB stays.
func watch(env Env, opts Options, proc *os.Process, started time.Time, free int64, done <-chan struct{}) watched {
	w := watched{peakMemory: -1, peakAnon: -1, free: free}
	tick, stop := env.Tick()
	defer stop()
	deadline := env.After(opts.Budget)

	observe := func() {
		cur, anon := sample(env.Cgroup)
		w.peakMemory = max(w.peakMemory, cur)
		w.peakAnon = max(w.peakAnon, anon)
	}
	kill := func(code string) {
		if w.code != "" {
			return
		}
		w.code = code
		_ = killGroup(proc)
	}
	observe()
	for {
		select {
		case <-done:
			return w
		case <-deadline:
			deadline = nil
			kill(scanwire.ErrTimeout)
		case <-tick:
			observe()
			if w.code != "" {
				continue
			}
			if env.Now().Sub(started) >= opts.Budget {
				kill(scanwire.ErrTimeout)
				continue
			}
			left, err := env.free()
			if err != nil {
				continue
			}
			w.free = left
			if left < opts.floor() {
				kill(scanwire.ErrNoSpace)
				if err := clearCache(env.Root); err == nil {
					w.cleared = true
				}
			}
		}
	}
}
