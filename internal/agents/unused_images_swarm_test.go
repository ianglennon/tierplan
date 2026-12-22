//go:build swarm

// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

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
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// unusedShift is the janitor clock of the UnusedImages case, which the hour after a pull is judged by. It is a
// package variable because the case moves it while the server it was given to is running.
var unusedShift = &janitorShift{}

// sharedImageCopy is what the images list says of the worker's copy of an image.
type sharedImageCopy struct {
	listed bool
	nodeID string
	// block is the code of the block, empty when a bulk delete would remove the copy; users are who holds it,
	// each as "kind name".
	block string
	users []string
}

// sharedUnusedImages bulk-deletes unused images on a real swarm through real agents (plan 48-14, CLEAN-02,
// D-01, D-26, D-28). On the worker are an image only a service scaled to zero names, one only a service's
// previous version names and one nobody names; no container is made from any of them, so only the services
// hold the first two. They are listed and skipped with the service's name, the third goes, the previous
// version can still be rolled back to, and with the services removed the two can be deleted.
//
// Then how many task records a global service keeps: the Janitor page says the task history limit counts for
// each node, and that it counts the current task.
func sharedUnusedImages(t *testing.T, f *swarmFix) {
	dockertest.LoadImage(t, dockertest.ServiceTestImage, f.sw.Nodes()...)
	mgr, worker := f.sw.Managers[0], f.sw.Workers[0]
	addr := dockertest.StartSwarmRegistry(t, f.sw, dockertest.RegistryOptions{})
	refOf := func(name string) string { return addr + "/unused/" + name + ":1" }
	push := func(name, marker string) string {
		t.Helper()
		return dockertest.PushVariantCmd(t, mgr, dockertest.ServiceTestImage, refOf(name), marker, `["sleep","3600"]`, nil)
	}
	push("zero", "zero")
	push("prev", "first")
	push("free", "free")
	push("hist", "hist")
	f.install(t)
	f.waitSwarmOnline(t, len(f.sw.Nodes()))
	cleanupSh(t, mgr, "docker service rm ui-zero ui-prev gl-hist")

	onWorker := func(line string) string {
		t.Helper()
		return strings.TrimSpace(sh(t, worker, line))
	}
	// containers are the containers of a service's tasks on the worker, in any state or in one.
	containers := func(service, status string) []string {
		t.Helper()
		line := "docker ps -aq --no-trunc --filter label=com.docker.swarm.service.name=" + service
		if status != "" {
			line += " --filter status=" + status
		}
		return strings.Fields(onWorker(line))
	}
	// runningImage waits until one task of the service runs on the worker from an image other than not.
	runningImage := func(service, not string) string {
		t.Helper()
		var id string
		testsupport.Poll(t, taskWait, service+" to run on the worker", func() (bool, string) {
			running := containers(service, "running")
			if len(running) != 1 {
				return false, fmt.Sprintf("running containers %v", running)
			}
			id = onWorker("docker inspect -f '{{.Image}}' " + running[0])
			return id != not, "it runs " + id
		})
		return id
	}
	// removeExited removes by hand what the swarm keeps of a service's earlier tasks, so that no container
	// holds an image and only the service's own definition does.
	removeExited := func(service string, left int) {
		t.Helper()
		testsupport.Poll(t, taskWait, "only the running containers of "+service+" to be left on the worker", func() (bool, string) {
			if exited := containers(service, "exited"); len(exited) > 0 {
				onWorker("docker rm " + strings.Join(exited, " "))
			}
			all := containers(service, "")
			return len(all) == left, fmt.Sprintf("containers %v", all)
		})
	}
	constraint := " --constraint node.hostname==" + worker.Hostname + " --stop-grace-period 1s "

	sh(t, mgr, "docker service create --detach --name ui-zero --replicas 1"+constraint+refOf("zero"))
	idZero := runningImage("ui-zero", "")
	sh(t, mgr, "docker service scale --detach ui-zero=0")
	testsupport.Poll(t, taskWait, "ui-zero to stop", func() (bool, string) {
		running := containers("ui-zero", "running")
		return len(running) == 0, fmt.Sprintf("running containers %v", running)
	})
	removeExited("ui-zero", 0)

	sh(t, mgr, "docker service create --detach --name ui-prev --replicas 1"+constraint+refOf("prev"))
	idPrev := runningImage("ui-prev", "")
	// The update names the digest it moves to, as a deploy that pins does. Without it the spec can be left
	// with the tag alone, and a tag also counts for the earlier build the containerd store keeps under a
	// name that holds it.
	second := push("prev", "second")
	sh(t, mgr, "docker service update --detach --image "+refOf("prev")+"@"+second+" ui-prev")
	runningImage("ui-prev", idPrev)
	testsupport.Poll(t, taskWait, "the update of ui-prev to end", func() (bool, string) {
		state := strings.TrimSpace(sh(t, mgr, "docker service inspect -f '{{.UpdateStatus.State}}' ui-prev"))
		return state == "completed", state
	})
	removeExited("ui-prev", 1)

	onWorker("docker pull -q " + refOf("free"))
	idFree := onWorker("docker image inspect -f '{{.Id}}' " + refOf("free"))
	ids := []string{idZero, idPrev, idFree}
	if len(map[string]bool{idZero: true, idPrev: true, idFree: true}) != 3 {
		t.Fatalf("the images share an ID: %v", ids)
	}
	t.Logf("image store of the worker: %s", onWorker("docker info --format '{{.ServerVersion}} {{.DriverStatus}}'"))
	for i, name := range []string{"zero", "prev, the first build", "free"} {
		t.Logf("%s on the worker: %s", name, onWorker("docker image inspect -f 'tags {{json .RepoTags}} digests {{json .RepoDigests}}' "+ids[i]))
	}

	listed := func() map[string]sharedImageCopy {
		t.Helper()
		code, body := f.srv.Do(http.MethodGet, "/api/env/"+f.env.ID+"/images?view=node", nil)
		var list struct {
			Items []struct {
				ID     string `json:"id"`
				Node   string `json:"node"`
				NodeID string `json:"nodeId"`
				Nodes  []struct {
					Blocked *struct {
						Code  string `json:"code"`
						Users []struct {
							Kind string `json:"kind"`
							Name string `json:"name"`
						} `json:"users"`
					} `json:"blocked"`
				} `json:"nodes"`
			} `json:"items"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &list) != nil {
			t.Fatalf("GET images = %d %s", code, body)
		}
		out := map[string]sharedImageCopy{}
		for _, it := range list.Items {
			if it.Node != worker.Hostname || len(it.Nodes) != 1 {
				continue
			}
			c := sharedImageCopy{listed: true, nodeID: it.NodeID}
			if b := it.Nodes[0].Blocked; b != nil {
				c.block = b.Code
				for _, u := range b.Users {
					c.users = append(c.users, u.Kind+" "+u.Name)
				}
			}
			out[it.ID] = c
		}
		return out
	}
	// waitList waits until the worker's copies of the images read as want says, which is "" for one a bulk
	// delete would remove, else the block's code and users.
	waitList := func(what string, want map[string]string) string {
		t.Helper()
		var nodeID string
		f.srv.WaitFor("the images list to show "+what, 2*time.Minute, func() (bool, string) {
			got := listed()
			ok := true
			var seen []string
			for id, w := range want {
				c := got[id]
				says := strings.TrimSpace(c.block + " " + strings.Join(c.users, ", "))
				ok = ok && c.listed && (says == w || w == "*")
				seen = append(seen, fmt.Sprintf("%.19s listed %v %q", id, c.listed, says))
				if c.listed {
					nodeID = c.nodeID
				}
			}
			return ok, strings.Join(seen, "; ")
		})
		return nodeID
	}

	// Seen once, so that every image has a time it was first seen, then two hours on.
	waitList("the three images", map[string]string{idZero: "*", idPrev: "*", idFree: "*"})
	unusedShift.by.Store(int64(2 * time.Hour))
	nodeID := waitList("who holds them", map[string]string{
		idZero: "image_in_use service ui-zero",
		idPrev: "image_in_use previous_service ui-prev",
		idFree: "",
	})

	type result struct {
		Result string `json:"result"`
		Code   string `json:"code"`
		Detail string `json:"detail"`
		Users  []struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"users"`
	}
	remove := func(images ...string) []result {
		t.Helper()
		targets := make([]map[string]string, len(images))
		for i, id := range images {
			targets[i] = map[string]string{"nodeId": nodeID, "imageId": id}
		}
		code, body := f.srv.Do(http.MethodPost, "/api/env/"+f.env.ID+"/images/remove",
			map[string]any{"scope": "unused", "bulkId": uuid.NewString(), "targets": targets})
		var got struct {
			Results []result `json:"results"`
		}
		if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil || len(got.Results) != len(images) {
			t.Fatalf("remove: %d %s (%v)", code, body, err)
		}
		return got.Results
	}
	has := func(id string) bool {
		t.Helper()
		_, err := worker.Sh(execCtx(t, time.Minute), "docker image inspect "+id)
		return err == nil
	}

	got := remove(idZero, idPrev, idFree)
	for i, want := range []string{"service ui-zero", "previous_service ui-prev"} {
		r := got[i]
		var users []string
		for _, u := range r.Users {
			users = append(users, u.Kind+" "+u.Name)
		}
		if r.Result != "skipped" || r.Code != "image_in_use" || !slices.Equal(users, []string{want}) {
			t.Errorf("the image of %s: %+v, want skipped image_in_use by it", want, r)
		}
	}
	if r := got[2]; r.Result != "done" {
		t.Errorf("the image nobody names: %+v, want done", r)
	}
	if !has(idZero) || !has(idPrev) || has(idFree) {
		t.Fatalf("on the worker: zero %v, previous %v, free %v, want the two services' images and not the free one", has(idZero), has(idPrev), has(idFree))
	}

	sh(t, mgr, "docker service rollback --detach ui-prev")
	testsupport.Poll(t, taskWait, "ui-prev to run its previous version again", func() (bool, string) {
		var seen []string
		for _, c := range containers("ui-prev", "running") {
			seen = append(seen, onWorker("docker inspect -f '{{.Image}}' "+c))
		}
		return slices.Equal(seen, []string{idPrev}), fmt.Sprintf("it runs %v", seen)
	})

	sh(t, mgr, "docker service rm ui-zero ui-prev")
	testsupport.Poll(t, taskWait, "the containers of the removed services to go", func() (bool, string) {
		left := append(containers("ui-zero", ""), containers("ui-prev", "")...)
		return len(left) == 0, fmt.Sprintf("containers %v", left)
	})
	waitList("the two images as free", map[string]string{idZero: "", idPrev: ""})
	for i, r := range remove(idZero, idPrev) {
		if r.Result != "done" {
			t.Errorf("image %d after its service was removed: %+v, want done", i, r)
		}
	}
	if has(idZero) || has(idPrev) {
		t.Error("an image of a removed service is still on the worker")
	}

	sharedGlobalHistory(t, f, refOf("hist"))
}

// sharedGlobalHistory measures the task records a global service keeps on the default task history limit of 5
// (D-26): as many on each node as the limit, the current task included.
func sharedGlobalHistory(t *testing.T, f *swarmFix, image string) {
	t.Helper()
	const limit = 5
	mgr, nodes := f.sw.Managers[0], len(f.sw.Nodes())
	if got := strings.TrimSpace(sh(t, mgr, "docker info --format '{{.Swarm.Cluster.Spec.Orchestration.TaskHistoryRetentionLimit}}'")); got != fmt.Sprint(limit) {
		t.Fatalf("the swarm's task history limit is %s, want the default %d", got, limit)
	}
	sh(t, mgr, "docker service create --detach --name gl-hist --mode global --update-parallelism 0 --stop-grace-period 1s "+image)

	lines := func(args string) []string {
		t.Helper()
		out := strings.TrimSpace(sh(t, mgr, "docker service ps gl-hist --no-trunc "+args))
		if out == "" {
			return nil
		}
		return strings.Split(out, "\n")
	}
	seen := map[string]bool{}
	// waitNewTasks waits until every node runs a task that was not running before.
	waitNewTasks := func() {
		t.Helper()
		var ids []string
		testsupport.Poll(t, taskWait, "every node to run the new task of gl-hist", func() (bool, string) {
			ids = ids[:0]
			on := map[string]bool{}
			tasks := lines("--filter desired-state=running --format '{{.ID}} {{.Node}} {{.CurrentState}}'")
			for _, l := range tasks {
				fields := strings.Fields(l)
				if len(fields) >= 3 && fields[2] == "Running" && !seen[fields[0]] {
					ids = append(ids, fields[0])
					on[fields[1]] = true
				}
			}
			return len(on) == nodes, strings.Join(tasks, "; ")
		})
		for _, id := range ids {
			seen[id] = true
		}
	}
	// waitRecords waits until every node has exactly limit task records of the service.
	waitRecords := func() {
		t.Helper()
		testsupport.Poll(t, taskWait, fmt.Sprintf("every node to hold %d task records of gl-hist", limit), func() (bool, string) {
			byNode := map[string]int{}
			for _, l := range lines("--format '{{.Node}} {{.ID}}'") {
				if node, _, ok := strings.Cut(l, " "); ok {
					byNode[node]++
				}
			}
			ok := len(byNode) == nodes
			for _, n := range byNode {
				ok = ok && n == limit
			}
			return ok, fmt.Sprintf("records by node %v", byNode)
		})
	}
	logExited := func(when string) {
		t.Helper()
		var seen []string
		for _, n := range f.sw.Nodes() {
			exited := strings.Fields(sh(t, n, "docker ps -aq --filter label=com.docker.swarm.service.name=gl-hist --filter status=exited"))
			seen = append(seen, fmt.Sprintf("%s %d", n.Hostname, len(exited)))
		}
		t.Logf("%s every node holds %d task records; exited containers by node: %s", when, limit, strings.Join(seen, ", "))
	}
	update := func() {
		t.Helper()
		sh(t, mgr, "docker service update --detach --force gl-hist")
		waitNewTasks()
	}

	waitNewTasks()
	for range 7 {
		update()
	}
	waitRecords()
	logExited("after 7 forced updates")
	update()
	waitRecords()
	logExited("after one more")
	sh(t, mgr, "docker service rm gl-hist")
}
