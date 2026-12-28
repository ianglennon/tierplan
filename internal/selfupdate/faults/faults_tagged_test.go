// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build selfupdatetest

package faults

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"
)

func TestChooseTurnsOnOneFault(t *testing.T) {
	for _, c := range []struct {
		name                           string
		exits, dies, slow, never, sick bool
	}{
		{name: ""},
		{name: "exit", exits: true},
		{name: "exit_ready", dies: true},
		{name: "slow", slow: true},
		{name: "never_ready", never: true},
		{name: "sick", sick: true},
	} {
		if err := choose(c.name); err != nil {
			t.Fatalf("choose(%q): %v", c.name, err)
		}
		got := [5]bool{ExitsAfterMigration, DiesWhenReady, SlowMigration, NeverReady, Sick}
		if want := [5]bool{c.exits, c.dies, c.slow, c.never, c.sick}; got != want {
			t.Errorf("choose(%q) = %v, want %v", c.name, got, want)
		}
	}
	if err := choose("sik"); err == nil {
		t.Error("choose takes a fault it does not know")
	}
	if err := choose(""); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationsAddsOneAboveTheNewest(t *testing.T) {
	built := fstest.MapFS{"00001_a.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}
	for _, name := range []string{"", "never_ready", "sick"} {
		if err := choose(name); err != nil {
			t.Fatal(err)
		}
		if got := names(t, built); len(got) != 1 {
			t.Errorf("fault %q: migrations %v", name, got)
		}
	}
	for _, name := range []string{"exit", "exit_ready", "slow"} {
		if err := choose(name); err != nil {
			t.Fatal(err)
		}
		got := names(t, built)
		if len(got) != 2 || got[1] != "99999_selfupdate_test_fault.sql" {
			t.Errorf("fault %q: migrations %v, want the built one and 99999", name, got)
		}
	}
	if err := choose(""); err != nil {
		t.Fatal(err)
	}
}

func names(t *testing.T, built fs.FS) []string {
	t.Helper()
	fsys, err := Migrations(built)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestDelayWaitsOnlyInASlowBuild(t *testing.T) {
	var waited []time.Duration
	old := Timer
	t.Cleanup(func() { Timer = old; _ = choose("") })
	Timer = func(d time.Duration) <-chan time.Time {
		waited = append(waited, d)
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}
	for _, name := range []string{"", "exit", "slow"} {
		if err := choose(name); err != nil {
			t.Fatal(err)
		}
		if err := Delay(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(waited) != 1 || waited[0] != 100*time.Second {
		t.Errorf("waited %v, want once 100s", waited)
	}
}

func TestDieLaterEndsOnlyABuildThatDies(t *testing.T) {
	var waited []time.Duration
	after := make(chan time.Time, 1)
	ended := make(chan int, 1)
	oldTimer, oldExit := Timer, exit
	t.Cleanup(func() { Timer, exit = oldTimer, oldExit; _ = choose("") })
	Timer = func(d time.Duration) <-chan time.Time {
		waited = append(waited, d)
		return after
	}
	exit = func(code int) { ended <- code }

	for _, name := range []string{"", "exit", "slow", "sick"} {
		if err := choose(name); err != nil {
			t.Fatal(err)
		}
		DieLater()
	}
	if len(waited) != 0 {
		t.Fatalf("a build without the fault waits to end: %v", waited)
	}
	if err := choose("exit_ready"); err != nil {
		t.Fatal(err)
	}
	DieLater()
	if len(waited) != 1 || waited[0] != 10*time.Second {
		t.Fatalf("waited %v, want once 10s", waited)
	}
	select {
	case <-ended:
		t.Fatal("ended before its time")
	default:
	}
	after <- time.Time{}
	if code := <-ended; code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
}

func TestHelperStopHoldsOncePerContainer(t *testing.T) {
	held := 0
	old := hold
	t.Cleanup(func() { hold = old })
	hold = func() { held++ }

	for _, c := range []struct {
		env     string
		points  []string
		holdsAt int
	}{
		{env: "stopped", points: []string{"before stopped", "journal stopped", "after stopped", "after stopped"}, holdsAt: 2},
		{env: "new_removed:2", points: []string{"after new_removed", "journal new_removed", "after new_removed"}, holdsAt: 2},
	} {
		dir, held0 := t.TempDir(), held
		t.Setenv(HelperStopEnv, c.env)
		stop := HelperStop(dir)
		if stop == nil {
			t.Fatalf("%s: no stop", c.env)
		}
		for i, at := range c.points {
			if err := stop(at); err != nil {
				t.Fatal(err)
			}
			if want := held0 + boolToInt(i >= c.holdsAt); held != want {
				t.Fatalf("%s: after point %d (%s) held %d times, want %d", c.env, i, at, held-held0, want-held0)
			}
		}
		host, err := os.Hostname()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, ".testfault-"+host)); err != nil {
			t.Errorf("%s: no marker: %v", c.env, err)
		}
		// The same container started again goes on: the marker is there.
		again, before := HelperStop(dir), held
		for _, at := range c.points {
			if err := again(at); err != nil {
				t.Fatal(err)
			}
		}
		if held != before {
			t.Errorf("%s: the helper held a second time in the same container", c.env)
		}
	}
}

// A power cut can take the marker of a stop. A helper that comes back after a reboot must not stop once more.
func TestHelperStopNotAgainAfterAReboot(t *testing.T) {
	old := bootID
	t.Cleanup(func() { bootID = old })
	bootID = func() string { return "second" }
	t.Setenv(HelperStopEnv, "stopped")
	for _, c := range []struct {
		name, journal string
		stops         bool
	}{
		{name: "no journal", stops: true},
		{name: "a journal of this run of the host", journal: `{"v":1,"step":"stopped","bootId":"second"}`, stops: true},
		{name: "a journal without one", journal: `{"v":1,"step":"stopped"}`, stops: true},
		{name: "a journal of the run before", journal: `{"v":1,"step":"stopped","bootId":"first"}`},
	} {
		dir := t.TempDir()
		if c.journal != "" {
			if err := os.WriteFile(filepath.Join(dir, "journal.json"), []byte(c.journal), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := HelperStop(dir) != nil; got != c.stops {
			t.Errorf("%s: stops %v, want %v", c.name, got, c.stops)
		}
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestHelperStopIsNothingWithoutItsVariable(t *testing.T) {
	for _, env := range []string{"", "stopped:0", "stopped:x", ":1"} {
		t.Setenv(HelperStopEnv, env)
		if HelperStop(t.TempDir()) != nil {
			t.Errorf("%q gives a stop", env)
		}
	}
}
