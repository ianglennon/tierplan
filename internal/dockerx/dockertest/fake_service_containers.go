// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"
)

// A followed service is one whose tasks and containers the fake keeps in step with its spec, as swarm and one node's
// engine do. The rules are those measured on Engines 24.0.9 and 29.10.0 (53-RESEARCH.md, the spike record of SU2 and
// SU9); each case of fake_service_containers_test.go is named after its row. What the record does not say is said at the
// place that decides it.
//
// Nothing here waits or looks at a clock: what swarm does by itself after a while (its restart delay, its update
// monitor, a process that ends later) happens when a test calls StepService.
//
// Not modelled: global services and jobs, the restart policy's maximum of attempts, the delay and the failure ratio of
// an update, a task that fails while the monitor of an update still runs (other than one that never ran), and a rollback
// that swarm starts by itself (RollBackService makes one).

// ServiceOutcome is how the task of an image behaves in a followed service.
type ServiceOutcome int

const (
	// TaskRuns is a task whose container starts and stays.
	TaskRuns ServiceOutcome = iota
	// TaskExits is a task whose process ends at once, before swarm has seen it run.
	TaskExits
	// TaskExitsWhenReady is a task whose process runs, and ends once swarm has had it running for a while: after the
	// update monitor, so the update counts as completed.
	TaskExitsWhenReady
	// TaskRejected is a task the node refuses, as for an image it cannot pull: it has an error and no container.
	TaskRejected
	// TaskPending is a task that no node takes: it has an error, no node and no container, and stays so.
	TaskPending
)

// ServiceImage is how the tasks of one image behave.
type ServiceImage struct {
	Outcome ServiceOutcome
	// ExitCode is what a process that ends gives; 0 means 1.
	ExitCode int
	// Err is the text of a rejected or a pending task; empty gives one of swarm's.
	Err string
}

// ServiceContainer is the container of one task of a followed service.
type ServiceContainer struct{ TaskID, ContainerID, Image string }

// ServiceContainers says how a followed service behaves.
type ServiceContainers struct {
	// Images is how the tasks of each image behave, by the image exactly as the spec writes it. An image that is not
	// there runs.
	Images map[string]ServiceImage
	// GracefulRestart makes RestartEngine a restart that shut the engine down in order: the container of a running task
	// is gone afterwards and the task says so. Without it the engine was killed: the container stays, exited with 255.
	// A real host gave either.
	GracefulRestart bool
	// OnStart and OnStop are told of each task container that starts or ends from now on, on the goroutine that made it
	// happen and before that call returns or is answered. The fake is not locked, so they may ask it anything.
	OnStart, OnStop func(ServiceContainer)
}

// defaultHistory is how many tasks swarm keeps per slot when it says nothing else: the one it wants and the four before.
const defaultHistory = 5

// The update statuses swarm writes.
const (
	updating          = "updating"
	updateCompleted   = "completed"
	updatePaused      = "paused"
	rollbackStarted   = "rollback_started"
	rollbackCompleted = "rollback_completed"
)

// fakeFollowed is one followed service. It is guarded by Fake.mu.
type fakeFollowed struct {
	id      string
	options ServiceContainers
	// tasks are the service's tasks in the order they were made, and made how many there have been.
	tasks []*fakeTask
	made  int
	// template is the task template of the spec as it was last seen, and replicas its replica count.
	template string
	replicas int
	// ended is, by slot, the template of a task that ended and that the restart condition does not replace.
	ended map[int]string
	// state, message and since are the service's UpdateStatus.
	state, message string
	since          time.Time
	// held keeps the containers swarm would stop.
	held bool
}

// fakeTask is one task of a followed service.
type fakeTask struct {
	task swarm.Task
	// template is the task template it was made from.
	template string
	// container is the ID of its container, "" for a task that has none, and started says it has been started.
	container string
	started   bool
	// ran says that swarm has seen it running.
	ran bool
	// waiting is a replacement that waits out swarm's restart delay.
	waiting bool
	exit    int
}

// wanted reports whether swarm wants the task to run, now or once it may start.
func (t *fakeTask) wanted() bool {
	return t.task.DesiredState == swarm.TaskStateRunning || t.task.DesiredState == swarm.TaskStateReady
}

// up reports whether the task has a process: started, and not seen to have ended.
func (t *fakeTask) up() bool {
	return t.started && (t.task.Status.State == swarm.TaskStateRunning || t.task.Status.State == swarm.TaskStateStarting)
}

// fakeEvent is a start or a stop a hook is told of, once the fake is unlocked.
type fakeEvent struct {
	hook func(ServiceContainer)
	c    ServiceContainer
}

// following is one pass over a followed service: the configuration it was read from, and what to tell the hooks.
type following struct {
	f      *Fake
	cfg    FakeConfig
	s      *fakeFollowed
	spec   swarm.ServiceSpec
	events *[]fakeEvent
}

// RunServiceContainers follows the configured replicated service from now on: it has the tasks and containers that its
// spec calls for, and they move as swarm moves them after a write of the service, a stop or an exit of a container, a
// restart of the engine and a lost leader. SetServiceTasks still replaces what /tasks says of it, for a task the rules
// here do not make (a second one, another node's); SetTaskState does not apply to it. It panics on a service it cannot
// follow, since a test would otherwise prove nothing.
func (f *Fake) RunServiceContainers(service string, options ServiceContainers) {
	defer f.await.notify()
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg := f.configLocked()
	fs, ok := cfg.resolveService(service)
	var spec swarm.ServiceSpec
	if ok {
		spec, ok = cfg.specOf(fs.ID)
	}
	if !ok || spec.Mode.Replicated == nil || spec.TaskTemplate.ContainerSpec == nil {
		panic("dockertest: not a replicated service with a container: " + service)
	}
	s := &fakeFollowed{id: fs.ID, options: options, ended: map[int]string{}}
	f.followed = append(f.followed, s)
	// What is there before the test looks is not told to the hooks.
	var events []fakeEvent
	f.follow(s, false, &events)
}

// StepService lets one of the things swarm does by itself after a while happen for the service, the first of these that
// there is: a replacement task has waited out the restart delay; the update monitor has seen the new task run, and the
// update is completed; the process of an image that exits when ready ends.
func (f *Fake) StepService(service string) {
	f.withFollowed(service, func(w *following) {
		if w.cfg.QuorumLost {
			return
		}
		waited := false
		for slot := 1; slot <= w.s.replicas; slot++ {
			if t := w.newest(slot); t != nil && t.waiting {
				t.waiting, waited = false, true
			}
		}
		if waited || w.completeUpdate() {
			return
		}
		for slot := 1; slot <= w.s.replicas; slot++ {
			t := w.newest(slot)
			if t == nil || t.task.Status.State != swarm.TaskStateRunning {
				continue
			}
			if image := w.image(t); image.Outcome == TaskExitsWhenReady {
				w.end(t, cmp.Or(image.ExitCode, 1))
			}
		}
	})
}

// HoldServiceStops keeps the containers of the service that swarm would stop running, as while a process takes its time
// to end: the tasks show what swarm wants of them, and a task that waits for the data is ready and not started.
func (f *Fake) HoldServiceStops(service string) {
	f.withFollowed(service, func(w *following) { w.s.held = true })
}

// LetServiceStops ends the containers HoldServiceStops kept.
func (f *Fake) LetServiceStops(service string) {
	f.withFollowed(service, func(w *following) { w.s.held = false })
}

// RegainQuorum gives the swarm the leader back that LoseQuorum took, and swarm catches up with what happened meanwhile.
func (f *Fake) RegainQuorum() {
	defer f.await.notify()
	f.mu.Lock()
	f.quorumLost = false
	f.mu.Unlock()
	f.followServices()
}

// withFollowed runs act on the followed service of that name or ID, brings it up to date and wakes Await. It panics on a
// service that is not followed.
func (f *Fake) withFollowed(service string, act func(w *following)) {
	defer f.await.notify()
	var events []fakeEvent
	func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		cfg := f.configLocked()
		fs, _ := cfg.resolveService(service)
		i := slices.IndexFunc(f.followed, func(s *fakeFollowed) bool { return s.id == fs.ID })
		if i < 0 {
			panic("dockertest: the service is not followed: " + service)
		}
		s := f.followed[i]
		spec, _ := cfg.specOf(s.id)
		act(&following{f: f, cfg: cfg, s: s, spec: spec, events: &events})
		f.follow(s, false, &events)
	}()
	tell(events)
}

// followServices brings every followed service up to date with what happened to its containers.
func (f *Fake) followServices() { f.followAll("") }

// serviceWritten brings every followed service up to date after a write of the service with this ID.
func (f *Fake) serviceWritten(id string) { f.followAll(id) }

func (f *Fake) followAll(written string) {
	var events []fakeEvent
	func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range slices.Clone(f.followed) {
			f.follow(s, s.id == written, &events)
		}
	}()
	tell(events)
}

func tell(events []fakeEvent) {
	for _, e := range events {
		if e.hook != nil {
			e.hook(e.c)
		}
	}
}

// specOf is the spec of the service with this ID as the engine answers it.
func (c FakeConfig) specOf(id string) (swarm.ServiceSpec, bool) {
	for _, s := range c.serviceList(false) {
		if s.ID == id {
			return s.Spec, true
		}
	}
	return swarm.ServiceSpec{}, false
}

// follow brings the service's tasks and containers to what its spec calls for. written says that the spec was just
// written. It does nothing that is done already, so it can run after anything. f.mu is held.
func (f *Fake) follow(s *fakeFollowed, written bool, events *[]fakeEvent) {
	cfg := f.configLocked()
	spec, found := cfg.specOf(s.id)
	w := &following{f: f, cfg: cfg, s: s, spec: spec, events: events}
	if !found {
		// The service is removed, and swarm takes its tasks and containers with it.
		for _, t := range slices.Clone(s.tasks) {
			w.remove(t)
		}
		f.followed = slices.DeleteFunc(f.followed, func(o *fakeFollowed) bool { return o == s })
		return
	}
	raw, err := json.Marshal(spec.TaskTemplate)
	if err != nil {
		panic("dockertest: " + err.Error())
	}
	replicas := 1
	if r := spec.Mode.Replicated; r != nil && r.Replicas != nil {
		replicas = int(*r.Replicas) //nolint:gosec // a test's replica count
	}
	if written {
		// A write clears the status; one that changes what the tasks of a running service are made of starts a rolling
		// update. A rollback keeps the status the write gave it. Going from no replicas to some is not an update.
		rolling := s.replicas > 0 && replicas > 0 && s.template != string(raw)
		s.state, s.message = "", ""
		switch st := f.svcState[s.id]; {
		case st.updateState != "":
			s.state, s.message, s.since = st.updateState, st.updateMessage, st.updateAt
		case rolling:
			s.state, s.message, s.since = updating, "update in progress", f.now()
		}
	}
	s.template, s.replicas = string(raw), replicas
	// Without a leader swarm schedules nothing: the containers go on as they are.
	if cfg.QuorumLost {
		return
	}
	w.observe()
	// One step can allow the next: an old task stops, and the new one may start.
	for w.schedule() || w.stop() || w.launch() {
	}
}

// observe moves the tasks by what became of their containers.
func (w *following) observe() {
	for _, t := range slices.Clone(w.s.tasks) {
		if !t.up() {
			continue
		}
		st := w.f.states[t.container]
		if st == removedState || !alive(st.state) {
			// The record does not say what swarm makes of a container a person removed; it is taken as killed.
			code := 137
			if run := w.f.life.runs[t.container]; st != removedState && run.exitCode != nil {
				code = *run.exitCode
			}
			w.tell(w.s.options.OnStop, t)
			// A task that swarm was removing goes with its container once it has ended, however it ended.
			if t.task.DesiredState == swarm.TaskStateRemove {
				t.started = false
				w.remove(t)
				continue
			}
			w.exited(t, code)
			continue
		}
		switch health := w.f.ctr.health[t.container]; {
		case health == "unhealthy" && t.task.DesiredState == swarm.TaskStateRunning && !w.s.held:
			// Swarm shuts the task down, and the process ends cleanly on the stop signal. While stops are held the
			// task stays as it is, unhealthy.
			w.halt(t)
			w.finish(t, swarm.TaskStateComplete, "", 0)
		case (health == "" || health == "healthy") && t.task.Status.State == swarm.TaskStateStarting:
			t.ran = true
			w.status(t, swarm.TaskStateRunning, "started")
		}
	}
}

// schedule makes the tasks the spec calls for and says which of them swarm no longer wants. It reports whether it
// changed anything.
func (w *following) schedule() bool {
	changed := false
	// Fewer replicas: the task of a slot that is gone is removed with its container; what had ended before stays.
	for _, t := range slices.Clone(w.s.tasks) {
		if t.task.Slot <= w.s.replicas || (!t.wanted() && t.task.DesiredState != swarm.TaskStateRemove) {
			continue
		}
		if w.s.held && t.up() {
			changed = w.want(t, swarm.TaskStateRemove) || changed
			continue
		}
		w.remove(t)
		changed = true
	}
	maps.DeleteFunc(w.s.ended, func(slot int, _ string) bool { return slot > w.s.replicas })
	startFirst := w.spec.UpdateConfig != nil && w.spec.UpdateConfig.Order == swarm.UpdateOrderStartFirst
	for slot := 1; slot <= w.s.replicas; slot++ {
		var current *fakeTask
		for _, t := range w.s.tasks {
			if t.task.Slot == slot && t.wanted() && t.template == w.s.template {
				current = t
			}
		}
		if current == nil && w.s.ended[slot] != w.s.template {
			current = w.newTask(slot, false)
			changed = true
		}
		for _, t := range w.s.tasks {
			if t.task.Slot != slot || t == current || !t.wanted() {
				continue
			}
			// With start-first the old task goes only once the new one runs; a new one that fails leaves it.
			if startFirst && t.up() && (current == nil || current.task.Status.State != swarm.TaskStateRunning) {
				continue
			}
			changed = w.want(t, swarm.TaskStateShutdown) || changed
		}
	}
	return changed
}

// stop ends the containers of the tasks swarm wants shut down, and reports whether it changed anything.
func (w *following) stop() bool {
	changed := false
	for _, t := range w.s.tasks {
		if t.task.DesiredState != swarm.TaskStateShutdown {
			continue
		}
		switch {
		case t.up() && !w.s.held:
			w.halt(t)
			changed = true
		case !t.started && !ended(t.task.Status.State):
			// Superseded before it started. The record does not say what becomes of its container; it stays created.
			w.status(t, swarm.TaskStateShutdown, "shutdown")
			changed = true
		}
	}
	return changed
}

// ended reports whether a task in this state is over.
func ended(state swarm.TaskState) bool {
	switch state {
	case swarm.TaskStateShutdown, swarm.TaskStateFailed, swarm.TaskStateComplete, swarm.TaskStateRejected:
		return true
	}
	return false
}

// launch starts the first task that is ready and may start, and reports whether there was one. With stop-first it may
// start once no task that swarm wants gone has its process any more.
func (w *following) launch() bool {
	for _, t := range w.s.tasks {
		if t.task.DesiredState != swarm.TaskStateReady || t.waiting || w.occupied(t.task.Slot) {
			continue
		}
		image := w.image(t)
		t.task.DesiredState = swarm.TaskStateRunning
		if image.Outcome == TaskRejected {
			w.finish(t, swarm.TaskStateRejected, cmp.Or(image.Err, "No such image: "+t.task.Spec.ContainerSpec.Image), 0)
			return true
		}
		health := w.cfg.HealthOnStart[t.task.Spec.ContainerSpec.Image]
		w.f.startedLocked(t.container, 0, health)
		t.started = true
		w.tell(w.s.options.OnStart, t)
		switch {
		case image.Outcome == TaskExits:
			code := cmp.Or(image.ExitCode, 1)
			w.end(t, code)
			w.tell(w.s.options.OnStop, t)
			w.exited(t, code)
		case health != "" && health != "healthy":
			w.status(t, swarm.TaskStateStarting, "starting")
		default:
			t.ran = true
			w.status(t, swarm.TaskStateRunning, "started")
		}
		return true
	}
	return false
}

// occupied reports whether a task of the slot that swarm wants gone still has its process, which a new one waits for.
func (w *following) occupied(slot int) bool {
	return slices.ContainsFunc(w.s.tasks, func(t *fakeTask) bool {
		return t.task.Slot == slot && !t.wanted() && t.up()
	})
}

// newTask makes a task for the slot from the spec as it is, with its container when its image gets that far: swarm makes
// the new container while the old one still runs. A replacement of a task that ended waits for StepService.
func (w *following) newTask(slot int, replacement bool) *fakeTask {
	s := w.s
	s.made++
	now := w.f.now()
	t := &fakeTask{template: s.template, waiting: replacement}
	t.task = swarm.Task{
		ID: fmt.Sprintf("%s-run-%04d", s.id, s.made), ServiceID: s.id, Slot: slot, NodeID: cmp.Or(w.cfg.SwarmNodeID, "node-1"),
		Spec: jsonCopy(w.spec.TaskTemplate), DesiredState: swarm.TaskStateReady,
	}
	t.task.Labels = maps.Clone(w.spec.Labels)
	t.task.CreatedAt, t.task.UpdatedAt = now, now
	delete(s.ended, slot)
	s.tasks = append(s.tasks, t)
	switch image := w.image(t); image.Outcome {
	case TaskPending:
		t.task.NodeID, t.task.DesiredState = "", swarm.TaskStateRunning
		w.status(t, swarm.TaskStatePending, "pending task scheduling")
		t.task.Status.Err = cmp.Or(image.Err, "no suitable node (scheduling constraints not satisfied on 1 node)")
	case TaskRejected:
		w.status(t, swarm.TaskStatePreparing, "preparing")
	default:
		w.create(t)
		w.status(t, swarm.TaskStateReady, "prepared")
	}
	w.trim(slot)
	return t
}

// create makes the task's container, not started, as the node's engine gets it from swarm.
func (w *following) create(t *fakeTask) {
	cs := t.task.Spec.ContainerSpec
	id := hexName("task", t.task.ID)
	name := w.spec.Name + "." + strconv.Itoa(t.task.Slot) + "." + t.task.ID
	labels := maps.Clone(cs.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, map[string]string{
		"com.docker.swarm.node.id":      t.task.NodeID,
		"com.docker.swarm.service.id":   w.s.id,
		"com.docker.swarm.service.name": w.spec.Name,
		"com.docker.swarm.task":         "",
		"com.docker.swarm.task.id":      t.task.ID,
		"com.docker.swarm.task.name":    name,
	})
	config := &container.Config{
		Image: cs.Image, Labels: labels, Env: cs.Env, Entrypoint: cs.Command, Cmd: cs.Args, WorkingDir: cs.Dir, User: cs.User,
		Healthcheck: cs.Healthcheck, StopSignal: cs.StopSignal,
	}
	var stopTimeout *int
	if cs.StopGracePeriod != nil {
		seconds := int(cs.StopGracePeriod.Seconds())
		stopTimeout, config.StopTimeout = &seconds, &seconds
	}
	img, _ := w.cfg.resolveImage(cs.Image)
	fc := FakeContainer{
		ID: id, Names: []string{"/" + name}, Image: cs.Image, ImageID: img.ID, State: "created", Status: "Created",
		Created: t.task.CreatedAt.Unix(), Labels: labels, StopSignal: cs.StopSignal, StopTimeout: stopTimeout,
		made: newFakeMade(id, container.CreateRequest{Config: config, HostConfig: &container.HostConfig{Mounts: cs.Mounts}}, img),
	}
	fc.Inspect.ImageID = img.ID
	for _, m := range cs.Mounts {
		if m.Source == "" {
			continue
		}
		fc.Mounts = append(fc.Mounts, m.Source)
		if fc.Inspect.MountTargets == nil {
			fc.Inspect.MountTargets = map[string]string{}
		}
		fc.Inspect.MountTargets[m.Source] = m.Target
	}
	for _, a := range t.task.Spec.Networks {
		n, ok := w.cfg.resolveNetwork(a.Target)
		if !ok {
			n = FakeNetwork{ID: a.Target, Name: a.Target}
		}
		if fc.Networks == nil {
			fc.Networks = map[string]FakeEndpoint{}
		}
		fc.Networks[n.Name] = FakeEndpoint{NetworkID: n.ID}
	}
	t.container = id
	w.f.ctr.created = append(w.f.ctr.created, fc)
	if w.f.states == nil {
		w.f.states = map[string]fakeState{}
	}
	w.f.states[id] = fakeState{"created", "Created"}
}

// trim removes the oldest tasks of the slot, and their containers, past what swarm keeps.
func (w *following) trim(slot int) {
	keep := w.cfg.HistoryLimit
	if keep <= 0 {
		keep = defaultHistory
	}
	over := -keep
	for _, t := range w.s.tasks {
		if t.task.Slot == slot {
			over++
		}
	}
	for _, t := range slices.Clone(w.s.tasks) {
		if over <= 0 {
			return
		}
		if t.task.Slot == slot && !t.wanted() && !t.up() {
			w.remove(t)
			over--
		}
	}
}

// remove takes the task and its container away, stopping it first.
func (w *following) remove(t *fakeTask) {
	if t.up() {
		w.halt(t)
	}
	if t.container != "" {
		w.f.states[t.container] = removedState
	}
	w.s.tasks = slices.DeleteFunc(w.s.tasks, func(o *fakeTask) bool { return o == t })
}

// halt is swarm's stop of a task's process: it ends cleanly on the stop signal, and the task is shut down.
func (w *following) halt(t *fakeTask) {
	w.end(t, 0)
	w.tell(w.s.options.OnStop, t)
	t.exit = 0
	w.status(t, swarm.TaskStateShutdown, "shutdown")
}

// end ends the process of the task's container with code.
func (w *following) end(t *fakeTask, code int) { w.f.endedLocked(t.container, code, false) }

// exited moves a task whose process ended by itself, or was ended by someone else than swarm.
func (w *following) exited(t *fakeTask, code int) {
	if code == 0 {
		w.finish(t, swarm.TaskStateComplete, "", 0)
		return
	}
	w.finish(t, swarm.TaskStateFailed, "task: non-zero exit ("+strconv.Itoa(code)+")", code)
}

// finish is the end of a task that swarm did not stop for a newer spec: swarm pauses an update whose new task never ran,
// and replaces the task as the restart condition says.
func (w *following) finish(t *fakeTask, state swarm.TaskState, errText string, code int) {
	wanted := t.wanted()
	t.exit = code
	t.task.DesiredState = swarm.TaskStateShutdown
	w.status(t, state, string(state))
	t.task.Status.Err = errText
	if !wanted || t.template != w.s.template || t.task.Slot > w.s.replicas {
		return
	}
	if !t.ran && w.s.state == updating {
		w.setStatus(updatePaused, "update paused due to failure or early termination of task "+t.task.ID)
	}
	condition := swarm.RestartPolicyConditionAny
	if p := w.spec.TaskTemplate.RestartPolicy; p != nil && p.Condition != "" {
		condition = p.Condition
	}
	if condition == swarm.RestartPolicyConditionNone || (condition == swarm.RestartPolicyConditionOnFailure && state == swarm.TaskStateComplete) {
		w.s.ended[t.task.Slot] = t.template
		return
	}
	w.newTask(t.task.Slot, true)
}

// completeUpdate ends an update or a rollback whose new tasks all run, and reports whether it did. The record has no
// measurement of a rollback asked for by the API; it is taken to end as an update does.
func (w *following) completeUpdate() bool {
	if w.s.state != updating && w.s.state != rollbackStarted {
		return false
	}
	for slot := 1; slot <= w.s.replicas; slot++ {
		if t := w.newest(slot); t == nil || t.template != w.s.template || t.task.Status.State != swarm.TaskStateRunning {
			return false
		}
	}
	if w.s.state == rollbackStarted {
		w.setStatus(rollbackCompleted, "rollback completed")
		return true
	}
	w.setStatus(updateCompleted, "update completed")
	return true
}

// setStatus is swarm's own change of the service's UpdateStatus, which moves the service's version.
func (w *following) setStatus(state, message string) {
	w.s.state, w.s.message = state, message
	if state != updatePaused {
		w.s.since = w.f.now()
	}
	st, ok := w.f.svcState[w.s.id]
	if !ok {
		fs, _ := w.cfg.resolveService(w.s.id)
		st = fakeServiceState{version: max(fs.Version, 1), spec: w.spec}
	}
	st.version++
	if w.f.svcState == nil {
		w.f.svcState = map[string]fakeServiceState{}
	}
	w.f.svcState[w.s.id] = st
}

// newest is the task of the slot that was made last among those swarm wants, or nil.
func (w *following) newest(slot int) *fakeTask {
	for _, t := range slices.Backward(w.s.tasks) {
		if t.task.Slot == slot && t.wanted() {
			return t
		}
	}
	return nil
}

// image is how the task's image behaves.
func (w *following) image(t *fakeTask) ServiceImage {
	return w.s.options.Images[t.task.Spec.ContainerSpec.Image]
}

// want changes what swarm wants of the task, and reports whether that was a change.
func (w *following) want(t *fakeTask, desired swarm.TaskState) bool {
	if t.task.DesiredState == desired {
		return false
	}
	t.task.DesiredState, t.waiting = desired, false
	return true
}

func (w *following) status(t *fakeTask, state swarm.TaskState, message string) {
	now := w.f.now()
	t.task.UpdatedAt = now
	t.task.Status = swarm.TaskStatus{State: state, Message: message, Timestamp: now, Err: t.task.Status.Err}
}

func (w *following) tell(hook func(ServiceContainer), t *fakeTask) {
	*w.events = append(*w.events, fakeEvent{hook: hook, c: ServiceContainer{TaskID: t.task.ID, ContainerID: t.container, Image: t.task.Spec.ContainerSpec.Image}})
}

// now is a time stamp later than every one given out before. f.mu is held.
func (f *Fake) now() time.Time {
	f.life.stamp()
	return f.life.last
}

// restartFollowed is what an engine restart does to the followed services: a running task's process is gone and the task
// failed, an update that was running reads completed, and a service without replicas loses its old tasks and their
// containers. It returns the containers it has dealt with. f.mu is held.
func (f *Fake) restartFollowed(cfg FakeConfig, events *[]fakeEvent) map[string]bool {
	mine := map[string]bool{}
	for _, s := range slices.Clone(f.followed) {
		spec, _ := cfg.specOf(s.id)
		w := &following{f: f, cfg: cfg, s: s, spec: spec, events: events}
		for _, t := range s.tasks {
			if t.container != "" {
				mine[t.container] = true
			}
		}
		if cfg.QuorumLost {
			// The processes are gone; swarm sees it once it has a leader.
			for _, t := range s.tasks {
				if t.up() && alive(f.states[t.container].state) {
					w.end(t, 255)
				}
			}
			continue
		}
		if s.replicas == 0 {
			for _, t := range slices.Clone(s.tasks) {
				w.remove(t)
			}
			continue
		}
		if s.state == updating {
			w.setStatus(updateCompleted, "update completed")
		}
		for _, t := range slices.Clone(s.tasks) {
			if !t.up() {
				continue
			}
			w.tell(s.options.OnStop, t)
			if s.options.GracefulRestart {
				name := spec.Name + "." + strconv.Itoa(t.task.Slot) + "." + t.task.ID
				f.states[t.container] = removedState
				w.finish(t, swarm.TaskStateFailed, "No such container: "+name, 255)
				continue
			}
			w.end(t, 255)
			w.exited(t, 255)
		}
	}
	return mine
}

// fakeServiceView is what the reads show of a followed service.
type fakeServiceView struct {
	tasks            []swarm.Task
	state, message   string
	since            time.Time
	running, desired uint64
}

// withFollowedServices returns c with the tasks, task counts and update statuses of the followed services, by service
// ID. The slice of rows is copied, so the Fake's own configuration is not touched.
func (c FakeConfig) withFollowedServices(followed []*fakeFollowed) FakeConfig {
	if len(followed) == 0 {
		return c
	}
	views := make(map[string]fakeServiceView, len(followed))
	for _, s := range followed {
		v := fakeServiceView{state: s.state, message: s.message, since: s.since, desired: uint64(s.replicas)} //nolint:gosec // not negative
		for _, t := range s.tasks {
			task := t.task
			// A task that has not been started shows no container.
			if t.started {
				task.Status.ContainerStatus = &swarm.ContainerStatus{ContainerID: t.container, ExitCode: t.exit}
			}
			if task.Status.State == swarm.TaskStateRunning && task.DesiredState == swarm.TaskStateRunning {
				v.running++
			}
			v.tasks = append(v.tasks, task)
		}
		views[s.id] = v
	}
	c.followed = views
	rows := slices.Clone(c.ServiceRows)
	for i, fs := range rows {
		v, ok := views[fs.ID]
		if !ok {
			continue
		}
		fs.Running, fs.Desired = v.running, v.desired
		fs.UpdateState, fs.UpdateMessage, fs.UpdateStartedAt, fs.UpdateCompletedAt = v.state, v.message, time.Time{}, time.Time{}
		if v.state != "" {
			fs.UpdateStartedAt = v.since
			if v.state == updateCompleted || v.state == rollbackCompleted {
				fs.UpdateCompletedAt = v.since
			}
		}
		rows[i] = fs
	}
	c.ServiceRows = rows
	return c
}
