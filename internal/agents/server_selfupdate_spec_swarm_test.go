// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build swarm

package agents_test

// A swarm service can name a spec that no task of it runs: after a deploy that failed and, starting the new task first,
// left the old one running. An update is refused while that is so, since a way back would go to what the service names.
// And the tasks of such a deploy stay in swarm's history, where they are not those of a later update to the same image.

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// What an install that is sound goes through passes the swarm check: nothing here may hold an update back.
func (s *selfHost) serviceThatRunsWhatItNames() {
	t := s.t
	s.makeHandService(selfNewTag, "--no-resolve-image")
	if image := specImage(s.service(selfHand).Spec); strings.Contains(image, "@") {
		t.Fatalf("the service's image is %s, want one that was not resolved", image)
	}
	s.awaitSwarmCheck("of a service as it was created", "passed", "")

	// Started first, a new task would wait for good for the published port that the old one holds.
	change := "docker service update --detach --no-resolve-image --update-order stop-first "
	s.sh(change + "--force " + selfHand)
	s.awaitUpdateState(selfHand, "completed")
	s.awaitSwarmCheck("after a forced update", "passed", "")

	s.sh(change + "--label-add com.example.new=1 " + selfHand)
	s.awaitSwarmCheck("after a change of the labels alone", "passed", "")

	s.sh("docker service scale --detach " + selfHand + "=0")
	testsupport.Poll(t, 3*time.Minute, "the server to have stopped", func() (bool, string) {
		out := strings.TrimSpace(s.sh("docker ps -q --filter label=com.docker.swarm.service.name=" + selfHand))
		return out == "", out
	})
	s.sh("docker service scale --detach " + selfHand + "=1")
	s.connect("docker service ps --no-trunc " + selfHand)
	s.signIn()
	s.awaitSwarmCheck("after a change of the replicas and back", "passed", "")

	s.failedDeploy(selfHand, selfRepo+":"+selfNewTag, "rollback", "rollback_completed")
	s.awaitSwarmCheck("after a finished rollback", "passed", "")

	s.deployStack(selfNewTag, "--resolve-image never")
	if image := specImage(s.service(selfService).Spec); strings.Contains(image, "@") {
		t.Fatalf("the stack's image is %s, want one that was not resolved", image)
	}
	s.awaitSwarmCheck("of a stack deployed without resolving the image", "passed", "")
}

// A deploy of the release failed and was paused: the old task runs on, and the start is refused. After the rollback the
// update to that release goes through, past the tasks that the failed deploy left.
func (s *selfHost) serviceUpdatedAfterFailedDeploy() {
	t := s.t
	s.makeHandService(selfNewTag, "")
	s.download(selfNewTag)

	s.failedDeploy(selfHand, s.pinned(selfNewTag), "pause", "paused")
	s.oneServer(selfHand)
	s.awaitSwarmCheck("while the service names what does not run", "failed", "spec_not_running")
	s.startRefused("spec_not_running")
	s.sh("docker service rollback --detach " + selfHand)
	s.awaitUpdateState(selfHand, "rollback_completed")

	was := s.service(selfHand)
	before := s.runningTask(selfHand)
	s.leftTasks(selfHand, selfNewTag)
	s.start()
	s.wantResult(s.awaitResult(nil), selfupdatewire.OutcomeUpdated)
	if last := s.awaitEnd("v" + selfNewTag); last.Outcome != "updated" || !last.Service {
		t.Errorf("the state route says %+v", last)
	}
	s.ranImage(selfNewTag)
	s.wantUpdatedService(selfHand, was, before)
	s.hasEnvironment("this-swarm")
}

// A deploy of the release failed and swarm rolled it back. The update to that release, whose server then changes the
// schema and ends, is watched by its own task, and goes back.
func (s *selfHost) serviceRolledBackAfterFailedDeploy() {
	s.makeHandService(selfBadTag, "")
	schema := s.database()
	s.download(selfBadTag)

	s.failedDeploy(selfHand, s.pinned(selfBadTag), "rollback", "rollback_completed")
	s.awaitSwarmCheck("after swarm rolled the deploy back", "passed", "")

	was := s.service(selfHand)
	before := s.runningTask(selfHand)
	s.leftTasks(selfHand, selfBadTag)
	s.start()
	s.wantResult(s.awaitResult(nil), selfupdatewire.OutcomeRolledBack)
	last := s.awaitEnd("v" + selfOldTag)
	s.ranImage(selfBadTag)
	s.wantRolledBack(last, selfBadTag, true)
	s.wantRolledBackService(selfHand, was, before)
	s.hasEnvironment("this-swarm")
	s.wantDatabaseAfterStop(selfHand, schema)
}

// failedDeploy deploys image to the service with a command that ends at once and does not touch the data: the new task
// fails, and, being started first, has left the old one running. ends is the state swarm's update then comes to. The
// deploy publishes no port, or swarm would not place the new task beside the old one.
func (s *selfHost) failedDeploy(service, image, onFailure, ends string) {
	s.t.Helper()
	s.sh("docker service update --detach --no-resolve-image --image " + image + " --args no-such-command" +
		" --publish-rm published=7480,target=7480,mode=host --update-failure-action " + onFailure + " " + service)
	s.awaitUpdateState(service, ends)
}

func (s *selfHost) awaitUpdateState(service, state string) {
	s.t.Helper()
	testsupport.Poll(s.t, 3*time.Minute, "swarm's update to be "+state, func() (bool, string) {
		is := strings.TrimSpace(s.sh("docker service inspect -f '{{if .UpdateStatus}}{{.UpdateStatus.State}}{{end}}' " + service))
		return is == state, is
	})
}

// leftTasks fails the case unless swarm still lists a failed task with the image of tag, without which it shows nothing.
func (s *selfHost) leftTasks(service, tag string) {
	s.t.Helper()
	out := s.sh("docker service ps --no-trunc --format '{{.Image}} {{.CurrentState}}' " + service)
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, ":"+tag) && strings.Contains(line, "Failed") {
			return
		}
	}
	s.t.Fatalf("swarm lists no failed task with the image of %s:\n%s", tag, out)
}

type selfCheck struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Reason string `json:"reason"`
}

// awaitSwarmCheck waits until the swarm check of the readiness is in the state given for the reason given.
func (s *selfHost) awaitSwarmCheck(when, state, reason string) {
	s.t.Helper()
	testsupport.Poll(s.t, 2*time.Minute, "the swarm check "+state+" "+when, func() (bool, string) {
		var readiness selfReadiness
		s.call(http.MethodGet, "/api/settings/update-readiness", nil, http.StatusOK, &readiness)
		for _, c := range readiness.Checks {
			if c.ID == "swarm" {
				return c.State == state && c.Reason == reason, c.State + " " + c.Reason
			}
		}
		return false, "no swarm check"
	})
}

// startRefused fails the case unless a start is refused for the swarm check alone, for the reason given.
func (s *selfHost) startRefused(reason string) {
	s.t.Helper()
	var readiness selfReadiness
	s.call(http.MethodGet, "/api/settings/update-readiness", nil, http.StatusOK, &readiness)
	code, _, answer := s.api(http.MethodPost, "/api/settings/self-update/start",
		map[string]string{"currentPassword": s.password, "confirmation": readiness.Confirmation})
	var refusal struct {
		Checks []selfCheck `json:"checks"`
	}
	if code != http.StatusConflict || json.Unmarshal(answer, &refusal) != nil {
		s.t.Fatalf("the start was answered with %d: %s", code, problemOf(answer))
	}
	var not []selfCheck
	for _, c := range refusal.Checks {
		if c.State != "passed" {
			not = append(not, c)
		}
	}
	if len(not) != 1 || not[0] != (selfCheck{ID: "swarm", State: "failed", Reason: reason}) {
		s.t.Errorf("the start was refused for %+v (%s)", not, problemOf(answer))
	}
}
