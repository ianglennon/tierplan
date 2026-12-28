// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/selfupdate/quiesce"
)

// asItIs is everything below dir: each entry with its mode, its time and what it holds.
func asItIs(t *testing.T, dir string) map[string]string {
	t.Helper()
	found := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		var held []byte
		if !e.IsDir() {
			if held, err = os.ReadFile(path); err != nil { //nolint:gosec // a file of the test
				return err
			}
		}
		found[path] = fmt.Sprintf("%s %s %q", info.Mode(), info.ModTime().Format(time.RFC3339Nano), held)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// `tierplan healthcheck` passes by the note of the container it runs in, and reading it changes nothing in the data
// directory (D-46).
func TestHealthcheckCommandReadsTheNoteAndWritesNothing(t *testing.T) {
	const own = "1111111111111111111111111111111111111111111111111111111111111111"
	// A server that takes the connection and says nothing.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	dir := t.TempDir()
	t.Setenv("TIERPLAN_DATA_DIR", dir)
	t.Setenv("TIERPLAN_LISTEN", ln.Addr().String())
	// The command compares the note with the real time, so the note is of now.
	end := quiesce.Keep(t.Context(), dir, own, acmetest.NewClock(time.Now()), slog.New(slog.DiscardHandler))
	t.Cleanup(end)
	before := asItIs(t, dir)

	cmd, _, err := newRoot().Find([]string{"healthcheck"})
	if err != nil || cmd.Name() != "healthcheck" {
		t.Fatalf("find healthcheck: %v", err)
	}
	if err := cmd.ParseFlags(nil); err != nil {
		t.Fatal(err)
	}
	cmd.SetContext(t.Context())
	if err := runHealthcheck(cmd, envs.SelfProcess{ContainerID: own}); err != nil {
		t.Errorf("with the note of its own container: %v", err)
	}
	err = runHealthcheck(cmd, envs.SelfProcess{ContainerID: strings.Repeat("2", 64)})
	if err == nil || !strings.Contains(err.Error(), "/healthz") {
		t.Errorf("with the note of another container: %v, want the error of the probe", err)
	}
	if after := asItIs(t, dir); !maps.Equal(before, after) {
		t.Errorf("the data directory changed:\n%q\nwant\n%q", after, before)
	}
}
