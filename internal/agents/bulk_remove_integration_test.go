// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package agents_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The bulk remove of containers on a real engine through a real agent (plan 48-14, CLEAN-03, D-19, D-21,
// D-22, D-27): what it leaves alone has to be what a later start, or a running image update, needs.

// removedContainer is one answer of the containers remove route.
type removedContainer struct {
	ID     string `json:"id"`
	Result string `json:"result"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

// listedContainer is what the containers list says of one container.
type listedContainer struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	NodeID           string `json:"nodeId"`
	Kept             bool   `json:"kept"`
	StackStopped     bool   `json:"stackStopped"`
	StackNeedsDeploy bool   `json:"stackNeedsDeploy"`
}

// listedContainer waits until the containers list holds the container of that name and returns its row.
func (f *saFix) listedContainer(t *testing.T, name string) listedContainer {
	t.Helper()
	var got listedContainer
	f.srv.WaitFor("the container "+name+" to be listed", time.Minute, func() (bool, string) {
		code, body := f.srv.Do(http.MethodGet, "/api/env/"+f.env.ID+"/containers", nil)
		var list struct {
			Items []listedContainer `json:"items"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &list) != nil {
			return false, string(body)
		}
		for _, it := range list.Items {
			if it.Name == name {
				got = it
				return true, ""
			}
		}
		return false, string(body)
	})
	return got
}

// removeContainers removes without force, as the Containers page does. With a bulkID the request is a
// bulk even with one target; without one and with one target it is the remove of that container alone.
func (f *saFix) removeContainers(t *testing.T, bulkID, nodeID string, ids ...string) []removedContainer {
	t.Helper()
	targets := make([]map[string]string, len(ids))
	for i, id := range ids {
		targets[i] = map[string]string{"nodeId": nodeID, "id": id}
	}
	req := map[string]any{"force": false, "removeVolumes": false, "targets": targets}
	if bulkID != "" {
		req["bulkId"] = bulkID
	}
	code, body := f.srv.Do(http.MethodPost, "/api/env/"+f.env.ID+"/containers/remove", req)
	var got struct {
		Results []removedContainer `json:"results"`
	}
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil || len(got.Results) != len(ids) {
		t.Fatalf("remove containers: %d %s (%v)", code, body, err)
	}
	return got.Results
}

// container is the ID and state of the container of that name on the host; ok is false when there is none.
func (f *saFix) container(t *testing.T, name string) (id, state string, ok bool) {
	t.Helper()
	out := strings.Fields(sh(t, f.host, "docker ps -a --no-trunc --filter name='^"+name+"$' --format '{{.ID}} {{.State}}'"))
	if len(out) != 2 {
		return "", "", false
	}
	return out[0], out[1], true
}

// stackJob waits for the job a stack's route answered with code and body to end, and returns it.
func (f *saFix) stackJob(t *testing.T, stackID string, code int, body []byte) saJob {
	t.Helper()
	var started struct {
		JobID string `json:"jobId"`
	}
	if code != http.StatusAccepted || json.Unmarshal(body, &started) != nil || started.JobID == "" {
		t.Fatalf("the job of stack %s was not started: %d %s", stackID, code, body)
	}
	var job saJob
	testsupport.Poll(t, standaloneDeployWait, "the job "+started.JobID+" to end", func() (bool, string) {
		code, body := f.srv.Do(http.MethodGet, f.api()+"/"+stackID+"/deploys/"+started.JobID, nil)
		if code != http.StatusOK {
			return false, fmt.Sprintf("GET the job = %d %s", code, body)
		}
		job = saJob{}
		if err := json.Unmarshal(body, &job); err != nil {
			return false, string(body)
		}
		return job.State != "running", string(body)
	})
	return job
}

// lifecycle stops or starts a stack through the API and returns its job as it ended.
func (f *saFix) lifecycle(t *testing.T, stackID, operation string) saJob {
	t.Helper()
	code, body := f.srv.Do(http.MethodPost, f.api()+"/"+stackID+"/"+operation, nil)
	return f.stackJob(t, stackID, code, body)
}

// TestBulkRemoveLeavesAStoppedStackStartable: a bulk remove leaves the container of a stopped stack, and
// Start then brings the stack back (D-21). Removed on its own the same container goes, and Start cannot
// make it again, which is what the dialog warns of and why the bulk leaves it; a deploy brings it back.
// If the SDK's Start ever makes it again, D-21's reason is gone and this test fails.
func TestBulkRemoveLeavesAStoppedStackStartable(t *testing.T) {
	f := startSAFix(t, dockertest.RegistryOptions{})
	image := f.registry + "/tp/stop:1"
	f.pushBusybox(t, image, nil)
	const stack, app = "bstop", "bstop-app-1"
	id := f.create(t, stack, "services:\n  app:\n    image: "+image+"\n    command: [\"sleep\", \"3600\"]\n    stop_grace_period: 1s\n", nil)
	f.deployOK(t, id)
	appID, _, ok := f.container(t, app)
	if !ok {
		t.Fatalf("no container %s after the deploy", app)
	}
	stop := func() {
		t.Helper()
		if job := f.lifecycle(t, id, "stop"); job.State != "done" {
			t.Fatalf("the stop ended %+v, want done", job)
		}
	}
	stop()
	dockertest.LoadImage(t, dockertest.ServiceTestImage, f.host)
	sh(t, f.host, "docker run --name plain "+dockertest.ServiceTestImage+" true")
	plainID, _, _ := f.container(t, "plain")

	row := f.listedContainer(t, app)
	if !row.StackStopped || row.StackNeedsDeploy {
		t.Errorf("the list says %+v of the stopped stack's container, want stackStopped alone", row)
	}
	f.listedContainer(t, "plain")
	got := f.removeContainers(t, uuid.NewString(), row.NodeID, appID, plainID)
	if r := got[0]; r.Result != "skipped" || r.Code != "stack_stopped" || !strings.Contains(r.Detail, stack) {
		t.Errorf("the stopped stack's container: %+v, want skipped stack_stopped naming %s", r, stack)
	}
	if r := got[1]; r.Result != "done" {
		t.Errorf("the plain stopped container: %+v, want done", r)
	}
	if now, state, ok := f.container(t, app); !ok || now != appID || state != "exited" {
		t.Fatalf("the stack's container after the bulk remove: %s %s %v, want %s exited", now, state, ok, appID)
	}
	if _, _, ok := f.container(t, "plain"); ok {
		t.Error("the plain container is still on the host")
	}

	if job := f.lifecycle(t, id, "start"); job.State != "done" {
		t.Fatalf("the start after the bulk remove ended %+v, want done", job)
	}
	if now, state, ok := f.container(t, app); !ok || now != appID || state != "running" {
		t.Fatalf("after the start: %s %s %v, want %s running", now, state, ok, appID)
	}

	stop()
	if r := f.removeContainers(t, "", row.NodeID, appID)[0]; r.Result != "done" {
		t.Fatalf("the remove of the container alone: %+v, want done", r)
	}
	job := f.lifecycle(t, id, "start")
	raw, _ := json.Marshal(job)
	t.Logf("Start after the container was removed on its own ended %s: %s", job.State, raw)
	// The step that starts the containers fails; the job reads partial when an earlier step of it was done.
	refused := slices.ContainsFunc(job.Items, func(it saJobItem) bool {
		return it.ID == "services" && it.State == "failed" && strings.Contains(it.Detail, "has no container to start")
	})
	if job.State == "done" || !refused {
		t.Fatalf("the start ended %s, want its containers not started for having none: %s", job.State, raw)
	}
	if now, state, ok := f.container(t, app); ok {
		t.Fatalf("the start made a container again: %s %s", now, state)
	}
	f.deployOK(t, id)
	if _, state, ok := f.container(t, app); !ok || state != "running" {
		t.Fatalf("after a deploy: %s %v, want the container running", state, ok)
	}
}

// TestBulkRemoveSkipsAnUpdateInProgress: while an image update waits for its replacement to become
// healthy, a bulk remove leaves the old container, which is the update's way back, and the update then
// ends well (D-19). The replacement becomes healthy when the test makes a file in it. An update that is
// only on record, with nothing holding the environment's lock, keeps its containers too (48-10): the
// test writes that record itself, as a server that had just restarted would find it.
//
// The agent has its default policy, which refuses a create that names masked or read-only paths. The
// engine reports its default ones for every container, so the update must not send them; the replacement
// then has the engine's defaults, as the old container had.
func TestBulkRemoveSkipsAnUpdateInProgress(t *testing.T) {
	f := startSAFix(t, dockertest.RegistryOptions{})
	dockertest.ForwardRegistry(t, f.host)
	addFixtureCredential(t, f.srv, f.registry, "tp")
	image := f.registry + "/tp/web:1"
	base := "/api/env/" + f.env.ID
	dockertest.PushVariantCmd(t, f.host, dockertest.ServiceTestImage, image, "A", `["sleep","3600"]`, nil)
	sh(t, f.host, "docker image rm -f "+image)
	sh(t, f.host, "docker run -d --name web --stop-signal SIGKILL --health-cmd 'test -f /ready' --health-interval 1s --health-start-period 5m "+image)
	sh(t, f.host, "docker exec web touch /ready")
	oldID, _, _ := f.container(t, "web")
	paths := func(id string) string {
		t.Helper()
		return sh(t, f.host, "docker inspect -f '{{json .HostConfig.MaskedPaths}} {{json .HostConfig.ReadonlyPaths}}' "+id)
	}
	oldPaths := paths(oldID)
	if !strings.Contains(oldPaths, "/proc/kcore") || !strings.Contains(oldPaths, "/proc/sysrq-trigger") {
		t.Fatalf("the engine reports %s, want its default masked and read-only paths", oldPaths)
	}
	// A second name of the first build in the same repository: on the containerd image store an image whose
	// only tag moves away has no digest reference left either, and the check then cannot tell what web runs.
	sh(t, f.host, "docker tag "+image+" "+f.registry+"/tp/web:kept")

	digestB := dockertest.PushVariantCmd(t, f.host, dockertest.ServiceTestImage, image, "B", `["sleep","3600"]`, nil)
	sh(t, f.host, "docker image rm -f "+image)
	var code int
	var body []byte
	f.srv.WaitFor("the server to accept a check", time.Minute, func() (bool, string) {
		code, body = f.srv.Do(http.MethodPost, base+"/updates/check", nil)
		return code != http.StatusTooManyRequests, string(body)
	})
	if code != http.StatusOK {
		t.Fatalf("POST updates/check = %d %s", code, body)
	}
	f.srv.WaitFor("web to read update available", 2*time.Minute, func() (bool, string) {
		u, _ := containerUpdate(t, f.srv, f.env.ID, "web")
		return u.State == "update_available" && u.RemoteDigest == digestB, fmt.Sprintf("%+v", u)
	})
	code, body = f.srv.Do(http.MethodPost, base+"/updates/run", map[string]any{"kind": "container", "name": "web", "expect": map[string]string{"web": digestB}})
	var started struct {
		JobID string `json:"jobId"`
	}
	if code != http.StatusAccepted || json.Unmarshal(body, &started) != nil || started.JobID == "" {
		t.Fatalf("POST updates/run = %d %s", code, body)
	}
	jobState := func() (string, string) {
		t.Helper()
		code, body := f.srv.Do(http.MethodGet, base+"/update-jobs/"+started.JobID, nil)
		var job struct {
			State string `json:"state"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &job) != nil {
			t.Fatalf("GET the update job = %d %s", code, body)
		}
		return job.State, string(body)
	}

	oldName := "web-tierplan-old-" + oldID[:12]
	var newID string
	testsupport.Poll(t, standaloneDeployWait, "the old container to be set aside and the replacement to run", func() (bool, string) {
		state, raw := jobState()
		if state != "running" {
			t.Fatalf("the update ended %s before the replacement was healthy: %s", state, raw)
		}
		_, oldState, hasOld := f.container(t, oldName)
		id, newState, hasNew := f.container(t, "web")
		newID = id
		return hasOld && oldState == "exited" && hasNew && id != oldID && newState == "running",
			sh(t, f.host, "docker ps -a --format '{{.Names}} {{.State}}'")
	})

	dockertest.LoadImage(t, dockertest.ServiceTestImage, f.host)
	sh(t, f.host, "docker run --name plain "+dockertest.ServiceTestImage+" true")
	plainID, _, _ := f.container(t, "plain")
	nodeID := f.listedContainer(t, oldName).NodeID
	f.listedContainer(t, "plain")
	got := f.removeContainers(t, uuid.NewString(), nodeID, oldID, plainID)
	if r := got[0]; r.Result != "skipped" || r.Code != "update_in_progress" {
		t.Errorf("the container the update keeps: %+v, want skipped update_in_progress", r)
	}
	if r := got[1]; r.Result != "done" {
		t.Errorf("the plain stopped container: %+v, want done", r)
	}
	if id, state, ok := f.container(t, oldName); !ok || id != oldID || state != "exited" {
		t.Fatalf("the old container after the bulk remove: %s %s %v, want %s exited", id, state, ok, oldID)
	}
	if state, raw := jobState(); state != "running" {
		t.Fatalf("the update was over when the bulk remove was made, ended %s: %s", state, raw)
	}

	sh(t, f.host, "docker exec "+newID+" touch /ready")
	var ended, raw string
	testsupport.Poll(t, standaloneDeployWait, "the update job to end", func() (bool, string) {
		ended, raw = jobState()
		return ended != "running", raw
	})
	if ended != "done" {
		t.Fatalf("the update ended %s, want done: %s", ended, raw)
	}
	if _, _, ok := f.container(t, oldName); ok {
		t.Error("the old container is still there after the update")
	}
	if id, state, ok := f.container(t, "web"); !ok || id != newID || state != "running" {
		t.Errorf("web after the update: %s %s %v, want %s running", id, state, ok, newID)
	} else if got := paths(id); got != oldPaths {
		t.Errorf("the replacement's masked and read-only paths = %s, want the engine's defaults %s", got, oldPaths)
	}
	if r := f.removeContainers(t, uuid.NewString(), nodeID, oldID)[0]; r.Code != "not_found" {
		t.Errorf("the container that is gone: %+v, want not_found", r)
	}

	// An update on record as running, with no job and so no lock: its old container is kept until the
	// record ends.
	sh(t, f.host, "docker run --name left "+dockertest.ServiceTestImage+" true")
	leftID, _, _ := f.container(t, "left")
	f.listedContainer(t, "left")
	st := f.srv.Core().Store()
	runs := updates.RunStore{Q: st.Q}
	run := updates.Run{ID: uuid.NewString(), EnvID: f.env.ID, Kind: "container", Workload: "elsewhere", OldContainer: leftID, State: updates.RunRunning, Actor: "system:test"}
	if err := runs.Insert(testsupport.Context(t), run); err != nil {
		t.Fatalf("record the run: %v", err)
	}
	if r := f.removeContainers(t, uuid.NewString(), nodeID, leftID)[0]; r.Result != "skipped" || r.Code != "update_in_progress" {
		t.Errorf("the old container of an update on record: %+v, want skipped update_in_progress", r)
	}
	if _, err := runs.Finish(testsupport.Context(t), run.ID, updates.RunDone, "", 0, 0); err != nil {
		t.Fatalf("finish the run: %v", err)
	}
	if r := f.removeContainers(t, uuid.NewString(), nodeID, leftID)[0]; r.Result != "done" {
		t.Errorf("after the record ended: %+v, want done", r)
	}
}

// TestBulkRemoveOfAKeptContainer: a container labelled tierplan.keep=true and one kept from the Janitor
// page are both kept in a bulk, also in a bulk of one, which is what the last part of a longer one looks
// like, and both go when removed alone (D-22).
func TestBulkRemoveOfAKeptContainer(t *testing.T) {
	f := startSAFix(t, dockertest.RegistryOptions{})
	dockertest.LoadImage(t, dockertest.ServiceTestImage, f.host)
	names := []string{"labelled", "kept-page", "free"}
	sh(t, f.host, "docker run --name labelled --label tierplan.keep=true "+dockertest.ServiceTestImage+" true")
	sh(t, f.host, "docker run --name kept-page "+dockertest.ServiceTestImage+" true")
	sh(t, f.host, "docker run --name free "+dockertest.ServiceTestImage+" true")
	ids := map[string]string{}
	var nodeID string
	for _, n := range names {
		ids[n], _, _ = f.container(t, n)
		nodeID = f.listedContainer(t, n).NodeID
	}
	code, body := f.srv.Do(http.MethodPut, "/api/env/"+f.env.ID+"/janitor/keeps",
		map[string]any{"targets": []map[string]string{{"kind": "container", "nodeId": nodeID, "ref": ids["kept-page"]}}})
	if code != http.StatusOK {
		t.Fatalf("keep kept-page: %d %s", code, body)
	}
	for _, n := range names {
		if row, want := f.listedContainer(t, n), n != "free"; row.Kept != want {
			t.Errorf("the list says kept %v of %s, want %v", row.Kept, n, want)
		}
	}

	if r := f.removeContainers(t, uuid.NewString(), nodeID, ids["labelled"])[0]; r.Result != "skipped" || r.Code != "kept" {
		t.Errorf("a bulk of one: %+v, want skipped kept", r)
	}
	got := f.removeContainers(t, uuid.NewString(), nodeID, ids["labelled"], ids["kept-page"], ids["free"])
	for i, n := range names[:2] {
		if got[i].Result != "skipped" || got[i].Code != "kept" {
			t.Errorf("%s in a bulk: %+v, want skipped kept", n, got[i])
		}
		if _, _, ok := f.container(t, n); !ok {
			t.Fatalf("%s is gone after a bulk remove", n)
		}
	}
	if got[2].Result != "done" {
		t.Errorf("free in a bulk: %+v, want done", got[2])
	}
	for _, n := range names[:2] {
		if r := f.removeContainers(t, "", nodeID, ids[n])[0]; r.Result != "done" {
			t.Errorf("%s removed alone: %+v, want done", n, r)
		}
		if _, _, ok := f.container(t, n); ok {
			t.Errorf("%s is still there after being removed alone", n)
		}
	}
}
