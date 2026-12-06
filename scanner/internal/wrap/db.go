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
	"regexp"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
)

const (
	// installedName is the marker db-install leaves under Root/db: the digest,
	// schema and build time of the DB now in db/trivy. It lets a repeated install
	// of the same digest answer the installed build when the .part is already gone.
	installedName = "db/installed.json"
	// oldSuffix names the DB the swap sets aside.
	oldSuffix = ".old"
	// maxMarker bounds how much of installed.json is read.
	maxMarker = 4 << 10
)

// hexRE is what a staging name is built from: the 64 lowercase hex digits of a
// digest that passed dbwire.ValidDigest.
var hexRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// installedMarker is db/installed.json.
type installedMarker struct {
	Digest  string    `json:"digest"`
	Schema  int       `json:"schema"`
	BuiltAt time.Time `json:"builtAt"`
}

// digestHex returns the 64 hex digits of a valid digest. Every staging path is built
// from its result, so a digest that is not "sha256:" and 64 lowercase hex digits never
// reaches a path (T-31-28).
func digestHex(digest string) (string, error) {
	if !dbwire.ValidDigest(digest) {
		return "", fmt.Errorf("%.80q is not a sha256 digest", digest)
	}
	return strings.TrimPrefix(digest, "sha256:"), nil
}

func partPath(root, hex string) string { return filepath.Join(root, stagingDir, hex+".part") }
func stageDir(root, hex string) string { return filepath.Join(root, stagingDir, hex) }
func installedPath(root string) string { return filepath.Join(root, installedName) }
func trivyDir(root string) string      { return filepath.Join(root, dbDir) }
func trivyOldDir(root string) string   { return filepath.Join(root, dbDir+oldSuffix) }
func stagingRoot(root string) string   { return filepath.Join(root, stagingDir) }

// readInstalled reads the marker. A missing or unreadable marker is not an error: it
// answers false.
func readInstalled(root string) (installedMarker, bool) {
	f, err := os.Open(installedPath(root)) //nolint:gosec // G304: a fixed name under the volume
	if err != nil {
		return installedMarker{}, false
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxMarker))
	if err != nil {
		return installedMarker{}, false
	}
	var m installedMarker
	if json.Unmarshal(raw, &m) != nil || !dbwire.ValidDigest(m.Digest) || m.Schema <= 0 {
		return installedMarker{}, false
	}
	return m, true
}

// dirBytes is the size of the regular files directly in dir. A missing directory is 0.
func dirBytes(dir string) (int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	var n int64
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return 0, err
		}
		n += info.Size()
	}
	return n, nil
}

// DBStatus reads what the volume holds: the DB in db/trivy and its schema and build
// time, the bytes it takes, the free space and the .part files in staging. It repairs
// an interrupted swap first (RecoverSwap, through EnsureLayout).
func DBStatus(env Env) (dbwire.Status, error) {
	if err := EnsureLayout(env.Root, env.JavaDB); err != nil {
		return dbwire.Status{}, err
	}
	st := dbwire.Status{V: dbwire.WrapperVersion, DB: dbwire.DBAbsent}
	if info, gerr := readDBInfo(env.Root); gerr == nil {
		built := info.updatedAt
		st.DB, st.Schema, st.BuiltAt = dbwire.DBPresent, info.schema, &built
	}
	n, err := dirBytes(trivyDir(env.Root))
	if err != nil {
		return dbwire.Status{}, fmt.Errorf("measure the DB: %w", err)
	}
	st.UnpackedBytes = n
	if st.FreeBytes, err = env.free(); err != nil {
		return dbwire.Status{}, fmt.Errorf("read the free space: %w", err)
	}
	parts, err := listParts(env.Root)
	if err != nil {
		return dbwire.Status{}, err
	}
	st.Parts = parts
	return st, nil
}

// listParts lists the .part files in staging whose name is a digest's hex.
func listParts(root string) ([]dbwire.Part, error) {
	entries, err := os.ReadDir(stagingRoot(root))
	if err != nil {
		return nil, fmt.Errorf("list the staging directory: %w", err)
	}
	var parts []dbwire.Part
	for _, e := range entries {
		hex, ok := strings.CutSuffix(e.Name(), ".part")
		if !ok || !hexRE.MatchString(hex) || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("stat %s: %w", e.Name(), err)
		}
		parts = append(parts, dbwire.Part{Digest: "sha256:" + hex, Size: info.Size()})
	}
	return parts, nil
}

// clearStaging removes everything in staging except the .part named keep (its file
// name, "" keeps nothing): every other .part, every staging directory and anything
// else a crash left (D-07).
func clearStaging(root, keep string) error {
	entries, err := os.ReadDir(stagingRoot(root))
	if err != nil {
		return fmt.Errorf("list the staging directory: %w", err)
	}
	for _, e := range entries {
		if keep != "" && e.Name() == keep {
			continue
		}
		if err := os.RemoveAll(filepath.Join(stagingRoot(root), e.Name())); err != nil {
			return fmt.Errorf("remove %s from staging: %w", e.Name(), err)
		}
	}
	return nil
}
