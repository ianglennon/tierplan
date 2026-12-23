// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package agents_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestUnusedDeleteThroughAnAgent bulk-deletes unused images on a real engine through a real agent
// (CLEAN-02, D-06, D-28). The host holds two tagged images: one with two names that nothing uses, and
// one a stopped container was made from. With the server's clock unmoved the free one is too new; two
// hours on, one request removes it by its names and leaves the other with its reason. The clock is
// moved, never waited for.
func TestUnusedDeleteThroughAnAgent(t *testing.T) {
	host := dockertest.StartHost(t, "")
	dockertest.LoadAgentImage(t, host)
	dockertest.LoadImage(t, dockertest.ServiceTestImage, host)
	dumpOnFailure(t, host)
	clock := &shiftedClock{}
	srv := servertest.Start(t, servertest.Options{Host: host.Gateway, JanitorClock: clock})

	env := srv.CreateAgentEnvironment("")
	sh(t, host, env.Install.Standalone.Command)
	srv.WaitOnline(env.ID, 60*time.Second)

	// Which image store ran: the two answer differently about names and tag times.
	t.Logf("image store: %s", strings.TrimSpace(sh(t, host, "docker info --format '{{.ServerVersion}} {{.DriverStatus}}'")))

	idOf := func(ref string) string {
		return strings.TrimSpace(sh(t, host, "docker image inspect -f '{{.Id}}' "+ref))
	}
	base := dockertest.ServiceTestImage
	// docker tag sets the engine's own record of when the image was tagged, on both stores.
	sh(t, host, "docker run --name f1 "+base+" sh -c 'echo free > /v' && docker commit f1 free:1 && docker tag free:1 other/free:2")
	free := idOf("free:1")
	sh(t, host, "docker run --name u1 "+base+" sh -c 'echo used > /v' && docker commit u1 inuse:1 && docker run --name user inuse:1 true")
	used := idOf("inuse:1")
	if free == used {
		t.Fatalf("the two images share the ID %s", free)
	}
	t.Logf("free image: tags %s digests %s", strings.TrimSpace(sh(t, host, "docker image inspect -f '{{json .RepoTags}}' "+free)),
		strings.TrimSpace(sh(t, host, "docker image inspect -f '{{json .RepoDigests}}' "+free)))

	var nodeID string
	srv.WaitFor("both images to be listed", time.Minute, func() (bool, string) {
		code, body := srv.Do(http.MethodGet, "/api/env/"+env.ID+"/images?view=node", nil)
		var list struct {
			Items []struct {
				ID     string `json:"id"`
				NodeID string `json:"nodeId"`
			} `json:"items"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &list) != nil {
			return false, string(body)
		}
		found := map[string]bool{}
		for _, it := range list.Items {
			if it.ID == free || it.ID == used {
				found[it.ID], nodeID = true, it.NodeID
			}
		}
		return len(found) == 2, string(body)
	})

	type result struct {
		ImageID string `json:"imageId"`
		Result  string `json:"result"`
		Code    string `json:"code"`
		Detail  string `json:"detail"`
	}
	remove := func(bulkID string, ids ...string) []result {
		t.Helper()
		targets := make([]map[string]string, len(ids))
		for i, id := range ids {
			targets[i] = map[string]string{"nodeId": nodeID, "imageId": id}
		}
		req := map[string]any{"scope": "unused", "targets": targets}
		if bulkID != "" {
			req["bulkId"] = bulkID
		}
		code, body := srv.Do(http.MethodPost, "/api/env/"+env.ID+"/images/remove", req)
		var got struct {
			Results []result `json:"results"`
		}
		if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil || len(got.Results) != len(ids) {
			t.Fatalf("remove: %d %s (%v)", code, body, err)
		}
		return got.Results
	}
	onHost := func(ref string) bool {
		_, err := host.Sh(execCtx(t, time.Minute), "docker image inspect "+ref)
		return err == nil
	}

	// The clock unmoved: the free image was tagged a moment ago.
	if r := remove("", free)[0]; r.Result != "skipped" || r.Code != "recently_pulled" {
		t.Fatalf("inside the hour: %+v, want skipped recently_pulled", r)
	}
	if !onHost(free) || !onHost("free:1") || !onHost("other/free:2") {
		t.Fatal("the free image lost a name inside the hour")
	}

	clock.by.Store(int64(2 * time.Hour))
	const bulkID = "0198f8d0-4c2a-7000-8000-000000000048"
	got := remove(bulkID, free, used)
	if r := got[0]; r.ImageID != free || r.Result != "done" {
		t.Fatalf("the free image: %+v, want done", r)
	}
	if r := got[1]; r.ImageID != used || r.Result != "skipped" || r.Code != "image_in_use" || !strings.Contains(r.Detail, "user") {
		t.Fatalf("the used image: %+v, want skipped image_in_use naming its container", r)
	}

	// On the engine: the free image and both its names are gone, the used one is untouched.
	for _, ref := range []string{free, "free:1", "other/free:2"} {
		if onHost(ref) {
			t.Errorf("%s is still on the host", ref)
		}
	}
	if !onHost(used) || !onHost("inuse:1") {
		t.Errorf("the image a container uses was removed or untagged")
	}
	rows := srv.AuditRows(audit.ActionImageRemoved)
	if len(rows) != 1 || rows[0].TargetID != free || rows[0].Details["bulk"] != bulkID {
		t.Errorf("image.removed rows = %+v, want one for the free image in the bulk", rows)
	}
	if rows := srv.AuditRows(audit.ActionImageUntagged); len(rows) != 0 {
		t.Errorf("image.untagged rows = %+v, want none", rows)
	}
	if ids := strings.Fields(sh(t, host, "docker images -aq --no-trunc")); slices.Contains(ids, free) {
		t.Errorf("the free image is still listed by the engine: %v", ids)
	}
}

// TestUnusedDeleteOfAnImageAnotherIsBuiltOn: both image stores keep an image another is built on when
// its names are taken off (plan 48-17). Through a real agent the answer says the names went and the
// image stayed, the audit says untagged and not removed, and the image built on it is untouched.
func TestUnusedDeleteOfAnImageAnotherIsBuiltOn(t *testing.T) {
	host := dockertest.StartHost(t, "")
	dockertest.LoadAgentImage(t, host)
	dockertest.LoadImage(t, dockertest.ServiceTestImage, host)
	dumpOnFailure(t, host)
	clock := &shiftedClock{}
	srv := servertest.Start(t, servertest.Options{Host: host.Gateway, JanitorClock: clock})

	env := srv.CreateAgentEnvironment("")
	sh(t, host, env.Install.Standalone.Command)
	srv.WaitOnline(env.ID, 60*time.Second)
	t.Logf("image store: %s", strings.TrimSpace(sh(t, host, "docker info --format '{{.ServerVersion}} {{.DriverStatus}}'")))

	idOf := func(ref string) string {
		return strings.TrimSpace(sh(t, host, "docker image inspect -f '{{.Id}}' "+ref))
	}
	sh(t, host, "docker run --name b1 "+dockertest.ServiceTestImage+" sh -c 'echo base > /v' && docker commit b1 base:1 && docker rm b1")
	sh(t, host, "docker create --name k1 base:1 true && docker commit k1 child:1 && docker rm k1")
	base, child := idOf("base:1"), idOf("child:1")

	var nodeID string
	srv.WaitFor("the base image to be listed", time.Minute, func() (bool, string) {
		code, body := srv.Do(http.MethodGet, "/api/env/"+env.ID+"/images?view=node", nil)
		var list struct {
			Items []struct {
				ID     string `json:"id"`
				NodeID string `json:"nodeId"`
			} `json:"items"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &list) != nil {
			return false, string(body)
		}
		for _, it := range list.Items {
			if it.ID == base {
				nodeID = it.NodeID
			}
		}
		return nodeID != "", string(body)
	})

	clock.by.Store(int64(2 * time.Hour))
	type result struct {
		Result string `json:"result"`
		Code   string `json:"code"`
		Detail string `json:"detail"`
	}
	remove := func() (int, result, string) {
		t.Helper()
		code, body := srv.Do(http.MethodPost, "/api/env/"+env.ID+"/images/remove",
			map[string]any{"scope": "unused", "targets": []map[string]string{{"nodeId": nodeID, "imageId": base}}})
		var got struct {
			Results []result `json:"results"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &got) != nil || len(got.Results) != 1 {
			return code, result{}, string(body)
		}
		return code, got.Results[0], string(body)
	}
	code, r, body := remove()
	t.Logf("the base image: %d %s", code, body)
	if r.Result != "failed" || r.Code != "action_failed" || !strings.Contains(r.Detail, "were removed, but the engine kept the image") {
		t.Fatalf("the base image: %d %+v, want its names removed and the image kept", code, r)
	}

	// On the engine: the name is gone, the image and the one built on it are not.
	if _, err := host.Sh(execCtx(t, time.Minute), "docker image inspect base:1"); err == nil {
		t.Error("base:1 is still a name")
	}
	if idOf(base) != base || idOf("child:1") != child {
		t.Error("an image was removed")
	}
	if rows := srv.AuditRows(audit.ActionImageUntagged); len(rows) != 1 || rows[0].TargetID != base || rows[0].Details["code"] != "action_failed" {
		t.Errorf("image.untagged rows = %+v, want one for the base image", rows)
	}
	if rows := srv.AuditRows(audit.ActionImageRemoved); len(rows) != 0 {
		t.Errorf("image.removed rows = %+v, want none", rows)
	}

	// What asking again answers differs between the stores, so it is recorded. Either way the image
	// built on it stays.
	code, _, body = remove()
	t.Logf("asked again: %d %s", code, body)
	if idOf("child:1") != child {
		t.Error("asking again removed the image built on it")
	}
}

// startUnusedFix is startSAFix with the server's janitor clock in the test's hands, which is the clock the
// hour after a pull is judged by.
func startUnusedFix(t *testing.T) (*saFix, *shiftedClock) {
	t.Helper()
	host := dockertest.StartHost(t, "")
	dockertest.LoadAgentImage(t, host)
	dumpOnFailure(t, host)
	clock := &shiftedClock{}
	srv := servertest.Start(t, servertest.Options{Host: host.Gateway, JanitorClock: clock})
	f := &saFix{host: host, srv: srv, registry: dockertest.StartRegistry(t, host, dockertest.RegistryOptions{})}
	f.env = srv.CreateAgentEnvironment("")
	sh(t, host, f.env.Install.Standalone.Command)
	srv.WaitOnline(f.env.ID, 60*time.Second)
	t.Logf("image store: %s", strings.TrimSpace(sh(t, host, "docker info --format '{{.ServerVersion}} {{.DriverStatus}}'")))
	return f, clock
}

// imageBlock and imageCopy are what the images list says of one node's copy of an image.
type imageBlock struct {
	Code  string `json:"code"`
	Until string `json:"until"`
}

type imageCopy struct {
	NodeID  string
	Blocked *imageBlock
}

// listedImage reads the images list, waits until it holds the image, and returns the copy the node has.
func (f *saFix) listedImage(t *testing.T, id string) imageCopy {
	t.Helper()
	var got imageCopy
	f.srv.WaitFor("the image "+id+" to be listed", time.Minute, func() (bool, string) {
		code, body := f.srv.Do(http.MethodGet, "/api/env/"+f.env.ID+"/images?view=node", nil)
		var list struct {
			Items []struct {
				ID     string `json:"id"`
				NodeID string `json:"nodeId"`
				Nodes  []struct {
					Blocked *imageBlock `json:"blocked"`
				} `json:"nodes"`
			} `json:"items"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &list) != nil {
			return false, string(body)
		}
		for _, it := range list.Items {
			if it.ID == id && len(it.Nodes) == 1 {
				got = imageCopy{NodeID: it.NodeID, Blocked: it.Nodes[0].Blocked}
				return true, ""
			}
		}
		return false, string(body)
	})
	return got
}

// unusedResult is one answer of a delete with scope unused.
type unusedResult struct {
	ImageID string `json:"imageId"`
	Result  string `json:"result"`
	Code    string `json:"code"`
	Detail  string `json:"detail"`
	Until   string `json:"until"`
	Users   []struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"users"`
}

// removeUnused is one bulk delete of unused images on the node, answered in the order of the images.
func (f *saFix) removeUnused(t *testing.T, bulkID, nodeID string, ids ...string) []unusedResult {
	t.Helper()
	targets := make([]map[string]string, len(ids))
	for i, id := range ids {
		targets[i] = map[string]string{"nodeId": nodeID, "imageId": id}
	}
	req := map[string]any{"scope": "unused", "targets": targets}
	if bulkID != "" {
		req["bulkId"] = bulkID
	}
	code, body := f.srv.Do(http.MethodPost, "/api/env/"+f.env.ID+"/images/remove", req)
	var got struct {
		Results []unusedResult `json:"results"`
	}
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil || len(got.Results) != len(ids) {
		t.Fatalf("remove: %d %s (%v)", code, body, err)
	}
	return got.Results
}

func (f *saFix) imageID(t *testing.T, ref string) string {
	t.Helper()
	return strings.TrimSpace(sh(t, f.host, "docker image inspect -f '{{.Id}}' "+ref))
}

func (f *saFix) hasImage(t *testing.T, ref string) bool {
	t.Helper()
	_, err := f.host.Sh(execCtx(t, time.Minute), "docker image inspect "+ref)
	return err == nil
}

// TestUnusedDeleteAfterAPull: an image TierPlan has just pulled is held for an hour and can be deleted
// after it, on both image stores (D-04, D-28). The classic store leaves the time of the last tag empty
// after a pull, so there the hour runs from when TierPlan first saw the image, and pulling the image
// again after its delete shows that the old time was forgotten. The clock is moved, never waited for.
func TestUnusedDeleteAfterAPull(t *testing.T) {
	f, clock := startUnusedFix(t)
	image := f.registry + "/tp/fresh:1"
	dockertest.PushVariant(t, f.host, dockertest.ServiceTestImage, image, "fresh", nil)
	sh(t, f.host, "docker image rm "+image)

	pull := func() {
		t.Helper()
		if job := pullAndWait(t, f.srv, f.env.ID, image, nil); job.State != "done" || len(job.Items) != 1 || job.Items[0].UpToDate {
			t.Fatalf("the pull = %+v, want done with a new image", job)
		}
	}
	// The engine's zero time starts with the year 1.
	tagTime := func() (string, bool) {
		t.Helper()
		at := strings.TrimSpace(sh(t, f.host, "docker image inspect -f '{{.Metadata.LastTagTime}}' "+image))
		return at, !strings.HasPrefix(at, "0001-")
	}
	// held fails unless the list and the delete both keep the image for having just arrived.
	held := func(id, when string) string {
		t.Helper()
		c := f.listedImage(t, id)
		if c.Blocked == nil || c.Blocked.Code != "recently_pulled" || c.Blocked.Until == "" {
			t.Fatalf("%s the list says %+v, want recently_pulled with a time", when, c.Blocked)
		}
		r := f.removeUnused(t, "", c.NodeID, id)[0]
		if r.Result != "skipped" || r.Code != "recently_pulled" || r.Until == "" {
			t.Fatalf("%s the delete answered %+v, want skipped recently_pulled with a time", when, r)
		}
		t.Logf("%s: held until %s", when, r.Until)
		if !f.hasImage(t, image) {
			t.Fatalf("%s the image is gone", when)
		}
		return c.NodeID
	}

	pull()
	id := f.imageID(t, image)
	at, tagged := tagTime()
	t.Logf("the engine's tag time after the pull: %s (given: %v)", at, tagged)
	nodeID := held(id, "just after the pull")

	clock.by.Store(int64(61 * time.Minute))
	if c := f.listedImage(t, id); c.Blocked != nil {
		t.Fatalf("61 minutes on the list says %+v, want no block", c.Blocked)
	}
	if r := f.removeUnused(t, "", nodeID, id)[0]; r.Result != "done" {
		t.Fatalf("61 minutes on the delete answered %+v, want done", r)
	}
	if f.hasImage(t, id) || f.hasImage(t, image) {
		t.Fatal("the image is still on the host")
	}

	// The same image again. Nothing lists the images between the delete and here, so only the delete
	// itself can have forgotten when the image was first seen.
	pull()
	if again := f.imageID(t, image); again != id {
		t.Fatalf("the second pull brought %s, want %s", again, id)
	}
	if at, tagged = tagTime(); tagged {
		// The engine says when this pull was, in its own time, so the server's clock goes back to it.
		t.Logf("the engine's tag time after the second pull: %s", at)
		clock.by.Store(0)
	}
	held(id, "after the second pull")
}

// TestUnusedDeleteKeepsWhatAStackNames: an image only a stack names is kept, whether the stack's deployed
// revision names it (with its container removed on the host by hand, as after a prune) or only a draft
// that was never deployed (D-01, D-03). The deployed stack's draft is then moved to another image, so
// that the revision alone holds the first. A third image nobody names goes, and after both stacks are
// removed from TierPlan the two go as well.
func TestUnusedDeleteKeepsWhatAStackNames(t *testing.T) {
	f, clock := startUnusedFix(t)
	one, two, free := f.registry+"/tp/one:1", f.registry+"/tp/two:1", f.registry+"/tp/free:1"
	for marker, ref := range map[string]string{"one": one, "two": two, "free": free} {
		dockertest.PushVariant(t, f.host, dockertest.ServiceTestImage, ref, marker, nil)
	}
	// The first is pulled by the deploy, by its digest.
	sh(t, f.host, "docker image rm "+one)

	compose := func(image string) string {
		return "services:\n  app:\n    image: " + image + "\n    command: [\"sleep\", \"3600\"]\n    stop_grace_period: 1s\n"
	}
	deployed := f.create(t, "named-deployed", compose(one), nil)
	f.deployOK(t, deployed)
	const container = "named-deployed-app-1"
	idOne := strings.TrimSpace(sh(t, f.host, "docker inspect -f '{{.Image}}' "+container))
	sh(t, f.host, "docker rm -f "+container)
	f.save(t, deployed, compose(f.registry+"/tp/elsewhere:1"), nil)
	drafted := f.create(t, "named-drafted", compose(two), nil)
	idTwo, idFree := f.imageID(t, two), f.imageID(t, free)
	if len(map[string]bool{idOne: true, idTwo: true, idFree: true}) != 3 {
		t.Fatalf("the images share an ID: %s %s %s", idOne, idTwo, idFree)
	}
	t.Logf("the deployed image: tags %s digests %s",
		strings.TrimSpace(sh(t, f.host, "docker image inspect -f '{{json .RepoTags}}' "+idOne)),
		strings.TrimSpace(sh(t, f.host, "docker image inspect -f '{{json .RepoDigests}}' "+idOne)))

	nodeID := f.listedImage(t, idOne).NodeID
	f.listedImage(t, idTwo)
	f.listedImage(t, idFree)
	clock.by.Store(int64(2 * time.Hour))

	got := f.removeUnused(t, "0198f8d0-4c2a-7000-8000-000000000049", nodeID, idOne, idTwo, idFree)
	for i, stack := range []string{"named-deployed", "named-drafted"} {
		r := got[i]
		if r.Result != "skipped" || r.Code != "named_by_stack" || !strings.Contains(r.Detail, stack) ||
			len(r.Users) != 1 || r.Users[0].Kind != "stack" || r.Users[0].Name != stack {
			t.Errorf("the image of %s: %+v, want skipped named_by_stack naming it", stack, r)
		}
	}
	if r := got[2]; r.Result != "done" {
		t.Errorf("the image nobody names: %+v, want done", r)
	}
	if !f.hasImage(t, idOne) || !f.hasImage(t, idTwo) || f.hasImage(t, idFree) {
		t.Fatalf("on the host: one %v, two %v, free %v, want the two stacks' images and not the free one",
			f.hasImage(t, idOne), f.hasImage(t, idTwo), f.hasImage(t, idFree))
	}

	for stack, id := range map[string]string{"named-deployed": deployed, "named-drafted": drafted} {
		code, body := f.srv.Do(http.MethodPost, f.api()+"/"+id+"/remove", map[string]any{"confirmName": stack, "volumes": []any{}, "keepDefinition": false})
		if job := f.stackJob(t, id, code, body); job.State != "done" {
			t.Fatalf("removing the stack %s ended %+v, want done", stack, job)
		}
	}
	for _, r := range f.removeUnused(t, "0198f8d0-4c2a-7000-8000-00000000004a", nodeID, idOne, idTwo) {
		if r.Result != "done" {
			t.Errorf("after the stacks were removed: %+v, want done", r)
		}
	}
	if f.hasImage(t, idOne) || f.hasImage(t, idTwo) {
		t.Error("an image of a removed stack is still on the host")
	}
}
