// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

var (
	removeOld = "DELETE /containers/" + oldID
	liveData  = "the database of the new server"
)

// dataDir is the data directory that the scene's exchange folder is in.
func (s *scene) dataDir() string {
	return filepath.Dir(filepath.Dir(s.folder.Path(selfupdatewire.PlanFile)))
}

// otherFiles are what lies beside the snapshots from before an update and is no business of the helper's.
var otherFiles = []string{"notes.txt", "prerestore-20260101T000000Z.db", "tierplan-20260101T000000Z.db"}

// withData puts a database into the data directory, five snapshots from before an update, the last of them this one's,
// and other files. It returns the snapshots, the oldest first.
func (s *scene) withData() []string {
	s.t.Helper()
	var snapshots []string
	for i := range 5 {
		snapshots = append(snapshots, backup.PreUpdateName("v0.4."+string(rune('0'+i)), sceneStart.Add(time.Duration(i-4)*time.Hour)))
	}
	dir := filepath.Join(s.dataDir(), selfupdatewire.BackupsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.t.Fatal(err)
	}
	for _, name := range append(slices.Clone(snapshots), otherFiles...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			s.t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(s.dataDir(), selfupdatewire.DatabaseFile), []byte(liveData), 0o600); err != nil {
		s.t.Fatal(err)
	}
	return snapshots
}

func (s *scene) backups() []string {
	s.t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.dataDir(), selfupdatewire.BackupsDir))
	if err != nil {
		s.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// kept is what is left of the backups after a good update: the newest three snapshots and everything else.
func kept(snapshots []string) []string {
	out := append(slices.Clone(snapshots[2:]), otherFiles...)
	slices.Sort(out)
	return out
}

func (s *scene) rawResult() string {
	s.t.Helper()
	raw, err := os.ReadFile(s.folder.Path(selfupdatewire.ResultFile))
	if err != nil {
		s.t.Fatal(err)
	}
	return string(raw)
}

// count is how often the run sent that write, whatever its query.
func (s *scene) count(write string) int {
	n := 0
	for _, w := range s.writes() {
		if path, _, _ := strings.Cut(w, "?"); path == write {
			n++
		}
	}
	return n
}

func TestFinishOrder(t *testing.T) {
	s := newScene(t, func(_ *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		plan.From.Digest, plan.To.Digest = "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
		plan.JobID, plan.Actor = "0199b7c2-4444-7000-8000-000000000004", selfupdatewire.Actor{ID: "u1", Name: "admin"}
	})
	var atRemoval []selfupdatewire.Result
	s.onWrite = func(write string) {
		if strings.HasPrefix(write, "DELETE ") {
			res, _ := s.result()
			atRemoval = append(atRemoval, res)
		}
	}
	s.updated()
	if len(atRemoval) != 2 {
		t.Fatalf("%d removals: %q", len(atRemoval), s.writes())
	}
	got := atRemoval[0]
	if got.FinishedAt.Before(sceneStart.Add(Soak)) || got.FinishedAt.After(s.clock.Now()) {
		t.Errorf("finished at %s", got.FinishedAt)
	}
	got.FinishedAt = time.Time{}
	want := selfupdatewire.Result{
		V: 1, UpdateID: updateID, Outcome: selfupdatewire.OutcomeUpdated, By: selfupdatewire.PartyHelper, Step: selfupdatewire.StepUpdated,
		From: s.plan.From, To: s.plan.To, JobID: s.plan.JobID, Actor: s.plan.Actor, StartedAt: s.plan.CreatedAt,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("result at the first removal\n %+v\nwant\n %+v", got, want)
	}
}

func TestFinishTidies(t *testing.T) {
	s := newScene(t, nil)
	snapshots := s.withData()
	var atEnd []string
	s.onWrite = func(write string) {
		if write == removeOwn {
			atEnd = s.backups()
		}
	}
	s.updated()

	got := s.writes()
	if got[len(got)-1] != removeOwn || s.count(removeOld) != 1 || !slices.Contains(got, removeOld) {
		t.Errorf("writes %q, want the old container removed without its volumes and the helper last", got)
	}
	for _, w := range got {
		if strings.Contains(w, "v=1") || strings.Contains(w, "/volumes") || strings.Contains(w, "/images") {
			t.Errorf("%s", w)
		}
	}
	if s.state(oldID) != "" || s.state(helperID) != "" {
		t.Errorf("left: old %q, helper %q", s.state(oldID), s.state(helperID))
	}
	if _, _, err := s.client.ImageDetail(testsupport.Context(t), oldImageID); err != nil {
		t.Errorf("the old image: %v", err)
	}
	if want := kept(snapshots); !slices.Equal(atEnd, want) {
		t.Errorf("backups as the helper removes itself %q, want %q", atEnd, want)
	}
	if got := s.journal(); got.Step != selfupdatewire.StepUpdated {
		t.Errorf("journal %+v", got)
	}
}

// died is what the helper panics with where a test has it die.
const died = "the helper died"

// die runs the helper and says whether a test's hook ended it in the middle.
func (s *scene) die(ctx context.Context) (dead bool, err error) {
	defer func() {
		if v := recover(); v != nil {
			if v != died {
				panic(v)
			}
			dead = true
		}
	}()
	return false, s.run(ctx)
}

// From the result updated on, people work with the new version and its database has moved on: whatever fails then, and
// wherever the helper dies, it never goes back (D-34).
func TestFinishNeverGoesBack(t *testing.T) {
	type faults struct{ removal, pruning bool }
	for name, f := range map[string]faults{
		"nothing fails": {}, "the removal fails": {removal: true}, "the pruning fails": {pruning: true},
		"both fail": {removal: true, pruning: true},
	} {
		// How many times a removal or a pruning is looked at before it, or before the next thing: each try is one.
		tries := map[bool]int{false: 1, true: tidyTries}
		points := map[string]int{
			"and it lives": -1, "and it dies before the removal": 0, "and it dies before the pruning": tries[f.removal],
			"and it dies before it removes itself": -1,
		}
		if f.removal {
			points["and it dies between two removals"] = 2
		}
		if f.pruning {
			points["and it dies between two prunings"] = tries[f.removal] + 2
		}
		for point, at := range points {
			t.Run(name+" "+point, func(t *testing.T) {
				selfFails := point == "and it dies before it removes itself"
				s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
					cfg.WriteFault = func(method, path string) dockertest.Fault {
						if method == "DELETE" && (f.removal && strings.HasSuffix(path, oldID) || selfFails && strings.HasSuffix(path, helperID)) {
							return dockertest.FaultStatus(500)
						}
						return dockertest.FaultNone
					}
				})
				snapshots := s.withData()
				if f.pruning {
					// A file where the folder of the snapshots should be cannot be read as one.
					dir := filepath.Join(s.dataDir(), selfupdatewire.BackupsDir)
					if err := os.RemoveAll(dir); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(dir, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				looks := 0
				s.beforeLook = func() {
					if _, there := s.result(); !there {
						return
					}
					if looks == at {
						at = -1
						panic(died)
					}
					looks++
				}

				dead, err := s.die(testsupport.Context(t))
				wantDead := strings.Contains(point, "dies") && !selfFails
				if dead != wantDead || (err != nil) != selfFails {
					t.Fatalf("died %v, err %v\n%s", dead, err, s.logs)
				}
				result := s.rawResult()
				if !dead && f.removal && s.count(removeOld) != tidyTries {
					t.Errorf("%d removals, want %d", s.count(removeOld), tidyTries)
				}
				if dead || selfFails {
					// The engine starts it again: it goes on with the tidying.
					s.beforeLook, selfFails = nil, false
					if err := s.run(testsupport.Context(t)); err != nil {
						t.Fatalf("%v\n%s", err, s.logs)
					}
				}

				if res, _ := s.result(); res.Outcome != selfupdatewire.OutcomeUpdated || s.rawResult() != result {
					t.Errorf("the result changed: %s, was %s", s.rawResult(), result)
				}
				assertOnlyRemovalsAfterTheStart(t, s)
				wantOld := ""
				if f.removal {
					wantOld = "exited"
				}
				if got := s.state(oldID); got != wantOld || s.state(helperID) != "" {
					t.Errorf("old container %q, want %q; helper %q", got, wantOld, s.state(helperID))
				}
				if raw, err := os.ReadFile(filepath.Join(s.dataDir(), selfupdatewire.DatabaseFile)); err != nil || string(raw) != liveData {
					t.Errorf("the database: %q, %v", raw, err)
				}
				if !f.pruning && !slices.Equal(s.backups(), kept(snapshots)) {
					t.Errorf("backups %q", s.backups())
				}
				if s.journal().Step != selfupdatewire.StepUpdated || s.journal().NewContainerID == "" {
					t.Errorf("journal %+v", s.journal())
				}
				if f.removal && !strings.Contains(s.logs.String(), "the old container could not be removed") {
					t.Errorf("not logged:\n%s", s.logs)
				}
				if f.pruning && !strings.Contains(s.logs.String(), "older snapshots could not be removed") {
					t.Errorf("not logged:\n%s", s.logs)
				}
			})
		}
	}
}

// assertOnlyRemovalsAfterTheStart asks that once the new server was started, nothing but removals changed the engine.
func assertOnlyRemovalsAfterTheStart(t *testing.T, s *scene) {
	t.Helper()
	started := false
	for _, w := range s.writes() {
		switch {
		case isCheck(w), strings.HasPrefix(w, "DELETE /containers/"):
		case strings.HasSuffix(w, "/start") && !strings.Contains(w, oldID) && !started:
			started = true
		case started:
			t.Errorf("after the new server was started: %s", w)
		}
	}
}

func TestFinishOldAlreadyGone(t *testing.T) {
	s := newScene(t, nil)
	s.withData()
	gone := false
	s.clock.onPoll = func() {
		if !gone {
			gone = true
			s.fake.Remove(oldID)
		}
	}
	s.updated()
	if !gone || s.count(removeOld) != 1 || s.state(helperID) != "" {
		t.Errorf("gone %v, writes %q", gone, s.writes())
	}
	if strings.Contains(s.logs.String(), "could not be removed") {
		t.Errorf("a container that is gone is no failure:\n%s", s.logs)
	}
}

func TestFinishAfterTheUpdateWasEnded(t *testing.T) {
	end := othersEnd["the server's result"]
	for name, arrange := range map[string]func(*scene){
		"before the helper looks": func(s *scene) {
			ended := false
			s.beforeLook = func() {
				if !ended && s.journal().Step == selfupdatewire.StepUpdated {
					ended = true
					end(s)
				}
			}
		},
		"in the moment of its own": func(s *scene) { s.beforeResult = func() { end(s) } },
		"before the helper is started again": func(s *scene) {
			if _, err := s.folder.Claim(selfupdatewire.Claim{UpdateID: updateID, By: selfupdatewire.PartyHelper}); err != nil {
				s.t.Fatal(err)
			}
			end(s)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, nil)
			s.withData()
			arrange(s)
			before := s.backups()
			if err := s.run(testsupport.Context(t)); err != nil {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			res, there := s.result()
			if !there || res.By != selfupdatewire.PartyServer || res.Outcome != selfupdatewire.OutcomeFailed {
				t.Errorf("the result: %+v", res)
			}
			got := s.writes()
			if got[len(got)-1] != removeOwn || s.state(helperID) != "" {
				t.Errorf("the helper is left: %q", got)
			}
			for i, w := range got[:len(got)-1] {
				if strings.HasPrefix(w, "DELETE ") {
					t.Errorf("removed %q", w)
				}
				if strings.Contains(w, "/stop") && i > 1 {
					t.Errorf("stopped %q", w)
				}
			}
			if after := s.backups(); !slices.Equal(after, before) {
				t.Errorf("backups %q, were %q", after, before)
			}
		})
	}
}

// A service has no old container for the helper to remove: swarm removes that of the old task. The rest is tidied as
// after the update of a plain container.
func TestServiceFinish(t *testing.T) {
	s := newServiceScene(t, nil)
	dir := filepath.Join(s.dataDir(), selfupdatewire.BackupsDir)
	var older []string
	for i := range 4 {
		older = append(older, backup.PreUpdateName("v0.4."+string(rune('0'+i)), sceneStart.Add(time.Duration(i-5)*time.Hour)))
	}
	for _, name := range append(slices.Clone(older), otherFiles...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s.updated()

	var removals []string
	for _, w := range s.writes() {
		if strings.HasPrefix(w, "DELETE ") {
			removals = append(removals, w)
		}
	}
	if !slices.Equal(removals, []string{removeOwn}) {
		t.Errorf("removals %q, want only the helper's own", removals)
	}
	if w := s.writes(); w[len(w)-1] != removeOwn {
		t.Errorf("the helper is not removed last: %q", last(w))
	}
	want := append([]string{older[2], older[3], filepath.Base(s.plan.Snapshot)}, otherFiles...)
	slices.Sort(want)
	if got := s.backups(); !slices.Equal(got, want) {
		t.Errorf("backups %q, want %q", got, want)
	}
}
