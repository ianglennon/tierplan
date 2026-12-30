// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package launch

import (
	"encoding/json"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

var (
	oldID    = strings.Repeat("ab", 32)
	newID    = strings.Repeat("ef", 32)
	helperID = strings.Repeat("cd", 32)
	// looksToLost and looksToRestart are how many looks after the first it takes.
	looksToLost    = int(LostAfter / SuperviseEvery)
	looksToRestart = int(BeatLimit / SuperviseEvery)
)

// walkClock is a clock a test moves, but for the waits of the code under test: each is over at once and the clock moves
// by it.
type walkClock struct {
	*acmetest.Clock
	waits  int
	onWait func(n int)
}

func (c *walkClock) After(d time.Duration) <-chan time.Time {
	ch := c.Quiet().After(d)
	c.waits++
	if c.onWait != nil {
		c.onWait(c.waits)
	}
	c.Advance(d)
	return ch
}

type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// entries are the log lines whose message starts with msg.
func (l *logBuffer) entries(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.Lines(l.String()) {
		entry := map[string]any{}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if text, _ := entry["msg"].(string); strings.HasPrefix(text, msg) {
			out = append(out, entry)
		}
	}
	return out
}

// superScene is a server that waits for a helper.
type superScene struct {
	*launchScene
	t      *testing.T
	folder *exchange.Folder
	clock  *walkClock
	logs   *logBuffer
	sup    *Supervisor
}

// oldServer is the server's container before the update, under the name and in the state given.
func oldServer(name, state string) dockertest.FakeContainer {
	return dockertest.FakeContainer{
		ID: oldID, Names: []string{"/" + name}, Image: "registry.example/tierplan:0.5.0", ImageID: oldImageID, State: state,
		Inspect: dockertest.FakeInspect{ImageID: oldImageID},
	}
}

func newServer(state string) dockertest.FakeContainer {
	return dockertest.FakeContainer{
		ID: newID, Names: []string{"/tierplan"}, Image: "registry.example/tierplan:0.5.1", ImageID: newImageID, State: state,
		Inspect: dockertest.FakeInspect{ImageID: newImageID},
	}
}

func helperIn(state string) dockertest.FakeContainer {
	return helperContainer(state, oldImageID, helperLabels())
}

// newSuperScene makes the scene, with a server that runs in the old container, and writes the plan.
func newSuperScene(t *testing.T, change func(*dockertest.FakeConfig), containers ...dockertest.FakeContainer) *superScene {
	t.Helper()
	s := &superScene{
		launchScene: newLaunchScene(t, change, containers...), t: t, folder: exchange.Open(t.TempDir()),
		clock: &walkClock{Clock: acmetest.NewClock(created)}, logs: &logBuffer{},
	}
	s.self.ID = s.plan.Server.ContainerID
	if err := s.folder.WritePlan(s.plan); err != nil {
		t.Fatal(err)
	}
	s.sup = s.supervisor()
	return s
}

func (s *superScene) supervisor() *Supervisor {
	return &Supervisor{
		Engine: s.client, Folder: s.folder, Plan: s.plan, Self: s.self, Clock: s.clock,
		Log: slog.New(slog.NewJSONHandler(s.logs, nil)),
	}
}

// check looks once and fails the test on an error.
func (s *superScene) check() {
	s.t.Helper()
	if err := s.sup.Check(testsupport.Context(s.t)); err != nil {
		s.t.Fatal(err)
	}
}

// look lets the time between two looks pass and looks, whatever comes of it.
func (s *superScene) look() {
	s.clock.Advance(SuperviseEvery)
	_ = s.sup.Check(testsupport.Context(s.t))
}

// journal writes where the helper stands, with beat as its last sign.
func (s *superScene) journal(step selfupdatewire.Step, newContainer string, beat time.Time) {
	s.t.Helper()
	j := selfupdatewire.Journal{UpdateID: s.plan.UpdateID, Step: step, NewContainerID: newContainer, BeatAt: beat}
	if err := s.folder.WriteJournal(j); err != nil {
		s.t.Fatal(err)
	}
}

func (s *superScene) wantWrites(want ...string) {
	s.t.Helper()
	if got := s.fake.Writes(); !slices.Equal(got, want) {
		s.t.Errorf("the writes are %q, want %q", got, want)
	}
}

func (s *superScene) result() (selfupdatewire.Result, bool) {
	s.t.Helper()
	res, there, err := s.folder.ReadResult()
	if err != nil {
		s.t.Fatal(err)
	}
	return res, there
}

var (
	startHelper   = "POST /containers/" + helperID + "/start"
	restartHelper = "POST /containers/" + helperID + "/restart"
)

func TestSuperviseStarts(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"exited", "created"} {
		t.Run(state, func(t *testing.T) {
			s := newSuperScene(t, nil, oldServer("tierplan", "running"), helperIn(state))
			s.check()
			s.wantWrites(startHelper)
			s.look()
			s.wantWrites(startHelper)
		})
	}
}

func TestSuperviseMakes(t *testing.T) {
	t.Parallel()
	s := newSuperScene(t, nil, oldServer("tierplan", "running"))
	s.check()
	creates := s.fake.ContainerCreates()
	if len(creates) != 1 || creates[0].Name != helperName || creates[0].Config.Image != oldImageID {
		t.Fatalf("the creates are %+v, want the helper from the old image", creates)
	}
	s.wantWrites("POST /containers/create?name="+helperName, "POST /containers/"+creates[0].ID+"/start")
}

func TestSuperviseRestarts(t *testing.T) {
	t.Parallel()
	t.Run("one that stands still", func(t *testing.T) {
		s := newSuperScene(t, nil, oldServer("tierplan", "running"), helperIn("running"))
		s.journal(selfupdatewire.StepStopped, "", created)
		s.check()
		for range looksToRestart - 1 {
			s.look()
		}
		s.wantWrites()
		s.look()
		s.wantWrites(restartHelper)
		// It gets the same time again.
		for range looksToRestart - 1 {
			s.look()
		}
		s.wantWrites(restartHelper)
		s.look()
		s.wantWrites(restartHelper, restartHelper)
	})
	t.Run("one that beats is left alone, with a clock an hour off", func(t *testing.T) {
		s := newSuperScene(t, nil, oldServer("tierplan", "running"), helperIn("running"))
		beat := created.Add(-time.Hour)
		s.journal(selfupdatewire.StepStopped, "", beat)
		s.check()
		for range 30 {
			beat = beat.Add(SuperviseEvery)
			s.journal(selfupdatewire.StepStopped, "", beat)
			s.look()
		}
		s.wantWrites()
	})
	t.Run("a clock that is set is not 60 seconds of looking", func(t *testing.T) {
		s := newSuperScene(t, nil, oldServer("tierplan", "running"), helperIn("running"))
		s.journal(selfupdatewire.StepStopped, "", created)
		s.check()
		s.clock.Advance(time.Hour)
		s.check()
		s.wantWrites()
	})
}

func TestSuperviseLeavesAStranger(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]dockertest.FakeContainer{
		"another image": helperContainer("exited", newImageID, helperLabels()),
		"no label":      helperContainer("running", oldImageID, nil),
	} {
		t.Run(name, func(t *testing.T) {
			s := newSuperScene(t, nil, oldServer("tierplan", "running"), c)
			s.check()
			for range looksToLost {
				s.look()
			}
			s.wantWrites()
			if n := len(s.logs.entries(t, "a container with the update helper's name")); n != 1 {
				t.Errorf("logged %d times, want once: %s", n, s.logs)
			}
			if !s.sup.Lost() {
				t.Error("the helper cannot be brought back, so it is lost")
			}
		})
	}
}

func TestSuperviseStopsWithAResult(t *testing.T) {
	t.Parallel()
	s := newSuperScene(t, nil, oldServer("tierplan", "running"))
	if _, err := s.folder.WriteFirstResult(selfupdatewire.Result{UpdateID: updateID, Outcome: selfupdatewire.OutcomeUpdated, By: selfupdatewire.PartyHelper}); err != nil {
		t.Fatal(err)
	}
	s.check()
	for range looksToLost {
		s.look()
	}
	s.wantWrites()
	if s.sup.Lost() {
		t.Error("an update that has a result has no lost helper")
	}
}

func TestSuperviseLost(t *testing.T) {
	t.Parallel()
	refusing := func(cfg *dockertest.FakeConfig) {
		cfg.WriteFault = func(_, path string) dockertest.Fault {
			if path == "/containers/create" {
				return dockertest.FaultStatus(500)
			}
			return dockertest.FaultNone
		}
	}
	// lostAfter looks until the helper is lost and says after how many looks that was.
	lostAfter := func(s *superScene) int {
		for n := range 3 * looksToLost {
			if s.sup.Lost() {
				return n
			}
			s.look()
		}
		return -1
	}
	want := func(t *testing.T, got, n int) {
		t.Helper()
		if got != n {
			t.Errorf("lost after %d more looks, want %d", got, n)
		}
	}

	t.Run("an engine that refuses the create", func(t *testing.T) {
		s := newSuperScene(t, refusing, oldServer("tierplan", "running"))
		if s.sup.Lost() {
			t.Error("lost before the first look")
		}
		if err := s.sup.Check(testsupport.Context(t)); err == nil {
			t.Error("a refused create is no error")
		}
		want(t, lostAfter(s), looksToLost)
	})
	t.Run("no socket", func(t *testing.T) {
		s := newSuperScene(t, nil, oldServer("tierplan", "running"))
		s.sup.Plan.Server.SocketPath += ".gone"
		_ = s.sup.Check(testsupport.Context(t))
		want(t, lostAfter(s), looksToLost)
		s.wantWrites()
	})
	t.Run("an engine that does not answer", func(t *testing.T) {
		s := newSuperScene(t, nil, oldServer("tierplan", "running"))
		s.fake.Stop()
		_ = s.sup.Check(testsupport.Context(t))
		want(t, lostAfter(s), looksToLost)
	})
	t.Run("one beat starts the time again", func(t *testing.T) {
		s := newSuperScene(t, refusing, oldServer("tierplan", "running"))
		_ = s.sup.Check(testsupport.Context(t))
		for range looksToLost / 2 {
			s.look()
		}
		s.journal(selfupdatewire.StepStopped, "", created.Add(time.Minute))
		s.look()
		want(t, lostAfter(s), looksToLost)
	})
	t.Run("so does a new server's first look", func(t *testing.T) {
		s := newSuperScene(t, refusing, oldServer("tierplan", "running"))
		s.journal(selfupdatewire.StepStopped, "", created.Add(-time.Hour))
		_ = s.sup.Check(testsupport.Context(t))
		for range looksToLost - 1 {
			s.look()
		}
		s.sup = s.supervisor()
		_ = s.sup.Check(testsupport.Context(t))
		want(t, lostAfter(s), looksToLost)
	})
	t.Run("a clock that is set, or a host that slept", func(t *testing.T) {
		s := newSuperScene(t, refusing, oldServer("tierplan", "running"))
		_ = s.sup.Check(testsupport.Context(t))
		s.clock.Advance(24 * time.Hour)
		_ = s.sup.Check(testsupport.Context(t))
		if s.sup.Lost() {
			t.Error("a jump of the clock made the helper lost")
		}
	})
	t.Run("a helper that beats during a call of 20 minutes", func(t *testing.T) {
		s := newSuperScene(t, nil, oldServer("tierplan", "running"), helperIn("running"))
		beat := created
		s.journal(selfupdatewire.StepCreated, "", beat)
		s.check()
		for range 2 * looksToLost {
			beat = beat.Add(SuperviseEvery)
			s.journal(selfupdatewire.StepCreated, "", beat)
			s.look()
			if s.sup.Lost() {
				t.Fatal("a helper that beats is lost")
			}
		}
		s.clock.Advance(20 * time.Minute)
		s.journal(selfupdatewire.StepCreated, "", beat.Add(20*time.Minute))
		s.check()
		if s.sup.Lost() {
			t.Error("a helper that beat while the server did not look is lost")
		}
		s.wantWrites()
	})
	t.Run("a helper that can be started and never gives a sign", func(t *testing.T) {
		s := newSuperScene(t, nil, oldServer("tierplan", "running"), helperIn("exited"))
		s.check()
		n := 0
		for ; n < 3*looksToLost && !s.sup.Lost(); n++ {
			// It ends at once each time it is started.
			s.fake.Exit(helperName, 1)
			s.look()
		}
		want(t, n, looksToLost)
		if starts := len(s.fake.Writes()); starts < 2 {
			t.Errorf("started %d times, want it started again and again", starts)
		}
	})
}

// A helper that lives waits beside a file it cannot read and gives its signs, so it is never lost. A person has to be told
// (B-IN-04).
func TestSuperviseTellsOfAFileThatStaysUnreadable(t *testing.T) {
	t.Parallel()
	for _, name := range []string{selfupdatewire.ResultFile, selfupdatewire.ClaimFile} {
		t.Run(name, func(t *testing.T) {
			s := newSuperScene(t, nil, oldServer("tierplan", "running"), helperIn("running"))
			beats := 0
			look := func(n int) {
				for range n {
					beats++
					s.journal(selfupdatewire.StepStopped, "", created.Add(time.Duration(beats)*time.Second))
					s.look()
				}
			}
			told := func() []map[string]any { return s.logs.entries(t, "a file of the update cannot be read") }
			damage := func() {
				if err := os.WriteFile(s.folder.Path(name), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			look(1)
			damage()
			look(looksToLost - 1)
			if got := told(); len(got) != 0 {
				t.Fatalf("told before LostAfter: %v", got)
			}
			// A file that can be read again starts the time again.
			if err := os.Remove(s.folder.Path(name)); err != nil {
				t.Fatal(err)
			}
			look(1)
			damage()
			look(looksToLost - 1)
			if got := told(); len(got) != 0 {
				t.Fatalf("the time did not start again: %v", got)
			}
			look(3)
			got := told()
			if len(got) != 1 || got[0]["level"] != "ERROR" || got[0]["file"] != s.folder.Path(name) || got[0]["guide"] != guide {
				t.Errorf("told %v, want one error with the file and the guide", got)
			}
			if s.sup.Lost() {
				t.Error("the helper gives signs and counts as lost")
			}
			s.wantWrites()
		})
	}
}

// Two servers that look at the same time make one container: the engine gives a name once.
func TestSuperviseAtOnce(t *testing.T) {
	t.Parallel()
	ctx := testsupport.Context(t)
	held, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	creates := 0
	s := newSuperScene(t, func(cfg *dockertest.FakeConfig) {
		cfg.WriteFault = func(_, path string) dockertest.Fault {
			if path != "/containers/create" {
				return dockertest.FaultNone
			}
			mu.Lock()
			creates++
			first := creates == 1
			mu.Unlock()
			if first {
				close(held)
				<-release
			}
			return dockertest.FaultNone
		}
	}, oldServer("tierplan", "running"))

	other := s.supervisor()
	done := make(chan error, 1)
	go func() { done <- s.sup.Check(ctx) }()
	// Both have found no helper: the first is in its create, the second makes it.
	testsupport.Await(t, "the first create", held)
	err := other.Check(ctx)
	close(release)
	if first := testsupport.Await(t, "the first look", done); first != nil || err != nil {
		t.Errorf("the looks end with %v and %v, want no error", first, err)
	}
	if n := len(s.fake.ContainerCreates()); n != 1 {
		t.Errorf("%d containers were made, want 1", n)
	}
}

// lostScene is a scene whose supervisor has looked once: the journal stands at step, and the helper has beaten at
// created.
func lostScene(t *testing.T, step selfupdatewire.Step, newContainer string, change func(*dockertest.FakeConfig), containers ...dockertest.FakeContainer) *superScene {
	t.Helper()
	s := newSuperScene(t, change, containers...)
	s.journal(step, newContainer, created)
	_ = s.sup.Check(testsupport.Context(t))
	return s
}

func endLost(t *testing.T, s *superScene) selfupdatewire.Result {
	t.Helper()
	res, err := s.sup.EndLost(testsupport.Context(t))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestEndLost(t *testing.T) {
	t.Parallel()
	t.Run("the server's result", func(t *testing.T) {
		s := lostScene(t, selfupdatewire.StepStopped, "", nil, oldServer("tierplan", "exited"))
		s.clock.Advance(time.Minute)
		res := endLost(t, s)
		want := selfupdatewire.Result{
			V: 1, UpdateID: updateID, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyServer,
			Step: selfupdatewire.StepStopped, Reason: selfupdatewire.ReasonStateChanged, From: s.plan.From, To: s.plan.To,
			NothingChanged: false, DataRestored: false, JobID: s.plan.JobID, Actor: s.plan.Actor, StartedAt: created,
			FinishedAt: created.Add(time.Minute),
		}
		same(t, "the result", res, want)
		stored, there := s.result()
		if !there {
			t.Fatal("no result")
		}
		same(t, "result.json", stored, want)
		if s.sup.Lost() {
			t.Error("an update that has ended has no lost helper")
		}
		// It stops, removes, renames and starts nothing but the helper that it looked after.
		for _, w := range s.fake.Writes() {
			if strings.Contains(w, "/stop") || strings.Contains(w, "DELETE ") || strings.Contains(w, "/rename") || strings.Contains(w, oldID+"/start") {
				t.Errorf("EndLost made the write %s", w)
			}
		}
	})
	t.Run("the helper wrote one in the same moment", func(t *testing.T) {
		s := lostScene(t, selfupdatewire.StepUpdated, newID, nil, oldServer("tierplan-"+updateID, "exited"), newServer("running"))
		theirs := selfupdatewire.Result{UpdateID: updateID, Outcome: selfupdatewire.OutcomeUpdated, By: selfupdatewire.PartyHelper, FinishedAt: created}
		if won, err := s.folder.WriteFirstResult(theirs); err != nil || !won {
			t.Fatal(won, err)
		}
		res := endLost(t, s)
		if res.By != selfupdatewire.PartyHelper || res.Outcome != selfupdatewire.OutcomeUpdated {
			t.Errorf("EndLost returns %s by %s, want the helper's result", res.Outcome, res.By)
		}
		if stored, _ := s.result(); stored.By != selfupdatewire.PartyHelper {
			t.Error("the helper's result was replaced")
		}
	})
	t.Run("a result of another update", func(t *testing.T) {
		s := lostScene(t, selfupdatewire.StepStopped, "", nil, oldServer("tierplan", "exited"))
		if _, err := s.folder.WriteFirstResult(selfupdatewire.Result{UpdateID: "another", By: selfupdatewire.PartyHelper}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.sup.EndLost(testsupport.Context(t)); err == nil {
			t.Error("another update's result was taken for this one's")
		}
	})
}

func TestEndLostBeatAfterTheResult(t *testing.T) {
	t.Parallel()
	quiet := int(BeatLimit / SuperviseEvery)
	// scene has a helper that has given a sign since the last look.
	scene := func(t *testing.T) *superScene {
		t.Helper()
		s := lostScene(t, selfupdatewire.StepStopped, "", nil, oldServer("tierplan", "running"), helperIn("running"))
		s.journal(selfupdatewire.StepStopped, "", created.Add(time.Second))
		return s
	}
	t.Run("no sign: nothing to wait for", func(t *testing.T) {
		s := lostScene(t, selfupdatewire.StepStopped, "", nil, oldServer("tierplan", "running"), helperIn("running"))
		endLost(t, s)
		if s.clock.waits != 0 {
			t.Errorf("waited %d times", s.clock.waits)
		}
	})
	t.Run("until the helper does not run any more", func(t *testing.T) {
		s := scene(t)
		s.clock.onWait = func(n int) {
			if _, there := s.result(); !there {
				t.Error("waiting before the result is written")
			}
			if len(s.fake.ContainerUpdates()) != 0 {
				t.Error("the policy was given back while the helper may still take it")
			}
			if n == 3 {
				s.fake.Exit(helperName, 0)
			}
		}
		endLost(t, s)
		if s.clock.waits != 3 {
			t.Errorf("waited %d times, want 3", s.clock.waits)
		}
	})
	t.Run("until 60 seconds of looking bring no further beat", func(t *testing.T) {
		s := scene(t)
		endLost(t, s)
		if s.clock.waits != quiet {
			t.Errorf("waited %d times, want %d", s.clock.waits, quiet)
		}
	})
	t.Run("a helper that goes on beating is waited for", func(t *testing.T) {
		s := scene(t)
		s.clock.onWait = func(n int) {
			if n <= 10 {
				s.journal(selfupdatewire.StepStopped, "", created.Add(time.Duration(n)*time.Minute))
			}
		}
		endLost(t, s)
		if want := 10 + quiet; s.clock.waits != want {
			t.Errorf("waited %d times, want %d", s.clock.waits, want)
		}
	})
}

func TestEndLostNamesWhatIsLeft(t *testing.T) {
	t.Parallel()
	marked := "tierplan-" + updateID
	type left struct{ id, name, state string }
	none := left{"", "", "not there"}
	helperStands := left{helperID, helperName, "stopped"}
	// The helper of these scenes stands and cannot be started.
	stuck := func(cfg *dockertest.FakeConfig) {
		cfg.WriteFault = func(_, path string) dockertest.Fault {
			if path != "/containers/"+oldID+"/update" {
				return dockertest.FaultStatus(500)
			}
			return dockertest.FaultNone
		}
	}
	cases := map[string]struct {
		step       selfupdatewire.Step
		newID      string
		containers []dockertest.FakeContainer
		old, new   left
		helper     left
	}{
		"before the stop": {
			step: selfupdatewire.StepRestartOff, containers: []dockertest.FakeContainer{oldServer("tierplan", "running"), helperIn("exited")},
			old: left{oldID, "tierplan", "running"}, new: none, helper: helperStands,
		},
		"after the stop": {
			step: selfupdatewire.StepStopped, containers: []dockertest.FakeContainer{oldServer("tierplan", "exited"), helperIn("exited")},
			old: left{oldID, "tierplan", "stopped"}, new: none, helper: helperStands,
		},
		"after the rename": {
			step: selfupdatewire.StepRenamed, containers: []dockertest.FakeContainer{oldServer(marked, "exited")},
			old: left{oldID, marked, "stopped"}, new: none, helper: none,
		},
		"after the create, before its ID was written down": {
			step: selfupdatewire.StepCreated, containers: []dockertest.FakeContainer{oldServer(marked, "exited"), newServer("created"), helperIn("exited")},
			old: left{oldID, marked, "stopped"}, new: left{newID, "tierplan", "stopped"}, helper: helperStands,
		},
		"after the create": {
			step: selfupdatewire.StepConnected, newID: newID, containers: []dockertest.FakeContainer{oldServer(marked, "exited"), newServer("created")},
			old: left{oldID, marked, "stopped"}, new: left{newID, "tierplan", "stopped"}, helper: none,
		},
		"after the start": {
			step: selfupdatewire.StepStarted, newID: newID, containers: []dockertest.FakeContainer{oldServer(marked, "exited"), newServer("running")},
			old: left{oldID, marked, "stopped"}, new: left{newID, "tierplan", "running"}, helper: none,
		},
		"in the way back": {
			step: selfupdatewire.StepOldRenamed, newID: newID, containers: []dockertest.FakeContainer{oldServer("tierplan", "exited"), helperIn("exited")},
			old: left{oldID, "tierplan", "stopped"}, new: left{newID, "", "not there"}, helper: helperStands,
		},
	}
	entry := func(t *testing.T, s *superScene) map[string]any {
		t.Helper()
		found := s.logs.entries(t, "the update helper is lost")
		if len(found) != 1 {
			t.Fatalf("%d entries of the lost helper: %s", len(found), s.logs)
		}
		if strings.Contains(s.logs.String(), "canary") {
			t.Error("the log holds a value of the environment")
		}
		if got := found[0]["snapshot"]; got != "backups/"+s.plan.Snapshot {
			t.Errorf("the snapshot is %v", got)
		}
		if got, _ := found[0]["guide"].(string); !strings.Contains(got, "docs/upgrade.md") || !strings.Contains(got, "If a one-click update does not finish") {
			t.Errorf("the guide is %q", got)
		}
		return found[0]
	}
	container := func(e map[string]any, key string) left {
		g, _ := e[key].(map[string]any)
		id, _ := g["id"].(string)
		name, _ := g["name"].(string)
		state, _ := g["state"].(string)
		return left{id, name, state}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := lostScene(t, tc.step, tc.newID, stuck, tc.containers...)
			endLost(t, s)
			e := entry(t, s)
			for key, want := range map[string]left{"old_container": tc.old, "new_container": tc.new, "helper_container": tc.helper} {
				if got := container(e, key); got != want {
					t.Errorf("%s is %+v, want %+v", key, got, want)
				}
			}
		})
	}
	t.Run("what the helper wrote down while it was waited for", func(t *testing.T) {
		s := lostScene(t, selfupdatewire.StepRenamed, "", stuck, oldServer("tierplan", "exited"), helperIn("running"))
		s.journal(selfupdatewire.StepRenamed, "", created.Add(time.Second))
		// While it is waited for, the helper records a new container that is gone again by the time of the look.
		s.clock.onWait = func(n int) {
			if n == 1 {
				s.journal(selfupdatewire.StepNewRemoved, newID, created.Add(2*time.Second))
			}
		}
		endLost(t, s)
		if got, want := container(entry(t, s), "new_container"), (left{newID, "", "not there"}); got != want {
			t.Errorf("new_container is %+v, want %+v", got, want)
		}
	})
	t.Run("an engine that does not answer", func(t *testing.T) {
		s := lostScene(t, selfupdatewire.StepConnected, newID, stuck, oldServer(marked, "exited"), newServer("created"))
		s.fake.Stop()
		endLost(t, s)
		e := entry(t, s)
		const unseen = "nobody looked: the engine did not answer"
		for key, want := range map[string]left{
			"old_container": {oldID, marked, unseen}, "new_container": {newID, "tierplan", unseen},
			"helper_container": {"", helperName, unseen},
		} {
			if got := container(e, key); got != want {
				t.Errorf("%s is %+v, want %+v", key, got, want)
			}
		}
	})
}

func TestEndLostGivesThePolicyBack(t *testing.T) {
	t.Parallel()
	updates := func(s *superScene) []string {
		var out []string
		for _, u := range s.fake.ContainerUpdates() {
			p := u.Config.RestartPolicy
			out = append(out, u.ID+" "+string(p.Name)+" "+strconv.Itoa(p.MaximumRetryCount))
		}
		return out
	}
	scene := func(t *testing.T, policy selfupdatewire.RestartPolicy, change func(*dockertest.FakeConfig)) *superScene {
		t.Helper()
		s := newSuperScene(t, change, oldServer("tierplan", "running"), helperIn("running"))
		s.plan.Server.RestartPolicy = policy
		s.sup.Plan = s.plan
		s.journal(selfupdatewire.StepStopped, "", created)
		s.check()
		return s
	}
	unlessStopped := selfupdatewire.RestartPolicy{Name: "unless-stopped"}

	t.Run("to the old container it runs in", func(t *testing.T) {
		s := scene(t, unlessStopped, nil)
		endLost(t, s)
		if got, want := updates(s), []string{oldID + " unless-stopped 0"}; !slices.Equal(got, want) {
			t.Errorf("the updates are %q, want %q", got, want)
		}
	})
	t.Run("with its retries", func(t *testing.T) {
		s := scene(t, selfupdatewire.RestartPolicy{Name: "on-failure", MaximumRetryCount: 3}, nil)
		endLost(t, s)
		if got, want := updates(s), []string{oldID + " on-failure 3"}; !slices.Equal(got, want) {
			t.Errorf("the updates are %q, want %q", got, want)
		}
	})
	t.Run("also beside a result of the helper", func(t *testing.T) {
		s := scene(t, unlessStopped, nil)
		if _, err := s.folder.WriteFirstResult(selfupdatewire.Result{UpdateID: updateID, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyHelper}); err != nil {
			t.Fatal(err)
		}
		endLost(t, s)
		if len(updates(s)) != 1 {
			t.Errorf("the updates are %q", updates(s))
		}
	})
	// On the way back the helper takes the policy of the new container before it stops it.
	t.Run("to the new container it runs in", func(t *testing.T) {
		s := scene(t, unlessStopped, func(cfg *dockertest.FakeConfig) { cfg.Containers = append(cfg.Containers, newServer("running")) })
		s.sup.Self = container.InspectResponse{ID: newID, Config: s.self.Config, HostConfig: s.self.HostConfig, Mounts: s.self.Mounts}
		s.journal(selfupdatewire.StepNewRemoved, newID, created)
		endLost(t, s)
		if got, want := updates(s), []string{newID + " unless-stopped 0"}; !slices.Equal(got, want) {
			t.Errorf("the updates are %q, want %q", got, want)
		}
	})
	t.Run("not by a server the helper did not make", func(t *testing.T) {
		s := scene(t, unlessStopped, nil)
		s.sup.Self = container.InspectResponse{ID: newID, Config: s.self.Config, HostConfig: s.self.HostConfig, Mounts: s.self.Mounts}
		endLost(t, s)
		if got := updates(s); got != nil {
			t.Errorf("the updates are %q, want none", got)
		}
	})
	t.Run("an engine that refuses", func(t *testing.T) {
		s := scene(t, selfupdatewire.RestartPolicy{Name: "on-failure", MaximumRetryCount: 3}, func(cfg *dockertest.FakeConfig) {
			cfg.WriteFault = func(_, path string) dockertest.Fault {
				if strings.HasSuffix(path, "/update") {
					return dockertest.FaultStatus(500)
				}
				return dockertest.FaultNone
			}
		})
		endLost(t, s)
		if want := `"command":"docker update --restart=on-failure:3 ` + oldID + `"`; !strings.Contains(s.logs.String(), want) {
			t.Errorf("the log does not hold %s: %s", want, s.logs)
		}
	})
}

const (
	serviceID   = "svc1abcdefghijklmnopqrstu"
	serviceName = "tp_tierplan"
)

// taskContainerID is the container of the task that waits, which the plan does not know: swarm made it after the plan
// was written.
var taskContainerID = strings.Repeat("7a", 32)

// ofAService makes the plan one of a service: the server it names is the task that ran when the plan was written.
func ofAService(p *selfupdatewire.Plan) {
	p.Server.Name = serviceName + ".1.q8r4k2m6n0p1"
	p.Server.Service = &selfupdatewire.Service{
		ID: serviceID, Name: serviceName, NodeID: "node-a", Image: "registry.example/tierplan:0.5.0", Replicas: 1, DataSource: "data",
	}
}

// swarmWith is the engine of a manager whose TierPlan service stands at image with replicas.
func swarmWith(image string, replicas uint64) func(*dockertest.FakeConfig) {
	return func(cfg *dockertest.FakeConfig) {
		cfg.SwarmState, cfg.SwarmControl, cfg.SwarmNodeID = "active", true, "node-a"
		cfg.TasksFollowWrites = true
		cfg.ServiceRows = []dockertest.FakeService{{ID: serviceID, Name: serviceName, Version: 5, Spec: &swarm.ServiceSpec{
			Annotations: swarm.Annotations{Name: serviceName},
			TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
				Image: image, Env: []string{"TIERPLAN_ENCRYPTION_KEY=canary-of-the-service"},
			}},
			Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}},
		}}}
	}
}

// newServiceSuper is newSuperScene for a server that is a task with an ID the plan does not know.
func newServiceSuper(t *testing.T, change func(*dockertest.FakeConfig), containers ...dockertest.FakeContainer) *superScene {
	t.Helper()
	s := newSuperScene(t, change, containers...)
	ofAService(&s.plan)
	s.self.ID = taskContainerID
	if err := s.folder.WritePlan(s.plan); err != nil {
		t.Fatal(err)
	}
	s.sup = s.supervisor()
	return s
}

// The helper of a service's update is looked after as that of a container's: it is no task of the service, and it is
// made from the old image with the mounts of the container that asks (D-15).
func TestSuperviseService(t *testing.T) {
	t.Parallel()
	t.Run("one that stands", func(t *testing.T) {
		s := newServiceSuper(t, swarmWith("registry.example/tierplan:0.5.1", 1), helperIn("exited"))
		s.check()
		s.wantWrites(startHelper)
	})
	t.Run("a missing one", func(t *testing.T) {
		s := newServiceSuper(t, swarmWith("registry.example/tierplan:0.5.1", 1))
		s.check()
		creates := s.fake.ContainerCreates()
		if len(creates) != 1 || creates[0].Name != helperName || creates[0].Config.Image != oldImageID {
			t.Fatalf("the creates are %+v, want the helper from the old image", creates)
		}
		if got, want := creates[0].HostConfig.Binds, s.self.HostConfig.Binds; !slices.Equal(got, want) {
			t.Errorf("the helper's binds are %q, want those of the task that asks, %q", got, want)
		}
		s.wantWrites("POST /containers/create?name="+helperName, "POST /containers/"+creates[0].ID+"/start")
	})
	t.Run("a silent one", func(t *testing.T) {
		s := newServiceSuper(t, swarmWith("registry.example/tierplan:0.5.1", 0), helperIn("running"))
		s.journal(selfupdatewire.StepStopped, "", created)
		s.check()
		for range looksToRestart {
			s.look()
		}
		s.wantWrites(restartHelper)
	})
}

// What a lost helper left of a service's update is told by the service and its newest task, not by two containers
// (D-07, D-15).
func TestEndLostOfAService(t *testing.T) {
	t.Parallel()
	const newImage = "registry.example/tierplan:0.5.1@sha256:" + "2222222222222222222222222222222222222222222222222222222222222222"
	// The helper stands and cannot be started.
	stuck := func(replicas uint64) func(*dockertest.FakeConfig) {
		return func(cfg *dockertest.FakeConfig) {
			swarmWith(newImage, replicas)(cfg)
			cfg.WriteFault = func(_, path string) dockertest.Fault {
				if strings.HasSuffix(path, "/start") {
					return dockertest.FaultStatus(500)
				}
				return dockertest.FaultNone
			}
		}
	}
	lost := func(t *testing.T, replicas uint64, change func(*superScene)) (*superScene, map[string]any) {
		t.Helper()
		s := newServiceSuper(t, stuck(replicas), helperIn("exited"))
		if replicas > 0 {
			s.fake.SetServiceTasks(serviceName,
				dockertest.FakeServiceTask{ID: "task-new", State: "failed", ContainerID: newID, Node: "node-a", Err: "canary-of-the-task"},
				dockertest.FakeServiceTask{ID: "task-old", State: "shutdown", ContainerID: oldID, Node: "node-a"},
			)
		}
		s.journal(selfupdatewire.StepStarted, newID, created)
		_ = s.sup.Check(testsupport.Context(t))
		if change != nil {
			change(s)
		}
		res := endLost(t, s)
		if res.Outcome != selfupdatewire.OutcomeFailed || res.By != selfupdatewire.PartyServer || !res.Service {
			t.Errorf("the result is %+v, want failed by the server, of a service", res)
		}
		found := s.logs.entries(t, "the update helper is lost: the update ended and nothing was put back")
		if len(found) != 1 {
			t.Fatalf("%d entries of the lost helper: %s", len(found), s.logs)
		}
		e := found[0]
		if e["update"] != updateID || e["step"] != string(selfupdatewire.StepStarted) || e["snapshot"] != "backups/"+s.plan.Snapshot {
			t.Errorf("update %v, step %v, snapshot %v", e["update"], e["step"], e["snapshot"])
		}
		if got, _ := e["guide"].(string); !strings.Contains(got, "If a one-click update does not finish") {
			t.Errorf("the guide is %q", got)
		}
		for _, key := range []string{"old_container", "new_container"} {
			if _, there := e[key]; there {
				t.Errorf("the entry of a service holds %s: %v", key, e[key])
			}
		}
		// No container of a service is renamed, so no name with the update's ID but the helper's is one to look for.
		logs := strings.ReplaceAll(s.logs.String(), helperName, "")
		for _, marked := range []string{"-" + updateID, s.plan.Server.Name} {
			if strings.Contains(logs, marked) {
				t.Errorf("the log names %q: %s", marked, s.logs)
			}
		}
		if strings.Contains(s.logs.String(), "canary") {
			t.Errorf("the log holds a value of the service or swarm's text on the task: %s", s.logs)
		}
		return s, e
	}
	group := func(t *testing.T, e map[string]any, key string, want map[string]any) {
		t.Helper()
		if !reflect.DeepEqual(e[key], want) {
			t.Errorf("%s is %v, want %v", key, e[key], want)
		}
	}
	helperStands := map[string]any{"id": helperID, "name": helperName, "state": "stopped"}

	t.Run("what swarm shows", func(t *testing.T) {
		_, e := lost(t, 1, nil)
		group(t, e, "service", map[string]any{"id": serviceID, "name": serviceName, "image": newImage, "replicas": float64(1)})
		group(t, e, "newest_task", map[string]any{"id": "task-new", "state": "failed", "container": newID})
		group(t, e, "helper_container", helperStands)
	})
	t.Run("a service without a task", func(t *testing.T) {
		_, e := lost(t, 0, nil)
		group(t, e, "service", map[string]any{"id": serviceID, "name": serviceName, "image": newImage, "replicas": float64(0)})
		group(t, e, "newest_task", map[string]any{"state": "none"})
	})
	t.Run("a service that is gone", func(t *testing.T) {
		_, e := lost(t, 1, func(s *superScene) {
			s.sup.Plan.Server.Service = &selfupdatewire.Service{ID: "gone1abcdefghijklmnopqrst", Name: serviceName}
		})
		group(t, e, "service", map[string]any{"id": "gone1abcdefghijklmnopqrst", "name": serviceName, "state": "not there"})
	})
	t.Run("an engine that does not answer", func(t *testing.T) {
		const unseen = "nobody looked: the engine did not answer"
		_, e := lost(t, 1, func(s *superScene) { s.fake.Stop() })
		group(t, e, "service", map[string]any{"id": serviceID, "name": serviceName, "state": unseen})
		group(t, e, "newest_task", map[string]any{"state": unseen})
		group(t, e, "helper_container", map[string]any{"id": "", "name": helperName, "state": unseen})
	})
}
