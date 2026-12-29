// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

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

// The two calls that one shape alone makes (D-36, D-56). A compose project's update moves a tag, so the image is one
// that cannot exist, given by its ID as the tag call takes it. A swarm service's update writes the service.
var (
	tagQuestion     = question{"tag", "POST", "/images/sha256:" + strings.Repeat("0", 64) + "/tag"}
	serviceQuestion = question{"service update", "POST", "/services/.tierplan-readiness-probe/update"}
)

// questionsOf is the questions that the install recorded in base is asked. A worker is asked what a container is: it
// cannot be asked about a service, and is not updated from here (D-14, D-56).
func questionsOf(base string) []question {
	switch base {
	case "compose.json":
		return append(slices.Clone(questions), tagQuestion)
	case "swarm-stack.json", "swarm-service.json":
		return append(slices.Clone(questions), serviceQuestion)
	}
	return slices.Clone(questions)
}

// probed is a question with a recorded install that is asked it.
type probed struct {
	question
	base string
}

// everyQuestion is each question once: those of every shape on docker run, and each of the two others on its own shape.
func everyQuestion() []probed {
	var all []probed
	for _, q := range questions {
		all = append(all, probed{q, "docker-run.json"})
	}
	return append(all, probed{tagQuestion, "compose.json"}, probed{serviceQuestion, "swarm-stack.json"})
}

// checksOn is the checks of the install recorded in base, all passed but for socket.
func checksOn(base string, socket Check) []Check {
	if strings.HasPrefix(base, "swarm-") && base != "swarm-worker.json" {
		return swarmChecksWith(socket)
	}
	return checksWith(socket)
}

// recordedRun is the install recorded in base with the offered image pulled.
func recordedRun(t *testing.T, base string) *install {
	t.Helper()
	if base == "docker-run.json" {
		return capableRun(t)
	}
	in := goodInstall(t, base)
	withPulled(in)
	return in
}

func (q question) line() string { return q.method + " " + q.path }

func (q question) is(method, path string) bool { return method == q.method && path == q.path }

// answered is the install recorded in base, with the offered image pulled, on an engine that answers each question with what answer says of it, and 404, which is
// that the call is let through, when it says nothing.
func answered(t *testing.T, base string, answer func(method, path string) (dockertest.Fault, bool)) (*install, *dockertest.Fake) {
	t.Helper()
	in := recordedRun(t, base)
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

// writes is the requests the engine was sent that are no reads, in order.
func writes(fake *dockertest.Fake) []string {
	return slices.DeleteFunc(fake.RequestLines(), func(line string) bool {
		return strings.HasPrefix(line, "GET ") || strings.HasPrefix(line, "HEAD ")
	})
}

func requestsOf(asked []question) []string {
	out := make([]string, 0, len(asked))
	for _, q := range asked {
		out = append(out, q.line())
	}
	return out
}

// The questions are those of the update's shape, and no other: docker run is asked nothing about a tag or a service,
// and a question about a service is sent only where the update is of a service, which outside a swarm, and on a worker,
// answers 503 and would fail the check (D-56).
func TestProbesByShape(t *testing.T) {
	letThrough := func(string, string) (dockertest.Fault, bool) { return dockertest.Fault{}, false }
	for _, tc := range []struct {
		name, base string
		change     func(*install)
		want       []question
	}{
		{"docker run", "docker-run.json", nil, questions},
		{"compose", "compose.json", nil, append(slices.Clone(questions), tagQuestion)},
		{"a swarm stack", "swarm-stack.json", nil, append(slices.Clone(questions), serviceQuestion)},
		{"a swarm service", "swarm-service.json", nil, append(slices.Clone(questions), serviceQuestion)},
		{"a swarm worker", "swarm-worker.json", nil, questions},
		{"not a container", "swarm-stack.json", func(in *install) { in.selfID = "" }, questions},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, fake := answered(t, tc.base, letThrough)
			if tc.change != nil {
				tc.change(in)
			}
			allGood().service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))
			if sent, want := writes(fake), requestsOf(tc.want); !slices.Equal(sent, want) {
				t.Errorf("asked %q,\n want %q", sent, want)
			}
		})
	}

	// The question about a service sends a spec that an engine reads as one, against version 1. An engine that would
	// take it, which this fake is made to do by having such a service, could start nothing from it, and is not believed.
	t.Run("the spec of the service question", func(t *testing.T) {
		in := recordedRun(t, "swarm-stack.json")
		in.engine.ServiceRows = append(in.engine.ServiceRows,
			dockertest.FakeService{ID: "zz0000000000000000000000z", Name: probeName, Replicas: 1, Desired: 1})
		in.engine.WriteFault = func(method, path string) dockertest.Fault {
			if serviceQuestion.is(method, path) {
				return dockertest.FaultNone
			}
			return dockertest.FaultStatus(http.StatusNotFound)
		}
		fake := engineWith(t, in.doc, in.engine)
		got := allGood().service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))
		wantChecks(t, got, swarmChecksWith(Check{ID: SocketCheck, State: NotChecked, Reason: CheckEngineNoAnswer}))

		updates := fake.ServiceUpdates()
		if len(updates) != 1 {
			t.Fatalf("%d updates of a service were taken, want the one question: %q", len(updates), fake.Writes())
		}
		if want := serviceQuestion.line() + "?version=1"; !slices.Contains(fake.Writes(), want) {
			t.Errorf("the writes %q do not have %q", fake.Writes(), want)
		}
		var spec swarm.ServiceSpec
		body := json.NewDecoder(bytes.NewReader(updates[0].Raw))
		body.DisallowUnknownFields()
		if err := body.Decode(&spec); err != nil {
			t.Fatalf("the body is no service spec: %v: %s", err, updates[0].Raw)
		}
		one := uint64(1)
		want := swarm.ServiceSpec{
			Annotations:  swarm.Annotations{Name: probeName},
			TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: probeImage}},
			Mode:         swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}},
		}
		if !reflect.DeepEqual(spec, want) {
			t.Errorf("the spec is %s,\n want the reserved name, one replicated task and the reserved image", updates[0].Raw)
		}
	})
}

// Each kind of call the helper needs is asked about, and a refusal of any one of them alone, as a socket proxy gives
// it, fails the check and ends the questions (D-47, D-59).
func TestProbeEachCall(t *testing.T) {
	passed := Check{ID: SocketCheck, State: Passed}
	refused := Check{ID: SocketCheck, State: Failed, Reason: CheckChangesRefused}

	for _, base := range []string{"docker-run.json", "compose.json", "swarm-stack.json"} {
		t.Run(base+" all let through", func(t *testing.T) {
			in, fake := answered(t, base, func(string, string) (dockertest.Fault, bool) { return dockertest.Fault{}, false })
			got := allGood().service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))
			wantChecks(t, got, checksOn(base, passed))
			if n, want := len(fake.Writes()), len(questionsOf(base)); n != want {
				t.Errorf("%d questions were asked, want %d: %q", n, want, fake.Writes())
			}
		})
	}

	for _, q := range everyQuestion() {
		for _, status := range []int{http.StatusForbidden, http.StatusMethodNotAllowed} {
			t.Run(q.call+" answered "+strconv.Itoa(status), func(t *testing.T) {
				in, fake := answered(t, q.base, only(q.question, dockertest.FaultStatus(status)))
				got := allGood().service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))
				wantChecks(t, got, checksOn(q.base, refused))
				if got.Ready() {
					t.Error("Ready() = true")
				}
				want := slices.Index(questionsOf(q.base), q.question) + 1
				if n := len(fake.Writes()); n != want {
					t.Errorf("%d questions were asked, want %d and no more after the refusal: %q", n, want, fake.Writes())
				}
			})
		}
	}
}

// withoutList are the checks of a swarm service whose list at path the socket does not give: the socket check says so, and
// without the tasks the swarm check cannot say what the server's task runs.
func withoutList(path string, socket Check) []Check {
	checks := swarmChecksWith(socket)
	if path == "/tasks" {
		i := slices.IndexFunc(checks, func(c Check) bool { return c.ID == SwarmCheck })
		checks[i] = Check{ID: SwarmCheck, State: NotChecked, Reason: CheckEngineNoAnswer}
	}
	return checks
}

// The two lists that the update of a swarm service goes by are asked for before the start: a proxy that lets every change
// through and not one of them would let a good update end with no server. An engine that does not answer is not a proxy
// that refuses, and no other install is asked.
func TestProbeReadsOfAService(t *testing.T) {
	reads := []string{"/tasks", "/containers/json"}
	run := func(t *testing.T, base, path string, set func(*dockertest.FakeConfig, func(string) bool)) (Preflight, []string, []string) {
		t.Helper()
		in := recordedRun(t, base)
		in.engine.WriteFault = func(string, string) dockertest.Fault { return dockertest.FaultStatus(http.StatusNotFound) }
		set(&in.engine, func(p string) bool { return p == path })
		fake := engineWith(t, in.doc, in.engine)
		logs := &bytes.Buffer{}
		got := allGood().service(in, fake, slog.New(slog.NewJSONHandler(logs, nil))).Preflight(testsupport.Context(t))
		return got, fake.RequestLines(), socketWarnings(t, logs)
	}
	deny := func(cfg *dockertest.FakeConfig, is func(string) bool) { cfg.DenyRead = is }
	fail := func(cfg *dockertest.FakeConfig, is func(string) bool) {
		cfg.FailRead = func(p string) string {
			if is(p) {
				return "the engine is unwell"
			}
			return ""
		}
	}
	for _, path := range reads {
		for _, base := range []string{"swarm-stack.json", "swarm-service.json"} {
			t.Run(base+" refused "+path, func(t *testing.T) {
				got, _, steps := run(t, base, path, deny)
				wantChecks(t, got, withoutList(path, Check{ID: SocketCheck, State: Failed, Reason: CheckChangesRefused}))
				if got.Ready() {
					t.Error("Ready() = true")
				}
				if len(steps) != 1 || !strings.HasSuffix(steps[0], " GET "+path) {
					t.Errorf("the warnings are of %q, want one that names GET %s", steps, path)
				}
			})
			t.Run(base+" not answered "+path, func(t *testing.T) {
				got, _, _ := run(t, base, path, fail)
				wantChecks(t, got, withoutList(path, Check{ID: SocketCheck, State: NotChecked, Reason: CheckEngineNoAnswer}))
			})
		}
		for _, base := range []string{"docker-run.json", "compose.json", "swarm-worker.json"} {
			t.Run(base+" is not asked "+path, func(t *testing.T) {
				if _, sent, _ := run(t, base, path, deny); slices.Contains(sent, "GET "+path) {
					t.Errorf("GET %s was sent: %q", path, sent)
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

	for _, q := range everyQuestion() {
		for _, tc := range []struct {
			name  string
			fault dockertest.Fault
			want  Check
		}{
			{"400", dockertest.FaultStatus(http.StatusBadRequest), passed},
			{"404", dockertest.FaultStatus(http.StatusNotFound), passed},
			{"a success", dockertest.FaultStatus(http.StatusOK), unknown},
			{"500", dockertest.FaultStatus(http.StatusInternalServerError), unknown},
			{"503", dockertest.FaultStatus(http.StatusServiceUnavailable), unknown},
			{"a closed connection", dockertest.FaultBefore, unknown},
		} {
			t.Run(q.call+" answered "+tc.name, func(t *testing.T) {
				in, fake := answered(t, q.base, only(q.question, tc.fault))
				got := allGood().service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))
				wantChecks(t, got, checksOn(q.base, tc.want))
			})
		}

		t.Run(q.call+" not answered in time", func(t *testing.T) {
			ctx, end := context.WithCancel(testsupport.Context(t))
			defer end()
			held := make(chan struct{})
			in, fake := answered(t, q.base, func(method, path string) (dockertest.Fault, bool) {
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
			// The list of this install's shape, as the read of the install gives it.
			shape := allGood().service(in, fake, slog.New(slog.DiscardHandler)).identify(testsupport.Context(t))
			got := allGood().service(in, fake, slog.New(slog.DiscardHandler)).checkSocket(ctx, cli, shape)
			if got.State != NotChecked || got.Reason != CheckEngineNoAnswer {
				t.Errorf("check = %+v, want %+v", got, unknown)
			}
		})
	}

	// An engine that is no manager answers a question about a service with 503, which says nothing about a proxy.
	t.Run("a service question that an engine which is no manager answers", func(t *testing.T) {
		cfg := worker()
		cfg.WriteFault = func(method, path string) dockertest.Fault {
			if serviceQuestion.is(method, path) {
				return dockertest.FaultNone
			}
			return dockertest.FaultStatus(http.StatusNotFound)
		}
		fake := dockertest.NewFake(t, cfg)
		cli, err := dockerx.New(fake)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cli.Close() })
		logs := &bytes.Buffer{}
		s := New(Options{SocketPath: fake.SocketPath(), Log: slog.New(slog.NewJSONHandler(logs, nil))})

		got := s.checkSocket(testsupport.Context(t), cli, Install{Shape: SwarmStack})

		if got.State != unknown.State || got.Reason != unknown.Reason {
			t.Errorf("check = %+v, want %+v", got, unknown)
		}
		if !strings.Contains(logs.String(), "not a swarm manager") {
			t.Errorf("the log does not say what the engine answered: %s", logs)
		}
	})

	t.Run("a refusal after an answer that says nothing", func(t *testing.T) {
		in, fake := answered(t, "docker-run.json", func(method, path string) (dockertest.Fault, bool) {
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
	read := func(t *testing.T, base string, answer func(string, string) (dockertest.Fault, bool)) []string {
		t.Helper()
		in, fake := answered(t, base, answer)
		logs := &bytes.Buffer{}
		allGood().service(in, fake, slog.New(slog.NewJSONHandler(logs, nil))).Preflight(testsupport.Context(t))
		return socketWarnings(t, logs)
	}
	for _, q := range everyQuestion() {
		t.Run(q.call, func(t *testing.T) {
			steps := read(t, q.base, only(q.question, dockertest.FaultStatus(http.StatusForbidden)))
			if len(steps) != 1 || !strings.HasSuffix(steps[0], " "+q.line()) {
				t.Errorf("the warnings are of %q, want one that names %q", steps, q.line())
			}
		})
	}
	t.Run("an engine that is unwell", func(t *testing.T) {
		steps := read(t, "docker-run.json", func(string, string) (dockertest.Fault, bool) {
			return dockertest.FaultStatus(http.StatusInternalServerError), true
		})
		want := []string{"probe the socket with " + questions[0].line()}
		if !slices.Equal(steps, want) {
			t.Errorf("the warnings are of %q, want %q", steps, want)
		}
	})
}
