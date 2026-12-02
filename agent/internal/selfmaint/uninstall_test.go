// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfmaint

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// uninstallServiceJSON is the agent's own service with its token secret, and one
// secret that belongs to somebody else and must never be touched.
const uninstallServiceJSON = `{
 "ID":"svc1","Version":{"Index":42},
 "Spec":{"Name":"tierplan-agent","Labels":{"tierplan.agent":"true"},
  "TaskTemplate":{"ContainerSpec":{"Image":"` + ownImage + `",
   "Secrets":[
    {"File":{"Name":"tierplan-agent-token","UID":"0","GID":"0","Mode":256},"SecretID":"sec-token","SecretName":"tierplan-agent-token-g2"},
    {"File":{"Name":"other","UID":"0","GID":"0","Mode":256},"SecretID":"sec-other","SecretName":"somebody-elses-secret"}
   ]}},
  "Mode":{"Global":{}}}}`

// swarmUninstallFixture is a swarm agent with the Docker socket and its state volume
// mounted, as the install leaves it, plus a second volume that is not the agent's.
func swarmUninstallFixture(t *testing.T, manager bool, mut func(*Config)) (*fakeEngine, *Maint) {
	t.Helper()
	f := newFakeEngine(t)
	f.swarmControl = manager
	f.serviceID, f.service = "svc1", uninstallServiceJSON
	f.addContainer(container.InspectResponse{
		ID: selfLong, Name: "/tierplan-agent.1.abc", State: &container.State{Running: true, Status: "running"},
		Config: &container.Config{
			Hostname: selfShort, Image: ownImage,
			Labels: map[string]string{"tierplan.agent": "true", "com.docker.swarm.service.id": "svc1"},
			Env:    []string{"TIERPLAN_AGENT_DOCKER_GID=998", "TIERPLAN_AGENT_URL=wss://x/agent/connect"},
		},
		Mounts: []container.MountPoint{
			{Type: mount.TypeBind, Source: sockPath, Destination: f.sock, RW: true},
			{Type: mount.TypeVolume, Name: "tierplan-agent", Destination: stateDir, RW: true},
			{Type: mount.TypeVolume, Name: "somebodys-data", Destination: "/data", RW: true},
		},
	})
	return f, newMaint(f, func(c *Config) {
		c.StateDir = stateDir
		if mut != nil {
			mut(c)
		}
	})
}

func TestASwarmManagerToldToRemoveTheServiceRemovesOnlyItsOwnServiceAndTokenSecretAfterStartingItsHelper(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, nil)

	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "u1", RemoveData: true, Service: true})
	if !res.OK || res.Error != "" || res.ID != "u1" || res.T != wire.TypeUpdateResult {
		t.Fatalf("the uninstall was refused: %+v", res)
	}
	if !reflect.DeepEqual(f.serviceDeletes, []string{"svc1"}) {
		t.Fatalf("services removed: %v, want only svc1", f.serviceDeletes)
	}
	if !reflect.DeepEqual(f.secretDeletes, []string{"sec-token"}) {
		t.Fatalf("secrets removed: %v, want only the token secret of this service (not somebody-elses-secret)", f.secretDeletes)
	}
	if len(f.volumeDeletes) != 0 {
		t.Fatalf("the agent removed a volume itself: %v (its helper does that once the container is gone)", f.volumeDeletes)
	}
	// The helper must exist before the service goes: the service removal kills this
	// very process.
	writes := f.writes()
	iStart, iService, iSecret := indexOf(writes, "POST /containers/", "/start"), indexOf(writes, "DELETE /services/svc1", ""), indexOf(writes, "DELETE /secrets/sec-token", "")
	if iStart < 0 || iService < 0 || iSecret < 0 || iStart >= iService || iService >= iSecret {
		t.Fatalf("want helper start, then service removal, then secret removal; writes: %v", writes)
	}
	if len(f.creates) != 1 {
		t.Fatalf("want one helper, got %d creates", len(f.creates))
	}
	h := f.creates[0].Req
	if want := []string{"helper", "remove-volume", "--wait", selfLong, "--volume", "tierplan-agent"}; !reflect.DeepEqual([]string(h.Cmd), want) {
		t.Errorf("helper command = %v, want %v", h.Cmd, want)
	}
	if h.Image != ownImage {
		t.Errorf("the helper runs %q, want the agent's own image %q (nothing is pulled)", h.Image, ownImage)
	}
	if h.Labels["tierplan.agent"] != "true" || h.Labels["tierplan.agent.helper"] != "true" {
		t.Errorf("helper labels = %v", h.Labels)
	}
	if !slices.Contains(h.Env, "TIERPLAN_AGENT_SOCKET="+f.sock) || !slices.Contains(h.Env, "TIERPLAN_AGENT_DOCKER_GID=998") {
		t.Errorf("helper env = %v", h.Env)
	}
	if len(f.pulled) != 0 {
		t.Errorf("an uninstall pulled %v", f.pulled)
	}
	hc := h.HostConfig
	if !hc.AutoRemove || !hc.ReadonlyRootfs || hc.NetworkMode != "none" {
		t.Errorf("the helper is not hardened: autoremove=%v readonly=%v network=%q", hc.AutoRemove, hc.ReadonlyRootfs, hc.NetworkMode)
	}
	if len(hc.Mounts) != 1 || hc.Mounts[0].Target != f.sock {
		t.Fatalf("helper mounts = %+v, want only the Docker socket: a mounted state volume would be in use and could not be removed", hc.Mounts)
	}
}

func indexOf(list []string, prefix, contains string) int {
	for i, s := range list {
		if strings.HasPrefix(s, prefix) && strings.Contains(s, contains) {
			return i
		}
	}
	return -1
}

func TestASwarmAgentNotToldToRemoveTheServiceOnlyStartsItsVolumeHelper(t *testing.T) {
	for _, manager := range []bool{true, false} {
		f, m := swarmUninstallFixture(t, manager, nil)
		res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "u", RemoveData: true})
		if !res.OK {
			t.Fatalf("manager=%v: refused: %+v", manager, res)
		}
		if len(f.serviceDeletes) != 0 || len(f.secretDeletes) != 0 || len(f.volumeDeletes) != 0 {
			t.Fatalf("manager=%v removed something itself: services %v secrets %v volumes %v", manager, f.serviceDeletes, f.secretDeletes, f.volumeDeletes)
		}
		if len(f.creates) != 1 {
			t.Fatalf("manager=%v: want one helper, got %d", manager, len(f.creates))
		}
		if want := []string{"helper", "remove-volume", "--wait", selfLong, "--volume", "tierplan-agent"}; !reflect.DeepEqual([]string(f.creates[0].Req.Cmd), want) {
			t.Fatalf("helper command = %v", f.creates[0].Req.Cmd)
		}
	}
}

func TestASwarmAgentKeepingItsDataStartsNoHelper(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, nil)
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: false})
	if !res.OK {
		t.Fatalf("refused: %+v", res)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("an uninstall that keeps the data and removes no service wrote %v", w)
	}
}

func TestAWorkerAskedToRemoveTheServiceRefusesAsNotAManagerAndChangesNothing(t *testing.T) {
	f, m := swarmUninstallFixture(t, false, nil)
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "w", RemoveData: true, Service: true})
	if res.OK || res.Error != wire.UpdateErrNotAManager {
		t.Fatalf("want %s: %+v", wire.UpdateErrNotAManager, res)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("a worker wrote to Docker: %v", w)
	}
}

func TestAServiceThatCannotBeRemovedIsAnUpdateFailedAndItsSecretIsKept(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, nil)
	f.service = "" // the engine answers 404 for the service
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true, Service: true})
	if res.OK || res.Error != wire.UpdateErrFailed {
		t.Fatalf("want %s: %+v", wire.UpdateErrFailed, res)
	}
	if len(f.secretDeletes) != 0 {
		t.Fatalf("a secret was removed although the service was not: %v", f.secretDeletes)
	}
}

func TestAServiceWithNoSecretOfTheAgentsOwnRemovesNoSecret(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, nil)
	f.service = strings.Replace(uninstallServiceJSON, "tierplan-agent-token-g2", "mine-not-tierplans", 1)
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true, Service: true})
	if !res.OK {
		t.Fatalf("refused: %+v", res)
	}
	if len(f.secretDeletes) != 0 {
		t.Fatalf("secrets that are not the agent's token were removed: %v", f.secretDeletes)
	}
	if !reflect.DeepEqual(f.serviceDeletes, []string{"svc1"}) {
		t.Fatalf("services removed: %v", f.serviceDeletes)
	}
}

func TestAHelperThatCannotStartMeansNothingIsRemovedAndTheHelperIsCleanedUp(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, nil)
	f.failStart[fakeID(1)] = true // the first container created is the helper
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true, Service: true})
	if res.OK || res.Error != wire.UpdateErrFailed {
		t.Fatalf("want %s: %+v", wire.UpdateErrFailed, res)
	}
	if len(f.serviceDeletes) != 0 || len(f.secretDeletes) != 0 {
		t.Fatalf("the service was removed although the helper could not start: %v %v", f.serviceDeletes, f.secretDeletes)
	}
	if _, left := f.containers[fakeID(1)]; left {
		t.Fatal("the helper that never started was left behind")
	}
}

func fakeID(n int) string { return fmt.Sprintf("%064x", n) }

func TestAnUninstallOfAnAgentThatDoesNotKnowItsOwnContainerRefusesAndWritesNothing(t *testing.T) {
	f := newFakeEngine(t)
	m := newMaint(f, nil)
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "x", RemoveData: true, Service: true})
	if res.OK || res.Error != wire.UpdateErrOwnContainerUnknown {
		t.Fatalf("want %s: %+v", wire.UpdateErrOwnContainerUnknown, res)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("wrote to Docker: %v", w)
	}
}

func TestAnUninstallWhoseOwnImageIsInAnotherRepositoryIsRefused(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, func(c *Config) { c.OwnRepository = "ghcr.io/somebody/else" })
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true, Service: true})
	if res.OK || res.Error != wire.UpdateErrOwnContainerUnknown {
		t.Fatalf("want %s: %+v", wire.UpdateErrOwnContainerUnknown, res)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("wrote to Docker: %v", w)
	}
}

func TestTwoUninstallsAtOnceAnswerBusyForTheSecond(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, nil)
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	m.beforeDocker = func() { started <- struct{}{}; <-gate }
	done := make(chan wire.UpdateResult, 1)
	go func() {
		done <- m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "a", RemoveData: true, Service: true})
	}()
	testsupport.Await(t, "the first uninstall to hold the lock", started)
	if !m.busy() {
		t.Fatal("the first uninstall holds the lock but the Manager does not report busy")
	}
	if second := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "b", RemoveData: true, Service: true}); second.OK || second.Error != wire.UpdateErrBusy || second.ID != "b" {
		t.Fatalf("the second uninstall must answer %s: %+v", wire.UpdateErrBusy, second)
	}
	close(gate)
	if first := <-done; !first.OK {
		t.Fatalf("the first uninstall failed: %+v", first)
	}
	if len(f.serviceDeletes) != 1 {
		t.Fatalf("want one service removal, got %v", f.serviceDeletes)
	}
}

// ---- standalone ----

func standaloneUninstallFixture(t *testing.T) (*fakeEngine, *Maint) {
	t.Helper()
	f, m := standaloneFixture(t, nil)
	f.images[ownImage] = image.InspectResponse{ID: "sha256:old", Config: oldImageConfig()}
	return f, m
}

func TestAStandaloneAgentStartsAHelperThatRemovesItsContainerAndThenItsVolume(t *testing.T) {
	f, m := standaloneUninstallFixture(t)
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "s1", RemoveData: true})
	if !res.OK || res.ID != "s1" {
		t.Fatalf("refused: %+v", res)
	}
	if len(f.creates) != 1 {
		t.Fatalf("want one helper, got %d", len(f.creates))
	}
	h := f.creates[0].Req
	want := []string{"helper", "remove-volume", "--wait", oldLong, "--volume", "tierplan-agent", "--remove-container"}
	if !reflect.DeepEqual([]string(h.Cmd), want) {
		t.Fatalf("helper command = %v, want %v", h.Cmd, want)
	}
	if h.Image != ownImage {
		t.Errorf("the helper runs %q, want %q", h.Image, ownImage)
	}
	if len(h.HostConfig.Mounts) != 1 {
		t.Errorf("helper mounts = %+v, want only the socket", h.HostConfig.Mounts)
	}
	if len(f.serviceDeletes)+len(f.secretDeletes)+len(f.volumeDeletes) != 0 {
		t.Fatalf("the agent removed things itself: %v %v %v", f.serviceDeletes, f.secretDeletes, f.volumeDeletes)
	}
	if _, running := f.containers[oldLong]; !running {
		t.Fatal("the agent's own container was removed by the agent: that is the helper's job, after the answer has gone out")
	}
}

func TestAStandaloneUninstallThatKeepsTheDataAddsKeepVolume(t *testing.T) {
	f, m := standaloneUninstallFixture(t)
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: false})
	if !res.OK {
		t.Fatalf("refused: %+v", res)
	}
	want := []string{"helper", "remove-volume", "--wait", oldLong, "--volume", "tierplan-agent", "--remove-container", "--keep-volume"}
	if got := []string(f.creates[0].Req.Cmd); !reflect.DeepEqual(got, want) {
		t.Fatalf("helper command = %v, want %v", got, want)
	}
}

func TestAStandaloneAgentIgnoresTheServiceFlag(t *testing.T) {
	f, m := standaloneUninstallFixture(t)
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true, Service: true})
	if !res.OK {
		t.Fatalf("refused: %+v", res)
	}
	if len(f.serviceDeletes) != 0 || len(f.secretDeletes) != 0 {
		t.Fatalf("a standalone agent removed a service or secret: %v %v", f.serviceDeletes, f.secretDeletes)
	}
}

func TestAStandaloneAgentWithoutAStateVolumeMountStillRemovesItselfButNoVolume(t *testing.T) {
	f, m := standaloneUninstallFixture(t)
	c := f.containers[oldLong]
	c.Mounts[1] = container.MountPoint{Type: mount.TypeBind, Source: "/srv/state", Destination: stateDir, RW: true}
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true})
	if !res.OK {
		t.Fatalf("refused: %+v", res)
	}
	want := []string{"helper", "remove-volume", "--wait", oldLong, "--remove-container", "--keep-volume"}
	if got := []string(f.creates[0].Req.Cmd); !reflect.DeepEqual(got, want) {
		t.Fatalf("helper command = %v, want %v (a bind-mounted state directory is the operator's and is left)", got, want)
	}
}

func TestAStandaloneUninstallThatCannotStartItsHelperKeepsTheAgent(t *testing.T) {
	f, m := standaloneUninstallFixture(t)
	f.failStart[fakeID(1)] = true
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true})
	if res.OK || res.Error != wire.UpdateErrFailed {
		t.Fatalf("want %s: %+v", wire.UpdateErrFailed, res)
	}
	if _, ok := f.containers[oldLong]; !ok {
		t.Fatal("the agent was removed")
	}
	if _, left := f.containers[fakeID(1)]; left {
		t.Fatal("the helper that never started was left behind")
	}
}

func TestAStandaloneUninstallWithAnAgentWithoutTheSocketMountFails(t *testing.T) {
	f, m := standaloneUninstallFixture(t)
	f.containers[oldLong].Mounts = f.containers[oldLong].Mounts[1:] // no socket
	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true})
	if res.OK || res.Error != wire.UpdateErrFailed {
		t.Fatalf("want %s: %+v", wire.UpdateErrFailed, res)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("wrote to Docker: %v", w)
	}
}

// The install names its token secret tierplan-agent-token-g<N>-<env tag> since the name
// carries an environment tag; an agent of the older naming (g<N> alone) is found too, and a
// secret that only looks similar is not.
func TestTokenSecretsFindsBothNamingsOfTheJoinTokenSecret(t *testing.T) {
	spec := func(names ...string) []byte {
		var secrets []string
		for i, n := range names {
			secrets = append(secrets, `{"SecretID":"sec`+string(rune('0'+i))+`","SecretName":"`+n+`"}`)
		}
		return []byte(`{"Spec":{"TaskTemplate":{"ContainerSpec":{"Secrets":[` + strings.Join(secrets, ",") + `]}}}}`)
	}
	got := tokenSecrets(spec("tierplan-agent-token-g3-0123456789ab", "tierplan-agent-token-g2", "tierplan-agent-token", "somebody-elses-secret"))
	if len(got) != 2 || got[0] != "sec0" || got[1] != "sec1" {
		t.Errorf("tokenSecrets = %v, want the IDs of the g3-<tag> and g2 secrets only", got)
	}
}

// stopperFunc is a ScannerStopper made from a function; its Resume does nothing.
type stopperFunc func(context.Context)

func (s stopperFunc) Stop(ctx context.Context) { s(ctx) }
func (s stopperFunc) Resume()                  {}

// stopRecorder is a ScannerStopper that records its calls in order.
type stopRecorder struct{ calls []string }

func (s *stopRecorder) Stop(context.Context) { s.calls = append(s.calls, "stop") }
func (s *stopRecorder) Resume()              { s.calls = append(s.calls, "resume") }

// A refusal found before anything changed leaves the scanner alone; a failure after
// the scanner was stopped resumes it, so the agent that stays can scan (AG-05).
func TestARefusedUninstallLeavesOrResumesTheScanner(t *testing.T) {
	t.Run("a worker asked to remove the service", func(t *testing.T) {
		f, m := swarmUninstallFixture(t, false, nil)
		addScannerObjects(f)
		rec := &stopRecorder{}
		m.cfg.Scanner = rec
		res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "w", RemoveData: true, Service: true})
		if res.OK || res.Error != wire.UpdateErrNotAManager {
			t.Fatalf("want %s: %+v", wire.UpdateErrNotAManager, res)
		}
		if len(rec.calls) != 0 {
			t.Errorf("scanner calls = %v, want none: the refusal came before anything changed", rec.calls)
		}
		if w := f.writes(); len(w) != 0 {
			t.Errorf("a refused uninstall wrote %v; the scanner's objects must stay", w)
		}
	})
	t.Run("a service that cannot be read", func(t *testing.T) {
		f, m := swarmUninstallFixture(t, true, nil)
		addScannerObjects(f)
		f.service = ""
		rec := &stopRecorder{}
		m.cfg.Scanner = rec
		res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true, Service: true})
		if res.OK || res.Error != wire.UpdateErrFailed {
			t.Fatalf("want %s: %+v", wire.UpdateErrFailed, res)
		}
		if len(rec.calls) != 0 {
			t.Errorf("scanner calls = %v, want none", rec.calls)
		}
		if w := f.writes(); len(w) != 0 {
			t.Errorf("a refused uninstall wrote %v", w)
		}
	})
	t.Run("a standalone agent without the socket mount", func(t *testing.T) {
		f, m := standaloneUninstallFixture(t)
		addScannerObjects(f)
		f.containers[oldLong].Mounts = f.containers[oldLong].Mounts[1:]
		rec := &stopRecorder{}
		m.cfg.Scanner = rec
		res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true})
		if res.OK || res.Error != wire.UpdateErrFailed {
			t.Fatalf("want %s: %+v", wire.UpdateErrFailed, res)
		}
		if len(rec.calls) != 0 {
			t.Errorf("scanner calls = %v, want none", rec.calls)
		}
	})
	t.Run("a helper that cannot start", func(t *testing.T) {
		f, m := standaloneUninstallFixture(t)
		f.failStart[fakeID(1)] = true
		rec := &stopRecorder{}
		m.cfg.Scanner = rec
		res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, RemoveData: true})
		if res.OK || res.Error != wire.UpdateErrFailed {
			t.Fatalf("want %s: %+v", wire.UpdateErrFailed, res)
		}
		if want := []string{"stop", "resume"}; !slices.Equal(rec.calls, want) {
			t.Errorf("scanner calls = %v, want %v: the agent stays, so it scans again", rec.calls, want)
		}
	})
}

var scannerLabels = map[string]string{"tierplan.role": "scanner"}

// addScannerObjects puts the scanner's container and volume on the node, plus an
// unlabelled container and volume that are not the scanner's and must stay.
func addScannerObjects(f *fakeEngine) {
	f.addContainer(container.InspectResponse{
		ID: "scanner0000000000000000000000000000000000000000000000000000000001", Name: "/tierplan-scanner",
		State:  &container.State{Running: true, Status: "running"},
		Config: &container.Config{Image: "ghcr.io/aquasecurity/trivy:0.1", Labels: scannerLabels},
	})
	f.addContainer(container.InspectResponse{
		ID: "other00000000000000000000000000000000000000000000000000000000002", Name: "/web",
		State:  &container.State{Running: true, Status: "running"},
		Config: &container.Config{Image: "nginx", Labels: map[string]string{"app": "web"}},
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumes["tierplan-scanner"] = scannerLabels
	f.volumes["somebodys-data"] = map[string]string{}
}

func TestUninstallRemovesScanner(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, nil)
	addScannerObjects(f)
	var stops int
	var writesAtStop []string
	m.cfg.Scanner = stopperFunc(func(context.Context) {
		stops++
		writesAtStop = f.writes()
	})

	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "u1", RemoveData: true})
	if !res.OK {
		t.Fatalf("the uninstall was refused: %+v", res)
	}
	if stops != 1 {
		t.Fatalf("the scanner stopper was called %d times, want once", stops)
	}
	if len(writesAtStop) != 0 {
		t.Fatalf("the stopper ran after writes %v, want it before any removal", writesAtStop)
	}
	if !reflect.DeepEqual(f.volumeDeletes, []string{"tierplan-scanner"}) {
		t.Fatalf("volumes removed: %v, want only tierplan-scanner (somebodys-data is not the scanner's)", f.volumeDeletes)
	}
	f.mu.Lock()
	_, scannerLeft := f.containers["scanner0000000000000000000000000000000000000000000000000000000001"]
	_, otherLeft := f.containers["other00000000000000000000000000000000000000000000000000000000002"]
	_, volLeft := f.volumes["somebodys-data"]
	f.mu.Unlock()
	if scannerLeft {
		t.Error("the scanner container is still there")
	}
	if !otherLeft || !volLeft {
		t.Errorf("an object that is not the scanner's was removed: container kept=%v volume kept=%v", otherLeft, volLeft)
	}
	writes := f.writes()
	iCont := indexOf(writes, "DELETE /containers/scanner", "")
	iVol := indexOf(writes, "DELETE /volumes/tierplan-scanner", "")
	iHelper := indexOf(writes, "POST /containers/create", "")
	if iCont < 0 || iVol < 0 || iHelper < 0 || iCont >= iVol || iVol >= iHelper {
		t.Fatalf("want container removal, volume removal, then the helper's create; writes: %v", writes)
	}
	if n := countPrefix(writes, "DELETE /containers/"); n != 1 {
		t.Errorf("%d containers were removed, want only the scanner's: %v", n, writes)
	}
}

// The uninstall removes the scanner's objects by their exact names and the label
// together: a user's container or volume that copies the label is left; a probe
// container a killed agent left is removed, since it would hold the volume.
func TestUninstallLeavesLookalikesOfTheScanner(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, nil)
	addScannerObjects(f)
	const probe = "probe0000000000000000000000000000000000000000000000000000000000003"
	f.addContainer(container.InspectResponse{
		ID: probe, Name: "/tierplan-scanner-probe-0123abcd",
		State:  &container.State{Status: "created"},
		Config: &container.Config{Image: "ghcr.io/aquasecurity/trivy:0.1", Labels: scannerLabels},
	})
	const lookalike = "look0000000000000000000000000000000000000000000000000000000000004"
	f.addContainer(container.InspectResponse{
		ID: lookalike, Name: "/my-app",
		State:  &container.State{Running: true, Status: "running"},
		Config: &container.Config{Image: "nginx", Labels: scannerLabels},
	})
	f.mu.Lock()
	f.volumes["my-app-data"] = scannerLabels
	f.mu.Unlock()

	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "u1", RemoveData: true})
	if !res.OK {
		t.Fatalf("the uninstall was refused: %+v", res)
	}
	f.mu.Lock()
	_, probeLeft := f.containers[probe]
	_, lookLeft := f.containers[lookalike]
	_, volLeft := f.volumes["my-app-data"]
	f.mu.Unlock()
	if probeLeft {
		t.Error("a left probe container of the scanner was not removed")
	}
	if !lookLeft || !volLeft {
		t.Errorf("a lookalike carrying the scanner's label was removed: container kept=%v volume kept=%v", lookLeft, volLeft)
	}
	if !reflect.DeepEqual(f.volumeDeletes, []string{"tierplan-scanner"}) {
		t.Errorf("volumes removed: %v, want only tierplan-scanner", f.volumeDeletes)
	}
}

func countPrefix(list []string, prefix string) int {
	n := 0
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}

func TestUninstallContinuesWhenScannerRemovalFails(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, nil)
	addScannerObjects(f)
	f.volumeErr = 409

	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "u1", RemoveData: true})
	if !res.OK || res.Error != "" {
		t.Fatalf("a scanner volume that cannot be removed stopped the uninstall: %+v", res)
	}
	if len(f.creates) != 1 {
		t.Fatalf("the removal helper was not started: %d creates", len(f.creates))
	}
}

func TestUninstallRefusedRemovesNothing(t *testing.T) {
	f, m := swarmUninstallFixture(t, true, func(c *Config) { c.SelfUpdate = false })
	addScannerObjects(f)
	stopped := false
	m.cfg.Scanner = stopperFunc(func(context.Context) { stopped = true })

	res := m.Uninstall(context.Background(), wire.Uninstall{T: wire.TypeUninstall, ID: "u1", RemoveData: true})
	if res.OK || res.Error != wire.UpdateErrSelfUpdateDisabled {
		t.Fatalf("want self_update_disabled, got %+v", res)
	}
	if stopped {
		t.Error("a refused uninstall stopped the scan service")
	}
	if c := f.callList(); len(c) != 0 {
		t.Fatalf("a refused uninstall made Docker calls: %v", c)
	}
}
