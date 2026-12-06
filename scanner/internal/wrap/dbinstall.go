// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
)

// errNoSpace is the extractor's refusal to write a file the volume cannot hold.
var errNoSpace = errors.New("not enough free space to unpack the DB")

// DBInstall re-verifies staging/<hex>.part on this host and swaps it in (D-09). It
// checks the blob against digest, size and schema with dbwire.Verify and
// dbwire.AgentLimits, unpacking into staging/<hex>/ as the blob streams, and only
// when the whole blob was accepted does it swap: db/trivy to db/trivy.old, the
// staging directory to db/trivy, then it removes db/trivy.old and the .part. Any
// failure leaves db/trivy as it was and removes the staging directory. A blob the
// verifier refuses also loses its .part, because the next offer starts at 0 (D-07);
// an older_build refusal removes it too; a full disk or any other failure keeps it.
//
// With no .part, and a marker naming the same digest over a DB that is present, the
// answer is that DB's schema and build time, so a repeated install is a no-op.
func DBInstall(env Env, digest string, size int64, schema int) dbwire.InstallResult {
	res := dbwire.InstallResult{V: dbwire.WrapperVersion}
	fail := func(code, format string, a ...any) dbwire.InstallResult {
		res.Error, res.Detail = code, fmt.Sprintf(format, a...)
		return res
	}
	hex, err := digestHex(digest)
	if err != nil {
		return fail(dbwire.ErrInstallFailed, "%v", err)
	}
	// EnsureLayout runs RecoverSwap before it creates a directory.
	if err := EnsureLayout(env.Root, env.JavaDB); err != nil {
		return fail(dbwire.ErrInstallFailed, "prepare the volume: %v", err)
	}

	part, err := os.Open(partPath(env.Root, hex)) //nolint:gosec // G304: a path built from a validated digest
	if errors.Is(err, os.ErrNotExist) {
		if m, ok := readInstalled(env.Root); ok && m.Digest == digest && m.Schema == schema {
			if _, gerr := readDBInfo(env.Root); gerr == nil {
				if err := clearStaging(env.Root, ""); err != nil {
					return fail(dbwire.ErrInstallFailed, "%v", err)
				}
				built := m.BuiltAt
				res.Schema, res.BuiltAt = m.Schema, &built
				return res
			}
		}
		return fail(dbwire.ErrTruncated, "the part for %s is missing", digest)
	}
	if err != nil {
		return fail(dbwire.ErrInstallFailed, "open the part: %v", err)
	}
	defer func() { _ = part.Close() }()

	stage := stageDir(env.Root, hex)
	if err := os.RemoveAll(stage); err != nil {
		return fail(dbwire.ErrInstallFailed, "clear the staging directory: %v", err)
	}
	if err := os.Mkdir(stage, 0o755); err != nil { //nolint:gosec // G301: the scanner runs as another uid than the agent and must traverse the volume
		return fail(dbwire.ErrInstallFailed, "create the staging directory: %v", err)
	}

	verified, err := dbwire.Verify(part, dbwire.Want{Digest: digest, Size: size, Schema: schema}, dbwire.AgentLimits, extractor(env, stage))
	if err != nil {
		_ = os.RemoveAll(stage)
		var ve *dbwire.VerifyError
		switch {
		case errors.As(err, &ve):
			// The blob is refused whole: the next offer starts at 0.
			_ = os.Remove(partPath(env.Root, hex))
			return fail(ve.Code, "%s", ve.Detail)
		case errors.Is(err, errNoSpace):
			return fail(dbwire.ErrNoSpace, "%v", err)
		case isNoSpace(err):
			return fail(dbwire.ErrNoSpace, "the volume is full")
		default:
			return fail(dbwire.ErrInstallFailed, "%v", err)
		}
	}

	// A blob that is not newer than the installed DB is refused (D-09, D-15 check 5),
	// so a wrong offer cannot roll the DB back. The same digest as the installed one
	// is the repeated install: nothing changes and it answers as the no-op does.
	if cur, gerr := readDBInfo(env.Root); gerr == nil && !verified.UpdatedAt.After(cur.updatedAt) {
		_ = os.RemoveAll(stage)
		_ = os.Remove(partPath(env.Root, hex))
		if m, ok := readInstalled(env.Root); ok && m.Digest == digest && m.Schema == verified.Schema {
			built := cur.updatedAt
			res.Schema, res.BuiltAt = m.Schema, &built
			return res
		}
		return fail(dbwire.ErrOlderBuild, "the DB build time %s is not newer than the installed one, %s",
			verified.UpdatedAt.UTC().Format(time.RFC3339), cur.updatedAt.UTC().Format(time.RFC3339))
	}

	if err := swap(env, stage); err != nil {
		_ = os.RemoveAll(stage)
		return fail(dbwire.ErrInstallFailed, "%v", err)
	}
	// The DB is in place. The marker only serves a repeated install, so a failure to
	// write it is not a failed install.
	_ = writeInstalled(env.Root, installedMarker{Digest: digest, Schema: verified.Schema, BuiltAt: verified.UpdatedAt})
	_ = os.RemoveAll(trivyOldDir(env.Root))
	_ = os.Remove(partPath(env.Root, hex))
	built := verified.UpdatedAt
	res.Schema, res.BuiltAt = verified.Schema, &built
	return res
}

// extractor writes the blob's two files into stage, each created with O_EXCL under a
// fixed name, after checking that the volume holds the file and the reserve.
func extractor(env Env, stage string) dbwire.Extractor {
	return func(name string, size int64, r io.Reader) error {
		if name != dbwire.DBFileName && name != dbwire.MetadataFileName {
			return fmt.Errorf("unexpected file %q", name)
		}
		free, err := env.free()
		if err != nil {
			return fmt.Errorf("read the free space: %w", err)
		}
		if free < size+dbwire.PreflightReserve {
			return fmt.Errorf("%w: %d bytes are free, %s needs %d and the reserve is %d", errNoSpace, free, name, size, dbwire.PreflightReserve)
		}
		f, err := os.OpenFile(filepath.Join(stage, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // G304, G302: a fixed name under a directory built from a validated digest; the scanner runs as another uid than the agent
		if err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}
		if _, err := io.Copy(f, r); err != nil {
			_ = f.Close()
			return fmt.Errorf("write %s: %w", name, err)
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return fmt.Errorf("sync %s: %w", name, err)
		}
		return f.Close()
	}
}

func (e Env) rename(oldPath, newPath string) error {
	if e.Rename != nil {
		return e.Rename(oldPath, newPath)
	}
	return os.Rename(oldPath, newPath)
}

// swap puts the unpacked DB in stage in place of db/trivy with two renames: db/trivy
// to db/trivy.old (when there is a db/trivy), then stage to db/trivy. When the second
// fails, db/trivy.old goes back. The marker is removed first, so it never names a
// digest the directory does not hold.
func swap(env Env, stage string) error {
	trivy, old := trivyDir(env.Root), trivyOldDir(env.Root)
	if err := os.Remove(installedPath(env.Root)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the installed marker: %w", err)
	}
	if err := os.RemoveAll(old); err != nil {
		return fmt.Errorf("clear %s: %w", old, err)
	}
	moved := false
	if _, err := os.Lstat(trivy); err == nil {
		if err := env.rename(trivy, old); err != nil {
			return fmt.Errorf("set the current DB aside: %w", err)
		}
		moved = true
	}
	if err := env.rename(stage, trivy); err != nil {
		if moved {
			if _, serr := os.Lstat(trivy); errors.Is(serr, os.ErrNotExist) {
				if rerr := os.Rename(old, trivy); rerr != nil {
					return fmt.Errorf("move the new DB into place: %w (and the old DB could not be put back: %v)", err, rerr)
				}
			}
		}
		return fmt.Errorf("move the new DB into place: %w", err)
	}
	syncDir(filepath.Dir(trivy))
	return nil
}

// writeInstalled writes the marker through a temp file and a rename.
func writeInstalled(root string, m installedMarker) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	path := installedPath(root)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644) //nolint:gosec // G304, G302: a fixed name under the volume; the scanner runs as another uid than the agent
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// syncDir fsyncs a directory so a rename in it survives a crash. It is best effort.
func syncDir(dir string) {
	d, err := os.Open(dir) //nolint:gosec // G304: a directory under the volume
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// RecoverSwap repairs a swap a crash cut short. With db/trivy missing and
// db/trivy.old present, the first rename ran and the second did not: the old DB goes
// back. With both present, the second ran and the removal did not: db/trivy.old goes.
// It must run before anything creates db/trivy, which is why EnsureLayout calls it
// before it makes a directory.
func RecoverSwap(root string) error {
	trivy, old := trivyDir(root), trivyOldDir(root)
	if _, err := os.Lstat(old); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect %s: %w", old, err)
	}
	_, err := os.Lstat(trivy)
	switch {
	case err == nil:
		if err := os.RemoveAll(old); err != nil {
			return fmt.Errorf("remove %s: %w", old, err)
		}
	case errors.Is(err, os.ErrNotExist):
		if err := os.Rename(old, trivy); err != nil {
			return fmt.Errorf("put %s back: %w", old, err)
		}
	default:
		return fmt.Errorf("inspect %s: %w", trivy, err)
	}
	return nil
}
