// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package quiesce

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
)

const (
	self  = "1111111111111111111111111111111111111111111111111111111111111111"
	other = "2222222222222222222222222222222222222222222222222222222222222222"
)

var at = time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

// notePath is where the note of dir is. It is spelled out, so that a change of the name is a change a test sees.
func notePath(dir string) string { return filepath.Join(dir, "selfupdate", "quiesced.json") }

func noteText(id string, when time.Time) string {
	return fmt.Sprintf(`{"containerId":%q,"at":%q}`, id, when.Format(time.RFC3339Nano))
}

// put writes text where the note of dir is.
func put(t *testing.T, dir, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(notePath(dir)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notePath(dir), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestQuiesceFresh(t *testing.T) {
	// aged is a note of the container id that was written age before at.
	aged := func(id string, age time.Duration) func(*testing.T, string) {
		return func(t *testing.T, dir string) { put(t, dir, noteText(id, at.Add(-age))) }
	}
	text := func(s string) func(*testing.T, string) {
		return func(t *testing.T, dir string) { put(t, dir, s) }
	}
	cases := []struct {
		name string
		put  func(*testing.T, string)
		asks string
		want bool
	}{
		{"written now", aged(self, 0), self, true},
		{"59 s old", aged(self, 59*time.Second), self, true},
		{"61 s old", aged(self, 61*time.Second), self, false},
		{"59 s ahead", aged(self, -59*time.Second), self, true},
		{"61 s ahead", aged(self, -61*time.Second), self, false},
		{"of another container", aged(other, 0), self, false},
		{"no container ID", aged("", 0), "", false},
		{"of a container, asked without an ID", aged(self, 0), "", false},
		{"without a time", text(`{"containerId":"` + self + `"}`), self, false},
		{"broken", text(noteText(self, at)[:40]), self, false},
		{"with more after it", text(noteText(self, at) + "}"), self, false},
		// Without the limit it would be read: what follows the note is white space.
		{"too long", text(noteText(self, at) + strings.Repeat(" ", 4<<10)), self, false},
		{"absent", func(*testing.T, string) {}, self, false},
		{"a link to a note", func(t *testing.T, dir string) {
			elsewhere := filepath.Join(t.TempDir(), "note")
			if err := os.WriteFile(elsewhere, []byte(noteText(self, at)), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(notePath(dir)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, notePath(dir)); err != nil {
				t.Fatal(err)
			}
		}, self, false},
		{"a directory in its place", func(t *testing.T, dir string) {
			if err := os.MkdirAll(notePath(dir), 0o700); err != nil {
				t.Fatal(err)
			}
		}, self, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			c.put(t, dir)
			if got := Fresh(dir, c.asks, at); got != c.want {
				t.Errorf("Fresh = %t, want %t", got, c.want)
			}
		})
	}
}

// wantNote fails unless the note of dir names this container and the time when.
func wantNote(t *testing.T, dir string, when time.Time) {
	t.Helper()
	raw, err := os.ReadFile(notePath(dir)) //nolint:gosec // a file of the test
	if err != nil {
		t.Fatalf("the note: %v", err)
	}
	var got struct {
		ContainerID string    `json:"containerId"`
		At          time.Time `json:"at"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("the note %q: %v", raw, err)
	}
	if got.ContainerID != self || !got.At.Equal(when) {
		t.Fatalf("the note = %+v, want container %s at %s", got, self, when)
	}
}

// files are the files below dir.
func files(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			found = append(found, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestQuiesceKeep(t *testing.T) {
	logTo := func(b *bytes.Buffer) *slog.Logger { return slog.New(slog.NewTextHandler(b, nil)) }

	t.Run("renewed until the end", func(t *testing.T) {
		dir, clock, logged := t.TempDir(), acmetest.NewClock(at), &bytes.Buffer{}
		end := Keep(t.Context(), dir, self, clock, logTo(logged))
		defer end()
		// It is there before Keep returns.
		wantNote(t, dir, at)
		if !Fresh(dir, self, at) {
			t.Error("the note that Keep wrote is not fresh")
		}
		if info, err := os.Stat(notePath(dir)); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("the note: %v, %v, want 0600", info.Mode(), err)
		}
		if info, err := os.Stat(filepath.Dir(notePath(dir))); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("the folder: %v, %v, want 0700", info.Mode(), err)
		}

		clock.WaitArmed(t)
		clock.Advance(9 * time.Second)
		wantNote(t, dir, at)
		clock.Advance(time.Second)
		clock.WaitArmed(t) // the next wait is armed once the note is written
		wantNote(t, dir, at.Add(10*time.Second))
		clock.Advance(10 * time.Second)
		clock.WaitArmed(t)
		wantNote(t, dir, at.Add(20*time.Second))

		end()
		if left := files(t, dir); len(left) != 0 {
			t.Errorf("left after the end: %q", left)
		}
		end() // a second end does nothing
		if logged.Len() != 0 {
			t.Errorf("logged %s", logged)
		}
	})

	t.Run("the context ended first", func(t *testing.T) {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		end := Keep(ctx, dir, self, acmetest.NewClock(at), slog.New(slog.DiscardHandler))
		wantNote(t, dir, at)
		cancel()
		end()
		if left := files(t, dir); len(left) != 0 {
			t.Errorf("left after the end: %q", left)
		}
	})

	t.Run("a folder that cannot be written", func(t *testing.T) {
		dir, clock, logged := t.TempDir(), acmetest.NewClock(at), &bytes.Buffer{}
		// A file where the folder belongs.
		if err := os.WriteFile(filepath.Join(dir, "selfupdate"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		end := Keep(t.Context(), dir, self, clock, logTo(logged))
		defer end()
		if n := strings.Count(logged.String(), "level=WARN"); n != 1 {
			t.Fatalf("%d warnings when Keep returned, want 1: %s", n, logged)
		}
		for range 3 {
			clock.WaitArmed(t)
			clock.Advance(10 * time.Second)
		}
		clock.WaitArmed(t)
		end()
		if n := strings.Count(logged.String(), "level=WARN"); n != 1 {
			t.Errorf("%d warnings, want 1: %s", n, logged)
		}
		if Fresh(dir, self, at) {
			t.Error("a note that could not be written is fresh")
		}
	})

	t.Run("no container ID", func(t *testing.T) {
		dir := t.TempDir()
		end := Keep(t.Context(), dir, "", acmetest.NewClock(at), slog.New(slog.DiscardHandler))
		defer end()
		if left := files(t, dir); len(left) != 0 {
			t.Errorf("a note that names no container was written: %q", left)
		}
	})
}
