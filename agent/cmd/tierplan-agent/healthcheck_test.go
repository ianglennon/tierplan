// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/agent/internal/privdrop"
	"github.com/ianglennon/tierplan/agent/internal/state"
	"github.com/ianglennon/tierplan/agent/internal/version"
)

const unprovenLine = "tierplan-agent: this version has not connected to TierPlan from this host yet\n"

// setVersion makes the binary under test report v for the length of the test.
func setVersion(t *testing.T, v string) {
	t.Helper()
	prev := version.Version
	version.Version = v
	t.Cleanup(func() { version.Version = prev })
}

// healthcheck runs `tierplan-agent healthcheck` with nothing in the environment
// but the state directory: no address and no join token.
func healthcheck(dir string) (int, *harness) {
	h := &harness{}
	d := h.deps(map[string]string{"TIERPLAN_AGENT_STATE_DIR": dir}, nil)
	d.args = []string{"healthcheck"}
	return run(d), h
}

func prove(t *testing.T, dir, v string) {
	t.Helper()
	if err := state.MarkConnectedVersion(dir, v); err != nil {
		t.Fatal(err)
	}
}

// TestHealthcheckNeedsThisVersion pins D-41: the check passes only on the proof of
// its own version. The proof another version left never counts, an agent stays
// healthy after a restart of the same version, and the check connects to nothing.
func TestHealthcheckNeedsThisVersion(t *testing.T) {
	setVersion(t, "v1.5.0")
	dir := t.TempDir()

	expect := func(step string, want int) {
		t.Helper()
		code, h := healthcheck(dir)
		if code != want {
			t.Fatalf("%s: exit %d, want %d; stderr: %s", step, code, want, h.stderr.String())
		}
		wantErr := ""
		if want != 0 {
			wantErr = unprovenLine
		}
		if got := h.stderr.String(); got != wantErr || h.stdout.Len() != 0 {
			t.Fatalf("%s: stderr %q and stdout %q, want %q and nothing", step, got, h.stdout.String(), wantErr)
		}
		if !reflect.DeepEqual(h.events, []string{"drop"}) {
			t.Fatalf("%s: events = %v; the check drops its privileges and does nothing else", step, h.events)
		}
		if !reflect.DeepEqual(h.dropOpt, privdrop.Options{}) {
			t.Fatalf("%s: drop options = %+v; the check joins no group of the Docker socket", step, h.dropOpt)
		}
	}

	expect("nothing connected yet", 1)
	prove(t, dir, "v1.4.0")
	expect("only the previous version has connected", 1)
	prove(t, dir, "v1.5.0")
	expect("this version has connected", 0)
	expect("asked again, as after a restart of the same version", 0)

	// The first start of another version is unhealthy until it has connected.
	version.Version = "v1.6.0"
	expect("another version on the same volume", 1)
}

// The state directory is UID 1000's, mode 0700, and the check is started as root
// without the capability to open it, so it reads nothing before it has dropped.
func TestHealthcheckReadsTheProofOnlyAfterTheDrop(t *testing.T) {
	setVersion(t, "v1.5.0")
	dir := t.TempDir()
	h := &harness{}
	d := h.deps(map[string]string{"TIERPLAN_AGENT_STATE_DIR": dir}, nil)
	d.args = []string{"healthcheck"}
	drop := d.drop
	d.drop = func(o privdrop.Options) (privdrop.Result, error) {
		prove(t, dir, "v1.5.0") // there to be read only from here on
		return drop(o)
	}
	if code := run(d); code != 0 {
		t.Fatalf("exit %d, want 0; stderr: %s", code, h.stderr.String())
	}
}

// TestHealthcheckEdges holds that a missing, foreign or broken proof is never taken
// for a healthy agent: exit 1 with the one line, and no panic.
func TestHealthcheckEdges(t *testing.T) {
	write := func(content string) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			t.Helper()
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	long := "v1.5.0-" + strings.Repeat("x", 300)
	for name, tc := range map[string]struct {
		// version is what the binary reports, v1.5.0 when unset (unless noVersion).
		version   string
		noVersion bool
		place     func(t *testing.T, path string)
	}{
		"no file":                       {place: func(*testing.T, string) {}},
		"an empty file":                 {place: write("")},
		"only a newline":                {place: write("\n")},
		"an empty file and no version":  {noVersion: true, place: write("")},
		"a file longer than 256 bytes":  {version: long, place: write(long + "\n")},
		"the version and more after it": {place: write("v1.5.0\nv1.5.0\n")},
		"the start of the version":      {place: write("v1.5")},
		"a directory in its place": {place: func(t *testing.T, path string) {
			t.Helper()
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		// A link to itself cannot be opened by anybody, root included.
		"a file that cannot be opened": {place: func(t *testing.T, path string) {
			t.Helper()
			if err := os.Symlink(path, path); err != nil {
				t.Fatal(err)
			}
		}},
		"a file without read permission": {place: func(t *testing.T, path string) {
			t.Helper()
			if os.Geteuid() == 0 {
				t.Skip("root reads a file of mode 0000")
			}
			write("v1.5.0\n")(t, path)
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			v := tc.version
			if v == "" && !tc.noVersion {
				v = "v1.5.0"
			}
			setVersion(t, v)
			dir := t.TempDir()
			tc.place(t, filepath.Join(dir, state.ConnectedVersionFile))
			code, h := healthcheck(dir)
			if code != 1 || h.stderr.String() != unprovenLine || h.stdout.Len() != 0 {
				t.Errorf("exit %d, stderr %q, stdout %q; want 1 and the one line", code, h.stderr.String(), h.stdout.String())
			}
		})
	}

	t.Run("no state directory", func(t *testing.T) {
		setVersion(t, "v1.5.0")
		if code, h := healthcheck(filepath.Join(t.TempDir(), "not-there")); code != 1 || h.stderr.String() != unprovenLine {
			t.Errorf("exit %d, stderr %q; want 1 and the one line", code, h.stderr.String())
		}
	})

	t.Run("the privileges cannot be dropped", func(t *testing.T) {
		setVersion(t, "v1.5.0")
		dir := t.TempDir()
		prove(t, dir, "v1.5.0")
		h := &harness{dropErr: errors.New("set gid 1000: operation not permitted")}
		d := h.deps(map[string]string{"TIERPLAN_AGENT_STATE_DIR": dir}, nil)
		d.args = []string{"healthcheck"}
		if code := run(d); code != 1 {
			t.Errorf("exit %d, want 1", code)
		}
		if want := "tierplan-agent: the health check could not drop its privileges\n"; h.stderr.String() != want {
			t.Errorf("stderr %q, want %q", h.stderr.String(), want)
		}
	})

	// A start would refuse this configuration. The check does not read it.
	t.Run("a bad or missing join token does not matter", func(t *testing.T) {
		setVersion(t, "v1.5.0")
		for name, env := range map[string]map[string]string{
			"no address and no token": {},
			"a configuration no start would take": { //nolint:gosec // a test fixture, not a credential
				"TIERPLAN_AGENT_URL":             "ws://tierplan.example/agent/connect",
				"TIERPLAN_AGENT_JOIN_TOKEN":      secret,
				"TIERPLAN_AGENT_JOIN_TOKEN_FILE": "/run/secrets/not-there",
				"TIERPLAN_AGENT_DOCKER_GID":      "not a number",
				"TIERPLAN_AGENT_READ_ONLY":       "maybe",
			},
		} {
			dir := t.TempDir()
			env["TIERPLAN_AGENT_STATE_DIR"] = dir
			for _, want := range []int{1, 0} {
				if want == 0 {
					prove(t, dir, "v1.5.0")
				}
				h := &harness{}
				d := h.deps(env, nil)
				d.args = []string{"healthcheck"}
				if code := run(d); code != want {
					t.Errorf("%s: exit %d, want %d; stderr: %s", name, code, want, h.stderr.String())
				}
				if !reflect.DeepEqual(h.events, []string{"drop"}) {
					t.Errorf("%s: events = %v; the check reads no configuration and connects to nothing", name, h.events)
				}
				if out := h.stderr.String() + h.stdout.String(); strings.Contains(out, secret) || strings.Contains(out, "tierplan.example") {
					t.Errorf("%s: the output names the token or the server: %s", name, out)
				}
			}
		}
	})
}
