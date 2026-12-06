// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
)

// sameTree fails the test unless got holds exactly the files and hashes of want.
func sameTree(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("tree has %d files, want %d", len(got), len(want))
	}
	for n, sum := range want {
		if got[n] != sum {
			t.Fatalf("%s differs", n)
		}
	}
}

func TestRecoverSwapAfterTheFirstRenamePutsTheOldDBBack(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	trivy, old := filepath.Join(te.Root, "db", "trivy"), filepath.Join(te.Root, "db", "trivy.old")
	want := treeHash(t, trivy)
	if err := os.Rename(trivy, old); err != nil {
		t.Fatal(err)
	}
	// A stage directory the crash left is no reason to keep the old DB out.
	if err := os.MkdirAll(filepath.Join(te.Root, "db", "staging", strings.Repeat("e", 64)), 0o755); err != nil { //nolint:gosec // G301: a test volume
		t.Fatal(err)
	}

	st, err := DBStatus(te.Env) // EnsureLayout recovers
	if err != nil {
		t.Fatal(err)
	}
	if st.DB != dbwire.DBPresent || st.Schema != dbSchema {
		t.Fatalf("db-status = %+v, want the old build back", st)
	}
	sameTree(t, treeHash(t, trivy), want)
	if exists(old) {
		t.Fatal("db/trivy.old is still there")
	}
}

func TestRecoverSwapAfterTheSecondRenameRemovesTheOldDB(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	trivy, old := filepath.Join(te.Root, "db", "trivy"), filepath.Join(te.Root, "db", "trivy.old")
	if err := os.Rename(trivy, old); err != nil {
		t.Fatal(err)
	}
	// The new DB is in db/trivy: a different build of the same files.
	if err := os.Mkdir(trivy, 0o755); err != nil { //nolint:gosec // G301: a test volume
		t.Fatal(err)
	}
	db, meta := dbwiretest.FixtureDB(t)
	if err := os.WriteFile(filepath.Join(trivy, "trivy.db"), db, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trivy, "metadata.json"), append(meta, ' '), 0o600); err != nil {
		t.Fatal(err)
	}
	want := treeHash(t, trivy)

	if err := EnsureLayout(te.Root, te.JavaDB); err != nil {
		t.Fatal(err)
	}
	sameTree(t, treeHash(t, trivy), want)
	if exists(old) {
		t.Fatal("db/trivy.old is still there")
	}
}

func TestRecoverSwapLeavesTheOtherStatesAlone(t *testing.T) {
	t.Run("nothing on the volume", func(t *testing.T) {
		if err := RecoverSwap(t.TempDir()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("only db/trivy", func(t *testing.T) {
		te := newTestEnv(t)
		placeDB(t, te)
		want := treeHash(t, filepath.Join(te.Root, "db", "trivy"))
		if err := RecoverSwap(te.Root); err != nil {
			t.Fatal(err)
		}
		sameTree(t, treeHash(t, filepath.Join(te.Root, "db", "trivy")), want)
	})
}

func TestDBInstallRecoversASwapCutShortBeforeItInstalls(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	trivy, old := filepath.Join(te.Root, "db", "trivy"), filepath.Join(te.Root, "db", "trivy.old")
	want := treeHash(t, trivy)
	if err := os.Rename(trivy, old); err != nil {
		t.Fatal(err)
	}
	blob := dbwiretest.BuildBlob(t, dbwiretest.Options{Extra: "x"}) // refused, so the old DB must stay
	putPart(t, te, blob.Digest, blob.Bytes)
	// putPart ran EnsureLayout and so recovered; cut the swap short again.
	if err := os.Rename(trivy, old); err != nil {
		t.Fatal(err)
	}
	res := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
	if res.Error != dbwire.ErrBadLayout {
		t.Fatalf("%+v, want bad_layout", res)
	}
	sameTree(t, treeHash(t, trivy), want)
	if exists(old) {
		t.Fatal("db/trivy.old is still there")
	}
}

func TestDBInstallReplacesTheCurrentDB(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	trivy := filepath.Join(te.Root, "db", "trivy")
	built := time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)
	blob := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: built})
	part := putPart(t, te, blob.Digest, blob.Bytes)

	res := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
	if res.Error != "" || res.BuiltAt == nil || !res.BuiltAt.Equal(built) {
		t.Fatalf("%+v, want the new build %v", res, built)
	}
	if exists(part) || exists(filepath.Join(te.Root, "db", "trivy.old")) {
		t.Fatal("the part or db/trivy.old is left behind")
	}
	if names := stagingEntries(t, te); len(names) != 0 {
		t.Fatalf("staging holds %v", names)
	}
	st, err := DBStatus(te.Env)
	if err != nil || st.BuiltAt == nil || !st.BuiltAt.Equal(built) {
		t.Fatalf("db-status = %+v (%v), want the new build", st, err)
	}
	if _, err := os.Stat(filepath.Join(trivy, "trivy.db")); err != nil {
		t.Fatal(err)
	}
}

func TestDBInstallFailedSecondRenamePutsTheOldDBBack(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	trivy := filepath.Join(te.Root, "db", "trivy")
	want := treeHash(t, trivy)
	blob := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)})
	part := putPart(t, te, blob.Digest, blob.Bytes)

	te.Rename = func(from, to string) error {
		if to == trivy {
			return errors.New("injected failure of the second rename")
		}
		return os.Rename(from, to)
	}
	res := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
	if res.Error != dbwire.ErrInstallFailed {
		t.Fatalf("%+v, want install_failed", res)
	}
	sameTree(t, treeHash(t, trivy), want)
	if exists(filepath.Join(te.Root, "db", "trivy.old")) {
		t.Fatal("db/trivy.old is still there")
	}
	if !exists(part) {
		t.Fatal("the part was deleted after an install_failed, want it kept")
	}
	if names := stagingEntries(t, te); len(names) != 1 {
		t.Fatalf("staging holds %v, want only the part", names)
	}
}

func TestDBInstallTwiceForTheSameDigestIsANoOp(t *testing.T) {
	te := newTestEnv(t)
	blob := dbwiretest.FixtureBlob(t)
	trivy := filepath.Join(te.Root, "db", "trivy")
	putPart(t, te, blob.Digest, blob.Bytes)

	first := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
	if first.Error != "" {
		t.Fatalf("first install: %+v", first)
	}
	want := treeHash(t, trivy)
	// A leftover staging directory (a crash after the install) is cleaned by the repeat.
	if err := os.MkdirAll(filepath.Join(te.Root, "db", "staging", strings.Repeat("f", 64)), 0o755); err != nil { //nolint:gosec // G301: a test volume
		t.Fatal(err)
	}

	second := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
	if second.Error != "" || second.Schema != first.Schema || second.BuiltAt == nil || first.BuiltAt == nil || !second.BuiltAt.Equal(*first.BuiltAt) {
		t.Fatalf("second install %+v differs from the first %+v", second, first)
	}
	sameTree(t, treeHash(t, trivy), want)
	if names := stagingEntries(t, te); len(names) != 0 {
		t.Fatalf("staging holds %v, want nothing", names)
	}
	if exists(filepath.Join(te.Root, "db", "trivy.old")) {
		t.Fatal("db/trivy.old is left behind")
	}
}

func TestDBInstallWithNoPartAndNoMatchingMarkerIsTruncated(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	otherBlob := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)})
	for name, setup := range map[string]func(t *testing.T, te *testEnv){
		"nothing installed": func(*testing.T, *testEnv) {},
		"a DB installed from another digest": func(t *testing.T, te *testEnv) {
			putPart(t, te, otherBlob.Digest, otherBlob.Bytes)
			if res := DBInstall(te.Env, otherBlob.Digest, otherBlob.Size, dbSchema); res.Error != "" {
				t.Fatalf("setup install: %+v", res)
			}
		},
		"the DB removed after its install": func(t *testing.T, te *testEnv) {
			putPart(t, te, blob.Digest, blob.Bytes)
			if res := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema); res.Error != "" {
				t.Fatalf("setup install: %+v", res)
			}
			if err := os.RemoveAll(filepath.Join(te.Root, "db", "trivy")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			te := newTestEnv(t)
			setup(t, te)
			res := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
			if res.Error != dbwire.ErrTruncated || !strings.Contains(res.Detail, "missing") {
				t.Fatalf("%+v, want truncated saying the part is missing", res)
			}
		})
	}
}

// A blob whose build is older than, or equal to, the installed DB's is refused with
// older_build and changes nothing, even when the offer claimed a newer build (C-WR-02).
func TestDBInstallRefusesABlobThatIsNotNewerThanTheInstalledDB(t *testing.T) {
	fixture := dbwiretest.FixtureBlob(t)
	for name, built := range map[string]time.Time{
		"older": fixture.UpdatedAt.Add(-time.Hour),
		"equal": fixture.UpdatedAt,
	} {
		t.Run(name, func(t *testing.T) {
			te := newTestEnv(t)
			placeDB(t, te)
			trivy := filepath.Join(te.Root, "db", "trivy")
			want := treeHash(t, trivy)
			blob := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: built})
			part := putPart(t, te, blob.Digest, blob.Bytes)

			res := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
			if res.Error != dbwire.ErrOlderBuild || res.BuiltAt != nil {
				t.Fatalf("%+v, want older_build", res)
			}
			sameTree(t, treeHash(t, trivy), want)
			if exists(part) || exists(filepath.Join(te.Root, "db", "trivy.old")) {
				t.Fatal("the part or db/trivy.old is left behind")
			}
			if names := stagingEntries(t, te); len(names) != 0 {
				t.Fatalf("staging holds %v, want nothing", names)
			}
		})
	}
}

// The installed digest sent again with its part still on the volume is the repeated
// install, not an older build: it answers as the no-op does and clears the part.
func TestDBInstallOfTheInstalledDigestWithAPartStaysIdempotent(t *testing.T) {
	te := newTestEnv(t)
	blob := dbwiretest.FixtureBlob(t)
	putPart(t, te, blob.Digest, blob.Bytes)
	first := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
	if first.Error != "" {
		t.Fatalf("first install: %+v", first)
	}
	trivy := filepath.Join(te.Root, "db", "trivy")
	want := treeHash(t, trivy)
	part := putPart(t, te, blob.Digest, blob.Bytes)

	second := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
	if second.Error != "" || second.Schema != first.Schema || second.BuiltAt == nil || first.BuiltAt == nil || !second.BuiltAt.Equal(*first.BuiltAt) {
		t.Fatalf("second install %+v differs from the first %+v", second, first)
	}
	sameTree(t, treeHash(t, trivy), want)
	if exists(part) {
		t.Fatal("the part is left behind")
	}
	if names := stagingEntries(t, te); len(names) != 0 {
		t.Fatalf("staging holds %v, want nothing", names)
	}
}
