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
