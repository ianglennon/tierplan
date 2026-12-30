// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"reflect"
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
