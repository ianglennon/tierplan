// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package driver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// planned is the rollout behind the starts of a test: the real store of the rollouts, with a list that the test gives.
type planned struct {
	*rollout.Store
	r *recorder
	// plan makes the list, and runningErr fails the question whether one runs.
	plan       func(ctx context.Context) ([]rollout.Row, error)
	runningErr error
	// answered runs after each answer to that question, with the number of the answer.
	answered func(n int)

	mu       sync.Mutex
	answers  int
	versions []string
}

func (p *planned) Running(ctx context.Context) (bool, error) {
	p.r.add("running")
	if p.runningErr != nil {
		return false, p.runningErr
	}
	running, err := p.Store.Running(ctx)
	p.mu.Lock()
	p.answers++
	n := p.answers
	p.mu.Unlock()
	if p.answered != nil {
		p.answered(n)
	}
	return running, err
}

func (p *planned) Plan(ctx context.Context, from, to string) ([]rollout.Row, error) {
	p.r.add("plan")
	p.mu.Lock()
	p.versions = append(p.versions, from+" "+to)
	p.mu.Unlock()
	if p.plan == nil {
		return nil, nil
	}
	return p.plan(ctx)
}

func (s *scene) rollout() *planned {
	log := slog.New(slog.DiscardHandler)
	store := rollout.NewStore(s.st).WithAudit(audit.NewWriter(s.st, s.vault, log, s.clock.Now)).WithClock(s.clock)
	return &planned{Store: store, r: s.r}
}

func (s *scene) driverWith(r Rollout) *Driver {
	o := s.options()
	o.Rollout = r
	return New(o)
}

// run records a rollout of an earlier update in state.
func (s *scene) run(p *planned, id string, state rollout.RunState) {
	s.t.Helper()
	ctx := context.Background()
	err := p.InTx(ctx, func(tx *sql.Tx) error {
		return p.InsertRun(ctx, tx, rollout.Run{
			ID: id, UpdateID: "update-" + id, FromVersion: "v0.4.0", ToVersion: "v0.5.0", State: state,
			CreatedAt: beganAt, UpdatedAt: beganAt,
		})
	})
	if err != nil {
		s.t.Fatal(err)
	}
}

func (s *scene) runOf(p *planned, updateID string) rollout.Run {
	s.t.Helper()
	run, found, err := p.RunByUpdate(context.Background(), nil, updateID)
	if err != nil || !found {
		s.t.Fatalf("the run of %s: found %t, %v", updateID, found, err)
	}
	return run
}

var proxyRow = rollout.Row{
	EnvID: "env-1", EnvName: "Edge", Kind: rollout.KindProxy, NodeID: "node-1", ToVersion: "v0.5.1",
}

// slowFleet is a fleet of environments with one agent each, whose hosts answer or hang. No service is switched on.
type slowFleet struct {
	rollout.IngressPort
	rollout.AgentPort
	envs    []rollout.FleetEnvironment
	answers map[string]bool
	// hung is told that a host was asked that does not answer.
	hung chan string
}

func (f *slowFleet) Environments(context.Context) ([]rollout.FleetEnvironment, error) {
	return f.envs, nil
}
func (f *slowFleet) ReadOnly(context.Context, string) (bool, error) { return false, nil }
func (f *slowFleet) Images(string) rollout.Images                   { return rollout.Images{Agent: "agent:0.5.1"} }
func (f *slowFleet) Outside(string, string) rollout.Reason          { return "" }

func (f *slowFleet) LoopState(context.Context, string, rollout.Kind, time.Time) (rollout.LoopState, error) {
	return rollout.LoopOff, nil
}

func (f *slowFleet) AgentFacts(ctx context.Context, envID string) (rollout.AgentFacts, error) {
	if f.answers[envID] {
		return rollout.AgentFacts{Agents: []rollout.AgentFact{
			{ID: "agent-" + envID, Name: envID, Version: "0.5.0", Connected: true, SelfUpdate: true},
		}}, nil
	}
	select {
	case f.hung <- envID:
	default: // one that is asked after the list was cut
	}
	<-ctx.Done()
	return rollout.AgentFacts{}, ctx.Err()
}

// lengths hands out the planner's timers and fires those of one length.
type lengths struct {
	mu     sync.Mutex
	timers map[time.Duration][]chan time.Time
}

func (l *lengths) Now() time.Time { return beganAt }

func (l *lengths) After(d time.Duration) <-chan time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	ch := make(chan time.Time, 1)
	l.timers[d] = append(l.timers[d], ch)
	return ch
}

func (l *lengths) fire(d time.Duration) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.timers[d])
	for _, ch := range l.timers[d] {
		ch <- beganAt
	}
	l.timers[d] = nil
	return n
}

// The list is made while nothing is held, so that a host that is slow does not prolong the pause (D-08, D-10).
func TestStartPlansBeforeTheHold(t *testing.T) {
	t.Run("the list is recorded with the start", func(t *testing.T) {
		s := newScene(t)
		p := s.rollout()
		p.plan = func(context.Context) ([]rollout.Row, error) {
			if s.gate.hold.Held() {
				t.Error("changes are held while the list is made")
			}
			return []rollout.Row{proxyRow}, nil
		}
		started, err := s.driverWith(p).Start(context.Background(), s.request())
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"install", "running", "target", "fetch", "plan", "begin", "drain", "quiet", "holdstarts", "preflight",
			"running", "target", "restart",
		}
		if got := s.r.list(); !slices.Equal(got, want) {
			t.Errorf("order %v, want %v", got, want)
		}
		if want := []string{"v0.5.0 v0.5.1"}; !slices.Equal(p.versions, want) {
			t.Errorf("the list was asked from and to %q, want %q", p.versions, want)
		}
		run := s.runOf(p, started.UpdateID)
		if run.State != rollout.RunServer || run.JobID == "" || run.JobID == started.JobID || run.ActorID != alice.ID ||
			run.FromVersion != "v0.5.0" || run.ToVersion != "v0.5.1" {
			t.Errorf("the run is %+v, the update %+v", run, started)
		}
		rows, err := p.Rows(context.Background(), nil, run.ID)
		if err != nil || len(rows) != 1 || rows[0].EnvName != "Edge" || rows[0].State != rollout.StateQueued {
			t.Errorf("the rows are %+v, %v", rows, err)
		}
		// The update's job and the rollout's.
		if n := s.count(`SELECT count(*) FROM jobs`); n != 2 {
			t.Errorf("%d jobs", n)
		}
	})

	// The first environment answers, nine hang: eight of them are asked beside it, and the ninth after the list was cut.
	t.Run("a list that takes longer than 30 seconds in all is cut", func(t *testing.T) {
		s := newScene(t)
		fleet := &slowFleet{answers: map[string]bool{"e00": true}, hung: make(chan string, 16)}
		for i := range 10 {
			id := fmt.Sprintf("e%02d", i)
			fleet.envs = append(fleet.envs, rollout.FleetEnvironment{ID: id, Name: id, Agents: true})
		}
		clock := &lengths{timers: map[time.Duration][]chan time.Time{}}
		planner := &rollout.Planner{Fleet: fleet, Ingress: fleet, Agents: fleet, Clock: clock}
		p := s.rollout()
		p.plan = func(ctx context.Context) ([]rollout.Row, error) {
			plan, err := planner.Plan(ctx, "v0.5.0", "v0.5.1")
			return plan.Rows, err
		}
		d := s.driverWith(p)
		ctx := testsupport.Context(t)
		type answer struct {
			started Started
			err     error
		}
		done := make(chan answer, 1)
		go func() {
			started, err := d.Start(ctx, s.request())
			done <- answer{started, err}
		}()
		for range 8 {
			select {
			case <-fleet.hung:
			case got := <-done:
				t.Fatalf("the start ended before the hosts were asked: %v", got.err)
			case <-ctx.Done():
				t.Fatal("the hosts were not asked")
			}
		}
		if s.gate.hold.Held() {
			t.Error("changes are held while the hosts are waited for")
		}
		if n := clock.fire(30 * time.Second); n != 1 {
			t.Fatalf("%d limits of 30 seconds on the whole list, want one", n)
		}
		var got answer
		select {
		case got = <-done:
		case <-ctx.Done():
			t.Fatal("the start waits for hosts after the list was cut")
		}
		if got.err != nil {
			t.Fatal(got.err)
		}
		rows, err := p.Rows(context.Background(), nil, s.runOf(p, got.started.UpdateID).ID)
		if err != nil {
			t.Fatal(err)
		}
		states := map[string]string{}
		for _, r := range rows {
			states[r.EnvID] += fmt.Sprintf("%s %s %s;", r.Kind, r.State, r.Reason)
		}
		if len(states) != 10 || states["e00"] != "agent queued ;" {
			t.Errorf("the rows are %v", states)
		}
		for _, e := range fleet.envs[1:] {
			if got := states[e.ID]; got != "agent skipped unreachable;" {
				t.Errorf("%s: %q, want its agents skipped as unreachable", e.ID, got)
			}
		}
	})

	failed := errors.New("the database does not answer")
	for name, set := range map[string]func(*planned){
		"an error of the list":            func(p *planned) { p.plan = func(context.Context) ([]rollout.Row, error) { return nil, failed } },
		"an error of whether one is open": func(p *planned) { p.runningErr = failed },
	} {
		t.Run(name+" ends the start with nothing held", func(t *testing.T) {
			s := newScene(t)
			p := s.rollout()
			set(p)
			started, err := s.driverWith(p).Start(context.Background(), s.request())
			var refusal *Refusal
			if !errors.Is(err, failed) || errors.As(err, &refusal) || started != (Started{}) {
				t.Fatalf("Start = %+v, %v, want the database's error", started, err)
			}
			if slices.Contains(s.r.list(), "begin") {
				t.Errorf("changes were held: %v", s.r.list())
			}
			s.nothingChanged()
		})
	}
}

// No second update of the whole fleet begins on top of one that runs; a halted one is closed by the next (D-45).
func TestStartWhileARollout(t *testing.T) {
	for _, state := range []rollout.RunState{rollout.RunServer, rollout.RunRunning} {
		t.Run("refused while one is "+string(state), func(t *testing.T) {
			s := newScene(t)
			p := s.rollout()
			s.run(p, "old", state)
			started, err := s.driverWith(p).Start(context.Background(), s.request())
			refusedWith(t, err, CodeRolloutRunning)
			if started != (Started{}) {
				t.Errorf("started %+v", started)
			}
			if calls := s.r.list(); slices.Contains(calls, "begin") || slices.Contains(calls, "plan") {
				t.Errorf("it was not refused before the list and the hold: %v", calls)
			}
			s.nothingChanged()
		})
	}

	// Try again sets a halted one running between the two questions.
	t.Run("one that runs by the time changes are held", func(t *testing.T) {
		s := newScene(t)
		p := s.rollout()
		s.install.onPreflight = func() { s.run(p, "old", rollout.RunRunning) }
		_, err := s.driverWith(p).Start(context.Background(), s.request())
		refusedWith(t, err, CodeRolloutRunning)
		if !slices.Contains(s.r.list(), "begin") {
			t.Errorf("it was refused before anything was held: %v", s.r.list())
		}
		s.nothingChanged()
	})

	t.Run("one that the record finds running", func(t *testing.T) {
		s := newScene(t)
		p := s.rollout()
		p.answered = func(n int) {
			if n == 2 {
				s.run(p, "old", rollout.RunRunning)
			}
		}
		_, err := s.driverWith(p).Start(context.Background(), s.request())
		refusedWith(t, err, CodeRolloutRunning)
		s.nothingChanged()
	})

	t.Run("allowed while one is halted", func(t *testing.T) {
		s := newScene(t)
		p := s.rollout()
		s.run(p, "old", rollout.RunHalted)
		started, err := s.driverWith(p).Start(context.Background(), s.request())
		if err != nil {
			t.Fatal(err)
		}
		run := s.runOf(p, started.UpdateID)
		old := s.runOf(p, "update-old")
		if old.State != rollout.RunSuperseded || old.SupersededBy != run.ID || run.State != rollout.RunServer {
			t.Errorf("the halted run is %q, closed by %q; the new one is %+v", old.State, old.SupersededBy, run)
		}
	})

	// A restart that another has taken: the record of the update is ended, and the rollout with it.
	t.Run("a start whose restart is taken fails its rollout", func(t *testing.T) {
		s := newScene(t)
		s.refuseRestart = true
		p := s.rollout()
		if _, err := s.driverWith(p).Start(context.Background(), s.request()); !errors.Is(err, ErrRecorded) {
			t.Fatalf("Start: %v, want one that says that the start is recorded", err)
		}
		var state string
		if err := s.st.Read.QueryRow(`SELECT state FROM rollout_runs`).Scan(&state); err != nil || state != string(rollout.RunFailed) {
			t.Errorf("the run is %q, %v, want failed", state, err)
		}
	})
}
