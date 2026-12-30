// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// deploys writes the service with image, as a deploy by somebody does, and lets swarm get on with it.
func (s *serviceScene) deploys(image string) {
	s.t.Helper()
	ctx := testsupport.Context(s.t)
	detail, _, err := s.client.ServiceInspect(ctx, svcID)
	if err != nil {
		s.t.Fatal(err)
	}
	var spec map[string]any
	if err := json.Unmarshal(s.spec(), &spec); err != nil {
		s.t.Fatal(err)
	}
	task, _ := spec["TaskTemplate"].(map[string]any)
	cs, ok := task["ContainerSpec"].(map[string]any)
	if !ok {
		s.t.Fatal("the spec has no container spec")
	}
	cs["Image"] = image
	raw, err := json.Marshal(spec)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.client.ServiceSpecUpdate(ctx, svcID, detail.Version, raw); err != nil {
		s.t.Fatal(err)
	}
	for range 3 {
		s.fake.StepService(svcName)
	}
}

// failedDeployBefore is an earlier deploy of the version the update moves to that did not come up: swarm started it
// beside the old server, as start-first does, it ended for the data the old one holds, and the service was brought back
// to the old image, by swarm or by hand. The old server runs on, the failed tasks of the new image stay in swarm's
// list, newer than the old server's own task, and what swarm keeps of the spec before names the new image.
func (s *serviceScene) failedDeployBefore() {
	s.t.Helper()
	before := s.images[newPinned]
	s.images[newPinned] = dockertest.ServiceImage{Outcome: dockertest.TaskExits, ExitCode: 1}
	s.mu.Lock()
	// The server of the deploy gets nowhere: it writes nothing into the data and says nothing.
	made, silent, onStart := s.made, s.silent, s.onStart
	s.made, s.silent, s.onStart = []string{"deployed-before"}, true, nil
	s.mu.Unlock()
	s.deploys(newPinned)
	if image, _, err := svcspec.Read(s.spec()); err != nil || image != oldPinned {
		s.deploys(oldPinned)
	}
	s.images[newPinned] = before
	if before == (dockertest.ServiceImage{}) {
		delete(s.images, newPinned)
	}
	s.mu.Lock()
	s.made, s.silent, s.onStart = made, silent, onStart
	s.mu.Unlock()

	if !slices.ContainsFunc(s.tasksNow(), func(r dockerx.TaskRow) bool {
		return r.Image == newPinned && r.ContainerID != "" && r.State != "running"
	}) || s.running() == "" || s.replicas() != 1 {
		s.t.Fatalf("the earlier deploy left no failed task beside the old server: %+v", s.tasksNow())
	}
	if raw := s.fake.ServiceUpdates(); len(raw) == 0 {
		s.t.Fatal("nothing was deployed")
	}
}

// leftoverScene is a service scene after failedDeployBefore.
func leftoverScene(t *testing.T) *serviceScene {
	t.Helper()
	s := newServiceScene(t, nil)
	s.failedDeployBefore()
	return s
}

// tasksNow are the IDs of the tasks swarm lists for the service.
func (s *serviceScene) tasksNow() []dockerx.TaskRow {
	s.t.Helper()
	rows, err := s.client.Tasks(testsupport.Context(s.t), dockerx.TaskFilter{ServiceIDs: []string{svcID}})
	if err != nil {
		s.t.Fatal(err)
	}
	return rows
}

// watched is the task of the container the journal says the helper watched.
func (s *serviceScene) watched() dockerx.TaskRow {
	s.t.Helper()
	id := s.journal().NewContainerID
	for _, r := range s.tasksNow() {
		if r.ContainerID == id && id != "" {
			return r
		}
	}
	s.t.Fatalf("no task has the watched container %q", id)
	return dockerx.TaskRow{}
}

// A task that an earlier deploy of the same image left behind is no sign of this update (B-CR-02): the new version is
// found among the tasks swarm made for the helper's write, and passes.
func TestServiceLeftoverTasksOfTheSameImage(t *testing.T) {
	s := leftoverScene(t)
	before := s.tasksNow()
	s.swarmActs()

	s.updated()

	if task := s.watched(); slices.ContainsFunc(before, func(r dockerx.TaskRow) bool { return r.ID == task.ID }) {
		t.Errorf("the helper watched task %s, which was there before the update", task.ID)
	}
}

// With such tasks there, a new version that really fails is still judged by its own task, and the old server that is
// brought back is a task of the way back.
func TestServiceLeftoverTasksWithAFailingVersion(t *testing.T) {
	s := leftoverScene(t)
	before := s.tasksNow()
	s.images[newPinned] = dockertest.ServiceImage{Outcome: dockertest.TaskExits, ExitCode: 3}
	s.swarmActs()

	if err := s.run(testsupport.Context(t)); err == nil {
		t.Fatalf("the update worked\n%s", s.logs)
	}

	res := s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
	if res.ExitCode == nil || *res.ExitCode != 3 {
		t.Errorf("exit code %v, want the new task's 3", res.ExitCode)
	}
	old := s.running()
	for _, r := range before {
		if r.ContainerID == old {
			t.Errorf("the old server after the way back is the task %s from before the update", r.ID)
		}
	}
}

// Where the tasks of the time before cannot be written down nothing is switched: a helper that was started again could
// not tell them from the tasks of its own write.
func TestServiceNothingIsSwitchedWithoutTheRecord(t *testing.T) {
	s := newServiceScene(t, func(set serviceSetup) {
		set.cfg.FailRead = func(path string) string {
			if strings.HasPrefix(path, "/tasks") {
				return "the daemon is unwell"
			}
			return ""
		}
	})

	if err := s.run(testsupport.Context(t)); err == nil {
		t.Fatalf("the update worked\n%s", s.logs)
	}

	res := s.ended(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonCreateFailed)
	if !res.NothingChanged {
		t.Errorf("result %+v, want one that says that nothing changed", res)
	}
	if updates := s.fake.ServiceUpdates(); len(updates) != 0 {
		t.Errorf("the service was written %d times", len(updates))
	}
}
