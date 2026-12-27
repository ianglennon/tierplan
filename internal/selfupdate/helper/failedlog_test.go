// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// logged is a watch over a new container whose log can be written. env are variables of the new container.
func logged(t *testing.T, tty bool, logType string, env ...string) *watched {
	t.Helper()
	return newWatched(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		c := &cfg.Containers[len(cfg.Containers)-1]
		c.Inspect.Tty, c.Inspect.LogType, c.Inspect.Env = tty, logType, env
	})
}

// save saves the log of the new container as the way back does.
func (w *watched) save() error {
	w.t.Helper()
	in, err := w.client.ContainerInspectFull(testsupport.Context(w.t), madeID)
	if err != nil {
		w.t.Fatal(err)
	}
	return w.r.saveFailedLog(testsupport.Context(w.t), madeID, in)
}

// saved is failed.log as its lines without the engine's timestamp, and false when there is no file.
func (w *watched) saved() ([]string, int, bool) {
	w.t.Helper()
	raw, there, err := w.folder.ReadFailedLog()
	if err != nil {
		w.t.Fatal(err)
	}
	if !there {
		return nil, 0, false
	}
	var lines []string
	for line := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\n"), "\n") {
		at, text, ok := strings.Cut(line, " ")
		if !ok || len(at) != len("2026-01-01T00:00:00.000000000Z") || !strings.HasPrefix(at, "2026-") {
			w.t.Fatalf("a line that is not whole: %.60q", line)
		}
		lines = append(lines, text)
	}
	return lines, len(raw), true
}

func (w *watched) wrote(lines ...dockertest.FakeLogLine) { w.fake.AppendLogs(madeID, lines...) }

func numbered(n, padding int) []dockertest.FakeLogLine {
	lines := make([]dockertest.FakeLogLine, n)
	for i := range lines {
		lines[i] = dockertest.FakeLogLine{Text: fmt.Sprintf("line %d %s", i+1, strings.Repeat("x", padding))}
	}
	return lines
}

func TestFailedLog(t *testing.T) {
	for _, tty := range []bool{false, true} {
		t.Run(fmt.Sprintf("the last 200 lines, tty %v", tty), func(t *testing.T) {
			w := logged(t, tty, "")
			w.wrote(numbered(1000, 0)...)
			if err := w.save(); err != nil {
				t.Fatal(err)
			}
			lines, _, _ := w.saved()
			if len(lines) != 200 || lines[0] != "line 801 " || lines[199] != "line 1000 " {
				t.Fatalf("%d lines: %q ... %q", len(lines), first(lines), last(lines))
			}
		})
	}
	// 200 lines of 1 KB, and 200 of more than a line may have: the second more than is ever held of the log.
	for _, padding := range []int{1000, 12_000} {
		t.Run(fmt.Sprintf("at most 64 KiB, lines of %d", padding), func(t *testing.T) {
			w := logged(t, false, "")
			w.wrote(numbered(200, padding)...)
			if err := w.save(); err != nil {
				t.Fatal(err)
			}
			lines, size, _ := w.saved()
			if size > 64<<10 || size < 60<<10 {
				t.Errorf("%d bytes", size)
			}
			if len(lines) == 0 || !strings.HasPrefix(last(lines), "line 200 ") {
				t.Fatalf("the end is not kept: %.40q", last(lines))
			}
			from := 200 - len(lines) + 1
			for i, line := range lines {
				if !strings.HasPrefix(line, fmt.Sprintf("line %d ", from+i)) {
					t.Fatalf("line %d of the file is %.40q, want line %d", i, line, from+i)
				}
			}
		})
	}
	t.Run("both streams in the engine's order", func(t *testing.T) {
		w := logged(t, false, "")
		w.wrote(
			dockertest.FakeLogLine{Text: "one"}, dockertest.FakeLogLine{Stream: "stderr", Text: "two"},
			dockertest.FakeLogLine{Text: "three"}, dockertest.FakeLogLine{Stream: "stderr", Text: "four"},
		)
		if err := w.save(); err != nil {
			t.Fatal(err)
		}
		if lines, _, _ := w.saved(); !slices.Equal(lines, []string{"one", "two", "three", "four"}) {
			t.Errorf("%q", lines)
		}
	})
	t.Run("no line, no file", func(t *testing.T) {
		w := logged(t, false, "")
		if err := w.save(); err != nil {
			t.Fatal(err)
		}
		if lines, _, there := w.saved(); there {
			t.Errorf("a file: %q", lines)
		}
		if len(w.fake.LogQueries()) == 0 {
			t.Error("the log was not read")
		}
	})
}

func first(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return lines[0]
}

func last(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

func TestFailedLogRedacts(t *testing.T) {
	const (
		masterKey = "canary-master-key-0123456789"
		password  = "canary-database-password"
		bearer    = "canaryBearer0123456789"
		token     = "tpu_canary0123456789abcdef"
		pemLine   = "canaryPrivateKeyMiddleLine"
	)
	w := logged(t, false, "",
		"TIERPLAN_ENCRYPTION_KEY="+masterKey, "DB_PASSWORD="+password, "TIERPLAN_PUBLIC_URL=https://visible.example",
		"SIGNING_KEY=-----BEGIN-----\n"+pemLine+"\n-----END-----")
	w.wrote(
		dockertest.FakeLogLine{Text: "starting with " + masterKey + " and " + password},
		dockertest.FakeLogLine{Stream: "stderr", Text: "Authorization: Bearer " + bearer},
		dockertest.FakeLogLine{Text: "a request used " + token + " today"},
		dockertest.FakeLogLine{Text: "\x1b[31mred words\x1b[0m\a of https://visible.example"},
		dockertest.FakeLogLine{Text: "split " + masterKey[:9] + "\x1b[0m" + masterKey[9:] + " by an escape"},
		dockertest.FakeLogLine{Text: "panic: " + pemLine},
	)
	if err := w.save(); err != nil {
		t.Fatal(err)
	}
	lines, _, _ := w.saved()
	if len(lines) != 6 {
		t.Fatalf("%d lines of 6", len(lines))
	}
	text := strings.Join(lines, "\n")
	// A failure names the canary's kind and never its value.
	for kind, value := range map[string]string{
		"the master key": masterKey, "the password": password, "the bearer token": bearer, "the API token": token,
		"a line of a private key": pemLine,
	} {
		if strings.Contains(text, value) {
			t.Errorf("%s is in failed.log", kind)
		}
		if strings.Contains(w.logs.String(), value) {
			t.Errorf("%s is in the helper's own log", kind)
		}
	}
	if strings.ContainsAny(text, "\x1b\a") || !strings.Contains(text, "red words of https://visible.example") {
		t.Errorf("control characters are not gone, or a plain value is: %q", lines[3])
	}
	if strings.Contains(w.logs.String(), "red words") {
		t.Error("the helper's own log holds a line of the failed server")
	}
}

func TestFailedLogFails(t *testing.T) {
	t.Run("the engine gives no log", func(t *testing.T) {
		w := logged(t, false, "none")
		if err := w.save(); err != nil {
			t.Fatalf("the way back would stop: %v", err)
		}
		if _, _, there := w.saved(); there {
			t.Error("a file")
		}
		if !strings.Contains(w.logs.String(), "cannot read the log") {
			t.Errorf("not logged:\n%s", w.logs)
		}
	})
	t.Run("a server has ended the update", func(t *testing.T) {
		w := logged(t, false, "")
		w.wrote(numbered(3, 0)...)
		othersEnd["the server's result"](w.scene)
		if err := w.save(); !errors.Is(err, errEnded) {
			t.Errorf("err %v", err)
		}
		if _, _, there := w.saved(); there {
			t.Error("a file")
		}
	})
}
