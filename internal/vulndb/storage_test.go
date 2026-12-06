// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/proto/dbwire"
)

const (
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	digestC = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func TestStorageBeginCommitAbort(t *testing.T) {
	st := storage{dir: filepath.Join(t.TempDir(), "vulndb")}

	p, err := st.Begin(2, digestA)
	if err != nil {
		t.Fatal(err)
	}
	partPath := filepath.Join(st.schemaDir(2), strings.TrimPrefix(digestA, "sha256:")+".tar.gz.part")
	fi, err := os.Stat(partPath)
	if err != nil {
		t.Fatalf("the part file is not where it should be: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("part mode = %v, want 0600", fi.Mode().Perm())
	}
	if di, _ := os.Stat(st.schemaDir(2)); di.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode = %v, want 0700", di.Mode().Perm())
	}
	if _, err := p.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := p.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := listDir(t, st.schemaDir(2)); len(got) != 1 || got[0] != strings.TrimPrefix(digestA, "sha256:")+".tar.gz" {
		t.Fatalf("after Commit the directory holds %v, want the finished blob alone", got)
	}
	if b, _ := os.ReadFile(filepath.Join(st.schemaDir(2), strings.TrimPrefix(digestA, "sha256:")+".tar.gz")); string(b) != "hello" {
		t.Fatalf("committed bytes = %q", b)
	}
	p.Abort() // after Commit it does nothing
	if got := listDir(t, st.schemaDir(2)); len(got) != 1 {
		t.Fatalf("Abort after Commit removed the blob: %v", got)
	}

	q, err := st.Begin(2, digestB)
	if err != nil {
		t.Fatal(err)
	}
	q.Abort()
	if got := listDir(t, st.schemaDir(2)); len(got) != 1 {
		t.Fatalf("after Abort the directory holds %v, want the earlier blob alone", got)
	}

	for _, bad := range []string{"", "sha256:../../etc/passwd", "sha256:AAAA", "md5:" + strings.Repeat("a", 32), strings.Repeat("a", 64)} {
		if _, err := st.Begin(2, bad); err == nil {
			t.Fatalf("Begin accepted the digest %q", bad)
		}
	}
}

func TestStoragePreflightWantsTwiceTheSizePlus256MiB(t *testing.T) {
	st := storage{dir: t.TempDir()}
	const size = 150 << 20
	need := uint64(2*size + 256<<20)
	free := func(n uint64) func(string) (uint64, error) {
		return func(string) (uint64, error) { return n, nil }
	}

	var ve *dbwire.VerifyError
	err := st.Preflight(2, size, free(need-1))
	if !errors.As(err, &ve) || ve.Code != dbwire.ErrNoSpace {
		t.Fatalf("one byte under: %v, want no_space", err)
	}
	if err := st.Preflight(2, size, free(need)); err != nil {
		t.Fatalf("exactly enough: %v", err)
	}
	if err := st.Preflight(2, maxBlobSize+1, free(1<<62)); !errors.As(err, &ve) || ve.Code != dbwire.ErrSizeOutOfBand {
		t.Fatalf("an offered size over the cap: %v, want size_out_of_band", err)
	}
	if err := st.Preflight(2, 0, free(1<<62)); !errors.As(err, &ve) || ve.Code != dbwire.ErrSizeOutOfBand {
		t.Fatalf("an offered size of zero: %v, want size_out_of_band", err)
	}
	broken := func(string) (uint64, error) { return 0, errors.New("statfs failed") }
	if err := st.Preflight(2, size, broken); err == nil || errors.As(err, &ve) {
		t.Fatalf("an unreadable volume: %v, want a plain error", err)
	}
}

func TestStoragePruneAndSweep(t *testing.T) {
	st := storage{dir: t.TempDir()}
	write := func(schema int, name string) {
		t.Helper()
		if err := os.MkdirAll(st.schemaDir(schema), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(st.schemaDir(schema), name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hexA, hexB, hexC := strings.TrimPrefix(digestA, "sha256:"), strings.TrimPrefix(digestB, "sha256:"), strings.TrimPrefix(digestC, "sha256:")
	write(2, hexA+".tar.gz")
	write(2, hexB+".tar.gz")
	write(2, hexC+".tar.gz.part")
	write(3, hexA+".tar.gz")
	write(3, hexB+".tar.gz.part")
	write(4, hexC+".tar.gz.part")
	write(4, hexB+".tar.gz")

	// Sweep: schema 2 has a row (keeps A), schema 3 has no row (keeps its blob but loses its .part), schema 4 is busy.
	if err := st.Sweep(map[int][]string{2: {digestA, ""}}, func(s int) bool { return s == 4 }); err != nil {
		t.Fatal(err)
	}
	if got := listDir(t, st.schemaDir(2)); len(got) != 1 || got[0] != hexA+".tar.gz" {
		t.Fatalf("schema 2 after Sweep: %v, want A alone", got)
	}
	if got := listDir(t, st.schemaDir(3)); len(got) != 1 || got[0] != hexA+".tar.gz" {
		t.Fatalf("schema 3 after Sweep: %v, want its blob and no part", got)
	}
	if got := listDir(t, st.schemaDir(4)); len(got) != 2 {
		t.Fatalf("schema 4 is busy and must be left alone: %v", got)
	}

	// Prune keeps the named digests only.
	write(2, hexB+".tar.gz")
	if err := st.Prune(2, digestB, digestC); err != nil {
		t.Fatal(err)
	}
	if got := listDir(t, st.schemaDir(2)); len(got) != 1 || got[0] != hexB+".tar.gz" {
		t.Fatalf("schema 2 after Prune: %v, want B alone", got)
	}
}
