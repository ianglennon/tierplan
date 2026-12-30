// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build swarm

package agents_test

// The update of TierPlan's own server on a real swarm (Phase 53), forward and back: the stack of the install guide and a
// service made by hand, on a throwaway swarm of one node. What the two real-engine tests share is in
// server_selfupdate_host_test.go.
//
// A stack is the swarm service that stands for the failing image here, and one is enough on a real engine (D-38). The
// helper branches on the plan's service block alone, which names a service by its ID and has no field for a stack;
// `docker service create` and `docker stack deploy` give the same kind of object, and the stack's labels stay in the raw
// spec like every other label. So the way back of a service made by hand is the same code with the same calls. The stack
// is taken because it has one thing more that must survive, its labels, and because the file that drifts belongs to it.
// TestServiceBack (internal/selfupdate/helper) runs without a stack's labels, and the dev swarm run of 53-24 shows the
// hand-made one going back.

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	selfStack   = "tierplan"
	selfService = "tierplan_tierplan"
	selfAgent   = "tierplan-agent"
	selfHand    = "tierplan-hand"
	// selfData is the folder of the stack's data volume on the node, selfHandData that of the hand-made service's.
	selfData     = "/var/lib/docker/volumes/tierplan_tierplan-data/_data"
	selfHandData = "/var/lib/docker/volumes/hand-data/_data"
	selfFile     = "/tierplan.yml"
)

// TestServerSelfUpdate, the four updates with the node and its images, took on the dev host without -race: 212 s on
// Engine 29 and 240 s on Engine 24. With TestServerSelfUpdateCompose that is seven updates in 332 s and 377 s. The three
// cases of server_selfupdate_spec_swarm_test.go came after those times.
func TestServerSelfUpdate(t *testing.T) {
	requireSelfImages(t)
	host := dockertest.StartSwarm(t, "", 1, 0).Managers[0]
	dockertest.LoadImage(t, dockertest.LocalAgentImage, host)
	s := newSelfHost(t, host)
	// The agent that the old server's install command names.
	s.publish(dockertest.LocalAgentImage, selfRepo+"-agent:"+selfOldTag)

	t.Run("stack_updated", func(t *testing.T) { s.on(t).stackUpdated() })
	t.Run("stack_failed_after_schema_change", func(t *testing.T) { s.on(t).stackFailedAfterSchemaChange() })
	t.Run("service_updated", func(t *testing.T) { s.on(t).serviceUpdated() })
	t.Run("engine_restart_while_watching", func(t *testing.T) { s.on(t).engineRestartWhileWatching() })
	t.Run("service_that_runs_what_it_names", func(t *testing.T) { s.on(t).serviceThatRunsWhatItNames() })
	t.Run("service_updated_after_failed_deploy", func(t *testing.T) { s.on(t).serviceUpdatedAfterFailedDeploy() })
	t.Run("service_rolled_back_after_failed_deploy", func(t *testing.T) { s.on(t).serviceRolledBackAfterFailedDeploy() })
}

func (s *selfHost) stackUpdated() {
	t := s.t
	s.deployStack(selfNewTag)
	s.makeSwarmRows()

	was := s.service(selfService)
	before := s.runningTask(selfService)
	sum := s.sums(selfFile)
	s.download(selfNewTag)
	s.start()
	s.wantResult(s.awaitResult(s.noneRejected(selfService)), selfupdatewire.OutcomeUpdated)
	if last := s.awaitEnd("v" + selfNewTag); last.Outcome != "updated" || last.To != "v"+selfNewTag || !last.Service {
		t.Errorf("the state route says %+v", last)
	}

	s.wantUpdatedService(selfService, was, before)
	s.ranImage(selfNewTag)
	s.checkRows()
	s.wantPlan(was, before.NodeID)
	s.noMarker()
	if got := s.sums(selfFile); got != sum {
		t.Errorf("the stack file changed: %s, was %s", got, sum)
	}
}

// The new server applies a migration and ends. Swarm has no registry from the end of the download to the end of the
// update, so the new task and, after it, the task of the old image both start from what the node holds (D-19).
func (s *selfHost) stackFailedAfterSchemaChange() {
	t := s.t
	s.deployStack(selfBadTag)
	s.makeSwarmRows()

	was := s.service(selfService)
	before := s.runningTask(selfService)
	sum := s.sums(selfFile)
	schema := s.database()
	s.download(selfBadTag)
	s.registryAway(s.pinned(selfBadTag))
	s.start()
	res := s.awaitResult(s.noneRejected(selfService))
	s.wantResult(res, selfupdatewire.OutcomeRolledBack)
	last := s.awaitEnd("v" + selfOldTag)
	s.registryBack()
	s.noneRejected(selfService)()
	s.ranImage(selfBadTag)

	s.wantRolledBack(last, selfBadTag, true)
	s.wantRolledBackService(selfService, was, before)
	s.checkRows()
	s.noMarker()
	if got := s.sums(selfFile); got != sum {
		t.Errorf("the stack file changed: %s, was %s", got, sum)
	}
	s.wantDatabaseAfterStop(selfService, schema)
}

// A service made with docker service create, with everything of its owner's that the two writes of an update must leave:
// a secret, a config, labels, a health check and update settings that start the new task first.
func (s *selfHost) serviceUpdated() {
	t := s.t
	s.makeHandService(selfNewTag, "")

	was := s.service(selfHand)
	before := s.runningTask(selfHand)
	// What the comparison below is worth depends on the spec having all of it.
	cs := containerSpec(was.Spec)
	for _, field := range []string{"Secrets", "Configs", "Labels", "Healthcheck"} {
		if cs[field] == nil {
			t.Fatalf("the service's spec has no %s", field)
		}
	}
	if owner, _ := was.Spec["Labels"].(map[string]any); owner["com.example.owner"] != "me" {
		t.Fatalf("the service's labels are %v", was.Spec["Labels"])
	}
	if update, _ := was.Spec["UpdateConfig"].(map[string]any); update["Order"] != "start-first" {
		t.Fatalf("the service's update settings are %v", was.Spec["UpdateConfig"])
	}

	s.download(selfNewTag)
	s.registryAway(s.pinned(selfNewTag))
	s.start()
	s.wantResult(s.awaitResult(s.noneRejected(selfHand)), selfupdatewire.OutcomeUpdated)
	last := s.awaitEnd("v" + selfNewTag)
	s.registryBack()
	if last.Outcome != "updated" || last.To != "v"+selfNewTag || !last.Service || last.SettingsNotRestored {
		t.Errorf("the state route says %+v", last)
	}
	s.noneRejected(selfHand)()
	s.ranImage(selfNewTag)

	s.wantUpdatedService(selfHand, was, before)
	s.hasEnvironment("this-swarm")
	s.noMarker()
}

// makeHandService makes TierPlan's service anew as a person would with docker service create, with the release of tag on
// offer, finishes the setup and adds an environment. flags are more of docker service create's.
func (s *selfHost) makeHandService(tag, flags string) {
	s.t.Helper()
	s.wipeSwarm()
	s.releases(selfOldTag, tag)
	s.data, s.dump = selfHandData, swarmDump(selfHand)
	s.sh("printf made-up-by-the-test | docker secret create hand-secret - >/dev/null && " +
		"printf a-config | docker config create hand-config - >/dev/null")
	s.sh("docker service create --detach " + flags + " --name " + selfHand + " --replicas 1 --constraint node.hostname==" + s.node.Hostname +
		" --publish published=7480,target=7480,mode=host" +
		" --mount type=volume,source=hand-data,target=/data" +
		" --mount type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock" +
		" --mount type=bind,source=/selfupdatetest,target=/selfupdatetest,readonly" +
		" --secret hand-secret --config source=hand-config,target=/hand-config" +
		" --label com.example.owner=me --container-label com.example.mine=yes" +
		" --env SELF_UPDATE_TEST_MARKER=" + selfMarker +
		" --health-interval 20s --health-timeout 7s --health-retries 4 --health-start-period 35m" +
		" --update-order start-first --update-parallelism 2 --update-failure-action continue --update-delay 3s" +
		" --stop-grace-period 30s " + selfRepo + ":" + selfOldTag)
	s.connect("docker service ps --no-trunc " + selfHand)
	s.setUp("label=com.docker.swarm.service.name=" + selfHand)
	s.makeEnvironment("agent", "this-swarm")
}

// The engine is stopped while the helper watches the new server, and started again. That ends the new server's task, so
// the update is usually rolled back (D-29); a watch that had passed by then ends as updated. Either way the data is right.
func (s *selfHost) engineRestartWhileWatching() {
	t := s.t
	s.deployStack(selfNewTag)
	s.makeEnvironment("agent", "this-swarm")

	was := s.service(selfService)
	before := s.runningTask(selfService)
	sum := s.sums(selfFile)
	schema := s.database()
	s.download(selfNewTag)
	s.start()
	testsupport.Poll(t, 5*time.Minute, "the new server to be watched", func() (bool, string) {
		j := s.journal()
		return j.Step == selfupdatewire.StepObserving && j.NewContainerID != "", string(j.Step)
	})
	if res, there := s.result(); there {
		t.Fatalf("the update had ended as %s before the engine was stopped", res.Outcome)
	}
	if err := dockertest.StopNode(execCtx(t, 3*time.Minute), s.node); err != nil {
		t.Fatal(err)
	}
	if err := dockertest.StartNode(execCtx(t, 3*time.Minute), s.node); err != nil {
		t.Fatal(err)
	}
	s.cutOff()
	s.registryBack()
	s.followHelper()

	res := s.awaitResult(nil)
	t.Logf("after the restart of the engine the update ended as %s (%s)", res.Outcome, res.Reason)
	switch res.Outcome {
	case selfupdatewire.OutcomeUpdated:
		s.awaitEnd("v" + selfNewTag)
		s.wantUpdatedService(selfService, was, before)
	case selfupdatewire.OutcomeRolledBack:
		last := s.awaitEnd("v" + selfOldTag)
		if last.Outcome != "rolled_back" || !last.DataRestored || last.SettingsNotRestored {
			t.Errorf("the state route says %+v", last)
		}
		s.wantRolledBackService(selfService, was, before)
	default:
		t.Fatalf("the update ended as %s at %s (%s)", res.Outcome, res.Step, res.Reason)
	}
	s.hasEnvironment("this-swarm")
	if got := s.sums(selfFile); got != sum {
		t.Errorf("the stack file changed: %s, was %s", got, sum)
	}
	s.wantDatabaseAfterStop(selfService, schema)
}

// swarmDump are the lines that say why a case on a swarm failed, for the service named.
func swarmDump(service string) []string {
	return []string{
		"docker service ps --no-trunc " + service,
		"docker service logs --tail 120 " + service + " 2>&1 | grep -viE 'token|password'",
		"docker service logs --tail 20 " + selfAgent + " 2>&1 | grep -viE 'token|password'",
	}
}

// wipeSwarm removes what an earlier case left: every service, and with them their containers, the stack's network, the
// data, the secret and the config. The registry and its images stay.
func (s *selfHost) wipeSwarm() {
	s.t.Helper()
	s.sh("docker stack rm " + selfStack + " >/dev/null 2>&1; docker service rm " + selfAgent + " " + selfHand + " >/dev/null 2>&1; true")
	testsupport.Poll(s.t, 3*time.Minute, "the services of the case before to be gone", func() (bool, string) {
		left := strings.TrimSpace(s.sh("docker ps -a --filter label=com.docker.swarm.service.id --format '{{.Names}}'; " +
			"docker network ls -q --filter label=com.docker.stack.namespace=" + selfStack))
		return left == "", left
	})
	s.sh("docker ps -aq --filter label=tierplan.role=update-helper | xargs -r docker rm -f >/dev/null; " +
		"docker volume prune -af >/dev/null; docker secret rm hand-secret >/dev/null 2>&1; docker config rm hand-config >/dev/null 2>&1; " +
		"pkill -f '[d]ocker logs -f'; pkill -f '[d]ocker events'; rm -f /helper.log /started.log; true")
	if left := strings.TrimSpace(s.sh("docker volume ls -q | grep -E 'tierplan|hand-data' || true")); left != "" {
		s.t.Fatalf("volumes of the case before are left: %s", left)
	}
}

// deployStack deploys the stack anew with the old release, with the release of tag on offer, and finishes the setup.
// flags are more of docker stack deploy's.
func (s *selfHost) deployStack(tag string, flags ...string) {
	s.t.Helper()
	s.wipeSwarm()
	s.releases(selfOldTag, tag)
	s.data, s.dump = selfData, swarmDump(selfService)
	s.write(selfFile, s.stackFile())
	s.sh("docker stack deploy " + strings.Join(flags, " ") + " -c " + selfFile + " " + selfStack)
	s.connect("docker service ps --no-trunc " + selfService)
	s.setUp("label=com.docker.swarm.service.name=" + selfService)
}

// stackFile is the stack file of the install guide, for this node, with the old release, the test's releases mounted, a
// variable whose value no file of an update may hold, and update settings of the owner's that differ from those of the
// switch, so that it shows that they come back.
func (s *selfHost) stackFile() []byte {
	s.t.Helper()
	file := s.guideBlock("../../docs/install-in-swarm.md", "## The stack file")
	file = s.replaced(file, `image: ghcr\.io/ianglennon/tierplan:\S+`, "image: "+selfRepo+":"+selfOldTag+
		"\n    environment:\n      - SELF_UPDATE_TEST_MARKER="+selfMarker)
	file = s.replaced(file, `- /var/run/docker\.sock:/var/run/docker\.sock\n`,
		"- /var/run/docker.sock:/var/run/docker.sock\n      - /selfupdatetest:/selfupdatetest:ro\n")
	file = s.replaced(file, `parallelism: 1\n`, "parallelism: 2\n        failure_action: rollback\n")
	file = s.replaced(file, `NODE-HOSTNAME`, s.node.Hostname)
	return []byte(file)
}

// makeSwarmRows makes rows that have to outlive the update: the environment of this swarm, which is added through agents
// as the server's own host is a node of it, and a stack in it.
func (s *selfHost) makeSwarmRows() {
	s.t.Helper()
	var added struct {
		ID      string `json:"id"`
		Install struct {
			Swarm struct {
				Command string `json:"command"`
			} `json:"swarm"`
		} `json:"install"`
	}
	s.call(http.MethodPost, "/api/environments", map[string]string{"kind": "agent", "name": "this-swarm"}, http.StatusCreated, &added)
	s.envID = added.ID
	// An update of the agent is none of this test, and one that runs would hold the server's own update back.
	s.call(http.MethodPatch, "/api/env/"+s.envID, map[string]bool{"autoUpdate": false}, http.StatusOK, nil)

	// The agent reaches the server at the public URL, which is localhost: on the node's own network that is the port
	// the server's task publishes there. The command holds the join token, so nothing of it is printed.
	command := strings.Replace(added.Install.Swarm.Command, "docker service create ", "docker service create --network host ", 1)
	if command == added.Install.Swarm.Command {
		s.t.Fatal("the answer holds no command that creates the agent's service")
	}
	if _, err := s.node.Sh(execCtx(s.t, 3*time.Minute), command); err != nil {
		s.t.Fatal("the install command of the agent failed")
	}
	s.makeStack(3 * time.Minute)
}

// selfServiceDoc is what docker service inspect says, as far as the test reads it.
type selfServiceDoc struct {
	ID           string
	Spec         map[string]any
	PreviousSpec map[string]any
}

func (s *selfHost) service(name string) selfServiceDoc {
	s.t.Helper()
	var docs []selfServiceDoc
	if err := json.Unmarshal([]byte(s.sh("docker service inspect "+name)), &docs); err != nil || len(docs) != 1 {
		s.t.Fatalf("inspect the service: %v (%d services)", err, len(docs))
	}
	return docs[0]
}

func containerSpec(spec map[string]any) map[string]any {
	task, _ := spec["TaskTemplate"].(map[string]any)
	cs, _ := task["ContainerSpec"].(map[string]any)
	return cs
}

// specImage is the image that a service's spec names, empty for a spec that names none.
func specImage(spec map[string]any) string {
	image, _ := containerSpec(spec)["Image"].(string)
	return image
}

// withImage is spec with another image, spec itself unchanged.
func withImage(t *testing.T, spec map[string]any, image string) map[string]any {
	t.Helper()
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	cs := containerSpec(out)
	if cs == nil {
		t.Fatal("the service's spec has no container spec")
	}
	cs["Image"] = image
	return out
}

type selfTask struct {
	ID, NodeID string
	Status     struct{ State string }
	Spec       struct{ ContainerSpec struct{ Image string } }
}

// runningTask is the one task of the service that swarm wants running, once its container is started. It is not waited
// to be healthy: below Engine 25 the image's first health probe comes 30 seconds after the start, and that the server
// answers is asked of the server itself.
func (s *selfHost) runningTask(service string) selfTask {
	s.t.Helper()
	var task selfTask
	testsupport.Poll(s.t, 3*time.Minute, "one running task of the service", func() (bool, string) {
		out := s.sh("ids=$(docker service ps -q --filter desired-state=running " + service + "); " +
			"if [ -n \"$ids\" ]; then docker inspect $ids; else echo '[]'; fi")
		var tasks []selfTask
		if err := json.Unmarshal([]byte(out), &tasks); err != nil {
			s.t.Fatalf("inspect the tasks: %v", err)
		}
		if len(tasks) != 1 {
			return false, fmt.Sprintf("%d tasks", len(tasks))
		}
		task = tasks[0]
		return task.Status.State == "running" || task.Status.State == "starting", task.Status.State
	})
	return task
}

// noneRejected fails the case when swarm has rejected a task of the service, as it does for an image it cannot get.
func (s *selfHost) noneRejected(service string) func() {
	return func() {
		s.t.Helper()
		if out := s.sh("docker service ps --no-trunc --format '{{.CurrentState}} {{.Error}}' " + service); strings.Contains(out, "Rejected") {
			s.t.Fatalf("swarm rejected a task:\n%s", out)
		}
	}
}

// oneServer fails the case unless one container of the service runs.
func (s *selfHost) oneServer(service string) {
	s.t.Helper()
	running := strings.Fields(s.sh("docker ps -q --filter label=com.docker.swarm.service.name=" + service))
	if len(running) != 1 {
		s.t.Errorf("%d containers of the service run", len(running))
	}
}

// wantUpdatedService fails unless the service is the one it was, with one new task on the same node with the new image by
// digest, and a spec that differs from the earlier one in the image alone. The helper wrote it twice: the new image with
// the update settings of the switch, and then the owner's settings again.
func (s *selfHost) wantUpdatedService(name string, was selfServiceDoc, before selfTask) {
	t := s.t
	t.Helper()
	image := s.pinned(selfNewTag)
	is := s.service(name)
	if is.ID != was.ID {
		t.Errorf("the service is %s, was %s", is.ID, was.ID)
	}
	if got := specImage(is.Spec); got != image {
		t.Errorf("the service's image is %s, want %s", got, image)
	}
	if !reflect.DeepEqual(is.Spec, withImage(t, was.Spec, image)) {
		t.Errorf("the spec differs from the spec before in more than the image: update settings %v, were %v",
			is.Spec["UpdateConfig"], was.Spec["UpdateConfig"])
	}
	// Swarm gives the spec before without some of its fields, so only what the switch sets is compared.
	update, _ := is.PreviousSpec["UpdateConfig"].(map[string]any)
	got := map[string]any{"Order": update["Order"], "Parallelism": update["Parallelism"], "FailureAction": update["FailureAction"]}
	want := map[string]any{"Order": "stop-first", "Parallelism": float64(1), "FailureAction": "pause"}
	if specImage(is.PreviousSpec) != image || !maps.Equal(got, want) {
		t.Errorf("the spec before the last write has %s and %v, want the switch: %s and %v", specImage(is.PreviousSpec), got, image, want)
	}
	task := s.runningTask(name)
	if task.ID == before.ID || task.NodeID != before.NodeID || task.Spec.ContainerSpec.Image != image {
		t.Errorf("the running task %s on %s has %s, want a new task on %s with %s",
			task.ID, task.NodeID, task.Spec.ContainerSpec.Image, before.NodeID, image)
	}
	s.oneServer(name)
}

// wantRolledBackService fails unless the service's spec is the one it was, the old image as it was written before, one
// replica and the owner's update settings included, and one task runs it on the node it was on.
func (s *selfHost) wantRolledBackService(name string, was selfServiceDoc, before selfTask) {
	t := s.t
	t.Helper()
	is := s.service(name)
	if is.ID != was.ID || !reflect.DeepEqual(is.Spec, was.Spec) {
		t.Errorf("the service's spec is not the one from before: image %s, was %s; mode %v, update settings %v, were %v",
			specImage(is.Spec), specImage(was.Spec), is.Spec["Mode"], is.Spec["UpdateConfig"], was.Spec["UpdateConfig"])
	}
	task := s.runningTask(name)
	if task.NodeID != before.NodeID || task.Spec.ContainerSpec.Image != specImage(was.Spec) {
		t.Errorf("the running task %s on %s has %s", task.ID, task.NodeID, task.Spec.ContainerSpec.Image)
	}
	s.oneServer(name)
}

// wantDatabaseAfterStop takes the server's replica away and fails unless its database has the schema given.
func (s *selfHost) wantDatabaseAfterStop(service, schema string) {
	s.t.Helper()
	version := "docker service inspect -f '{{.Version.Index}} {{json .Spec.Mode}}' " + service
	before := strings.TrimSpace(s.sh("date -u +%T && " + version))
	s.sh("docker service scale --detach " + service + "=0")
	after := strings.TrimSpace(s.sh(version))
	// Once, on Engine 29, the task stayed running for three minutes after this scale, and nothing told whether somebody
	// had written the service again or swarm had not acted on the write. A timeout ends the test from inside Poll, so
	// what tells the two apart is said on the way out.
	stopped := false
	defer func() {
		if !stopped {
			s.t.Logf("%s before the scale (time, version, mode): %q; right after it: %q", service, before, after)
			s.sayWhatSwarmHas(service)
		}
	}()
	testsupport.Poll(s.t, 3*time.Minute, "the server to have stopped", func() (bool, string) {
		out := strings.TrimSpace(s.sh("docker ps -q --filter label=com.docker.swarm.service.name=" + service))
		return out == "", out
	})
	stopped = true
	if got := s.database(); got != schema {
		s.t.Errorf("the database has %s, want %s as before the update", got, schema)
	}
}

// swarmLine picks the lines of an engine's log that are of swarm.
var swarmLine = regexp.MustCompile(`module=|node\.session|node\.id=|service\.id=|task\.id=|orchestrator|reconcil|raft`)

// sayWhatSwarmHas logs what swarm holds of the service and what the node's engine said of swarm: replicas back at 1
// under a later version mean that somebody wrote the service; no replica beside a running task means that swarm has not
// acted. It fails nothing of its own.
func (s *selfHost) sayWhatSwarmHas(service string) {
	ctx := execCtx(s.t, 2*time.Minute)
	for _, line := range []string{
		"docker service inspect -f 'version {{.Version.Index}} updated {{.UpdatedAt}} mode {{json .Spec.Mode}} " +
			"previous mode {{if .PreviousSpec}}{{json .PreviousSpec.Mode}}{{end}} update status {{json .UpdateStatus}}' " + service,
		"docker service ps --no-trunc " + service,
		"docker events --since 10m --until \"$(date +%s)\" --filter type=service",
	} {
		out, err := s.node.Sh(ctx, line)
		s.t.Logf("$ %s\n%s(error: %v)", line, out, err)
	}
	var lines []string
	for _, line := range strings.Split(s.node.Logs(ctx), "\n") {
		if swarmLine.MatchString(line) && !strings.Contains(strings.ToLower(line), "token") {
			lines = append(lines, line)
		}
	}
	s.t.Logf("the last lines of swarm in the engine's log:\n%s", strings.Join(lines[max(0, len(lines)-200):], "\n"))
}

// wantPlan reads what the update left in its folder: the plan names the service with the owner's update settings, and the
// result says that the update was of a service.
func (s *selfHost) wantPlan(was selfServiceDoc, node string) {
	s.t.Helper()
	var plan selfupdatewire.Plan
	if err := json.Unmarshal([]byte(s.sh("cat "+selfData+"/selfupdate/plan.json")), &plan); err != nil {
		s.t.Fatal(err)
	}
	want := &selfupdatewire.Service{
		ID: was.ID, Name: selfService, NodeID: node, Image: specImage(was.Spec), Replicas: 1,
		UpdateSettings: &selfupdatewire.UpdateSettings{Parallelism: 2, FailureAction: "rollback", Order: "stop-first"},
		DataSource:     "tierplan_tierplan-data",
	}
	// The fingerprint is of the engine's own answer, which the CLI does not give: that it is the right one shows in the
	// update itself, where the helper stops at a spec that does not have it.
	got := plan.Server.Service
	if got == nil || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(got.Fingerprint) {
		s.t.Fatalf("the plan's service has no fingerprint: %+v", got)
	}
	want.Fingerprint = got.Fingerprint
	if !reflect.DeepEqual(got, want) {
		s.t.Errorf("the plan's service is %+v, want %+v", got, want)
	}
	if res, _ := s.result(); !res.Service {
		s.t.Error("the result does not say that the update was of a service")
	}
}
