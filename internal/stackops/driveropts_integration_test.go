// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package stackops_test

import (
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// TestAdoptingAVolumeWithDriverOptionsOnARealEngine adopts and deploys a project that the docker compose command
// made with a volume that has driver options, on a real engine. A volume holds data, so the deploy must not make it
// again: a file that holds <hidden> for an option is refused, and after the adoption and its first deploy the engine's
// volume is the one it was, with its data.
//
// The compose command of an engine's image decides what the rebuild can know. One that stamps a config hash on a
// volume (engine 29's) lets the rebuild write the options, hidden for a reader without secrets.reveal. An older one
// (engine 24's) stamps none, so the rebuild writes the volume with no options and the Compose SDK leaves it alone.
func TestAdoptingAVolumeWithDriverOptionsOnARealEngine(t *testing.T) {
	if err := dockerx.InitCompose(t.TempDir(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("InitCompose: %v", err)
	}
	node := dockertest.StartHost(t, "")
	registry := dockertest.StartRegistry(t, node, dockertest.RegistryOptions{})
	image := registry + "/tp/share:1"
	dockertest.PushImage(t, node, "busybox:1.36.1", image, nil)
	rig := newRigOver(t, dockertest.UnixProxy(t, node.Host()))
	rig.deps.ConvergeTimeout = realEngineDeployBound
	repo := adoptRepo(t, rig)
	ctx := t.Context()
	const name, volume, device = "shop", "shop_data", "/srv/share-pw-1234"
	sh := func(command string) string {
		t.Helper()
		out, err := node.Sh(ctx, command)
		if err != nil {
			t.Fatalf("%s: %v\n%s", command, err, out)
		}
		return strings.TrimSpace(out)
	}
	compose := func(option string) string {
		return "services:\n  web:\n    image: " + image + "\n    command: [sleep, \"3600\"]\n    stop_grace_period: 1s\n" +
			"    volumes: [data:/data]\nvolumes:\n  data:\n    driver_opts:\n      type: none\n      o: bind\n      device: " + option + "\n"
	}
	sh("mkdir -p " + device + " /srv/shop && echo " + base64.StdEncoding.EncodeToString([]byte(compose(device))) +
		" | base64 -d > /srv/shop/compose.yaml && docker compose -p " + name + " -f /srv/shop/compose.yaml up -d 2>&1")
	sh("docker compose -p " + name + " -f /srv/shop/compose.yaml exec -T web sh -c 'echo kept > /data/marker'")
	// What a volume made again would not have: its creation time, and the hash the first one was stamped with.
	volumeState := func() string {
		t.Helper()
		return sh("docker volume inspect " + volume + ` --format '{{.CreatedAt}} {{index .Labels "com.docker.compose.config-hash"}} {{json .Options}}'`)
	}
	made := volumeState()
	container := sh("docker ps -q --no-trunc --filter label=com.docker.compose.project=" + name)

	stamped := sh("docker volume inspect "+volume+` --format '{{index .Labels "com.docker.compose.config-hash"}}'`) != ""

	// The file a reader without secrets.reveal is shown.
	shown, err := rig.deps.RebuildLive(ctx, rig.envID, stackops.DiscoveredStack(rig.envID, name, stacks.TargetStandalone), stackops.RebuildOptions{})
	if err != nil {
		t.Fatalf("rebuild without reveal: %v", err)
	}
	y := string(shown.YAML)
	if strings.Contains(y, "pw-1234") || strings.Contains(y, "external:") {
		t.Fatalf("the file without reveal = %s, want the volume the project's own and no option value", y)
	}
	if got := strings.Contains(y, "device: <hidden>"); got != stamped {
		t.Fatalf("the file without reveal shows hidden options = %v with a config hash %v: %s", got, stamped, y)
	}

	// A copy of a file with a hidden option, deployed: refused, and nothing on the engine is touched.
	copyText := y
	if !stamped {
		copyText = compose("<hidden>")
	}
	copied := standaloneInput(name, copyText)
	copied.Pins, copied.RevisionID = &memPins{}, "rev-copy"
	res, job := rig.deployStandaloneWithin(t, copied, realEngineDeployBound)
	if res.OK() || res.Wrote || res.Code != "stack_invalid" {
		t.Fatalf("deploy of the file with hidden values: %+v items %v, want the check to refuse it", res, itemStates(job))
	}
	if got := volumeState(); got != made {
		t.Fatalf("the volume after the refused deploy = %s, want %s", got, made)
	}
	if got := sh("docker ps -q --no-trunc --filter label=com.docker.compose.project=" + name); got != container {
		t.Fatalf("the container after the refused deploy = %s, want %s left running", got, container)
	}

	st, err := rig.adopt(t, repo, stacks.TargetStandalone, name, stackops.SelfMarks{})
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	draft, err := repo.Draft(ctx, st.ID)
	if err != nil {
		t.Fatalf("draft: %v", err)
	}
	stored := string(draft.Copy.ComposeContents()[0].Content)
	if strings.Contains(stored, device) != stamped || strings.Contains(stored, "<hidden>") || strings.Contains(stored, "external:") {
		t.Fatalf("the adopted definition = %s, want the volume the project's own with its real options", stored)
	}
	in := stackops.StandaloneDeployInput{Stack: st, Copy: draft.Copy, Pins: &memPins{}, RevisionID: "rev-adopted"}
	res, job = rig.deployStandaloneWithin(t, in, realEngineDeployBound)
	if !res.OK() {
		t.Fatalf("first deploy of the adopted stack: %+v items %v", res, itemStates(job))
	}
	if got := volumeState(); got != made {
		t.Errorf("the volume after the first deploy = %s, want the same one, %s", got, made)
	}
	// The labels of ownership recreate the container, which mounts the same volume with the same data.
	if got := sh("docker compose -p " + name + " -f /srv/shop/compose.yaml exec -T web cat /data/marker"); got != "kept" {
		t.Errorf("the marker reads %q, want kept", got)
	}
}
