// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
	"github.com/moby/moby/api/types/container"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	selfUpdatePath = "/api/settings/self-update"
	probationID    = "0199b7c2-1111-7000-8000-000000000001"
)

func probationPlan() selfupdatewire.Plan {
	return selfupdatewire.Plan{
		UpdateID:  probationID,
		CreatedAt: time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC),
		From:      selfupdatewire.Release{Version: "v0.5.0"},
		To:        selfupdatewire.Release{Version: "v0.5.1"},
		Actor:     selfupdatewire.Actor{ID: "u1", Name: "admin"},
	}
}

func setServerVersion(t *testing.T, version string) {
	t.Helper()
	prev := buildinfo.Version
	buildinfo.Version = version
	t.Cleanup(func() { buildinfo.Version = prev })
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// probationFolder is a data directory with what write puts into its exchange folder.
func probationFolder(t *testing.T, write func(*exchange.Folder)) (string, *exchange.Folder) {
	t.Helper()
	dir := t.TempDir() + "/data"
	check(t, os.Mkdir(dir, 0o750))
	f := exchange.Open(dir)
	write(f)
	return dir, f
}

func planAndClaim(t *testing.T, by selfupdatewire.Party) func(*exchange.Folder) {
	return func(f *exchange.Folder) {
		t.Helper()
		check(t, f.WritePlan(probationPlan()))
		_, err := f.Claim(selfupdatewire.Claim{UpdateID: probationID, By: by, At: time.Now().UTC()})
		check(t, err)
	}
}

// A server that starts with a plan for its own version and a helper's claim writes ready.json with its container ID and
// version once it answers, and a server without such a plan writes none.
func TestServerReportsReadyForItsPlan(t *testing.T) {
	selfID := strings.Repeat("ef", 32)
	build := func(t *testing.T, dir string) *Server {
		t.Helper()
		// No engine: a server that holds changes looks after a helper, and must not ask the host's own Docker.
		cfg := testConfig(t, map[string]string{
			"TIERPLAN_DATA_DIR": dir, "TIERPLAN_LISTEN": "127.0.0.1:0", "DOCKER_HOST": "unix://" + dir + "/no-engine.sock",
		})
		srv, err := Build(context.Background(), cfg, slog.New(slog.DiscardHandler), WithSelfContainerID(selfID))
		check(t, err)
		return srv
	}

	for _, version := range []string{"v0.5.1", "v0.5.0"} { // the new server, and the old one that comes back (D-37)
		t.Run("writes it as "+version, func(t *testing.T) {
			setServerVersion(t, version)
			dir, f := probationFolder(t, planAndClaim(t, selfupdatewire.PartyHelper))
			srv := build(t, dir)
			if srv.probation == nil {
				t.Fatal("the server does not know that it is being watched")
			}
			if _, there, err := f.ReadReady(); there || err != nil {
				t.Fatalf("ready.json before the server listens: %v %v", there, err)
			}

			ctx, cancel := context.WithCancel(testsupport.Context(t))
			done := make(chan error, 1)
			go func() { done <- srv.Run(ctx) }()
			t.Cleanup(func() {
				cancel()
				<-done
			})
			testsupport.Await(t, "ready.json", srv.probation.reported)

			got, there, err := f.ReadReady()
			check(t, err)
			if !there || got.UpdateID != probationID || got.ContainerID != selfID || got.Version != version || got.At.IsZero() {
				t.Fatalf("ready.json: %v %+v", there, got)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		version string
		write   func(t *testing.T) func(*exchange.Folder)
	}{
		{"no plan", "v0.5.1", func(*testing.T) func(*exchange.Folder) { return func(*exchange.Folder) {} }},
		{"a plan nobody claimed", "v0.5.1", func(t *testing.T) func(*exchange.Folder) {
			return func(f *exchange.Folder) { check(t, f.WritePlan(probationPlan())) }
		}},
		{"a claim by the server", "v0.5.1", func(t *testing.T) func(*exchange.Folder) { return planAndClaim(t, selfupdatewire.PartyServer) }},
		{"a plan with its result", "v0.5.1", func(t *testing.T) func(*exchange.Folder) {
			return func(f *exchange.Folder) {
				planAndClaim(t, selfupdatewire.PartyHelper)(f)
				_, err := f.WriteFirstResult(selfupdatewire.Result{UpdateID: probationID, Outcome: selfupdatewire.OutcomeUpdated})
				check(t, err)
			}
		}},
		{"a plan of two other versions", "v0.6.0", func(t *testing.T) func(*exchange.Folder) { return planAndClaim(t, selfupdatewire.PartyHelper) }},
		{"a plan that cannot be read", "v0.5.1", func(t *testing.T) func(*exchange.Folder) {
			return func(f *exchange.Folder) {
				check(t, f.WritePlan(probationPlan()))
				_, err := f.Claim(selfupdatewire.Claim{UpdateID: probationID, By: selfupdatewire.PartyHelper})
				check(t, err)
				check(t, os.WriteFile(f.Path(selfupdatewire.PlanFile), []byte("{"), 0o600))
			}
		}},
	} {
		t.Run("writes none with "+tc.name, func(t *testing.T) {
			setServerVersion(t, tc.version)
			dir, _ := probationFolder(t, tc.write(t))
			srv := build(t, dir)
			t.Cleanup(func() { _ = srv.Close() })
			// The server decides while it is built whether it reports, so no wait is needed.
			if srv.probation != nil {
				t.Fatal("the server takes itself to be watched")
			}
		})
	}

	// The helper watches the old server too, after it has rolled the update back (D-37).
	t.Run("writes it after a rollback", func(t *testing.T) {
		setServerVersion(t, "v0.5.0")
		dir, f := probationFolder(t, func(f *exchange.Folder) {
			planAndClaim(t, selfupdatewire.PartyHelper)(f)
			writeResult(t, f, helperResult(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited))
		})
		p := newProbation(dir, startRole(f, "v0.5.0"), "v0.5.0", selfID, slog.New(slog.DiscardHandler))
		if p == nil {
			t.Fatal("the server does not know that it is being watched")
		}
		p.after = func(time.Duration) <-chan time.Time {
			c := make(chan time.Time, 1)
			c <- time.Time{}
			return c
		}
		asked := 0
		p.run(testsupport.Context(t), func(context.Context) error {
			if asked++; asked < 2 {
				return errors.New("not yet")
			}
			return nil
		})
		if got, there, err := f.ReadReady(); !there || err != nil || got.Version != "v0.5.0" {
			t.Fatalf("ready.json %v %v %+v after %d questions", there, err, got, asked)
		}
	})

	// A failure is tried again every second, for as long as the update is unfinished.
	t.Run("asks again after a failure", func(t *testing.T) {
		dir, f := probationFolder(t, planAndClaim(t, selfupdatewire.PartyHelper))
		asked, waits := 0, []time.Duration{}
		p := newProbation(dir, startRole(f, "v0.5.1"), "v0.5.1", selfID, slog.New(slog.DiscardHandler))
		p.after = func(d time.Duration) <-chan time.Time {
			waits = append(waits, d)
			c := make(chan time.Time, 1)
			c <- time.Time{}
			return c
		}
		p.run(testsupport.Context(t), func(context.Context) error {
			if asked++; asked < 3 {
				return errors.New("not yet")
			}
			return nil
		})
		if _, there, err := f.ReadReady(); !there || err != nil || asked != 3 {
			t.Fatalf("ready.json %v %v after %d questions", there, err, asked)
		}
		if !reflect.DeepEqual(waits, []time.Duration{time.Second, time.Second}) {
			t.Fatalf("waits %v", waits)
		}
	})

	t.Run("stops asking when the update has ended", func(t *testing.T) {
		dir, f := probationFolder(t, planAndClaim(t, selfupdatewire.PartyHelper))
		p := newProbation(dir, startRole(f, "v0.5.1"), "v0.5.1", selfID, slog.New(slog.DiscardHandler))
		p.after = func(time.Duration) <-chan time.Time {
			c := make(chan time.Time, 1)
			c <- time.Time{}
			return c
		}
		asked := 0
		p.run(testsupport.Context(t), func(context.Context) error {
			asked++
			_, err := f.WriteFirstResult(selfupdatewire.Result{UpdateID: probationID, Outcome: selfupdatewire.OutcomeFailed})
			check(t, err)
			return errors.New("not yet")
		})
		if _, there, _ := f.ReadReady(); there || asked != 1 {
			t.Fatalf("ready.json %v after %d questions", there, asked)
		}
	})
}

// The state route tells a session that may read settings how the last update ended, from the result alone.
func TestSelfUpdateStateTellsTheLastOutcome(t *testing.T) {
	srv, ts, admin := installServer(t, slog.New(slog.DiscardHandler))
	f := exchange.Open(srv.DataDir().Path)

	get := func() map[string]any {
		t.Helper()
		code, header, body := installGet(t, ts, selfUpdatePath, admin, "")
		if code != http.StatusOK || header.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s: %d %q %s, want 200 no-store", selfUpdatePath, code, header.Get("Cache-Control"), body)
		}
		var got map[string]any
		check(t, json.Unmarshal(body, &got))
		delete(got, "$schema")
		return got
	}
	want := func(body string) {
		t.Helper()
		var w map[string]any
		check(t, json.Unmarshal([]byte(body), &w))
		if got := get(); !reflect.DeepEqual(got, w) {
			t.Fatalf("GET %s = %v, want %v", selfUpdatePath, got, w)
		}
	}

	// The install of this server has no data mount, so there is never a button.
	want(`{"button":"hidden","download":null,"inProgress":null,"last":null}`)
	// A plan without a result is no outcome: it is an update that runs.
	check(t, f.WritePlan(probationPlan()))
	want(`{"button":"hidden","download":null,"last":null,"inProgress":{"updateId":"` + probationID + `","from":"v0.5.0","to":"v0.5.1",
		"startedAt":"2027-01-02T10:00:00Z","startedBy":"admin"}}`)

	res := selfupdatewire.Result{
		UpdateID: probationID, Outcome: selfupdatewire.OutcomeUpdated, By: selfupdatewire.PartyHelper, Step: selfupdatewire.StepUpdated,
		From: probationPlan().From, To: probationPlan().To, Actor: probationPlan().Actor,
		StartedAt: time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC), FinishedAt: time.Date(2027, 1, 2, 10, 2, 0, 0, time.UTC),
	}
	check(t, f.WriteResult(res))
	want(`{"button":"hidden","download":null,"inProgress":null,"last":{"updateId":"` + probationID + `","outcome":"updated","nothingChanged":false,"dataRestored":false,"reason":"",
		"from":"v0.5.0","to":"v0.5.1","startedBy":"admin","startedAt":"2027-01-02T10:00:00Z","finishedAt":"2027-01-02T10:02:00Z",
		"exitCode":null,"hasLog":false,"service":false,"snapshot":"","settingsNotRestored":false}}`)

	code := 137
	res.Outcome, res.Reason, res.DataRestored, res.ExitCode = selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited, true, &code
	check(t, f.WriteResult(res))
	check(t, f.WriteFailedLog([]byte("canary-52-log-line\n")))
	want(`{"button":"hidden","download":null,"inProgress":null,"last":{"updateId":"` + probationID + `","outcome":"rolled_back","nothingChanged":false,"dataRestored":true,"reason":"exited",
		"from":"v0.5.0","to":"v0.5.1","startedBy":"admin","startedAt":"2027-01-02T10:00:00Z","finishedAt":"2027-01-02T10:02:00Z",
		"exitCode":137,"hasLog":true,"service":false,"snapshot":"","settingsNotRestored":false}}`)
	if _, _, body := installGet(t, ts, selfUpdatePath, admin, ""); strings.Contains(string(body), "canary-52-log-line") {
		t.Errorf("the state holds log text: %s", body)
	}

	// A reason this version does not know is passed on as unknown.
	res.Outcome, res.Reason, res.DataRestored, res.NothingChanged, res.ExitCode = selfupdatewire.OutcomeFailed, "of_a_later_version", false, true, nil
	check(t, f.WriteResult(res))
	check(t, f.WriteFailedLog(nil))
	want(`{"button":"hidden","download":null,"inProgress":null,"last":{"updateId":"` + probationID + `","outcome":"failed","nothingChanged":true,"dataRestored":false,"reason":"unknown",
		"from":"v0.5.0","to":"v0.5.1","startedBy":"admin","startedAt":"2027-01-02T10:00:00Z","finishedAt":"2027-01-02T10:02:00Z",
		"exitCode":null,"hasLog":false,"service":false,"snapshot":"","settingsNotRestored":false}}`)

	// What cannot be read is never "no update".
	for _, broken := range []string{`{`, `{"v":2}`} {
		check(t, os.WriteFile(f.Path(selfupdatewire.ResultFile), []byte(broken), 0o600))
		if code, _, body := installGet(t, ts, selfUpdatePath, admin, ""); code != http.StatusInternalServerError {
			t.Errorf("result.json %q: %d %s, want 500", broken, code, body)
		}
	}
}

// How an update ended is told to a session that may read settings, and to no one else (D-01).
func TestSelfUpdateStatePermissions(t *testing.T) {
	onlyASessionThatReadsSettings(t, selfUpdatePath)
}

// heldSteps makes a held server say each step of its end, and wait until the test lets it go on.
// letGo ends every wait there is and will be. A test registers it after the server's own cleanup, so that it runs
// before it and a test that fails in the middle leaves no step waiting.
func heldSteps() (opt Option, steps <-chan string, resume, letGo func()) {
	at, on := make(chan string), make(chan struct{})
	ended := make(chan struct{})
	letGo = func() { close(ended) }
	opt = func(o *buildOptions) {
		o.heldStep = func(step string) {
			select {
			case at <- step:
			case <-ended:
				return
			}
			select {
			case <-on:
			case <-ended:
			}
		}
	}
	return opt, at, func() { on <- struct{}{} }, letGo
}

func wantStep(t *testing.T, steps <-chan string, want string) {
	t.Helper()
	select {
	case got := <-steps:
		if got != want {
			t.Fatalf("step %q, want %q", got, want)
		}
	case <-testsupport.Context(t).Done():
		t.Fatalf("the held server did not come to the step %q", want)
	}
}

// next lets one pass of a held server's loop go by.
func (s *heldScene) next(t *testing.T, d time.Duration) {
	t.Helper()
	s.clock.AwaitTimer(t, updatePass)
	s.clock.Advance(d)
}

// workersStarted is whether a worker has waited on the clock of the certificate refresh.
func (s *heldScene) workersStarted() bool { return len(s.workers.armed) != 0 }

// The outcome is in the database, then the workers run, then the hold is lifted, in this order (D-34, D-39).
func TestHeldServerFinal(t *testing.T) {
	for _, c := range []struct {
		outcome selfupdatewire.Outcome
		reason  selfupdatewire.Reason
		action  string
	}{
		{selfupdatewire.OutcomeUpdated, "", audit.ActionUpdateCompleted},
		{selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited, audit.ActionUpdateRolledBack},
		{selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStopFailed, audit.ActionUpdateFailed},
	} {
		t.Run(string(c.outcome), func(t *testing.T) {
			s := newScene(t, "v0.5.1", nil)
			hook, steps, resume, letGo := heldSteps()
			srv := s.start(t, hook)
			t.Cleanup(letGo)
			ts := serve(t, srv)
			want := []string{audit.ActionUpdateStarted, c.action}

			s.clock.AwaitTimer(t, updatePass)
			if got := updateRows(t, srv); !slices.Equal(got, want[:1]) || !srv.hold.Held() {
				t.Fatalf("before the result: %q, held %v", got, srv.hold.Held())
			}
			writeResult(t, s.folder, helperResult(c.outcome, c.reason))
			s.clock.Advance(updatePass)

			wantStep(t, steps, "told")
			if got := updateRows(t, srv); !slices.Equal(got, want) || !srv.hold.Held() || s.workersStarted() {
				t.Errorf("told: %q, held %v, workers %v", got, srv.hold.Held(), s.workersStarted())
			}
			resume()
			wantStep(t, steps, "workers")
			testsupport.Await(t, "the workers", s.workers.armed)
			if !srv.hold.Held() {
				t.Error("the hold is lifted before the workers run")
			}
			// The first round of a worker can start a job (B-IN-01).
			if _, err := srv.jobs.Start(jobs.Spec{Kind: "pull", Owner: "system", Items: []jobs.ItemSpec{{ID: "one"}}}, func(context.Context, *jobs.Reporter) {}); err != nil {
				t.Errorf("the workers run while the start of a job is refused: %v", err)
			}
			if code, _ := s.ask(t, ts, http.MethodPost, "/api/env/"+s.envID+"/containers/c-web/stop", nil); code != http.StatusServiceUnavailable {
				t.Errorf("a change while the workers start: %d, want 503", code)
			}
			resume()
			wantStep(t, steps, "lifted")
			code, header := s.ask(t, ts, http.MethodGet, "/api/me", nil)
			if srv.hold.Held() || code != http.StatusOK || header.Get(httpx.UpdatingHeader) != "" {
				t.Errorf("lifted: held %v, GET /api/me %d, header %q", srv.hold.Held(), code, header.Get(httpx.UpdatingHeader))
			}
			resume()
			testsupport.Await(t, "the end of the hold", srv.update.lifted)
		})
	}
}

// A result that was written while the server was not looking is found, with nothing to announce it.
func TestHeldServerPollsNotEvents(t *testing.T) {
	s := newScene(t, "v0.5.1", nil)
	srv := s.start(t)
	s.clock.AwaitTimer(t, updatePass)
	writeResult(t, s.folder, helperResult(selfupdatewire.OutcomeUpdated, ""))
	s.clock.Advance(updatePass)
	testsupport.Await(t, "the hold to be lifted", srv.update.lifted)
	if res, _ := readResult(t, s.folder); res.DeliveredAt.IsZero() {
		t.Error("the result is not marked as told")
	}
}

// refusesCreates is an engine that makes no helper.
func refusesCreates(s *heldScene) {
	s.cfg.WriteFault = func(_, path string) dockertest.Fault {
		if path == "/containers/create" {
			return dockertest.FaultStatus(http.StatusInternalServerError)
		}
		return dockertest.FaultNone
	}
}

// looksUntilLost is how many looks after the first find a helper lost.
const looksUntilLost = int(launch.LostAfter / launch.SuperviseEvery)

// When the helper cannot be brought back for LostAfter, the server that runs ends the update without a rollback: it
// writes and tells the result, starts its workers and accepts changes, and touches no container or database file (D-74).
func TestHeldServerLosesTheHelper(t *testing.T) {
	for _, c := range []struct{ name, version string }{{"the new server runs", "v0.5.1"}, {"the old server runs", "v0.5.0"}} {
		t.Run(c.name, func(t *testing.T) {
			s := newScene(t, c.version, refusesCreates)
			database := filepath.Join(s.dir, "tierplan.db")
			file, err := os.Stat(database)
			check(t, err)
			srv := s.start(t)

			for range looksUntilLost - 1 {
				s.next(t, launch.SuperviseEvery)
			}
			s.clock.AwaitTimer(t, updatePass)
			if _, there := readResult(t, s.folder); there || !srv.hold.Held() || s.workersStarted() {
				t.Fatalf("before the helper is lost: result %v, held %v, workers %v", there, srv.hold.Held(), s.workersStarted())
			}
			s.clock.Advance(launch.SuperviseEvery)
			s.next(t, updatePass)
			testsupport.Await(t, "the hold to be lifted", srv.update.lifted)

			res, _ := readResult(t, s.folder)
			if res.Outcome != selfupdatewire.OutcomeFailed || res.Reason != selfupdatewire.ReasonStateChanged ||
				res.By != selfupdatewire.PartyServer || res.NothingChanged || res.DataRestored || res.DeliveredAt.IsZero() {
				t.Errorf("result.json: %+v, want failed state_changed by the server, told, nothing said to be unchanged", res)
			}
			if got, want := updateRows(t, srv), []string{audit.ActionUpdateStarted, audit.ActionUpdateFailed}; !slices.Equal(got, want) {
				t.Errorf("the audit log holds %q, want %q", got, want)
			}
			testsupport.Await(t, "the workers", s.workers.armed)
			if srv.hold.Held() {
				t.Error("changes are still held")
			}
			now, err := os.Stat(database)
			check(t, err)
			if !os.SameFile(file, now) {
				t.Error("the database file was moved")
			}
			for _, write := range s.writes() {
				if strings.Contains(write, "/stop") || strings.Contains(write, "/rename") || strings.HasPrefix(write, "DELETE ") {
					t.Errorf("the server sent %q", write)
				}
			}
			given := slices.Contains(s.writes(), "POST /containers/"+oldServerID+"/update")
			if want := c.version == "v0.5.0"; given != want {
				t.Errorf("restart policy given back = %v, want %v", given, want)
			}
		})
	}

	// A helper that writes its result just before the server would end the update is the one that is told, whole.
	t.Run("the helper's result comes first", func(t *testing.T) {
		s := newScene(t, "v0.5.1", refusesCreates)
		srv := s.start(t)
		for range looksUntilLost - 1 {
			s.next(t, launch.SuperviseEvery)
		}
		s.clock.AwaitTimer(t, updatePass)
		writeResult(t, s.folder, helperResult(selfupdatewire.OutcomeUpdated, ""))
		s.clock.Advance(launch.SuperviseEvery)
		testsupport.Await(t, "the hold to be lifted", srv.update.lifted)
		res, _ := readResult(t, s.folder)
		if res.Outcome != selfupdatewire.OutcomeUpdated || res.By != selfupdatewire.PartyHelper || res.Reason != "" {
			t.Errorf("result.json: %+v, want the helper's", res)
		}
		if got, want := updateRows(t, srv), []string{audit.ActionUpdateStarted, audit.ActionUpdateCompleted}; !slices.Equal(got, want) {
			t.Errorf("the audit log holds %q, want %q", got, want)
		}
	})
}

// After an update ended without its helper, the log names the containers and the snapshot that are left (D-74).
func TestHeldServerNamesWhatIsLeft(t *testing.T) {
	s := newScene(t, "v0.5.1", func(s *heldScene) {
		s.cfg.Containers = append(s.cfg.Containers, dockertest.FakeContainer{
			ID: strings.Repeat("cd", 32), Names: []string{"/" + helperName}, Image: oldImage, ImageID: oldImage, State: "exited",
			Labels: map[string]string{scanwire.RoleLabel: updatehelper.Role}, Inspect: dockertest.FakeInspect{ImageID: oldImage},
		})
		// The helper is there and cannot be started.
		s.cfg.WriteFault = func(_, path string) dockertest.Fault {
			if strings.HasSuffix(path, "/start") {
				return dockertest.FaultStatus(http.StatusInternalServerError)
			}
			return dockertest.FaultNone
		}
	})
	check(t, s.folder.WriteJournal(selfupdatewire.Journal{UpdateID: probationID, Step: selfupdatewire.StepStarted, NewContainerID: newServerID}))
	srv := s.start(t)
	for range looksUntilLost {
		s.next(t, launch.SuperviseEvery)
	}
	s.next(t, updatePass)
	testsupport.Await(t, "the hold to be lifted", srv.update.lifted)

	var entry string
	for line := range strings.Lines(s.log.String()) {
		if strings.Contains(line, "the update helper is lost") {
			entry = line
		}
	}
	for _, want := range []string{
		"tierplan-" + probationID, `"name":"tierplan"`, helperName, "backups/" + s.plan.Snapshot, oldServerID, newServerID,
	} {
		if !strings.Contains(entry, want) {
			t.Errorf("the log does not name %q: %s", want, entry)
		}
	}
}

// A helper that waits for a slow engine is not taken for lost: as long as it gives its sign, the server waits (D-74).
func TestHeldServerWaitsForASlowHelper(t *testing.T) {
	s := newScene(t, "v0.5.1", func(s *heldScene) {
		s.cfg.Containers = append(s.cfg.Containers, dockertest.FakeContainer{
			ID: strings.Repeat("cd", 32), Names: []string{"/" + helperName}, Image: oldImage, ImageID: oldImage, State: "running",
			Labels: map[string]string{scanwire.RoleLabel: updatehelper.Role}, Inspect: dockertest.FakeInspect{ImageID: oldImage},
		})
	})
	beat := func(n int) {
		check(t, s.folder.WriteJournal(selfupdatewire.Journal{
			UpdateID: probationID, Step: selfupdatewire.StepStopped, BeatAt: updateStartedAt.Add(time.Duration(n) * time.Second),
		}))
	}
	beat(0)
	srv := s.start(t)
	for n := range 150 { // 25 minutes
		s.clock.AwaitTimer(t, updatePass)
		beat(n + 1)
		s.clock.Advance(launch.SuperviseEvery)
	}
	s.clock.AwaitTimer(t, updatePass)
	if _, there := readResult(t, s.folder); there || !srv.hold.Held() {
		t.Errorf("after 25 minutes with a sign: result %v, held %v", there, srv.hold.Held())
	}
	if writes := s.writes(); len(writes) != 0 {
		t.Errorf("the server sent %q", writes)
	}
}

// A held server ends at its stop signal as any other does.
func TestHeldServerStops(t *testing.T) {
	s := newScene(t, "v0.5.1", nil)
	srv := s.start(t)
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	testsupport.Await(t, "ready.json", srv.probation.reported)
	s.clock.AwaitTimer(t, updatePass)
	cancel()
	select {
	case err := <-done:
		check(t, err)
	case <-testsupport.Context(t).Done():
		t.Fatal("the held server did not stop")
	}
	select {
	case <-srv.update.lifted:
		t.Error("the hold was lifted")
	default:
	}
	if _, there := readResult(t, s.folder); there || s.workersStarted() {
		t.Errorf("after the stop: result %v, workers %v", there, s.workersStarted())
	}
}

// What a held server cannot read is put aside once nothing else can end the update, so that no server stays held for
// good and no start fails.
func TestHeldServerSetsAsideWhatItCannotRead(t *testing.T) {
	aside := func(t *testing.T, s *heldScene, name string) {
		t.Helper()
		if _, err := os.Stat(s.folder.Path(name) + ".unreadable"); err != nil {
			t.Errorf("%s was not put aside: %v", name, err)
		}
	}
	lost := func(t *testing.T, s *heldScene, srv *Server, name string) {
		t.Helper()
		for range looksUntilLost - 1 {
			s.next(t, launch.SuperviseEvery)
		}
		s.clock.AwaitTimer(t, updatePass)
		if !srv.hold.Held() {
			t.Fatalf("the hold is lifted before LostAfter")
		}
		s.clock.Advance(launch.SuperviseEvery)
		s.next(t, updatePass)
		testsupport.Await(t, "the hold to be lifted", srv.update.lifted)
		res, there := readResult(t, s.folder)
		if !there || res.UpdateID != probationID || res.Outcome != selfupdatewire.OutcomeFailed ||
			res.Reason != selfupdatewire.ReasonStateChanged || res.By != selfupdatewire.PartyServer || res.NothingChanged {
			t.Errorf("result.json: %v %+v, want failed state_changed by the server", there, res)
		}
		aside(t, s, name)
		if got, want := updateRows(t, srv), []string{audit.ActionUpdateStarted, audit.ActionUpdateFailed}; !slices.Equal(got, want) {
			t.Errorf("the audit log holds %q, want %q", got, want)
		}
		if unfinished, err := exchange.Unfinished(s.dir); unfinished || err != nil {
			t.Errorf("unfinished = %v %v", unfinished, err)
		}
	}

	t.Run("the plan", func(t *testing.T) {
		s := newScene(t, "v0.5.1", nil)
		damage(t, s.folder, selfupdatewire.PlanFile)
		lost(t, s, s.start(t), selfupdatewire.PlanFile)
		for _, told := range []string{`"claimed_by":"helper"`, s.plan.UpdateID} {
			if !strings.Contains(s.log.String(), told) {
				t.Errorf("the log does not say %s", told)
			}
		}
	})

	t.Run("the result", func(t *testing.T) {
		s := newScene(t, "v0.5.1", refusesCreates)
		damage(t, s.folder, selfupdatewire.ResultFile)
		lost(t, s, s.start(t), selfupdatewire.ResultFile)
	})

	// The helper had read the plan and has ended the update: its result is told without a wait.
	t.Run("the plan, beside the helper's result", func(t *testing.T) {
		s := newScene(t, "v0.5.1", nil)
		damage(t, s.folder, selfupdatewire.PlanFile)
		srv := s.start(t)
		s.clock.AwaitTimer(t, updatePass)
		writeResult(t, s.folder, helperResult(selfupdatewire.OutcomeUpdated, ""))
		s.clock.Advance(launch.SuperviseEvery)
		s.next(t, updatePass)
		testsupport.Await(t, "the hold to be lifted", srv.update.lifted)
		aside(t, s, selfupdatewire.PlanFile)
		if got, want := updateRows(t, srv), []string{audit.ActionUpdateStarted, audit.ActionUpdateCompleted}; !slices.Equal(got, want) {
			t.Errorf("the audit log holds %q, want %q", got, want)
		}
	})
}

// After a rollback the helper can still turn the result into failed, and the server tells that too, for as long as the
// helper is there (D-36).
func TestServerFollowsARollback(t *testing.T) {
	rolledBack := func(t *testing.T, change func(*heldScene)) (*heldScene, *Server) {
		t.Helper()
		s := newScene(t, "v0.5.0", change)
		writeResult(t, s.folder, helperResult(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited))
		srv := s.start(t)
		if srv.hold.Held() {
			t.Fatal("the server holds changes beside a result")
		}
		return s, srv
	}
	want := []string{audit.ActionUpdateStarted, audit.ActionUpdateRolledBack}

	t.Run("the helper's second word", func(t *testing.T) {
		s, srv := rolledBack(t, func(s *heldScene) {
			s.cfg.Containers = append(s.cfg.Containers, dockertest.FakeContainer{
				ID: strings.Repeat("cd", 32), Names: []string{"/" + helperName}, Image: oldImage, ImageID: oldImage, State: "running",
				Labels: map[string]string{scanwire.RoleLabel: updatehelper.Role}, Inspect: dockertest.FakeInspect{ImageID: oldImage},
			})
		})
		s.clock.AwaitTimer(t, updatePass)
		if got := updateRows(t, srv); !slices.Equal(got, want) {
			t.Fatalf("the audit log holds %q, want %q", got, want)
		}
		second := helperResult(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStartFailed)
		first, _ := readResult(t, s.folder)
		second.DeliveredAt = first.DeliveredAt
		writeResult(t, s.folder, second)
		s.clock.Advance(updatePass)
		testsupport.Await(t, "the end of the following", srv.update.followed)
		if got := updateRows(t, srv); !slices.Equal(got, append(slices.Clone(want), audit.ActionUpdateFailed)) {
			t.Errorf("the audit log holds %q after the second word", got)
		}
	})

	t.Run("the helper is gone", func(t *testing.T) {
		_, srv := rolledBack(t, nil)
		testsupport.Await(t, "the end of the following", srv.update.followed)
		if got := updateRows(t, srv); !slices.Equal(got, want) {
			t.Errorf("the audit log holds %q, want %q", got, want)
		}
	})
}

// taskID is the container of a task that swarm made after the plan was written.
var taskID = strings.Repeat("7a", 32)

// ofAService makes the plan of the scene one of a service: the server it names is the task that ran when the plan was
// written.
func ofAService(s *heldScene) {
	s.plan.Server.Service = &selfupdatewire.Service{
		ID: "svc1abcdefghijklmnopqrstu", Name: "tp_tierplan", NodeID: "node-a", Image: "registry.example/tierplan:0.5.0",
		Replicas: 1, DataSource: "tierplan-data",
	}
}

// asReplacedTask puts a new task of the old image in the place of the server's container.
func asReplacedTask(s *heldScene) {
	ofAService(s)
	s.selfID = taskID
	s.cfg.Containers[0] = dockertest.FakeContainer{
		ID: taskID, Names: []string{"/tp_tierplan.1.new"}, Image: "registry.example/tierplan:0.5.0", ImageID: oldImage,
		State: "running", Inspect: dockertest.FakeInspect{
			ImageID: oldImage, Document: ownDocument(taskID, "tp_tierplan.1.new", oldImage, s.dir, s.fake.SocketPath()),
		},
	}
}

// restartPolicies are the writes that set a restart policy.
func restartPolicies(writes []string) []string {
	return slices.DeleteFunc(slices.Clone(writes), func(w string) bool {
		return !strings.HasPrefix(w, "POST /containers/") || !strings.HasSuffix(w, "/update")
	})
}

// A task's container has no restart policy of the server's to give back: swarm starts tasks (D-15). Not even the
// container the plan names gets one.
func TestNoPolicyOnATask(t *testing.T) {
	t.Run("the start of a server", func(t *testing.T) {
		s := newScene(t, "v0.5.0", ofAService)
		res := helperResult(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStartFailed)
		res.Service = true
		writeResult(t, s.folder, res)
		srv := s.start(t)
		if got, want := updateRows(t, srv), []string{audit.ActionUpdateStarted, audit.ActionUpdateFailed}; !slices.Equal(got, want) {
			t.Fatalf("the audit log holds %q, want %q", got, want)
		}
		if got := restartPolicies(s.writes()); len(got) != 0 {
			t.Errorf("the server set a restart policy on a task: %q", got)
		}
	})
	t.Run("GivePolicyBack", func(t *testing.T) {
		s := newScene(t, "v0.5.0", ofAService)
		client, err := dockerx.New(s.fake)
		check(t, err)
		t.Cleanup(func() { _ = client.Close() })
		sup := &launch.Supervisor{
			Engine: client, Folder: s.folder, Plan: s.plan, Self: container.InspectResponse{ID: oldServerID},
			Log: slog.New(slog.DiscardHandler),
		}
		sup.GivePolicyBack(testsupport.Context(t))
		if got := restartPolicies(s.writes()); len(got) != 0 {
			t.Errorf("GivePolicyBack set a restart policy on a task: %q", got)
		}
	})
}

// Under swarm the server that says it is ready is a task whose container the plan does not name, the new one and, after
// a rollback, the old one too (D-48).
func TestServerReportsReadyAsATask(t *testing.T) {
	report := func(t *testing.T, s *heldScene, version, containerID string) {
		t.Helper()
		srv := s.start(t)
		if srv.probation == nil {
			t.Fatal("the server does not know that it is being watched")
		}
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		done := make(chan error, 1)
		go func() { done <- srv.Run(ctx) }()
		t.Cleanup(func() {
			cancel()
			<-done
		})
		testsupport.Await(t, "ready.json", srv.probation.reported)
		got, there, err := s.folder.ReadReady()
		check(t, err)
		if !there || got.UpdateID != probationID || got.ContainerID != containerID || got.Version != version {
			t.Fatalf("ready.json: %v %+v, want version %s of container %s", there, got, version, containerID)
		}
	}
	t.Run("the new server", func(t *testing.T) {
		s := newScene(t, "v0.5.1", ofAService)
		report(t, s, "v0.5.1", newServerID)
	})
	t.Run("the old one after a rollback", func(t *testing.T) {
		s := newScene(t, "v0.5.0", asReplacedTask)
		res := helperResult(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		res.Service, res.DataRestored = true, true
		writeResult(t, s.folder, res)
		report(t, s, "v0.5.0", taskID)
	})
}

// A task of the old version that swarm starts while the helper holds the claim, before the switch, is a held server
// like any other: it starts no second update and changes nothing until the end.
func TestOldTaskReplacedBeforeTheSwitch(t *testing.T) {
	s := newScene(t, "v0.5.0", func(s *heldScene) {
		asReplacedTask(s)
		s.cfg.Containers = append(s.cfg.Containers, dockertest.FakeContainer{
			ID: strings.Repeat("cd", 32), Names: []string{"/" + helperName}, Image: oldImage, ImageID: oldImage, State: "running",
			Labels: map[string]string{scanwire.RoleLabel: updatehelper.Role}, Inspect: dockertest.FakeInspect{ImageID: oldImage},
		})
	})
	check(t, s.folder.WriteJournal(selfupdatewire.Journal{UpdateID: probationID, Step: selfupdatewire.StepClaim}))
	srv := s.start(t)
	ts := serve(t, srv)
	s.clock.AwaitTimer(t, updatePass)
	if !srv.hold.Held() || s.workersStarted() {
		t.Fatalf("held %v, workers %v, want a held server", srv.hold.Held(), s.workersStarted())
	}
	for _, path := range []string{selfUpdatePath + "/start", "/api/env/" + s.envID + "/containers/c-web/stop"} {
		if code, header := s.ask(t, ts, http.MethodPost, path, nil); code != http.StatusServiceUnavailable || header.Get(httpx.UpdatingHeader) != "1" {
			t.Errorf("POST %s: %d, %s %q, want 503 updating", path, code, httpx.UpdatingHeader, header.Get(httpx.UpdatingHeader))
		}
	}
	// No second helper, no write of the service and no policy.
	if writes := s.writes(); len(writes) != 0 {
		t.Errorf("the held task sent %q", writes)
	}

	res := helperResult(selfupdatewire.OutcomeUpdated, "")
	res.Service = true
	writeResult(t, s.folder, res)
	s.clock.Advance(updatePass)
	testsupport.Await(t, "the hold to be lifted", srv.update.lifted)
	if got := restartPolicies(s.writes()); len(got) != 0 {
		t.Errorf("the server set a restart policy on a task: %q", got)
	}
}

// What a server ends itself says whether it was of a service: a plan that no helper claimed by the plan, and an update
// whose plan cannot be read by the note of the unfinished update.
func TestServerEndsAServiceUpdate(t *testing.T) {
	t.Run("no helper claimed it", func(t *testing.T) {
		s := newScene(t, "v0.5.0", ofAService)
		check(t, os.Remove(s.folder.Path(selfupdatewire.ClaimFile)))
		s.start(t)
		res, there := readResult(t, s.folder)
		if !there || res.Reason != selfupdatewire.ReasonHelperUnclaimed || !res.Service {
			t.Errorf("result = %+v, %t, want one of a service", res, there)
		}
	})
	t.Run("the plan cannot be read", func(t *testing.T) {
		s := newScene(t, "v0.5.1", ofAService)
		damage(t, s.folder, selfupdatewire.PlanFile)
		srv := s.start(t)
		for range looksUntilLost {
			s.next(t, launch.SuperviseEvery)
		}
		s.next(t, updatePass)
		testsupport.Await(t, "the hold to be lifted", srv.update.lifted)
		res, there := readResult(t, s.folder)
		if !there || res.Reason != selfupdatewire.ReasonStateChanged || !res.Service {
			t.Errorf("result = %+v, %t, want one of a service", res, there)
		}
	})
}
