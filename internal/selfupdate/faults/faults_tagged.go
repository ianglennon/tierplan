// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build selfupdatetest

// Package faults is the ways in which a test build of TierPlan can fail on purpose, for the runs of its own update on
// real engines (scripts/self-update-smoke.sh, scripts/self-update-route-smoke.sh). This is the build with the tag selfupdatetest. No published binary is
// built with it: scripts/release-tags-check.sh holds a release to that.
package faults

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing/fstest"
	"time"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Server is the fault of this build's server, set with -ldflags -X: empty for none, else "exit" (applies one more
// migration and ends), "exit_ready" (applies one more migration, serves, says that it is ready and ends ServesFor later),
// "slow" (takes SlowFor over one more migration), "never_ready" or "sick" (the health command fails once the server has
// said that it is ready).
var Server = ""

// The faults of the server, as Server names them. They are variables so that tests can turn one on.
var ExitsAfterMigration, DiesWhenReady, SlowMigration, NeverReady, Sick bool

func init() {
	if err := choose(Server); err != nil {
		panic(err)
	}
}

// choose turns on the fault name and every other off. A name that is not known is an error, so that a build with a
// spelling mistake does not pass for one without a fault.
func choose(name string) error {
	ExitsAfterMigration, DiesWhenReady = name == "exit", name == "exit_ready"
	SlowMigration, NeverReady, Sick = name == "slow", name == "never_ready", name == "sick"
	switch name {
	case "", "exit", "exit_ready", "slow", "never_ready", "sick":
		return nil
	}
	return fmt.Errorf("unknown test fault %q", name)
}

// EveryShape is a server that updates itself in one click whatever way it was installed, when the install is capable of
// it: the updates of the other shapes are run here while they are built. Plan 53-14 lifts the refusal in a published
// build and removes this.
const EveryShape = true

const (
	// ExtraVersion is the number of the one more migration, above every real one.
	ExtraVersion = 99999
	// SlowFor is how long the slow migration takes: longer than Docker needs to call the server unhealthy.
	SlowFor = 100 * time.Second
	// ServesFor is how long a server that dies when ready still serves: less than the time it is watched for, and long
	// enough for changes to be sent to it.
	ServesFor = 10 * time.Second

	extraName = "99999_selfupdate_test_fault.sql"
	extraSQL  = `-- +goose Up
CREATE TABLE selfupdate_test_fault (id INTEGER PRIMARY KEY, note TEXT NOT NULL);
INSERT INTO selfupdate_test_fault (id, note) VALUES (1, 'one'), (2, 'two');
`
)

// Migrations are the migrations a server applies: the ones it was built with and, for a fault that needs a changed
// schema, one more above them.
func Migrations(built fs.FS) (fs.FS, error) {
	if !ExitsAfterMigration && !DiesWhenReady && !SlowMigration {
		return built, nil
	}
	all := fstest.MapFS{extraName: {Data: []byte(extraSQL)}}
	names, err := fs.Glob(built, "*.sql")
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		data, err := fs.ReadFile(built, name)
		if err != nil {
			return nil, err
		}
		all[name] = &fstest.MapFile{Data: data}
	}
	return all, nil
}

// Timer is how the slow migration and a server that dies when ready wait.
var Timer = time.After

// Delay is what a slow migration waits. It does nothing in a build without that fault.
func Delay(ctx context.Context) error {
	if !SlowMigration {
		return nil
	}
	slog.Warn("test fault: the migration is slow", "for", SlowFor)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-Timer(SlowFor):
		return nil
	}
}

// exit ends the process.
var exit = os.Exit

// DieLater is called once a watched server has said that it is ready. It does nothing in a build without that fault;
// with it the process ends ServesFor later, with a changed schema behind it and requests answered meanwhile.
func DieLater() {
	if !DiesWhenReady {
		return
	}
	slog.Warn("test fault: this build serves and then ends; the database is at schema version "+strconv.Itoa(ExtraVersion), "after", ServesFor)
	after := Timer(ServesFor)
	go func() {
		<-after
		exit(1)
	}()
}

// HelperStopEnv is the variable of the helper's container that says after which step it stops and waits to be killed:
// the step, and after a colon which change of that step when it is not the first ("new_removed:2"). Only this build
// reads it, and release-tags-check looks for its name in the binaries of a release.
const HelperStopEnv = "TIERPLAN_SELFUPDATE_TEST_STOP"

// markerPrefix begins the name of the file that says that the helper of a container has stopped once.
const markerPrefix = ".testfault-"

// hold is where a stopped helper stays until it is killed.
var hold = func() {
	for {
		time.Sleep(time.Hour)
	}
}

// bootID names the run of the host's kernel.
var bootID = func() string {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// rebooted says that the update in dir was at work in an earlier run of the host. A power cut can take the marker, which
// nobody flushed, while the journal is flushed at each step.
func rebooted(dir string) bool {
	raw, err := os.ReadFile(filepath.Join(dir, selfupdatewire.JournalFile)) //nolint:gosec // G304: the exchange folder
	if err != nil {
		return false
	}
	var j selfupdatewire.Journal
	if err := json.Unmarshal(raw, &j); err != nil {
		return false
	}
	return j.BootID != "" && j.BootID != bootID()
}

// HelperStop is what an update helper is told after each of its steps, nil when its container names no step. At the
// named change it writes a marker into dir, which is the exchange folder, and does not return. It does so once per
// container: the same container started again finds the marker and goes on. After a reboot of the host in the middle of
// the update it never stops, marker or not. It has to be called before the helper writes its journal.
func HelperStop(dir string) func(at string) error {
	step, nth, counted := strings.Cut(os.Getenv(HelperStopEnv), ":")
	n := 1
	if counted {
		var err error
		if n, err = strconv.Atoi(nth); err != nil {
			return nil
		}
	}
	if step == "" || n < 1 || rebooted(dir) {
		return nil
	}
	seen := 0
	return func(at string) error {
		if at != "after "+step {
			return nil
		}
		if seen++; seen != n {
			return nil
		}
		// A container's host name is its short ID.
		host, err := os.Hostname()
		if err != nil {
			return err
		}
		marker := filepath.Join(dir, markerPrefix+filepath.Base(host))
		if _, err := os.Stat(marker); err == nil {
			return nil
		}
		if err := os.WriteFile(marker, []byte(step+"\n"), 0o600); err != nil { //nolint:gosec // G703: the data folder and the last part of the host name
			return err
		}
		slog.Warn("test fault: the update helper stops here and waits to be killed", "step", step)
		hold()
		return nil
	}
}
