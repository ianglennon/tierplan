// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// question is one kind of call the update helper needs, as the request the socket check asks about it with.
type question struct{ call, method, path string }

// questions is every question of the socket check, in the order in which they are asked (D-59). It is written out here
// and not read from the code, so that a call cannot drop out unseen. Starting an exec is a request of its own, which a
// proxy's rules by path can refuse while they let an exec be made.
var questions = []question{
	{"create", "POST", "/containers/create"},
	{"start", "POST", "/containers/.tierplan-readiness-probe/start"},
	{"stop", "POST", "/containers/.tierplan-readiness-probe/stop"},
	{"restart", "POST", "/containers/.tierplan-readiness-probe/restart"},
	{"rename", "POST", "/containers/.tierplan-readiness-probe/rename"},
	{"update", "POST", "/containers/.tierplan-readiness-probe/update"},
	{"exec", "POST", "/containers/.tierplan-readiness-probe/exec"},
	{"exec start", "POST", "/exec/.tierplan-readiness-probe/start"},
	{"connect", "POST", "/networks/.tierplan-readiness-probe/connect"},
	{"remove", "DELETE", "/containers/.tierplan-readiness-probe"},
}

func (q question) line() string { return q.method + " " + q.path }

func (q question) is(method, path string) bool { return method == q.method && path == q.path }

// answered is a capable install on an engine that answers each question with what answer says of it, and 404, which is
// that the call is let through, when it says nothing.
func answered(t *testing.T, answer func(method, path string) (dockertest.Fault, bool)) (*install, *dockertest.Fake) {
	t.Helper()
	in := capableRun(t)
	in.engine.WriteFault = func(method, path string) dockertest.Fault {
		if fault, ok := answer(method, path); ok {
			return fault
		}
		return dockertest.FaultStatus(http.StatusNotFound)
	}
	return in, engineWith(t, in.doc, in.engine)
}

// only answers the question q with fault, and leaves the others at 404.
func only(q question, fault dockertest.Fault) func(string, string) (dockertest.Fault, bool) {
	return func(method, path string) (dockertest.Fault, bool) { return fault, q.is(method, path) }
}

// Each kind of call the helper needs is asked about, and a refusal of any one of them alone, as a socket proxy gives
// it, fails the check and ends the questions (D-47, D-59).
func TestProbeEachCall(t *testing.T) {
	passed := Check{ID: SocketCheck, State: Passed}
	refused := Check{ID: SocketCheck, State: Failed, Reason: CheckChangesRefused}

	t.Run("all let through", func(t *testing.T) {
		in, fake := answered(t, func(string, string) (dockertest.Fault, bool) { return dockertest.Fault{}, false })
		got := allGood().service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))
		wantChecks(t, got, checksWith(passed))
		if n := len(fake.Writes()); n != len(questions) {
			t.Errorf("%d questions were asked, want %d: %q", n, len(questions), fake.Writes())
		}
	})

	for i, q := range questions {
		for _, status := range []int{http.StatusForbidden, http.StatusMethodNotAllowed} {
			t.Run(q.call+" answered "+strconv.Itoa(status), func(t *testing.T) {
				in, fake := answered(t, only(q, dockertest.FaultStatus(status)))
				got := allGood().service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))
				wantChecks(t, got, checksWith(refused))
				if got.Ready() {
					t.Error("Ready() = true")
				}
				if n := len(fake.Writes()); n != i+1 {
					t.Errorf("%d questions were asked, want %d and no more after the refusal: %q", n, i+1, fake.Writes())
				}
			})
		}
	}
}

// Only 400 and 404 say that a call is let through. A success names a change of something that cannot exist, so it is
// not believed, and it, 500, a lost answer and the end of the time give "could not be checked". A refusal of a later
// call still counts.
func TestProbeAnswers(t *testing.T) {
	passed := Check{ID: SocketCheck, State: Passed}
	unknown := Check{ID: SocketCheck, State: NotChecked, Reason: CheckEngineNoAnswer}

	for _, q := range questions {
		for _, tc := range []struct {
			name  string
			fault dockertest.Fault
			want  Check
		}{
			{"400", dockertest.FaultStatus(http.StatusBadRequest), passed},
			{"404", dockertest.FaultStatus(http.StatusNotFound), passed},
			{"a success", dockertest.FaultStatus(http.StatusOK), unknown},
			{"500", dockertest.FaultStatus(http.StatusInternalServerError), unknown},
			{"a closed connection", dockertest.FaultBefore, unknown},
		} {
			t.Run(q.call+" answered "+tc.name, func(t *testing.T) {
				in, fake := answered(t, only(q, tc.fault))
				got := allGood().service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))
				wantChecks(t, got, checksWith(tc.want))
			})
		}

		t.Run(q.call+" not answered in time", func(t *testing.T) {
			ctx, end := context.WithCancel(testsupport.Context(t))
			defer end()
			held := make(chan struct{})
			in, fake := answered(t, func(method, path string) (dockertest.Fault, bool) {
				if q.is(method, path) {
					end()
					<-held
				}
				return dockertest.Fault{}, false
			})
			// Before the fake stops, which waits for its handlers.
			t.Cleanup(func() { close(held) })
			cli, err := dockerx.New(fake)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cli.Close() })
			got := allGood().service(in, fake, slog.New(slog.DiscardHandler)).checkSocket(ctx, cli)
			if got.State != NotChecked || got.Reason != CheckEngineNoAnswer {
				t.Errorf("check = %+v, want %+v", got, unknown)
			}
		})
	}

	t.Run("a refusal after an answer that says nothing", func(t *testing.T) {
		in, fake := answered(t, func(method, path string) (dockertest.Fault, bool) {
			switch {
			case questions[0].is(method, path):
				return dockertest.FaultStatus(http.StatusInternalServerError), true
			case questions[len(questions)-1].is(method, path):
				return dockertest.FaultStatus(http.StatusForbidden), true
			}
			return dockertest.Fault{}, false
		})
		got := allGood().service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))
		wantChecks(t, got, checksWith(Check{ID: SocketCheck, State: Failed, Reason: CheckChangesRefused}))
	})
}

// socketWarnings are the steps of the warnings of the socket check in logs.
func socketWarnings(t *testing.T, logs *bytes.Buffer) []string {
	t.Helper()
	var steps []string
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var entry struct{ Level, Check, Step string }
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("a log line: %v: %s", err, line)
		}
		if entry.Level == "WARN" && entry.Check == string(SocketCheck) {
			steps = append(steps, entry.Step)
		}
	}
	return steps
}

// The warning names the refused request, so that a person can allow it in the proxy. An engine that is unwell is
// warned of once, not once for each question.
func TestProbeLogs(t *testing.T) {
	read := func(t *testing.T, answer func(string, string) (dockertest.Fault, bool)) []string {
		t.Helper()
		in, fake := answered(t, answer)
		logs := &bytes.Buffer{}
		allGood().service(in, fake, slog.New(slog.NewJSONHandler(logs, nil))).Preflight(testsupport.Context(t))
		return socketWarnings(t, logs)
	}
	for _, q := range questions {
		t.Run(q.call, func(t *testing.T) {
			steps := read(t, only(q, dockertest.FaultStatus(http.StatusForbidden)))
			if len(steps) != 1 || !strings.HasSuffix(steps[0], " "+q.line()) {
				t.Errorf("the warnings are of %q, want one that names %q", steps, q.line())
			}
		})
	}
	t.Run("an engine that is unwell", func(t *testing.T) {
		steps := read(t, func(string, string) (dockertest.Fault, bool) {
			return dockertest.FaultStatus(http.StatusInternalServerError), true
		})
		want := []string{"probe the socket with " + questions[0].line()}
		if !slices.Equal(steps, want) {
			t.Errorf("the warnings are of %q, want %q", steps, want)
		}
	})
}
