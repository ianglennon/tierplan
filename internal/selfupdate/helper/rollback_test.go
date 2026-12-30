// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func (s *scene) live() string { return filepath.Join(s.dataDir(), selfupdatewire.DatabaseFile) }

func (s *scene) snapshotPath() string {
	return filepath.Join(s.dataDir(), selfupdatewire.BackupsDir, s.plan.Snapshot)
}

func (s *scene) sqlite(path, query string, statements ...string) *sql.DB {
	s.t.Helper()
	dsn, err := store.FileURI(path, query)
	if err != nil {
		s.t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		s.t.Fatal(err)
	}
	for _, statement := range statements {
		if _, err := db.ExecContext(context.Background(), statement); err != nil {
			s.t.Error(err)
		}
	}
	return db
}

// withDatabase gives the data directory a database of schema 1 and the snapshot the plan names, taken as the server
// takes it.
func (s *scene) withDatabase() {
	s.t.Helper()
	db := s.sqlite(s.live(), "", "CREATE TABLE things (name TEXT)", "INSERT INTO things VALUES ('before')", "PRAGMA user_version = 1")
	if err := db.Close(); err != nil {
		s.t.Fatal(err)
	}
	if err := backup.PreUpdateSnapshot(context.Background(), s.dataDir(), s.plan.Snapshot); err != nil {
		s.t.Fatal(err)
	}
}

// wrote changes the database as a later server does, with another schema when schema is set, and leaves a write-ahead
// log and shared memory beside it.
func (s *scene) wrote(schema bool) {
	statements := []string{"INSERT INTO things VALUES ('after')"}
	if schema {
		statements = append(statements, "ALTER TABLE things ADD COLUMN more TEXT", "PRAGMA user_version = 2")
	}
	if err := s.sqlite(s.live(), "", statements...).Close(); err != nil {
		s.t.Error(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.WriteFile(s.live()+suffix, []byte("of the new server"), 0o600); err != nil {
			s.t.Error(err)
		}
	}
}

// database is what the live database holds: its rows and the version of its schema. It is read without making a file.
func (s *scene) database() ([]string, int) {
	s.t.Helper()
	db := s.sqlite(s.live(), "mode=ro&immutable=1")
	defer func() { _ = db.Close() }()
	var version int
	if err := db.QueryRowContext(context.Background(), "PRAGMA user_version").Scan(&version); err != nil {
		s.t.Fatal(err)
	}
	rows, err := db.QueryContext(context.Background(), "SELECT name FROM things")
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			s.t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	return names, version
}

// dataFiles are the database, its write-ahead log and the snapshot as they are, "" for one that is not there.
func (s *scene) dataFiles() [3]string {
	s.t.Helper()
	var out [3]string
	for i, path := range []string{s.live(), s.live() + "-wal", s.snapshotPath()} {
		raw, err := os.ReadFile(path) //nolint:gosec // a file of the test's folder
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !strings.Contains(err.Error(), "is a directory") {
			s.t.Fatal(err)
		}
		out[i] = string(raw)
	}
	return out
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// locked says whether someone holds the data directory's lock.
func (s *scene) locked() bool {
	release, err := datadir.Lock(s.dataDir())
	if errors.Is(err, datadir.ErrLocked) {
		return true
	}
	if err != nil {
		s.t.Error(err)
		return false
	}
	_ = release()
	return false
}

// The writes of the two containers. The new one's ID is the fake's.
func isStart(write string) bool {
	return strings.HasPrefix(write, "POST /containers/") && strings.Contains(write, "/start")
}

func isNewStart(write string) bool { return isStart(write) && !strings.Contains(write, oldID) }

// renamedAway is the rename that makes room for the new container.
func renamedAway(write string) bool {
	return strings.Contains(write, "/rename") && strings.Contains(write, updateID)
}

// failOn has the engine answer 500 to every write whose path is the one asked for.
func failOn(cfg *dockertest.FakeConfig, match func(path string) bool) {
	before := cfg.WriteFault
	cfg.WriteFault = func(method, path string) dockertest.Fault {
		if match(path) {
			return dockertest.FaultStatus(500)
		}
		if before != nil {
			return before(method, path)
		}
		return dockertest.FaultNone
	}
}

func policyOnFailure(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
	cfg.RestartPolicies = map[string]string{oldID: "on-failure"}
	cfg.Containers[0].Inspect.Document.HostConfig.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyOnFailure}
	plan.Server.RestartPolicy = selfupdatewire.RestartPolicy{Name: "on-failure"}
}

// broken is a scene with a database whose update fails for the reason. The database is changed after the snapshot, as
// the old server's stop and the new server's migration change it.
type broken struct {
	*scene
	// started says that the new container was started, and schema that its server changes the schema.
	started, schema bool
	// atStart is called at the first poll after the start of the new container.
	atStart func()
}

var steps = map[selfupdatewire.Reason]selfupdatewire.Step{
	selfupdatewire.ReasonCreateFailed: selfupdatewire.StepCreated, selfupdatewire.ReasonConnectFailed: selfupdatewire.StepConnected,
	selfupdatewire.ReasonConfigDiffers: selfupdatewire.StepCompared, selfupdatewire.ReasonStartFailed: selfupdatewire.StepStarted,
	selfupdatewire.ReasonExited: selfupdatewire.StepObserving, selfupdatewire.ReasonRestarted: selfupdatewire.StepObserving,
	selfupdatewire.ReasonUnhealthy: selfupdatewire.StepObserving, selfupdatewire.ReasonReadyTimeout: selfupdatewire.StepObserving,
}

func newBroken(t *testing.T, reason selfupdatewire.Reason, extra func(*dockertest.FakeConfig, *selfupdatewire.Plan)) *broken {
	t.Helper()
	b := &broken{schema: true}
	b.scene = newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		switch reason {
		case selfupdatewire.ReasonCreateFailed:
			failOn(cfg, func(path string) bool { return strings.HasSuffix(path, "/containers/create") })
		case selfupdatewire.ReasonConnectFailed:
			threeNetworks(cfg, plan)
			failOn(cfg, func(path string) bool { return strings.HasSuffix(path, "/connect") })
		case selfupdatewire.ReasonConfigDiffers:
			onNew(cfg, func(d *container.InspectResponse) { d.HostConfig.Privileged = true })
		case selfupdatewire.ReasonStartFailed:
			failOn(cfg, func(path string) bool {
				return strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/start") && !strings.Contains(path, oldID)
			})
		case selfupdatewire.ReasonExited:
			// With unless-stopped the engine would start it again, which is a restart.
			policyOnFailure(cfg, plan)
		case selfupdatewire.ReasonUnhealthy:
			cfg.ExecResults = func(id string, _ []string) (int, string) {
				if id == oldID {
					return 0, ""
				}
				return 1, ""
			}
		}
		if extra != nil {
			extra(cfg, plan)
		}
	})
	b.onWrite = func(write string) {
		if renamedAway(write) {
			b.wrote(b.schema)
		}
		if isNewStart(write) {
			b.started = true
			b.fake.AppendLogs("tierplan", dockertest.FakeLogLine{Text: "cannot migrate the database"})
			if reason == selfupdatewire.ReasonReadyTimeout {
				if err := os.Remove(b.folder.Path(selfupdatewire.ReadyFile)); err != nil {
					t.Error(err)
				}
			}
		}
	}
	done := false
	b.clock.onPoll = func() {
		if !b.started || done {
			return
		}
		done = true
		if b.atStart != nil {
			b.atStart()
		}
		switch reason {
		case selfupdatewire.ReasonExited:
			// Code 0 stays down under on-failure.
			b.fake.Exit("tierplan", 0)
		case selfupdatewire.ReasonRestarted:
			b.fake.RestartContainer("tierplan")
		}
	}
	b.withDatabase()
	return b
}

// rolledBack runs the update and asks that it ended rolled back for that reason, with the old server on the old data.
func (s *scene) rolledBack(reason selfupdatewire.Reason) selfupdatewire.Result {
	s.t.Helper()
	err := s.run(testsupport.Context(s.t))
	res, there := s.result()
	if err == nil || !there || res.Outcome != selfupdatewire.OutcomeRolledBack || res.By != selfupdatewire.PartyHelper || res.Reason != reason {
		s.t.Fatalf("want rolled_back, %s: %v, result %+v\n%s", reason, err, res, s.logs)
	}
	if res.NothingChanged || !res.DataRestored {
		s.t.Errorf("nothingChanged %v, dataRestored %v", res.NothingChanged, res.DataRestored)
	}
	s.oldIsBack()
	rows, version := s.database()
	if !slices.Equal(rows, []string{"before"}) || version != 1 {
		s.t.Errorf("the database holds %q, schema %d", rows, version)
	}
	for _, gone := range []string{s.live() + "-wal", s.live() + "-shm", s.snapshotPath()} {
		if exists(gone) {
			s.t.Errorf("%s is left", filepath.Base(gone))
		}
	}
	return res
}

// oldIsBack asks that the old container runs under its name with its policy, and that no other has the name.
func (s *scene) oldIsBack() {
	s.t.Helper()
	old := s.inspect(oldID)
	if old.Name != "/tierplan" || !old.State.Running || string(old.HostConfig.RestartPolicy.Name) != s.plan.Server.RestartPolicy.Name {
		s.t.Errorf("the old container: name %s, running %v, policy %s\n%s", old.Name, old.State.Running, old.HostConfig.RestartPolicy.Name, s.logs)
	}
	if named := s.inspect("tierplan"); named.ID != oldID {
		s.t.Errorf("the name is another container's: %s", named.ID[:12])
	}
}

// restoreFailed runs the update and asks that it ended with the old server not started and nothing said to be put back.
func (s *scene) restoreFailed() selfupdatewire.Result {
	s.t.Helper()
	res := s.failed(selfupdatewire.ReasonRestoreFailed)
	if res.DataRestored || res.NothingChanged {
		s.t.Errorf("result %+v", res)
	}
	for _, write := range s.writes() {
		if isStart(write) && strings.Contains(write, oldID) {
			s.t.Error("the old server was started")
		}
	}
	if s.state(oldID) == "running" {
		s.t.Error("the old server runs")
	}
	if logs := s.logs.String(); !strings.Contains(logs, "backups/") || !strings.Contains(logs, "docs/upgrade.md") {
		s.t.Errorf("the log does not say where to go on:\n%s", logs)
	}
	return res
}

func TestRollbackEveryReason(t *testing.T) {
	for reason, step := range steps {
		t.Run(string(reason), func(t *testing.T) {
			b := newBroken(t, reason, nil)
			res := b.rolledBack(reason)
			if res.Step != step || res.From != b.plan.From || res.To != b.plan.To {
				t.Errorf("result %+v", res)
			}
			if reason == selfupdatewire.ReasonExited && (res.ExitCode == nil || *res.ExitCode != 0) {
				t.Errorf("exit code %v", res.ExitCode)
			}
			log, kept, err := b.folder.ReadFailedLog()
			if err != nil {
				t.Fatal(err)
			}
			if step == selfupdatewire.StepObserving && reason != selfupdatewire.ReasonReadyTimeout &&
				!strings.Contains(string(log), "cannot migrate the database") {
				t.Errorf("failed.log %v: %q", kept, log)
			}
			if last := b.writes()[len(b.writes())-1]; last != removeOwn {
				t.Errorf("the helper is not the last to go: %s", last)
			}
			// Which version came back and how the data is, and no snapshot named as a way back (D-57).
			logs := b.logs.String()
			if !strings.Contains(logs, "v0.5.0") || !strings.Contains(logs, "as it was before the update") || strings.Contains(logs, "preupdate-") {
				t.Errorf("the log:\n%s", logs)
			}
		})
	}
}

func TestRollbackSameSchema(t *testing.T) {
	b := newBroken(t, selfupdatewire.ReasonUnhealthy, nil)
	b.schema = false
	b.rolledBack(selfupdatewire.ReasonUnhealthy)
}

func TestRollbackOrder(t *testing.T) {
	b := newBroken(t, selfupdatewire.ReasonUnhealthy, nil)
	// seen is what stands at each write of the engine from the stop of the new server on, and at the look before the
	// files are moved.
	var seen []string
	note := func(what string) {
		rows, _ := b.database()
		outcome := selfupdatewire.Outcome("none")
		if res, there := b.result(); there {
			outcome = res.Outcome
		}
		seen = append(seen, fmt.Sprintf("%s: step %s, locked %v, result %s, log %v, data %s, ready %v", what, b.journal().Step, b.locked(),
			outcome, exists(b.folder.Path(selfupdatewire.FailedLogFile)), rows[len(rows)-1], exists(b.folder.Path(selfupdatewire.ReadyFile))))
	}
	migrate := b.onWrite
	b.onWrite = func(write string) {
		migrate(write)
		if step := b.journal().Step; step != "" && slices.Index(backSteps, step) >= 0 {
			method, path, _ := strings.Cut(write, " ")
			path, query, _ := strings.Cut(path, "?")
			if strings.Contains(query, "v=1") || strings.Contains(query, "force=1") && !strings.Contains(path, helperID) {
				t.Errorf("a removal asks too much: %s", write)
			}
			switch {
			case strings.Contains(path, helperID):
				note(method + " helper")
			case strings.Contains(path, oldID):
				note(method + " old " + path[strings.LastIndex(path, "/")+1:])
			default:
				note(method + " new " + path[strings.LastIndex(path, "/")+1:])
			}
		}
	}
	looked := false
	b.beforeLook = func() {
		if !looked && b.journal().Step == selfupdatewire.StepDBRestored && b.locked() {
			looked = true
			if b.state(oldID) == "running" || b.inspect("tierplan-"+updateID).ID != oldID {
				t.Error("the old server runs, or lost its marked name")
			}
			if _, err := b.client.ContainerInspectFull(context.Background(), "tierplan"); err == nil {
				t.Error("the new container is still there when the files are moved")
			}
			note("before the files")
		}
	}
	b.rolledBack(selfupdatewire.ReasonUnhealthy)

	newID := b.journal().NewContainerID[:12]
	want := []string{
		"POST new update: step new_removed, locked false, result none, log true, data after, ready true",
		"POST new stop: step new_removed, locked false, result none, log true, data after, ready true",
		"DELETE new " + newID + ": step new_removed, locked false, result none, log true, data after, ready true",
		"before the files: step db_restored, locked true, result none, log true, data after, ready true",
		"POST old rename: step old_renamed, locked false, result rolled_back, log true, data before, ready true",
		"POST old update: step old_policy, locked false, result rolled_back, log true, data before, ready true",
		"POST old start: step old_started, locked false, result rolled_back, log true, data before, ready false",
		"DELETE helper: step old_watched, locked false, result rolled_back, log true, data before, ready false",
	}
	if len(seen) > 2 {
		// The new container's ID in the path is as long as the engine made it.
		seen[2] = strings.Replace(seen[2], b.journal().NewContainerID, newID, 1)
	}
	if !slices.Equal(seen, want) {
		t.Errorf("seen:\n%s\nwant:\n%s", strings.Join(seen, "\n"), strings.Join(want, "\n"))
	}
}

var backSteps = []selfupdatewire.Step{
	selfupdatewire.StepLogsSaved, selfupdatewire.StepNewRemoved, selfupdatewire.StepDBRestored, selfupdatewire.StepOldRenamed,
	selfupdatewire.StepOldPolicy, selfupdatewire.StepOldStarted, selfupdatewire.StepOldWatched,
}

func TestRollbackNeedsTheLock(t *testing.T) {
	t.Run("another holds it", func(t *testing.T) {
		b := newBroken(t, selfupdatewire.ReasonConfigDiffers, nil)
		release, err := datadir.Lock(b.dataDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = release() }()
		var before [3]string
		migrate := b.onWrite
		b.onWrite = func(write string) {
			migrate(write)
			if renamedAway(write) {
				before = b.dataFiles()
			}
		}
		b.restoreFailed()
		if b.dataFiles() != before || before[2] == "" {
			t.Error("a file was touched without the lock")
		}
		if waited := b.clock.Now().Sub(sceneStart); waited < lockLimit || waited > lockLimit+10*time.Second {
			t.Errorf("waited %s", waited)
		}
	})
	t.Run("it is let go while the helper waits", func(t *testing.T) {
		b := newBroken(t, selfupdatewire.ReasonConfigDiffers, nil)
		release, err := datadir.Lock(b.dataDir())
		if err != nil {
			t.Fatal(err)
		}
		polls := 0
		b.clock.onPoll = func() {
			if b.journal().Step == selfupdatewire.StepDBRestored {
				if polls++; polls == 10 {
					_ = release()
				}
			}
		}
		b.rolledBack(selfupdatewire.ReasonConfigDiffers)
		if polls < 10 {
			t.Errorf("%d polls", polls)
		}
	})
}

func TestRollbackWhileTheNewServerStillRuns(t *testing.T) {
	stops := 0
	b := newBroken(t, selfupdatewire.ReasonUnhealthy, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		failOn(cfg, func(path string) bool {
			if strings.HasSuffix(path, "/stop") && !strings.Contains(path, oldID) {
				stops++
				return true
			}
			return false
		})
	})
	var before [3]string
	b.atStart = func() { before = b.dataFiles() }
	b.restoreFailed()
	if b.dataFiles() != before || before[2] == "" {
		t.Error("a file was touched while the new server runs")
	}
	if b.state("tierplan") != "running" || stops != tidyTries {
		t.Errorf("the new server %s after %d stops", b.state("tierplan"), stops)
	}
}

func TestRollbackRestoreFails(t *testing.T) {
	for name, c := range map[string]struct {
		plan   func(*selfupdatewire.Plan)
		damage func(*broken)
		// untouched says that the database, its log and the snapshot are as the failure found them.
		untouched bool
	}{
		"the snapshot is gone": {nil, func(b *broken) {
			if err := os.Remove(b.snapshotPath()); err != nil {
				b.t.Error(err)
			}
		}, true},
		// An empty name would have PutBack remove the database.
		"the plan names no snapshot": {func(p *selfupdatewire.Plan) { p.Snapshot = "" }, nil, true},
		"the database cannot be removed": {nil, func(b *broken) {
			if err := errors.Join(os.Remove(b.live()+"-wal"), os.MkdirAll(filepath.Join(b.live()+"-wal", "x"), 0o700)); err != nil {
				b.t.Error(err)
			}
		}, true},
		"the snapshot cannot be moved": {nil, func(b *broken) {
			if err := os.Chmod(filepath.Dir(b.snapshotPath()), 0o500); err != nil { //nolint:gosec // a directory needs its search bit
				b.t.Error(err)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if !c.untouched && os.Geteuid() == 0 {
				t.Skip("root may write into a directory without its write bit")
			}
			var name string
			b := newBroken(t, selfupdatewire.ReasonConfigDiffers, nil)
			name = b.plan.Snapshot
			if c.plan != nil {
				c.plan(&b.plan)
				if err := b.folder.WritePlan(b.plan); err != nil {
					t.Fatal(err)
				}
				b.plan.Snapshot = name
			}
			t.Cleanup(func() { _ = os.Chmod(filepath.Dir(b.snapshotPath()), 0o700) }) //nolint:gosec // back as it was
			var before [3]string
			migrate := b.onWrite
			b.onWrite = func(write string) {
				migrate(write)
				if renamedAway(write) {
					if c.damage != nil {
						c.damage(b)
					}
					before = b.dataFiles()
				}
			}
			res := b.restoreFailed()
			if res.Step != selfupdatewire.StepDBRestored {
				t.Errorf("step %s", res.Step)
			}
			if got := b.dataFiles(); c.untouched && got != before {
				t.Error("the data is not as the failure found it")
			} else if !c.untouched && (got[0] != "" || got[2] == "") {
				// Half-restored: no database, and the snapshot still where it was.
				t.Errorf("the database is there %v, the snapshot %v", got[0] != "", got[2] != "")
			}
			if exists(b.folder.Path(selfupdatewire.RolledBackFile)) {
				t.Error("the version is on the list of those that were rolled back")
			}
		})
	}
}

func TestRollbackStopFailed(t *testing.T) {
	for name, c := range map[string]struct {
		fault func(method, path string, updates *int) dockertest.Fault
		step  selfupdatewire.Step
		verbs []string
		// kept says that the policy stays off, because the engine refuses to set it.
		kept bool
	}{
		"the engine refuses the stop": {
			func(_, path string, _ *int) dockertest.Fault {
				if strings.HasSuffix(path, "/stop") {
					return dockertest.FaultStatus(500)
				}
				return dockertest.FaultNone
			}, selfupdatewire.StepStopped, []string{"update", "stop", "stop", "stop", "stop", "stop", "update", "remove helper"}, false,
		},
		"the engine refuses to take the policy": {
			func(_, path string, updates *int) dockertest.Fault {
				if strings.HasSuffix(path, "/update") {
					*updates++
					return dockertest.FaultStatus(500)
				}
				return dockertest.FaultNone
			}, selfupdatewire.StepRestartOff, []string{"update", "update", "update", "update", "update", "remove helper"}, false,
		},
		"the engine refuses to give the policy back": {
			func(_, path string, updates *int) dockertest.Fault {
				if strings.HasSuffix(path, "/update") {
					if *updates++; *updates > 1 {
						return dockertest.FaultStatus(500)
					}
				}
				if strings.HasSuffix(path, "/stop") {
					return dockertest.FaultStatus(500)
				}
				return dockertest.FaultNone
			}, selfupdatewire.StepStopped, nil, true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			updates := 0
			s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
				cfg.WriteFault = func(method, path string) dockertest.Fault { return c.fault(method, path, &updates) }
			})
			s.withDatabase()
			before := s.dataFiles()
			res := s.failed(selfupdatewire.ReasonStopFailed)
			if res.Step != c.step || res.NothingChanged == c.kept || res.DataRestored {
				t.Errorf("result %+v", res)
			}
			if s.state(oldID) != "running" {
				t.Errorf("the old server is %s", s.state(oldID))
			}
			if s.dataFiles() != before {
				t.Error("a file of the data was touched")
			}
			policy := string(s.inspect(oldID).HostConfig.RestartPolicy.Name)
			switch {
			case c.kept:
				if !strings.Contains(s.logs.String(), "docker update --restart=unless-stopped "+oldID) {
					t.Errorf("the log has no command:\n%s", s.logs)
				}
			case policy != "unless-stopped":
				t.Errorf("policy %s", policy)
			case !slices.Equal(s.verbs(), c.verbs):
				t.Errorf("writes %q, want %q", s.verbs(), c.verbs)
			}
		})
	}
}

// The engine stopped the server and its answer did not arrive: the server is stopped, so the update goes on (D-22).
func TestRollbackStopAnswerLost(t *testing.T) {
	s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		cfg.WriteFault = func(_, path string) dockertest.Fault {
			if strings.HasSuffix(path, "/stop") {
				return dockertest.FaultAfter
			}
			return dockertest.FaultNone
		}
	})
	s.updated()
	if got, want := s.verbs(), []string{"update", "stop", "rename", "create", "start", "remove container", "remove helper"}; !slices.Equal(got, want) {
		t.Errorf("writes %q, want %q", got, want)
	}
}

// unhealthyBoth is a scene in which no health command succeeds: the new server's, and then the old one's.
func unhealthyBoth(t *testing.T) *broken {
	t.Helper()
	return newBroken(t, selfupdatewire.ReasonUnhealthy, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		cfg.ExecResults = func(string, []string) (int, string) { return 1, "" }
	})
}

// whenOldRuns calls do at every poll after the old server was started again.
func (b *broken) whenOldRuns(do func()) {
	before := b.clock.onPoll
	b.clock.onPoll = func() {
		before()
		if b.journal().Step == selfupdatewire.StepOldWatched {
			do()
		}
	}
}

func TestRollbackOldUnhealthy(t *testing.T) {
	// ends runs the update and asks that it ended with the old server running and not good.
	ends := func(t *testing.T, b *broken) {
		t.Helper()
		var started, ended time.Time
		var atRemoval selfupdatewire.Result
		migrate := b.onWrite
		b.onWrite = func(write string) {
			migrate(write)
			if isStart(write) && strings.Contains(write, oldID) {
				started = b.clock.Now()
			}
			if write == removeOwn {
				atRemoval, _ = b.result()
				ended = b.clock.Now()
			}
		}
		res := b.failed(selfupdatewire.ReasonOldUnhealthy)
		if !res.DataRestored || res.NothingChanged || res.Step != selfupdatewire.StepOldWatched || !res.DeliveredAt.IsZero() {
			t.Errorf("result %+v", res)
		}
		if atRemoval.Outcome != selfupdatewire.OutcomeFailed {
			t.Errorf("the second result is written after the helper is gone: %s", atRemoval.Outcome)
		}
		if waited := ended.Sub(started); waited < oldLimit || waited > oldLimit+10*time.Second {
			t.Errorf("waited %s", waited)
		}
		b.oldIsBack()
		if rows, version := b.database(); !slices.Equal(rows, []string{"before"}) || version != 1 {
			t.Errorf("the database holds %q, schema %d", rows, version)
		}
		logs := b.logs.String()
		if !strings.Contains(logs, "live database") || strings.Contains(logs, "preupdate-") {
			t.Errorf("the log:\n%s", logs)
		}
		if got := b.verbs(); got[len(got)-2] != "start" || got[len(got)-1] != "remove helper" {
			t.Errorf("something more was tried: %q", got)
		}
		list, _, err := b.folder.ReadRolledBack()
		if err != nil || len(list.Versions) != 1 {
			t.Errorf("rolled back %+v, %v", list, err)
		}
	}
	// delivered marks the result as the server does once it has told it.
	delivered := func(b *broken) {
		res, there := b.result()
		if there && res.Outcome == selfupdatewire.OutcomeRolledBack && res.DeliveredAt.IsZero() {
			res.DeliveredAt = b.clock.Now()
			if err := b.folder.WriteResult(res); err != nil {
				b.t.Error(err)
			}
		}
	}
	t.Run("it does not answer", func(t *testing.T) {
		b := unhealthyBoth(t)
		b.whenOldRuns(func() { delivered(b) })
		ends(t, b)
	})
	t.Run("what was written before does not count", func(t *testing.T) {
		b := unhealthyBoth(t)
		written := false
		before := b.onWrite
		b.onWrite = func(write string) {
			before(write)
			// Written before the old server is started again, so it is what an earlier one wrote.
			if strings.Contains(write, oldID+"/rename") && !renamedAway(write) {
				written = true
				old := selfupdatewire.Ready{UpdateID: updateID, ContainerID: oldID, Version: b.plan.From.Version, At: sceneStart}
				if err := b.folder.WriteReady(old); err != nil {
					t.Error(err)
				}
			}
		}
		ends(t, b)
		if !written {
			t.Error("nothing was written before the old server's start")
		}
	})
	t.Run("the server's mark crosses the second result", func(t *testing.T) {
		b := unhealthyBoth(t)
		var first selfupdatewire.Result
		crossed := false
		b.whenOldRuns(func() {
			switch res, _ := b.result(); {
			case res.Outcome == selfupdatewire.OutcomeRolledBack:
				first = res
			case !crossed:
				crossed = true
				first.DeliveredAt = b.clock.Now()
				if err := b.folder.WriteResult(first); err != nil {
					t.Error(err)
				}
			}
		})
		ends(t, b)
		if !crossed {
			t.Error("the helper did not look again")
		}
	})
	t.Run("ready.json is enough", func(t *testing.T) {
		b := unhealthyBoth(t)
		b.whenOldRuns(func() {
			ready := selfupdatewire.Ready{UpdateID: updateID, ContainerID: oldID[:12], Version: b.plan.From.Version, At: b.clock.Now()}
			if err := b.folder.WriteReady(ready); err != nil {
				t.Error(err)
			}
		})
		b.rolledBack(selfupdatewire.ReasonUnhealthy)
		if waited := b.clock.Now().Sub(sceneStart); waited > time.Minute {
			t.Errorf("the run took %s", waited)
		}
	})
}

// A new container that cannot be removed stays, stopped. The engine may start a stopped container by its policy when it
// restarts, and then two servers would run for one data directory.
func TestRollbackNewCannotBeRemoved(t *testing.T) {
	for _, policy := range []string{"always", "on-failure", "unless-stopped"} {
		t.Run(policy, func(t *testing.T) {
			b := newBroken(t, selfupdatewire.ReasonUnhealthy, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
				withPolicy(policy)(cfg, plan)
				cfg.WriteFault = func(method, path string) dockertest.Fault {
					if method == "DELETE" && !strings.Contains(path, helperID) {
						return dockertest.FaultStatus(500)
					}
					return dockertest.FaultNone
				}
			})
			res := b.failed(selfupdatewire.ReasonStateChanged)
			if !res.DataRestored {
				t.Errorf("result %+v", res)
			}
			made := b.inspect("tierplan")
			if made.ID == oldID || made.State.Running {
				t.Fatalf("the new container is not left: %s, running %v", made.ID[:12], made.State.Running)
			}
			if left := made.HostConfig.RestartPolicy.Name; left != container.RestartPolicyDisabled {
				t.Errorf("the new container is left with the policy %s", left)
			}
			b.fake.RestartEngine()
			if b.state(made.ID) == "running" || b.state(oldID) != "running" {
				t.Errorf("after a restart of the engine the new server is %s, the old one %s", b.state(made.ID), b.state(oldID))
			}
		})
	}
}

func TestRollbackOldGone(t *testing.T) {
	gone := func(t *testing.T, b *broken) {
		t.Helper()
		res := b.failed(selfupdatewire.ReasonStateChanged)
		if res.DataRestored || res.NothingChanged {
			t.Errorf("result %+v", res)
		}
		for _, write := range b.writes() {
			if renamedAway(write) {
				continue
			}
			if strings.Contains(write, "/rename") || isStart(write) && strings.Contains(write, oldID) {
				t.Errorf("the helper went on: %s", write)
			}
		}
	}
	t.Run("removed during the probation", func(t *testing.T) {
		b := newBroken(t, selfupdatewire.ReasonReadyTimeout, nil)
		var before [3]string
		b.atStart = func() {
			before = b.dataFiles()
			b.fake.Remove(oldID)
		}
		gone(t, b)
		if b.dataFiles() != before || before[2] == "" {
			t.Error("a file was touched")
		}
		made := b.inspect("tierplan")
		if made.State.Running || made.HostConfig.RestartPolicy.Name != container.RestartPolicyDisabled {
			t.Errorf("the new container: running %v, policy %s", made.State.Running, made.HostConfig.RestartPolicy.Name)
		}
	})
	t.Run("removed before the new container is made", func(t *testing.T) {
		b := newBroken(t, selfupdatewire.ReasonCreateFailed, nil)
		polls := 0
		b.beforeLook = func() {
			if b.journal().Step == selfupdatewire.StepRenamed && polls == 0 {
				polls++
				b.fake.Remove(oldID)
			}
		}
		gone(t, b)
		if !exists(b.snapshotPath()) {
			t.Error("the snapshot was moved")
		}
	})
}

func TestRollbackAfterTheUpdateWasEnded(t *testing.T) {
	for name, c := range map[string]struct {
		arrange func(b *broken, end func())
		// newState is what is left of the new server.
		newState string
	}{
		"before the stop of the new server": {func(b *broken, end func()) {
			b.beforeLook = func() {
				if b.journal().Step == selfupdatewire.StepNewRemoved {
					end()
				}
			}
		}, "running"},
		"with the stop already sent": {func(b *broken, end func()) {
			before := b.onWrite
			b.onWrite = func(write string) {
				before(write)
				if strings.Contains(write, "/stop") && !strings.Contains(write, oldID) {
					end()
				}
			}
		}, "running"},
		"between the lock and the first file": {func(b *broken, end func()) {
			b.beforeLook = func() {
				if b.journal().Step == selfupdatewire.StepDBRestored && b.locked() {
					end()
				}
			}
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBroken(t, selfupdatewire.ReasonUnhealthy, nil)
			var before [3]string
			var sent []string
			ended := false
			c.arrange(b, func() {
				if ended {
					return
				}
				ended = true
				before, sent = b.dataFiles(), b.writes()
				othersEnd["the server's result"](b.scene)
			})
			if err := b.run(testsupport.Context(t)); err != nil {
				t.Fatalf("%v\n%s", err, b.logs)
			}
			if !ended {
				t.Fatalf("the moment never came\n%s", b.logs)
			}
			if b.dataFiles() != before || before[2] == "" || before[1] == "" {
				t.Error("the data is not byte for byte as it was")
			}
			if exists(b.folder.Path(selfupdatewire.RolledBackFile)) {
				t.Error("rolled-back.json has an entry")
			}
			if res, _ := b.result(); res.By != selfupdatewire.PartyServer {
				t.Errorf("result %+v", res)
			}
			after := b.writes()[len(sent):]
			for _, write := range after {
				if write != removeOwn && !strings.Contains(write, "/stop") && !isStart(write) {
					t.Errorf("after the end: %s", write)
				}
			}
			if len(after) == 0 || after[len(after)-1] != removeOwn {
				t.Errorf("the helper did not remove itself: %q", after)
			}
			if got := b.state("tierplan"); got != c.newState {
				t.Errorf("the new server is %q, want %q", got, c.newState)
			}
		})
	}
}

func TestRollbackRecordsTheVersion(t *testing.T) {
	digest := "sha256:" + strings.Repeat("b", 64)
	withDigest := func(_ *dockertest.FakeConfig, plan *selfupdatewire.Plan) { plan.To.Digest = digest }
	entry := func(i int) selfupdatewire.RolledBackVersion {
		return selfupdatewire.RolledBackVersion{Version: fmt.Sprintf("v0.4.%d", i), At: sceneStart, Reason: selfupdatewire.ReasonExited}
	}
	t.Run("one entry, the earlier ones kept", func(t *testing.T) {
		b := newBroken(t, selfupdatewire.ReasonUnhealthy, withDigest)
		earlier := selfupdatewire.RolledBack{UpdateID: "0199b7c2-9999-7000-8000-000000000009"}
		for i := range 20 {
			earlier.Versions = append(earlier.Versions, entry(i))
		}
		if err := b.folder.WriteRolledBack(earlier); err != nil {
			t.Fatal(err)
		}
		b.rolledBack(selfupdatewire.ReasonUnhealthy)
		list, _, err := b.folder.ReadRolledBack()
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Versions) != 20 || list.UpdateID != updateID || list.Versions[0] != entry(1) {
			t.Fatalf("%d entries, of %s, the first %+v", len(list.Versions), list.UpdateID, list.Versions[0])
		}
		got := list.Versions[19]
		if got.Version != "v0.5.1" || got.Digest != digest || got.Reason != selfupdatewire.ReasonUnhealthy || got.At.Before(sceneStart) {
			t.Errorf("entry %+v", got)
		}
		// A second look at the same attempt adds nothing.
		r := &run{Options: b.options(), plan: b.plan}
		r.recordRolledBack(selfupdatewire.ReasonUnhealthy)
		if again, _, _ := b.folder.ReadRolledBack(); !slices.Equal(again.Versions, list.Versions) {
			t.Errorf("the attempt is on the list twice")
		}
	})
	t.Run("a list that cannot be read is begun again", func(t *testing.T) {
		b := newBroken(t, selfupdatewire.ReasonUnhealthy, withDigest)
		b.put(selfupdatewire.RolledBackFile, []byte("{"))
		b.rolledBack(selfupdatewire.ReasonUnhealthy)
		if list, _, err := b.folder.ReadRolledBack(); err != nil || len(list.Versions) != 1 {
			t.Errorf("%+v, %v", list, err)
		}
	})
}

func TestRollbackCancelled(t *testing.T) {
	t.Run("a call that is out is finished, and nothing follows", func(t *testing.T) {
		b := newBroken(t, selfupdatewire.ReasonUnhealthy, nil)
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		defer cancel()
		var sent []string
		before := b.onWrite
		b.onWrite = func(write string) {
			before(write)
			if strings.Contains(write, "/stop") && !strings.Contains(write, oldID) {
				cancel()
				sent = b.writes()
			}
		}
		if err := b.run(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("%v\n%s", err, b.logs)
		}
		if got := b.writes(); !slices.Equal(got, sent) {
			t.Errorf("went on: %q", got[len(sent):])
		}
		if b.state("tierplan") != "exited" {
			t.Errorf("the stop was cut off: %s", b.state("tierplan"))
		}
		if _, there := b.result(); there || b.journal().Step != selfupdatewire.StepNewRemoved {
			t.Errorf("a result, or step %s", b.journal().Step)
		}
	})
	t.Run("the files and the result go together", func(t *testing.T) {
		b := newBroken(t, selfupdatewire.ReasonUnhealthy, nil)
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		defer cancel()
		b.beforeLook = func() {
			if b.journal().Step == selfupdatewire.StepDBRestored && b.locked() {
				cancel()
			}
		}
		if err := b.run(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("%v\n%s", err, b.logs)
		}
		rows, _ := b.database()
		res, there := b.result()
		if !slices.Equal(rows, []string{"before"}) || !there || res.Outcome != selfupdatewire.OutcomeRolledBack {
			t.Errorf("database %q, result %+v", rows, res)
		}
		if b.state(oldID) == "running" || b.locked() {
			t.Errorf("the old server %s, locked %v", b.state(oldID), b.locked())
		}
	})
}

// blockJournal makes every write of the journal fail, as a full disk does, until the returned function is called.
func (s *scene) blockJournal() (free func()) {
	path := s.folder.Path(selfupdatewire.JournalFile)
	if err := errors.Join(os.Remove(path), os.MkdirAll(filepath.Join(path, "full"), 0o700)); err != nil {
		s.t.Error(err)
	}
	return func() {
		if err := os.RemoveAll(path); err != nil {
			s.t.Error(err)
		}
	}
}

func TestRollbackFullDisk(t *testing.T) {
	for name, freed := range map[string]bool{"the removal frees room": true, "nothing frees room": false} {
		t.Run(name, func(t *testing.T) {
			var b *broken
			var free func()
			b = newBroken(t, selfupdatewire.ReasonUnhealthy, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
				health := cfg.ExecResults
				cfg.ExecResults = func(id string, cmd []string) (int, string) {
					if id != oldID && free == nil {
						free = b.blockJournal()
					}
					return health(id, cmd)
				}
			})
			before := b.onWrite
			b.onWrite = func(write string) {
				before(write)
				if freed && strings.HasPrefix(write, "DELETE ") && !strings.Contains(write, helperID) {
					free()
				}
			}
			var files [3]string
			b.atStart = func() { files = b.dataFiles() }
			if freed {
				b.rolledBack(selfupdatewire.ReasonUnhealthy)
				return
			}
			b.restoreFailed()
			if b.dataFiles() != files || files[2] == "" {
				t.Error("a file was moved although the journal cannot be written")
			}
			if b.state("tierplan") != "" {
				t.Errorf("the new container was not removed first: %s", b.state("tierplan"))
			}
		})
	}
}

// reserve is the size of the helper's reserve, -1 when there is none.
func (s *scene) reserve() int {
	raw, err := os.ReadFile(s.folder.Path(exchange.ReserveFile))
	if err != nil {
		return -1
	}
	if len(bytes.Trim(raw, "\x00")) == 0 {
		s.t.Error("the reserve holds nothing")
	}
	return len(raw)
}

func TestRollbackReserve(t *testing.T) {
	for name, reason := range map[string]selfupdatewire.Reason{"a good update": "", "a rollback": selfupdatewire.ReasonUnhealthy} {
		t.Run(name, func(t *testing.T) {
			b := newBroken(t, reason, nil)
			held, back := -1, -2
			before := b.onWrite
			b.onWrite = func(write string) {
				before(write)
				if renamedAway(write) {
					held = b.reserve()
				}
				if strings.Contains(write, "/stop") && !strings.Contains(write, oldID) {
					back = b.reserve()
				}
			}
			_ = b.run(testsupport.Context(t))
			if held != 1<<20 {
				t.Errorf("%d bytes held before the new server", held)
			}
			if reason != "" && back != -1 {
				t.Errorf("%d bytes held during the way back", back)
			}
			if b.reserve() != -1 {
				t.Errorf("the reserve is left after the end")
			}
		})
	}
	t.Run("a server has ended the update", func(t *testing.T) {
		s := newScene(t, nil)
		ended := false
		s.onWrite = func(write string) {
			if renamedAway(write) {
				ended = true
				othersEnd["the server's result"](s)
			}
		}
		if err := s.run(testsupport.Context(t)); err != nil || !ended {
			t.Fatalf("%v\n%s", err, s.logs)
		}
		if s.reserve() != -1 {
			t.Error("the reserve is left after the end")
		}
	})
}

// The file part of the way back is one function, which the container path and the service path both run through (D-57).
// The database is touched only after the caller's condition, that no server runs, has held twice: before the lock is
// taken, and once more with the lock held, right before the first file is moved.
func TestPutFilesBackAsksFirst(t *testing.T) {
	// asked is one ask of the condition: whether the lock was held then, and the step the journal said.
	type asked struct {
		locked bool
		step   selfupdatewire.Step
	}
	for name, c := range map[string]struct {
		// fails is the ask at which the condition no longer holds, 0 for none.
		fails int
		asks  []asked
	}{
		"it holds":         {asks: []asked{{false, selfupdatewire.StepDBRestored}, {true, selfupdatewire.StepDBRestored}}},
		"it does not hold": {fails: 1, asks: []asked{{false, selfupdatewire.StepDBRestored}}},
		"it no longer holds with the lock held": {
			fails: 2, asks: []asked{{false, selfupdatewire.StepDBRestored}, {true, selfupdatewire.StepDBRestored}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, nil)
			s.withDatabase()
			s.wrote(true)
			before := s.dataFiles()
			o := s.options()
			o.Timing = o.Timing.withDefaults()
			r := &run{Options: o, plan: s.plan}
			still := errors.New("a server runs")
			var seen []asked
			stopped := func(context.Context) error {
				seen = append(seen, asked{s.locked(), s.journal().Step})
				if len(seen) == c.fails {
					return still
				}
				return nil
			}
			f := failure{step: selfupdatewire.StepObserving, reason: selfupdatewire.ReasonUnhealthy, cause: errors.New("unwell")}

			release, res, written, err := r.putFilesBack(testsupport.Context(t), f, stopped)
			if !slices.Equal(seen, c.asks) {
				t.Errorf("asked %v, want %v", seen, c.asks)
			}
			if c.fails != 0 {
				if !errors.Is(err, still) || written {
					t.Errorf("err %v, written %t", err, written)
				}
				if s.dataFiles() != before || before[2] == "" {
					t.Error("a file was touched although the condition did not hold")
				}
				if _, there := s.result(); there {
					t.Error("a result")
				}
				if s.locked() {
					t.Error("the lock is still held")
				}
				return
			}
			if err != nil || !written {
				t.Fatalf("err %v, written %t\n%s", err, written, s.logs)
			}
			if rows, version := s.database(); !slices.Equal(rows, []string{"before"}) || version != 1 {
				t.Errorf("the database holds %q, schema %d", rows, version)
			}
			stands, there := s.result()
			if !there || stands.Outcome != selfupdatewire.OutcomeRolledBack || !stands.DataRestored || res.Outcome != stands.Outcome ||
				res.Step != f.step || res.Reason != f.reason {
				t.Errorf("result %+v, answered %+v", stands, res)
			}
			// The lock is the caller's to let go, right before it starts the old server.
			if !s.locked() {
				t.Error("the lock was let go")
			}
			if err := release(); err != nil || s.locked() {
				t.Errorf("release: %v", err)
			}
		})
	}
}
