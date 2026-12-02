// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package agents_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// TestJanitorLeavesTheScanner runs the janitor on a real host that holds a stopped scanner
// container, its image and its volume (D-20, SC2): with every grace period over and the
// opt-in to remove stopped containers on, an unlabelled exited control container is
// removed, and the scanner container, whose tierplan.keep label protects it, the scanner
// image and the tierplan-scanner volume are left in place. The scanner container is ticked
// in Clean now as well, so the test fails if anything lets the run remove it.
func TestJanitorLeavesTheScanner(t *testing.T) {
	clock := &shiftedClock{}
	r := startScanRig(t, servertest.Options{JanitorClock: clock}, dockertest.ServiceTestImage)
	host, srv := r.host, r.srv

	r.scan(t, "it-janitor")
	ids := r.scannerContainers(t)
	if len(ids) != 1 {
		t.Fatalf("scanner containers = %v, want exactly one", ids)
	}
	scanner := ids[0]
	sh(t, host, "docker stop "+scanner)
	sh(t, host, "docker run --name control "+dockertest.ServiceTestImage+" true")
	control := strings.TrimSpace(sh(t, host, "docker inspect -f '{{.Id}}' control"))
	for _, c := range []struct{ name, id string }{{"the scanner container", scanner}, {"the control container", control}} {
		dockertest.Wait(t, time.Minute, c.name+" to read exited", func() (bool, string) {
			out, err := host.Sh(execCtx(t, time.Minute), "docker inspect -f '{{.State.Status}}' "+c.id)
			state := strings.TrimSpace(out)
			if err != nil {
				return false, err.Error()
			}
			return state == "exited", state
		})
	}

	// The opt-in that makes an unlabelled stopped container removable, saved on the environment.
	var pol struct {
		Version int64 `json:"version"`
	}
	code, body := srv.Do(http.MethodGet, "/api/env/"+r.env.ID+"/janitor/policy", nil)
	if code != http.StatusOK || json.Unmarshal(body, &pol) != nil {
		t.Fatalf("read the janitor policy: %d %s", code, body)
	}
	code, body = srv.Do(http.MethodPut, "/api/env/"+r.env.ID+"/janitor/policy", map[string]any{
		"version": pol.Version, "enabled": nil, "schedule": nil, "schedulePreset": nil, "keepN": nil, "graceHours": nil,
		"removeUnusedNetworks": nil, "removeStoppedContainers": true,
	})
	if code != http.StatusOK {
		t.Fatalf("save the janitor policy: %d %s", code, body)
	}

	// Every grace period is over.
	clock.by.Store(int64(48 * time.Hour))
	code, body = srv.Do(http.MethodPost, "/api/env/"+r.env.ID+"/janitor/preview", nil)
	if code != http.StatusOK {
		t.Fatalf("preview: %d %s", code, body)
	}
	var plan janitorPreviewRead
	if err := json.Unmarshal(body, &plan); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	find := func(items []janitorItemRead, ref string) (janitorItemRead, bool) {
		for _, it := range items {
			if it.Ref == ref {
				return it, true
			}
		}
		return janitorItemRead{}, false
	}
	ctl, ok := find(plan.Items, control)
	if !ok || ctl.Class != "removable" || ctl.Reason.Code != "stopped_standalone" {
		t.Fatalf("the control container = %+v in %+v, want it removable as a stopped standalone container", ctl, plan.Items)
	}
	if it, ok := find(plan.Items, scanner); ok {
		t.Errorf("the scanner container is on the plan as %+v: its keep label must protect it", it)
	}
	if it, ok := find(plan.NotRemoved, scanner); !ok || it.Class != "protected" || it.Reason.Code != "kept_label" {
		t.Errorf("the scanner container = %+v in %+v, want it protected by its keep label", it, plan.NotRemoved)
	}
	for _, it := range plan.Items {
		if it.Type == "image" && strings.Contains(it.Ref, "scanner") {
			t.Errorf("the plan removes the scanner image: %+v", it)
		}
	}

	// Clean now with the scanner container ticked beside the control container.
	code, body = srv.Do(http.MethodPost, "/api/env/"+r.env.ID+"/janitor/runs", map[string]any{
		"items": []map[string]string{
			{"type": "container", "nodeId": ctl.NodeID, "ref": control},
			{"type": "container", "nodeId": ctl.NodeID, "ref": scanner},
		},
	})
	if code != http.StatusAccepted {
		t.Fatalf("Clean now: %d %s", code, body)
	}
	var started struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal(body, &started); err != nil {
		t.Fatal(err)
	}
	var run struct {
		State  string `json:"state"`
		Counts struct {
			RemovedContainers int `json:"removedContainers"`
			RemovedImages     int `json:"removedImages"`
			Failed            int `json:"failed"`
		} `json:"counts"`
		Items []struct {
			Ref     string `json:"ref"`
			Outcome string `json:"outcome"`
		} `json:"items"`
	}
	srv.WaitFor("the janitor run to end", 2*time.Minute, func() (bool, string) {
		code, body := srv.Do(http.MethodGet, "/api/env/"+r.env.ID+"/janitor/runs/"+started.RunID, nil)
		if code != http.StatusOK || json.Unmarshal(body, &run) != nil {
			return false, string(body)
		}
		return run.State != "running" && run.State != "waiting", string(body)
	})
	if run.Counts.RemovedContainers != 1 || run.Counts.RemovedImages != 0 || run.Counts.Failed != 0 {
		t.Fatalf("run = %+v, want the control container removed and nothing else", run)
	}
	for _, it := range run.Items {
		if it.Ref == scanner && it.Outcome == "removed" {
			t.Errorf("the run removed the scanner container: %+v", it)
		}
	}

	exists := func(kind, ref string) bool {
		_, err := host.Sh(execCtx(t, time.Minute), "docker "+kind+" inspect "+ref)
		return err == nil
	}
	if exists("container", control) {
		t.Errorf("the control container %s is still on the host", control)
	}
	if !exists("container", scanner) {
		t.Errorf("the scanner container %s was removed", scanner)
	}
	if !exists("image", dockertest.LocalScannerImage) {
		t.Errorf("the scanner image %s was removed", dockertest.LocalScannerImage)
	}
	if !exists("volume", scanwire.VolumeName) {
		t.Errorf("the %s volume was removed", scanwire.VolumeName)
	}
}
