// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package exchange_test

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
)

const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

var running = exchange.RunningImage{
	ID:     "sha256:3333333333333333333333333333333333333333333333333333333333333333",
	Digest: "sha256:4444444444444444444444444444444444444444444444444444444444444444",
}

func TestSignaturesFile(t *testing.T) {
	// Bytes that are no text: they come back as they went in.
	bundles := [][]byte{[]byte(`{"mediaType":"x"}`), {0x00, 0xff, 0x0a}}
	// kept is a folder with the bundles kept in it, and the log of what it did not use.
	kept := func(t *testing.T) (string, *exchange.Folder, *bytes.Buffer) {
		t.Helper()
		dir := t.TempDir()
		log := &bytes.Buffer{}
		f := exchange.Open(dir)
		f.Log = slog.New(slog.NewTextHandler(log, nil))
		must(t, f.SaveSignatures("v0.5.1", digest, bundles, running))
		return dir, f, log
	}
	// none holds f to have no signatures for that release, and to say why.
	none := func(t *testing.T, f *exchange.Folder, log *bytes.Buffer, version, digest, why string) {
		t.Helper()
		got, ok := f.Signatures(version, digest)
		if ok || got != nil {
			t.Errorf("%d bundles kept (%v), want none", len(got), ok)
		}
		if !strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), why) {
			t.Errorf("the log does not say %q:\n%s", why, log)
		}
	}

	t.Run("written whole and read back", func(t *testing.T) {
		dir, f, log := kept(t)
		for range 2 {
			got, ok := f.Signatures("v0.5.1", digest)
			if !ok || !slices.EqualFunc(got, bundles, bytes.Equal) {
				t.Fatalf("read %v (%v), want what was kept", got, ok)
			}
			must(t, f.SaveSignatures("v0.5.1", digest, bundles, running))
		}
		if got := mode(t, folderPath(dir, exchange.SignaturesFile)); got != 0o600 {
			t.Errorf("file mode %o, want 600", got)
		}
		if got := names(t, folderPath(dir)); !slices.Equal(got, []string{exchange.SignaturesFile}) {
			t.Errorf("files %v, want the one and no temporary file", got)
		}
		if log.Len() != 0 {
			t.Errorf("a log of a read that worked:\n%s", log)
		}
	})

	t.Run("nothing kept", func(t *testing.T) {
		f := exchange.Open(t.TempDir())
		log := &bytes.Buffer{}
		f.Log = slog.New(slog.NewTextHandler(log, nil))
		if got, ok := f.Signatures("v0.5.1", digest); ok || got != nil || log.Len() != 0 {
			t.Errorf("%d bundles kept (%v) and the log %q, want none and silence", len(got), ok, log)
		}
	})

	// The file is read only as the plain file that SaveSignatures writes (C-WR-02).
	for name, spoil := range map[string]func(t *testing.T, path, other string){
		"a link":           func(t *testing.T, path, other string) { must(t, os.Symlink(other, path)) },
		"another name too": func(t *testing.T, path, other string) { must(t, os.Link(other, path)) },
	} {
		t.Run(name, func(t *testing.T) {
			dir, f, log := kept(t)
			path := folderPath(dir, exchange.SignaturesFile)
			other := filepath.Join(t.TempDir(), "other")
			must(t, os.Rename(path, other))
			spoil(t, path, other)
			none(t, f, log, "v0.5.1", digest, "not a plain file")
		})
	}

	t.Run("another version", func(t *testing.T) {
		_, f, log := kept(t)
		none(t, f, log, "v0.5.2", digest, "another image")
	})
	t.Run("another digest", func(t *testing.T) {
		_, f, log := kept(t)
		none(t, f, log, "v0.5.1", "sha256:"+strings.Repeat("2", 64), "another image")
	})

	for name, tc := range map[string]struct{ content, why string }{
		"cut off":     {`{"version":"v0.5.1","digest":"`, "broken"},
		"not JSON":    {"signatures", "broken"},
		"null":        {"null", "another image"},
		"no bundles":  {`{"version":"v0.5.1","digest":"` + digest + `"}`, "no signature"},
		"over 4 MiB":  {strings.Repeat(" ", 4<<20+1), "larger than"},
		"wrong types": {`{"version":"v0.5.1","digest":"` + digest + `","bundles":"x"}`, "broken"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, f, log := kept(t)
			must(t, os.WriteFile(folderPath(dir, exchange.SignaturesFile), []byte(tc.content), 0o600))
			none(t, f, log, "v0.5.1", digest, tc.why)
		})
	}

	t.Run("a directory where the file belongs", func(t *testing.T) {
		dir, f, log := kept(t)
		must(t, os.Remove(folderPath(dir, exchange.SignaturesFile)))
		must(t, os.Mkdir(folderPath(dir, exchange.SignaturesFile), 0o700))
		none(t, f, log, "v0.5.1", digest, "is a directory")
	})

	// What would not be read back is not written.
	t.Run("too much to keep", func(t *testing.T) {
		_, f, _ := kept(t)
		if err := f.SaveSignatures("v0.5.1", digest, [][]byte{make([]byte, 4<<20)}, running); err == nil {
			t.Error("bundles of more than the limit were written")
		}
		if got, ok := f.Signatures("v0.5.1", digest); !ok || !slices.EqualFunc(got, bundles, bytes.Equal) {
			t.Errorf("what was there is gone: %v %v", got, ok)
		}
	})

	t.Run("more than the other files may hold", func(t *testing.T) {
		_, f, _ := kept(t)
		large := [][]byte{bytes.Repeat([]byte("a"), 2*exchange.MaxFileSize)}
		must(t, f.SaveSignatures("v0.5.1", digest, large, running))
		if got, ok := f.Signatures("v0.5.1", digest); !ok || !slices.EqualFunc(got, large, bytes.Equal) {
			t.Errorf("%d bundles read (%v), want the large one", len(got), ok)
		}
	})
}

// The file also keeps the image that ran when the release was downloaded, under the two names a reader of the file
// knows it by.
func TestSignaturesRunningImage(t *testing.T) {
	dir := t.TempDir()
	f := exchange.Open(dir)
	f.Log = slog.New(slog.DiscardHandler)
	if got := f.RunningDigest(running.ID); got != "" {
		t.Errorf("with no file the digest is %q", got)
	}
	must(t, f.SaveSignatures("v0.5.1", digest, [][]byte{[]byte("x")}, running))

	if got := f.RunningDigest(running.ID); got != running.Digest {
		t.Errorf("RunningDigest = %q, want %q", got, running.Digest)
	}
	if got := f.RunningDigest("sha256:" + strings.Repeat("5", 64)); got != "" {
		t.Errorf("the digest of another image is %q", got)
	}
	if got := f.RunningDigest(""); got != "" {
		t.Errorf("the digest of no image is %q", got)
	}
	raw, err := os.ReadFile(folderPath(dir, exchange.SignaturesFile))
	must(t, err)
	for _, want := range []string{`"oldImageId":"` + running.ID + `"`, `"oldDigest":"` + running.Digest + `"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the file holds no %s: %s", want, raw)
		}
	}
}
