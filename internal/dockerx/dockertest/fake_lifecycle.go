// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
)

// What happens to a container that no list of writes tells: its process ends, it is restarted, its health changes, a
// person removes it, the engine restarts, and a write is refused or cut off. The rules are those of Docker 24 and 29.

// Fault is what FakeConfig.WriteFault makes of a write.
type Fault struct {
	status int
	cut    faultCut
	// held, when set, is called right before the connection is closed. A pointer, so that a Fault can be compared.
	held *func()
}

// faultCut is when a Fault closes the connection.
type faultCut int

const (
	cutNever faultCut = iota
	cutBefore
	cutAfter
)

var (
	// FaultNone lets the write through.
	FaultNone = Fault{}
	// FaultBefore closes the connection before the write takes effect.
	FaultBefore = Fault{cut: cutBefore}
	// FaultAfter lets the write take effect and closes the connection in place of the answer.
	FaultAfter = Fault{cut: cutAfter}
)

// FaultBeforeHeld is FaultBefore with a call of hold before the connection is closed: hold returns when the test lets
// the write go, so that the caller never hears of it. The write does not take effect.
func FaultBeforeHeld(hold func()) Fault { return Fault{cut: cutBefore, held: &hold} }

// FaultAfterHeld is FaultAfter with a call of hold once the write has taken effect, and before the connection is closed:
// the engine has done it and never answers.
func FaultAfterHeld(hold func()) Fault { return Fault{cut: cutAfter, held: &hold} }

// FaultStatus answers the write with that status and leaves it without effect.
func FaultStatus(code int) Fault { return Fault{status: code} }

// playFault plays fault on the write r. It returns the writer the write is to be answered into, or nil when the write
// is over already, and, for a lost answer, what closes the connection once the write has taken effect. A write that
// never reaches its handler is recorded here.
func (f *Fake) playFault(w http.ResponseWriter, r *http.Request, fault Fault) (http.ResponseWriter, func()) {
	switch {
	case fault.status != 0:
		f.recordWrite(r)
		writeJSON(w, fault.status, map[string]string{"message": fmt.Sprintf("fault: %s %s is answered with %d", r.Method, r.URL.Path, fault.status)})
		return nil, nil
	case fault.cut == cutBefore:
		f.recordWrite(r)
		if fault.held != nil {
			(*fault.held)()
		}
		cutConnection(w)
		return nil, nil
	case fault.cut == cutAfter:
		return &lostAnswer{header: http.Header{}}, func() {
			if fault.held != nil {
				(*fault.held)()
			}
			cutConnection(w)
		}
	}
	return w, nil
}

// cutConnection closes the connection under w without an answer.
func cutConnection(w http.ResponseWriter) {
	if !dropConnection(w) {
		panic(http.ErrAbortHandler)
	}
}

// lostAnswer takes an answer that never arrives. A handler that takes the connection over gets one whose other end is
// closed already, so what it does to the engine still happens.
type lostAnswer struct{ header http.Header }

func (l *lostAnswer) Header() http.Header       { return l.header }
func (*lostAnswer) Write(p []byte) (int, error) { return len(p), nil }
func (*lostAnswer) WriteHeader(int)             {}
func (*lostAnswer) Flush()                      {}

func (*lostAnswer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, other := net.Pipe()
	_ = other.Close()
	return conn, bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn)), nil
}

// fakeLife is what became of the containers since the fake started. It is guarded by Fake.mu.
type fakeLife struct {
	// runs is what the fake did to each container, by ID, and policies the restart policy a write gave it, written as
	// FakeConfig.RestartPolicies writes one.
	runs     map[string]fakeRun
	policies map[string]string
	// last is the latest time stamp given out, so that no two are the same.
	last time.Time
}

// fakeRun is what the fake did to one container. An empty or nil field leaves what FakeInspect says.
type fakeRun struct {
	startedAt, finishedAt string
	exitCode, restarts    *int
	// ran says that the fake itself started or ended the container, and byHand that a stop or a kill ended it.
	ran, byHand bool
	// checked says that SetHealth gave the container its health, whose checks are health, with failing the number of
	// the latest ones that failed.
	checked bool
	health  []*container.HealthcheckResult
	failing int
}

func (l *fakeLife) put(id string, run fakeRun) {
	if l.runs == nil {
		l.runs = map[string]fakeRun{}
	}
	l.runs[id] = run
}

func (l *fakeLife) setPolicy(id string, p container.RestartPolicy) {
	if l.policies == nil {
		l.policies = map[string]string{}
	}
	text := string(p.Name)
	if p.MaximumRetryCount > 0 {
		text += ":" + strconv.Itoa(p.MaximumRetryCount)
	}
	l.policies[id] = text
}

// stamp is the engine's time of something that happens now.
func (l *fakeLife) stamp() string {
	now := time.Now().UTC()
	if !now.After(l.last) {
		now = l.last.Add(time.Nanosecond)
	}
	l.last = now
	return now.Format(time.RFC3339Nano)
}

// startedLocked records that the engine started the container: it runs, with a new StartedAt and restarts as its count.
// A health other than "" replaces the container's and forgets its checks. f.mu is held.
func (f *Fake) startedLocked(id string, restarts int, health string) {
	run := f.life.runs[id]
	code := 0
	run.startedAt, run.exitCode, run.restarts = f.life.stamp(), &code, &restarts
	run.ran, run.byHand = true, false
	if health != "" {
		run.health, run.failing = nil, 0
		f.setHealthLocked(id, health)
	}
	f.life.put(id, run)
	f.states[id] = fakeState{"running", "Up 1 second"}
}

// endedLocked records that the container's process ended with code, by a stop or a kill when byHand is set. f.mu is
// held.
func (f *Fake) endedLocked(id string, code int, byHand bool) {
	run := f.life.runs[id]
	run.finishedAt, run.exitCode = f.life.stamp(), &code
	run.ran, run.byHand = true, byHand
	f.life.put(id, run)
	f.states[id] = fakeState{"exited", fmt.Sprintf("Exited (%d) 1 second ago", code)}
}

func (f *Fake) setHealthLocked(id, health string) {
	if f.ctr.health == nil {
		f.ctr.health = map[string]string{}
	}
	f.ctr.health[id] = health
}

// healthOnRestart is the health a container has once the engine started it again: starting when it has a health at all,
// or what FakeConfig.HealthOnStart says of its image.
func healthOnRestart(cfg FakeConfig, c FakeContainer) string {
	if h := cfg.HealthOnStart[c.Image]; h != "" {
		return h
	}
	if c.Health != "" {
		return "starting"
	}
	return ""
}

// restartPolicyOf is the name and the maximum retry count of the container's restart policy.
func restartPolicyOf(cfg FakeConfig, id string) (string, int) {
	name, retries, _ := strings.Cut(cfg.RestartPolicies[id], ":")
	n, _ := strconv.Atoi(retries)
	return name, n
}

func alive(state string) bool {
	return state == "running" || state == "paused" || state == "restarting"
}

// change runs act on the container ref names, with the fake locked, and wakes Await. It panics on a container the fake
// does not have, since a test that names one would otherwise prove nothing.
func (f *Fake) change(ref string, act func(cfg FakeConfig, c FakeContainer)) {
	defer f.await.notify()
	func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		cfg := f.configLocked()
		c, ok := cfg.resolveContainer(ref)
		if !ok {
			panic("dockertest: no such container: " + ref)
		}
		act(cfg, c)
	}()
	f.followServices()
}

// Exit ends the process of the running container with code, as a crash does. The restart policy then decides as the
// engine does: always and unless-stopped start it again, on-failure does for a code other than 0 while it has retries
// left, and each such start adds one to RestartCount. Every other container stays down. A container that does not run
// is left as it is. The container is named by ID or name.
func (f *Fake) Exit(name string, code int) {
	f.change(name, func(cfg FakeConfig, c FakeContainer) {
		if !alive(c.State) {
			return
		}
		policy, retries := restartPolicyOf(cfg, c.ID)
		f.endedLocked(c.ID, code, false)
		count := c.Inspect.RestartCount
		if policy == "always" || policy == "unless-stopped" || (policy == "on-failure" && code != 0 && (retries == 0 || count < retries)) {
			f.startedLocked(c.ID, count+1, healthOnRestart(cfg, c))
		}
	})
}

// RestartContainer restarts the container as a person does with docker restart: it runs, with a new StartedAt, and
// RestartCount starts again at 0. (Restart is taken: it brings a stopped daemon back.)
func (f *Fake) RestartContainer(name string) {
	f.change(name, func(cfg FakeConfig, c FakeContainer) {
		f.startedLocked(c.ID, 0, healthOnRestart(cfg, c))
	})
}

// SetHealth gives the container the health status (starting, healthy or unhealthy). A checkedAt that is not zero adds
// a check that began then to State.Health.Log, one that passed for healthy and one that failed for the others. The log
// keeps the latest five, as the engine's does.
func (f *Fake) SetHealth(name, status string, checkedAt time.Time) {
	f.change(name, func(_ FakeConfig, c FakeContainer) {
		f.setHealthLocked(c.ID, status)
		run := f.life.runs[c.ID]
		run.checked = true
		if !checkedAt.IsZero() {
			code, failing := 0, 0
			if status != "healthy" {
				code, failing = 1, run.failing+1
			}
			run.failing = failing
			run.health = append(slices.Clone(run.health), &container.HealthcheckResult{Start: checkedAt, End: checkedAt, ExitCode: code})
			run.health = run.health[max(0, len(run.health)-5):]
		}
		f.life.put(c.ID, run)
	})
}

// Remove removes the container, running or not, as a person does with docker rm -f. Its volumes stay.
func (f *Fake) Remove(name string) {
	f.change(name, func(_ FakeConfig, c FakeContainer) {
		f.states[c.ID] = removedState
	})
}

// RestartEngine restarts the engine, or its host: the containers stay, execs and event streams are gone, and the
// engine starts containers by their restart policy, each with a new StartedAt and a RestartCount of 0:
//   - one that ran: always, unless-stopped and on-failure start it; without a policy it has exited with 137;
//   - one that is down: always starts it, on-failure does when its exit code is not 0 and it has retries left (also
//     after a stop), and unless-stopped only when no stop or kill ended it;
//   - one that never ran stays created, whatever its policy.
//
// An exited container the fake did not end itself counts as stopped by hand. The socket stays; a test that wants the
// engine away for a while calls Stop before and Restart after. The task containers of a followed service have no policy
// of their own; swarm's part is in fake_service_containers.go.
func (f *Fake) RestartEngine() {
	var events []fakeEvent
	f.mu.Lock()
	cfg := f.configLocked()
	followed := f.restartFollowed(cfg, &events)
	for _, c := range cfg.Containers {
		if followed[c.ID] {
			continue
		}
		policy, retries := restartPolicyOf(cfg, c.ID)
		var start bool
		switch {
		case c.State == "created":
		case alive(c.State):
			start = policy == "always" || policy == "unless-stopped" || policy == "on-failure"
			if !start {
				f.endedLocked(c.ID, 137, false)
			}
		case policy == "always":
			start = true
		case policy == "unless-stopped":
			start = c.run != nil && c.run.ran && !c.run.byHand
		case policy == "on-failure":
			start = c.Inspect.ExitCode != 0 && (retries == 0 || c.Inspect.RestartCount < retries)
		}
		if start {
			f.startedLocked(c.ID, 0, healthOnRestart(cfg, c))
		}
	}
	f.mu.Unlock()
	tell(events)
	f.followServices()
	f.execs.mu.Lock()
	clear(f.execs.byID)
	f.execs.mu.Unlock()
	f.DropEventStreams()
	f.await.notify()
}

// withLifecycle returns c with what became of the containers: their times, exit codes, restart counts and restart
// policies. A removed container loses its restart policy too, so that its inspect is a 404. Nothing of c is written to.
func (c FakeConfig) withLifecycle(l *fakeLife, states map[string]fakeState) FakeConfig {
	policies := c.RestartPolicies
	owned := false
	own := func() {
		if !owned {
			policies, owned = maps.Clone(policies), true
			if policies == nil {
				policies = map[string]string{}
			}
		}
	}
	for id, s := range states {
		if _, has := policies[id]; has && s == removedState {
			own()
			delete(policies, id)
		}
	}
	cs := slices.Clone(c.Containers)
	for i := range cs {
		id := cs[i].ID
		if p, ok := l.policies[id]; ok {
			own()
			policies[id] = p
		}
		run, ok := l.runs[id]
		if !ok {
			continue
		}
		cs[i].run = &run
		in := &cs[i].Inspect
		if run.startedAt != "" {
			in.StartedAt = run.startedAt
		}
		if run.finishedAt != "" {
			in.FinishedAt = run.finishedAt
		}
		if run.exitCode != nil {
			in.ExitCode = *run.exitCode
		}
		if run.restarts != nil {
			in.RestartCount = *run.restarts
		}
	}
	c.Containers, c.RestartPolicies = cs, policies
	return c
}

var _ = registerFakeHandler((*Fake).serveContainerUpdate)

// containerUpdate matches POST /containers/{id}/update.
var containerUpdate = regexp.MustCompile(`^/containers/([^/]+)/update$`)

// FakeContainerUpdate is one container update the fake accepted, as the daemon decoded it.
type FakeContainerUpdate struct {
	ID     string
	Config container.UpdateConfig
}

// serveContainerUpdate answers POST /containers/{id}/update. Of the update only the restart policy has an effect, and
// an empty policy name leaves it as it is, as on the engine. An unknown container is the 404 a real daemon gives. The
// write is recorded whatever the answer.
func (f *Fake) serveContainerUpdate(w http.ResponseWriter, r *http.Request, p string, cfg FakeConfig) bool {
	if r.Method != http.MethodPost {
		return false
	}
	m := containerUpdate.FindStringSubmatch(p)
	if m == nil {
		return false
	}
	f.recordWrite(r)
	defer f.beginWrite(cfg.WriteDelay)()
	if cfg.DropWrites && dropConnection(w) {
		return true
	}
	if cfg.WriteError != "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": cfg.WriteError})
		return true
	}
	if cfg.PolicyDeny {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "agent_policy_denied: " + r.Method + " " + r.URL.Path})
		return true
	}
	c, known := cfg.resolveContainer(m[1])
	if !known {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "No such container: " + m[1]})
		return true
	}
	var req container.UpdateConfig
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid request body: " + err.Error()})
		return true
	}
	f.mu.Lock()
	f.ctr.updates = append(f.ctr.updates, FakeContainerUpdate{ID: c.ID, Config: req})
	if req.RestartPolicy.Name != "" {
		f.life.setPolicy(c.ID, req.RestartPolicy)
	}
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, container.UpdateResponse{})
	return true
}

// ContainerUpdates returns every container update the daemon accepted, in order, as the daemon decoded it.
func (f *Fake) ContainerUpdates() []FakeContainerUpdate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ctr.updates)
}
