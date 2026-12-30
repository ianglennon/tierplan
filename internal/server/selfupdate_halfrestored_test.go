// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// errStopsHere ends the putting back of the data between two of its steps, as a helper that is killed.
var errStopsHere = errors.New("the helper is cut off here")

const halfSnapshot = "preupdate-v0.5.0-20270102T100000Z.db"

// updatedDir is the data directory of an installed server in the middle of the way back of an update, before the first
// file is moved: the database, the snapshot from before the update and the folder with the plan, the helper's claim and
// its journal.
func updatedDir(t *testing.T, fake *dockertest.Fake, service bool) string {
	t.Helper()
	dir := dataDir(t)
	check(t, buildOn(t, dir, fake).Close())
	check(t, backup.PreUpdateSnapshot(context.Background(), dir, halfSnapshot))
	plan := startPlan()
	plan.Snapshot = halfSnapshot
	if service {
		plan.Server.Service = &selfupdatewire.Service{ID: "svc1", Name: "tp_tierplan", NodeID: "node-a"}
	}
	f := exchange.Open(dir)
	check(t, f.WritePlan(plan))
	writeClaim(t, f, selfupdatewire.PartyHelper)
	mark(t, f, "")
	return dir
}

// mark writes into the journal how far the putting back is, as the helper does.
func mark(t *testing.T, f *exchange.Folder, state string) {
	t.Helper()
	check(t, f.WriteJournal(selfupdatewire.Journal{UpdateID: probationID, Step: selfupdatewire.StepDBRestored, RestoreState: state}))
}

// putBack moves the snapshot back, and stops after the step at, or goes to the end with "".
func putBack(t *testing.T, dir, at string) (steps []string) {
	t.Helper()
	f := exchange.Open(dir)
	err := backup.PutBack(dir, halfSnapshot, func(state string) error {
		mark(t, f, state)
		return nil
	}, func(step string) error {
		steps = append(steps, step)
		if step == at {
			return errStopsHere
		}
		return nil
	})
	if at == "" {
		check(t, err)
	} else if !errors.Is(err, errStopsHere) {
		t.Fatalf("the putting back was not cut off at %q: %v, after %q", at, err, steps)
	}
	return steps
}

// tree is every file and folder of dir with what it holds and its mode.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	check(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sum := ""
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(path) //nolint:gosec // a file of the test's directory
			if err != nil {
				return err
			}
			sum = fmt.Sprintf("%x", sha256.Sum256(raw))
		}
		name, err := filepath.Rel(dir, path)
		out[name] = info.Mode().String() + " " + sum
		return err
	}))
	return out
}

func buildErr(t *testing.T, dir string, fake *dockertest.Fake) error {
	t.Helper()
	srv, err := Build(context.Background(), testConfig(t, engineEnv(dir, fake)), slog.New(slog.DiscardHandler))
	if err == nil {
		check(t, srv.Close())
	}
	return err
}

// A server never opens half-moved data: cut off between any two moves of the files, a server of either version refuses
// to start, and it touches nothing of the data directory, not the lock either. The server that the helper starts once
// the files are moved is never refused.
func TestServerRefusesHalfRestoredData(t *testing.T) {
	fake := emptyEngine(t)
	steps := putBack(t, updatedDir(t, fake, false), "")
	want := []string{
		"marker rolling_back", "remove the restored write-ahead log", "remove the restored shared memory",
		"remove the restored database", "move the snapshot's write-ahead log", "move the snapshot", "marker rolled_back",
	}
	if fmt.Sprint(steps) != fmt.Sprint(want) {
		t.Fatalf("the steps of the putting back are %q; the cuts below are of %q", steps, want)
	}
	for _, service := range []bool{false, true} {
		for _, step := range steps {
			t.Run(fmt.Sprintf("service %v, %s", service, step), func(t *testing.T) {
				dir := updatedDir(t, fake, service)
				putBack(t, dir, step)
				// What an earlier start of a server would have cleared away, had it got that far.
				check(t, os.WriteFile(filepath.Join(dir, vault.NewKeyFile), []byte("left by a rotation"), 0o600))
				check(t, os.Remove(filepath.Join(dir, datadir.LockFile)))

				for _, version := range []string{"v0.5.0", "v0.5.1"} {
					// With all files moved the data is whole: the old server, which the helper starts then, opens it, also
					// when neither the mark nor the result could be written. With the mark it is whole for either.
					refused := step != "marker rolled_back" && (step != "move the snapshot" || version != "v0.5.0")
					if !refused {
						continue
					}
					setServerVersion(t, version)
					before := tree(t, dir)
					err := buildErr(t, dir, fake)
					if !errors.Is(err, exchange.ErrHalfRestored) {
						t.Fatalf("Build of %s = %v, want the refusal", version, err)
					}
					if !strings.Contains(err.Error(), halfSnapshot) {
						t.Errorf("the refusal does not name the snapshot: %v", err)
					}
					if got := tree(t, dir); !maps.Equal(got, before) {
						t.Errorf("the refused start changed the data directory:\nbefore %v\nafter  %v", before, got)
					}
				}

				// The helper finishes the move, records it and starts the old server.
				setServerVersion(t, "v0.5.0")
				if step != "marker rolled_back" && step != "move the snapshot" {
					putBack(t, dir, "")
				}
				check(t, buildErr(t, dir, fake))
			})
		}
	}

	// A putting back that was given up leaves the files as they were at that moment.
	t.Run("after a putting back that failed", func(t *testing.T) {
		dir := updatedDir(t, fake, false)
		putBack(t, dir, "remove the restored database")
		writeResult(t, exchange.Open(dir), helperResult(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonRestoreFailed))
		before := tree(t, dir)
		if err := buildErr(t, dir, fake); !errors.Is(err, exchange.ErrHalfRestored) {
			t.Errorf("Build = %v, want the refusal", err)
		}
		if got := tree(t, dir); !maps.Equal(got, before) {
			t.Errorf("the refused start changed the data directory:\nbefore %v\nafter  %v", before, got)
		}
	})

	// The lock is not asked for: the refusal is the same while another holds it.
	t.Run("before the lock", func(t *testing.T) {
		dir := updatedDir(t, fake, false)
		putBack(t, dir, "remove the restored database")
		release, err := datadir.Lock(dir)
		check(t, err)
		defer func() { _ = release() }()
		if err := buildErr(t, dir, fake); !errors.Is(err, exchange.ErrHalfRestored) {
			t.Errorf("Build = %v, want the refusal and not the lock", err)
		}
	})
}

// A false refusal is as bad as a missed one: none of these keeps a server from opening its database.
func TestServerStartsBesideAnUpdateFolder(t *testing.T) {
	fake := emptyEngine(t)
	half := func(t *testing.T) (string, *exchange.Folder) {
		t.Helper()
		dir := updatedDir(t, fake, false)
		mark(t, exchange.Open(dir), backup.MarkerRollingBack)
		return dir, exchange.Open(dir)
	}
	for _, c := range []struct {
		name string
		dir  func(*testing.T) string
	}{
		{"a new data directory", dataDir},
		{"an ordinary start", func(t *testing.T) string {
			dir := dataDir(t)
			check(t, buildOn(t, dir, fake).Close())
			return dir
		}},
		{"a finished rollback", func(t *testing.T) string {
			dir := updatedDir(t, fake, false)
			putBack(t, dir, "")
			writeResult(t, exchange.Open(dir), helperResult(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited))
			return dir
		}},
		// As docs/upgrade.md has it: the plan is set aside, and the journal and the result stay.
		{"data put back by hand", func(t *testing.T) string {
			dir, f := half(t)
			writeResult(t, f, helperResult(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonRestoreFailed))
			check(t, os.Rename(f.Path(selfupdatewire.PlanFile), f.Path(selfupdatewire.PlanFile)+".ended"))
			return dir
		}},
		{"an old update folder", func(t *testing.T) string {
			dir := updatedDir(t, fake, false)
			mark(t, exchange.Open(dir), "")
			writeResult(t, exchange.Open(dir), helperResult(selfupdatewire.OutcomeUpdated, ""))
			return dir
		}},
		{"the folder of another update", func(t *testing.T) string {
			dir, f := half(t)
			p := startPlan()
			p.UpdateID = "0199b7c2-5555-7000-8000-000000000005"
			check(t, f.WritePlan(p))
			return dir
		}},
		{"a journal that cannot be read", func(t *testing.T) string {
			dir, f := half(t)
			damage(t, f, selfupdatewire.JournalFile)
			return dir
		}},
		{"a folder that cannot be read", func(t *testing.T) string {
			if os.Geteuid() == 0 {
				t.Skip("root reads every folder")
			}
			dir, _ := half(t)
			folder := filepath.Join(dir, selfupdatewire.Dir)
			check(t, os.Chmod(folder, 0))
			t.Cleanup(func() { _ = os.Chmod(folder, 0o700) }) //nolint:gosec // a directory of the test
			return dir
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			setServerVersion(t, "v0.5.0")
			srv := buildOn(t, c.dir(t), fake)
			var n int
			check(t, srv.Store().Read.QueryRow("SELECT count(*) FROM app_meta").Scan(&n))
			if _, err := os.Stat(filepath.Join(srv.DataDir().Path, store.DatabaseFile)); err != nil {
				t.Errorf("no database: %v", err)
			}
		})
	}
}
