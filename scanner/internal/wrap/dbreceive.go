// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/ianglennon/tierplan/proto/dbwire"
)

// receiveSyncEvery is the bytes written between fsyncs of the .part file (D-07).
const receiveSyncEvery = 8 << 20

// DBReceive appends stdin to staging/<hex>.part from offset, for the blob digest of
// size bytes (D-07, D-11). It first deletes every other .part and every staging
// directory, then refuses with no_space and writes nothing when the free space is
// under dbwire.PreflightNeed(size-offset, the DB's bytes now). The part is truncated
// to offset, so a chunk the agent resends after a cut lands in the same place, and an
// offset beyond what the part holds is a protocol error. The result's Size is the
// part's size after the write.
func DBReceive(env Env, digest string, offset, size int64, stdin io.Reader) dbwire.ReceiveResult {
	res := dbwire.ReceiveResult{V: dbwire.WrapperVersion}
	fail := func(code, format string, a ...any) dbwire.ReceiveResult {
		res.Error, res.Detail = code, fmt.Sprintf(format, a...)
		return res
	}
	hex, err := digestHex(digest)
	if err != nil {
		return fail(dbwire.ErrInvalidOffer, "%v", err)
	}
	if offset < 0 || size <= 0 || offset > size {
		return fail(dbwire.ErrInvalidOffer, "offset %d and size %d do not describe a part", offset, size)
	}
	if err := EnsureLayout(env.Root, env.JavaDB); err != nil {
		return fail(dbwire.ErrInstallFailed, "prepare the volume: %v", err)
	}
	if err := clearStaging(env.Root, hex+".part"); err != nil {
		return fail(dbwire.ErrInstallFailed, "%v", err)
	}
	path := partPath(env.Root, hex)
	have := int64(0)
	if st, err := os.Stat(path); err == nil {
		have = st.Size()
	}
	res.Size = have

	current, err := dirBytes(trivyDir(env.Root))
	if err != nil {
		return fail(dbwire.ErrInstallFailed, "measure the DB: %v", err)
	}
	free, err := env.free()
	if err != nil {
		return fail(dbwire.ErrInstallFailed, "read the free space: %v", err)
	}
	if need := dbwire.PreflightNeed(size-offset, current); free < need {
		return fail(dbwire.ErrNoSpace, "%d bytes are free and the sync needs %d", free, need)
	}
	if offset > have {
		return fail(dbwire.ErrProtocol, "the part holds %d bytes, the chunk starts at %d", have, offset)
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // G304, G302: a path built from a validated digest; the scanner runs as another uid than the agent
	if err != nil {
		return fail(dbwire.ErrInstallFailed, "open the part: %v", err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Truncate(offset); err != nil {
		return fail(codeFor(err), "truncate the part to %d: %v", offset, err)
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return fail(dbwire.ErrInstallFailed, "seek the part: %v", err)
	}
	res.Size = offset

	n, werr := copySynced(f, stdin, size-offset)
	res.Size = offset + n
	if err := f.Sync(); err != nil && werr == nil {
		werr = err
	}
	switch {
	case errors.Is(werr, errOverrun):
		return fail(dbwire.ErrProtocol, "more than the %d bytes the blob has were sent", size)
	case werr != nil:
		return fail(codeFor(werr), "write the part: %v", werr)
	}
	return res
}

// errOverrun is a stream longer than the blob.
var errOverrun = errors.New("the stream is longer than the blob")

// codeFor maps a write error to the code the agent acts on: a full disk is no_space.
func codeFor(err error) string {
	if isNoSpace(err) {
		return dbwire.ErrNoSpace
	}
	return dbwire.ErrInstallFailed
}

// copySynced copies r to f, fsyncing every receiveSyncEvery bytes, and returns the
// bytes written. A stream longer than limit is errOverrun, after limit bytes were
// written.
func copySynced(f *os.File, r io.Reader, limit int64) (int64, error) {
	buf := make([]byte, copyBuf)
	var total, sinceSync int64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if total+int64(n) > limit {
				n = int(limit - total)
				if n > 0 {
					if _, werr := f.Write(buf[:n]); werr != nil {
						return total, werr
					}
					total += int64(n)
				}
				return total, errOverrun
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return total, werr
			}
			total += int64(n)
			if sinceSync += int64(n); sinceSync >= receiveSyncEvery {
				sinceSync = 0
				if serr := f.Sync(); serr != nil {
					return total, serr
				}
			}
		}
		if errors.Is(rerr, io.EOF) {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}
