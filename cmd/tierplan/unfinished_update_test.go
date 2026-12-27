// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"bytes"
	"crypto/sha256"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// refusedUpdate is what a command says on stderr while an update is unfinished (D-25, D-65).
const refusedUpdate = "TierPlan is being updated, or an update was interrupted. Start TierPlan once and let it finish, then run this again"

// dataCommand is one command that works on the data directory, with what it is given.
type dataCommand struct {
	path  string // the command, as the command tree names it
	args  []string
	stdin string
	// beside is true for a command that does not take the data directory's lock, and so runs beside a server.
	beside bool
}

func dataCommands(a instanceA) []dataCommand {
	return []dataCommand{
		{path: "user unlock", args: []string{"user", "unlock", "admin"}, beside: true},
		{path: "user reset-password", args: []string{"user", "reset-password", "admin"}, beside: true},
		{path: "audit verify", args: []string{"audit", "verify"}, beside: true},
		{path: "backup", args: []string{"backup"}, stdin: cliPass + "\n", beside: true},
		{path: "restore", args: []string{"restore", "--yes", a.file}, stdin: cliPass + "\n"},
		{path: "key rotate", args: []string{"key", "rotate"}},
	}
}

// commandsThatLeaveTheDataAlone are the commands that neither open the database nor write to the data directory. The
// server settles an unfinished update when it starts, and update-helper is the update itself.
var commandsThatLeaveTheDataAlone = []string{"serve", "setup-token", "healthcheck", "openapi", "version", "permissions", "update-helper"}

// installedDir is a data directory with the database and key of instance a.
func installedDir(t *testing.T, a instanceA) string {
	t.Helper()
	dir := t.TempDir()
	if _, errOut, err := runCLIWith(t, dir, cliPass+"\n", "", "restore", a.file); err != nil {
		t.Fatalf("restore = %v, stderr %q", err, errOut)
	}
	return dir
}

// treeSums is the hash of every file of dir, by its name.
func treeSums(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	sums := map[string][32]byte{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			sums[name+"/"] = [32]byte{}
			return nil
		}
		b, err := os.ReadFile(path) //nolint:gosec // a file of the test's directory
		if err != nil {
			return err
		}
		sums[name] = sha256.Sum256(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return sums
}

func writeUpdatePlan(t *testing.T, dir string) {
	t.Helper()
	at := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	if err := exchange.Open(dir).WritePlan(selfupdatewire.Plan{UpdateID: "u1", CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
}

// Every command of the tree is either in dataCommands or among those that leave the data alone, so that a new one
// cannot be forgotten.
func TestCommandsRefuseAnUnfinishedUpdate(t *testing.T) {
	a := newInstanceA(t)

	var leaves []string
	var walk func(c *cobra.Command, path string)
	walk = func(c *cobra.Command, path string) {
		for _, sub := range c.Commands() {
			walk(sub, strings.TrimSpace(path+" "+sub.Name()))
		}
		if !c.HasSubCommands() {
			leaves = append(leaves, path)
		}
	}
	walk(newRoot(), "")
	want := slices.Clone(commandsThatLeaveTheDataAlone)
	for _, c := range dataCommands(a) {
		want = append(want, c.path)
	}
	slices.Sort(leaves)
	slices.Sort(want)
	if !slices.Equal(leaves, want) {
		t.Fatalf("the commands are %q, this test covers %q", leaves, want)
	}

	for _, c := range dataCommands(a) {
		for _, running := range []bool{false, true} {
			if running && !c.beside {
				continue // the lock refuses it first
			}
			name := c.path
			if running {
				name += " beside a server"
			}
			t.Run(name, func(t *testing.T) {
				dir := installedDir(t, a)
				writeUpdatePlan(t, dir)
				// What an interrupted key rotation leaves, which key rotate would otherwise clear away first.
				if err := os.WriteFile(filepath.Join(dir, vault.NewKeyFile), []byte("left over\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if running {
					release, err := datadir.Lock(dir)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = release() })
				}
				before := treeSums(t, dir)

				_, errOut, err := runCLIWith(t, dir, c.stdin, "", c.args...)
				if err == nil || exitCode(err) == 0 {
					t.Errorf("%v = %v, want a failure", c.args, err)
				}
				if !strings.Contains(errOut, refusedUpdate) {
					t.Errorf("%v stderr = %q, want %q", c.args, errOut, refusedUpdate)
				}
				if after := treeSums(t, dir); !maps.Equal(before, after) {
					t.Errorf("%v changed the data directory: before %v, after %v", c.args,
						slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
				}
			})
		}
	}
}

func TestCommandsWorkAfterAnUpdate(t *testing.T) {
	a := newInstanceA(t)
	for _, c := range dataCommands(a) {
		t.Run(c.path, func(t *testing.T) {
			dir := installedDir(t, a)
			writeUpdatePlan(t, dir)
			at := time.Date(2027, 1, 2, 10, 5, 0, 0, time.UTC)
			if _, err := exchange.Open(dir).WriteFirstResult(selfupdatewire.Result{
				UpdateID: "u1", By: selfupdatewire.PartyHelper, Outcome: selfupdatewire.OutcomeUpdated, StartedAt: at, FinishedAt: at,
			}); err != nil {
				t.Fatal(err)
			}
			if _, errOut, err := runCLIWith(t, dir, c.stdin, "", c.args...); err != nil {
				t.Fatalf("%v = %v, stderr %q", c.args, err, errOut)
			}
		})
	}
}

// planOnWrite has an update begin as soon as a command prints that its work is done.
type planOnWrite struct {
	t     *testing.T
	dir   string
	begun bool
}

func (w *planOnWrite) Write(p []byte) (int, error) {
	if !w.begun {
		w.begun = true
		writeUpdatePlan(w.t, w.dir)
	}
	return len(p), nil
}

// A command that runs beside a server cannot keep an update from beginning, so it says when one has.
func TestCommandsTellOfAnUpdateThatBeganMeanwhile(t *testing.T) {
	a := newInstanceA(t)
	const warning = "warning: an update of TierPlan began while this ran"
	for _, c := range dataCommands(a) {
		// audit verify only reads.
		if !c.beside || c.path == "audit verify" {
			continue
		}
		for _, update := range []bool{true, false} {
			name := c.path
			if !update {
				name += " without an update"
			}
			t.Run(name, func(t *testing.T) {
				dir := installedDir(t, a)
				t.Setenv("TIERPLAN_DATA_DIR", dir)
				out, errOut := &planOnWrite{t: t, dir: dir, begun: !update}, bytes.Buffer{}
				root := newRoot()
				root.SetIn(strings.NewReader(c.stdin))
				root.SetOut(out)
				root.SetErr(&errOut)
				root.SetArgs(c.args)
				if err := root.ExecuteContext(t.Context()); err != nil || !out.begun {
					t.Fatalf("%v = %v, update begun %v, stderr %q", c.args, err, out.begun, errOut.String())
				}
				if got := strings.Contains(errOut.String(), warning); got != update {
					t.Errorf("%v stderr = %q, want the warning: %v", c.args, errOut.String(), update)
				}
			})
		}
	}
}
