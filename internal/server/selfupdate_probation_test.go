// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"reflect"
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

	want(`{"last":null}`)
	// A plan without a result is no outcome.
	check(t, f.WritePlan(probationPlan()))
	want(`{"last":null}`)

	res := selfupdatewire.Result{
		UpdateID: probationID, Outcome: selfupdatewire.OutcomeUpdated, By: selfupdatewire.PartyHelper, Step: selfupdatewire.StepUpdated,
		From: probationPlan().From, To: probationPlan().To, Actor: probationPlan().Actor,
		StartedAt: time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC), FinishedAt: time.Date(2027, 1, 2, 10, 2, 0, 0, time.UTC),
	}
	check(t, f.WriteResult(res))
	want(`{"last":{"updateId":"` + probationID + `","outcome":"updated","nothingChanged":false,"dataRestored":false,"reason":"",
		"from":"v0.5.0","to":"v0.5.1","startedBy":"admin","startedAt":"2027-01-02T10:00:00Z","finishedAt":"2027-01-02T10:02:00Z",
		"exitCode":null,"hasLog":false}}`)

	code := 137
	res.Outcome, res.Reason, res.DataRestored, res.ExitCode = selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited, true, &code
	check(t, f.WriteResult(res))
	check(t, f.WriteFailedLog([]byte("canary-52-log-line\n")))
	want(`{"last":{"updateId":"` + probationID + `","outcome":"rolled_back","nothingChanged":false,"dataRestored":true,"reason":"exited",
		"from":"v0.5.0","to":"v0.5.1","startedBy":"admin","startedAt":"2027-01-02T10:00:00Z","finishedAt":"2027-01-02T10:02:00Z",
		"exitCode":137,"hasLog":true}}`)
	if _, _, body := installGet(t, ts, selfUpdatePath, admin, ""); strings.Contains(string(body), "canary-52-log-line") {
		t.Errorf("the state holds log text: %s", body)
	}

	// A reason this version does not know is passed on as unknown.
	res.Outcome, res.Reason, res.DataRestored, res.NothingChanged, res.ExitCode = selfupdatewire.OutcomeFailed, "of_a_later_version", false, true, nil
	check(t, f.WriteResult(res))
	check(t, f.WriteFailedLog(nil))
	want(`{"last":{"updateId":"` + probationID + `","outcome":"failed","nothingChanged":true,"dataRestored":false,"reason":"unknown",
		"from":"v0.5.0","to":"v0.5.1","startedBy":"admin","startedAt":"2027-01-02T10:00:00Z","finishedAt":"2027-01-02T10:02:00Z",
		"exitCode":null,"hasLog":false}}`)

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
