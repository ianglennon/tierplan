// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
)

// A refused verdict of the gate ends a deploy at the scan step, through the deploy's own failure path, with nothing written
// (phase 35, GATE-02, GATE-03, D-17, D-18).

const refusedMessage = "nginx:1.27 has 1 finding at or above 9.0."

func refusedVerdict(code string) stackops.GateVerdict {
	return stackops.GateVerdict{
		Outcome: stackops.GateRefused, Code: code, Image: "nginx:1.27", Service: "web", Keys: []string{"k"},
		Message: refusedMessage, Blocking: true, OverrideAllowed: true,
	}
}

// checkRefusedScan is what every refusal of a stack deploy shows on its scan item and result.
func checkRefusedScan(t *testing.T, job jobs.Job, code string) {
	t.Helper()
	scan := itemByID(t, job, stackops.ItemScan)
	if scan.State != jobs.ItemFailed || scan.Code != code || scan.Message != refusedMessage {
		t.Fatalf("scan item = %s %s %q, want failed with %s and the verdict's message", scan.State, scan.Code, scan.Message, code)
	}
	var keys []string
	if err := json.Unmarshal([]byte(scan.Result["keys"]), &keys); err != nil || !slices.Equal(keys, []string{"k"}) {
		t.Errorf("scan result keys = %q, want [k]", scan.Result["keys"])
	}
	if scan.Result["blocking"] != "true" || scan.Result["overrideAllowed"] != "true" || scan.Result["automatic"] != "false" {
		t.Errorf("scan result = %v, want blocking and overrideAllowed true and automatic false", scan.Result)
	}
}

func TestGateSwarmRefusalFailsBeforeWrites(t *testing.T) {
	t.Parallel()
	rig, gate := gateRig(t, nil)
	gate.Verdict = refusedVerdict(stackops.CodeVulnBlocked)
	_, in := stackInput(t, "site", pinCompose("nginx:1.27"), nil)

	res, job := rig.deploy(t, in)

	if res.OK() || res.Code != stackops.CodeVulnBlocked || res.Wrote {
		t.Fatalf("result = %+v, want vuln_blocked with nothing written", res)
	}
	if res.FailedService != "web" {
		t.Errorf("FailedService = %q, want the service the image is for, not the image", res.FailedService)
	}
	checkRefusedScan(t, job, stackops.CodeVulnBlocked)
	got := itemStates(job)
	for _, id := range []string{stackops.ItemNetworks, stackops.ItemObjects, stackops.ItemServices} {
		if got[id] != "skipped:not_run" {
			t.Errorf("item %s = %s, want not run", id, got[id])
		}
	}
	if w := swarmWrites(rig.fake.Writes()); len(w) != 0 {
		t.Errorf("writes = %v, want no network, secret, config or service write", w)
	}
}

func TestGateSwarmUnverifiedRefusal(t *testing.T) {
	t.Parallel()
	rig, gate := gateRig(t, nil)
	gate.Verdict = refusedVerdict(stackops.CodeVulnUnverified)
	_, in := stackInput(t, "site", pinCompose("nginx:1.27"), nil)

	res, job := rig.deploy(t, in)

	if res.OK() || res.Code != stackops.CodeVulnUnverified || res.Wrote {
		t.Fatalf("result = %+v, want vuln_unverified with nothing written", res)
	}
	checkRefusedScan(t, job, stackops.CodeVulnUnverified)
	if w := swarmWrites(rig.fake.Writes()); len(w) != 0 {
		t.Errorf("writes = %v, want none", w)
	}
}

func TestGateSwarmRefusalCleansPulls(t *testing.T) {
	t.Parallel()
	rig, gate := gateRig(t, nil)
	ctx := t.Context()
	gate.Verdict = refusedVerdict(stackops.CodeVulnBlocked)
	gate.OnJudge = func(req stackops.GateRequest) { gatePulls(t, ctx, rig, gate, req) }
	_, in := stackInput(t, "site", pinCompose(appImage), nil)

	res, job := rig.deploy(t, in)

	if res.Code != stackops.CodeVulnBlocked || res.Wrote {
		t.Fatalf("result = %+v, want vuln_blocked with nothing written", res)
	}
	removals := imageRemovals(rig)
	if len(removals) != 1 || !strings.Contains(removals[0], digestOf("b")) || strings.Contains(removals[0], "force") {
		t.Fatalf("image removals = %v, want exactly the image the gate pulled, never forced", removals)
	}
	cleanup := itemByID(t, job, stackops.ItemCleanup)
	if cleanup.Result["scanPulledRemoved"] != "1" || cleanup.Result["scanPulledLeft"] != "" {
		t.Errorf("cleanup result = %v, want scanPulledRemoved=1 and none left", cleanup.Result)
	}
}

func TestGateStandaloneRefusalFailsBeforeUp(t *testing.T) {
	t.Parallel()
	rig := newStandaloneRig(t)
	stand := &upStandIn{}
	rig.deps.Up = stand.up
	gate := stackopstest.NewFakeScanGate()
	gate.Verdict = refusedVerdict(stackops.CodeVulnBlocked)
	rig.deps.Scan = gate
	in := standaloneInput("demo", gateStandaloneApp)
	in.Reviewed = appPins()

	res, job := rig.deployStandalone(t, in)

	if res.OK() || res.Code != stackops.CodeVulnBlocked || res.Wrote || stand.callCount() != 0 {
		t.Fatalf("result = %+v after %d runs, want vuln_blocked with no Compose up and nothing written", res, stand.callCount())
	}
	if res.FailedService != "web" {
		t.Errorf("FailedService = %q, want the service the image is for, not the image", res.FailedService)
	}
	checkRefusedScan(t, job, stackops.CodeVulnBlocked)
	got := itemStates(job)
	for _, id := range []string{stackops.ItemNetworks, stackops.ItemVolumes, stackops.ItemServices} {
		if got[id] != "skipped:not_run" {
			t.Errorf("item %s = %s, want not run", id, got[id])
		}
	}
	for _, w := range rig.fake.Writes() {
		if strings.Contains(w, "/containers/create") {
			t.Errorf("write %q, want no container created", w)
		}
	}
}

func TestGateStandaloneRefusalCleansPrePull(t *testing.T) {
	t.Parallel()
	rig := newStandaloneRig(t)
	stand := &upStandIn{}
	rig.deps.Up = stand.up
	gate := stackopstest.NewFakeScanGate()
	gate.Verdict = refusedVerdict(stackops.CodeVulnBlocked)
	rig.deps.Scan = gate
	in := standaloneInput("demo", gateStandaloneApp)
	in.Reviewed = appPins()

	res, job := rig.deployStandalone(t, in)

	if res.Code != stackops.CodeVulnBlocked || res.Wrote {
		t.Fatalf("result = %+v, want vuln_blocked with nothing written", res)
	}
	removals := imageRemovals(rig)
	if len(removals) != 1 || !strings.Contains(removals[0], digestOf("b")) || strings.Contains(removals[0], "force") {
		t.Fatalf("image removals = %v, want exactly the image the pre-pull put there, never forced", removals)
	}
	if got := itemByID(t, job, stackops.ItemCleanup).Result["scanPulledRemoved"]; got != "1" {
		t.Errorf("cleanup result = %v, want scanPulledRemoved=1", itemByID(t, job, stackops.ItemCleanup).Result)
	}
}

// The cleanup names a node by the ID the ledger holds, the one WriteOnNode takes (an agent's ID), never by the swarm node ID the
// targets are keyed by, so an image that stayed reads with its node's name.
func TestNodeNameOfKeysByTheWriteTarget(t *testing.T) {
	t.Parallel()
	names := stackops.NodeNameOf(map[string]envs.NodeRef{
		"swarm-node-1": {ID: "agent-1", Name: "worker-1"},
		"swarm-node-2": {ID: "agent-2", Name: "worker-2"},
	})
	if got := names("agent-2"); got != "worker-2" {
		t.Errorf("name of agent-2 = %q, want worker-2", got)
	}
	if got := names("swarm-node-1"); got != "" {
		t.Errorf("name of a swarm node ID = %q, want none: the ledger never holds one", got)
	}
}
