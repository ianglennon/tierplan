// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package exchange_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	halfID   = "0199b7c2-4444-7000-8000-000000000004"
	halfSnap = "preupdate-v0.5.0-20270102T100000Z.db"
)

// halfFolder is a data directory whose journal says that the data is being put back.
type halfFolder struct {
	t      *testing.T
	dir    string
	folder *exchange.Folder
}

func newHalfFolder(t *testing.T) *halfFolder {
	t.Helper()
	dir := t.TempDir()
	h := &halfFolder{t: t, dir: dir, folder: exchange.Open(dir)}
	h.plan(selfupdatewire.Plan{
		UpdateID: halfID, From: selfupdatewire.Release{Version: "v0.5.0"}, To: selfupdatewire.Release{Version: "v0.5.1"},
		Snapshot: halfSnap,
	})
	h.journal(halfID, backup.MarkerRollingBack)
	// The moment with no database: the new one is removed and the snapshot not yet in its place.
	h.write(filepath.Join(selfupdatewire.BackupsDir, halfSnap))
	return h
}

func (h *halfFolder) plan(p selfupdatewire.Plan) {
	h.t.Helper()
	if err := h.folder.WritePlan(p); err != nil {
		h.t.Fatal(err)
	}
}

func (h *halfFolder) journal(updateID, state string) {
	h.t.Helper()
	j := selfupdatewire.Journal{UpdateID: updateID, Step: selfupdatewire.StepDBRestored, RestoreState: state}
	if err := h.folder.WriteJournal(j); err != nil {
		h.t.Fatal(err)
	}
}

func (h *halfFolder) result(updateID string, o selfupdatewire.Outcome) {
	h.t.Helper()
	if err := h.folder.WriteResult(selfupdatewire.Result{UpdateID: updateID, Outcome: o}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *halfFolder) write(name string) {
	h.t.Helper()
	path := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *halfFolder) remove(name string) {
	h.t.Helper()
	if err := os.Remove(filepath.Join(h.dir, name)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *halfFolder) in(name string) string { return filepath.Join(selfupdatewire.Dir, name) }

func TestRefuseHalfRestored(t *testing.T) {
	t.Parallel()
	snapshot := filepath.Join(selfupdatewire.BackupsDir, halfSnap)
	moved := func(h *halfFolder) {
		h.remove(snapshot)
		h.write(selfupdatewire.DatabaseFile)
	}
	const oldVersion, newVersion = "v0.5.0", "v0.5.1"
	for _, c := range []struct {
		name    string
		change  func(*halfFolder)
		version string
		refused bool
	}{
		{"no database, for the old server", func(*halfFolder) {}, oldVersion, true},
		{"no database, for the new server", func(*halfFolder) {}, newVersion, true},
		{"the database beside the snapshot", func(h *halfFolder) { h.write(selfupdatewire.DatabaseFile) }, oldVersion, true},
		{"neither file", func(h *halfFolder) { h.remove(snapshot) }, oldVersion, true},
		{"a result of another update", func(h *halfFolder) { h.result("another", selfupdatewire.OutcomeRolledBack) }, oldVersion, true},
		{"a result that cannot be read", func(h *halfFolder) { h.write(h.in(selfupdatewire.ResultFile)) }, oldVersion, true},
		{"a plan that cannot be read", func(h *halfFolder) { h.write(h.in(selfupdatewire.PlanFile)) }, oldVersion, true},
		{"a failed result of this update", func(h *halfFolder) { h.result(halfID, selfupdatewire.OutcomeFailed) }, oldVersion, true},
		{"a failed result of this update, for the new server", func(h *halfFolder) { h.result(halfID, selfupdatewire.OutcomeFailed) }, newVersion, true},
		// The files are moved and only the mark is missing: the data is whole, and it is the old server's.
		{"all moved, for the old server", moved, oldVersion, false},
		{"all moved, for the new server", moved, newVersion, true},

		{"a result of this update", func(h *halfFolder) { h.result(halfID, selfupdatewire.OutcomeRolledBack) }, oldVersion, false},
		{"a failed result of this update, all moved, for the old server", func(h *halfFolder) {
			moved(h)
			h.result(halfID, selfupdatewire.OutcomeFailed)
		}, oldVersion, false},
		{"a failed result, and the data is recorded as put back", func(h *halfFolder) {
			h.journal(halfID, backup.MarkerRolledBack)
			h.result(halfID, selfupdatewire.OutcomeFailed)
		}, newVersion, false},
		{"a failed result, and nothing was put back", func(h *halfFolder) {
			h.journal(halfID, "")
			h.result(halfID, selfupdatewire.OutcomeFailed)
		}, newVersion, false},
		// The guide's way back by hand copies the snapshot and sets the plan aside, and nothing else.
		{"put back by hand without a result", func(h *halfFolder) {
			h.write(selfupdatewire.DatabaseFile)
			h.remove(h.in(selfupdatewire.PlanFile))
		}, oldVersion, false},
		{"put back by hand after a failed result", func(h *halfFolder) {
			h.write(selfupdatewire.DatabaseFile)
			h.result(halfID, selfupdatewire.OutcomeFailed)
			h.remove(h.in(selfupdatewire.PlanFile))
		}, oldVersion, false},
		{"the data is recorded as put back", func(h *halfFolder) { h.journal(halfID, backup.MarkerRolledBack) }, newVersion, false},
		{"nothing is being put back", func(h *halfFolder) { h.journal(halfID, "") }, newVersion, false},
		{"the plan of another update", func(h *halfFolder) { h.plan(selfupdatewire.Plan{UpdateID: "another", Snapshot: halfSnap}) }, oldVersion, false},
		{"a journal that cannot be read", func(h *halfFolder) { h.write(h.in(selfupdatewire.JournalFile)) }, oldVersion, false},
		{"a journal of another format", func(h *halfFolder) {
			if err := os.WriteFile(h.folder.Path(selfupdatewire.JournalFile), []byte(`{"v":2,"restoreState":"rolling_back"}`), 0o600); err != nil {
				h.t.Fatal(err)
			}
		}, oldVersion, false},
		{"no journal", func(h *halfFolder) { h.remove(h.in(selfupdatewire.JournalFile)) }, oldVersion, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHalfFolder(t)
			c.change(h)
			err := exchange.RefuseHalfRestored(h.dir, c.version)
			if refused := errors.Is(err, exchange.ErrHalfRestored); refused != c.refused || (err != nil) != c.refused {
				t.Errorf("RefuseHalfRestored = %v, want refused %v", err, c.refused)
			}
		})
	}

	t.Run("no update folder, and no data directory", func(t *testing.T) {
		for _, dir := range []string{t.TempDir(), filepath.Join(t.TempDir(), "not-there")} {
			if err := exchange.RefuseHalfRestored(dir, oldVersion); err != nil {
				t.Errorf("RefuseHalfRestored(%s) = %v", dir, err)
			}
			if _, err := os.Stat(filepath.Join(dir, selfupdatewire.Dir)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the look made a folder: %v", err)
			}
		}
	})

	// The refusal is all that a person has: it names the snapshot, and what to do by hand.
	t.Run("what it says", func(t *testing.T) {
		h := newHalfFolder(t)
		err := exchange.RefuseHalfRestored(h.dir, oldVersion)
		if err == nil {
			t.Fatal("not refused")
		}
		text := err.Error()
		for _, want := range []string{
			filepath.Join(h.dir, snapshot), filepath.Join(h.dir, selfupdatewire.DatabaseFile), filepath.Join(h.dir, selfupdatewire.Dir),
			"tierplan-update-helper-" + halfID, "-wal", "move", "docs/upgrade.md",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("the refusal does not name %q: %s", want, text)
			}
		}
		if strings.Contains(text, "docker service") {
			t.Errorf("a plain container's refusal names a service: %s", text)
		}
		h.plan(selfupdatewire.Plan{
			UpdateID: halfID, Snapshot: halfSnap,
			Server: selfupdatewire.Server{Service: &selfupdatewire.Service{Name: "tp_tierplan"}},
		})
		if got := exchange.RefuseHalfRestored(h.dir, oldVersion).Error(); !strings.Contains(got, "docker service scale tp_tierplan=0") {
			t.Errorf("the refusal of a service does not say to scale it to 0: %s", got)
		}
	})
}
