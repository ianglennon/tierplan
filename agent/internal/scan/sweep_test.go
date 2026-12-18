// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"errors"
	"slices"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// scannerLabels are the labels every scanner object carries.
func scannerLabels() map[string]string {
	return map[string]string{scanwire.RoleLabel: scanwire.RoleScanner, scanwire.KeepLabel: "true"}
}

// seedContainer places a container with the given labels on the fake.
func seedContainer(eng *fakeEngine, name string, labels map[string]string, running bool) string {
	return eng.seed(ContainerSpec{
		Name:       name,
		Config:     &container.Config{Image: testRef, Labels: labels},
		HostConfig: &container.HostConfig{},
	}, running)
}

func (f *fakeEngine) containerNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for _, c := range f.containers {
		names = append(names, c.spec.Name)
	}
	slices.Sort(names)
	return names
}

func (f *fakeEngine) volumeNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for n := range f.volumes {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// seedHost puts the objects of a crashed agent and some that are not the
// scanner's on the fake.
// The containers a lookalike user object holds: the scanner's label, but a name
// the agent never gives.
var lookalikes = []string{"my-app", "tierplan-scanner-2", "tierplan-scanner-probe-xyz"}

func seedHost(eng *fakeEngine) {
	seedContainer(eng, scanwire.ContainerName, scannerLabels(), true)
	seedContainer(eng, "tierplan-scanner-probe-0123abcd", scannerLabels(), false)
	seedContainer(eng, "someone-elses", map[string]string{"app": "web"}, true)
	for _, n := range lookalikes {
		seedContainer(eng, n, scannerLabels(), true)
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	eng.volumes[scanwire.VolumeName] = scannerLabels()
	eng.volumes["tierplan-scanner-old"] = scannerLabels()
	eng.volumes["someone-elses-data"] = map[string]string{"app": "web"}
}

// keptContainers are the containers a sweep of seedHost leaves.
func keptContainers() []string {
	kept := append([]string{"someone-elses"}, lookalikes...)
	slices.Sort(kept)
	return kept
}

func TestSweepRemovesStrayContainersAndOldVolumes(t *testing.T) {
	eng := newFakeEngine()
	svc := newTestService(t, eng, nil)
	seedHost(eng)

	if err := svc.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if got, want := eng.containerNames(), keptContainers(); !slices.Equal(got, want) {
		t.Errorf("containers left = %v, want %v: the scanner and a left probe go in every state; the unlabelled one and the labelled lookalikes stay", got, want)
	}
	if got, want := eng.volumeNames(), []string{"someone-elses-data", scanwire.VolumeName, "tierplan-scanner-old"}; !slices.Equal(got, want) {
		t.Errorf("volumes left = %v, want %v: the sweep removes no volume, a labelled lookalike included", got, want)
	}
	if got := eng.volumeRemoves; len(got) != 0 {
		t.Errorf("VolumeRemove calls = %v, want none", got)
	}
}

func TestSweepContinuesAfterAFailure(t *testing.T) {
	eng := newFakeEngine()
	svc := newTestService(t, eng, nil)
	seedHost(eng)
	eng.mu.Lock()
	eng.errs["ContainerRemove"] = errInjected
	eng.mu.Unlock()

	err := svc.Sweep(t.Context())
	if !errors.Is(err, errInjected) {
		t.Fatalf("Sweep error = %v, want the container failure joined in", err)
	}
	if n := eng.removes; n != 0 {
		t.Errorf("removes = %d with every removal failing", n)
	}

	// The engine recovers and the next start finishes the job.
	eng.mu.Lock()
	delete(eng.errs, "ContainerRemove")
	eng.mu.Unlock()
	if err := svc.Sweep(t.Context()); err != nil {
		t.Fatalf("second Sweep: %v", err)
	}
	if got := eng.containerNames(); !slices.Equal(got, keptContainers()) {
		t.Errorf("containers left = %v, want %v", got, keptContainers())
	}
}

func TestStartupCleanupOnAHostWithScanningOffKeepsTheVolume(t *testing.T) {
	eng := newFakeEngine()
	svc := newTestService(t, eng, func(c *Config) { c.On, c.OffReason = false, "host_off" })
	seedHost(eng)

	if err := svc.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if got := eng.containerNames(); !slices.Equal(got, keptContainers()) {
		t.Errorf("containers left = %v, want no scanner container", got)
	}
	if got := eng.volumeNames(); !slices.Contains(got, scanwire.VolumeName) {
		t.Errorf("volumes left = %v, want the current volume kept", got)
	}
}

// The sweep's probe-name rule matches every name the probe gives (probe.go).
func TestSweepKnowsTheProbesNames(t *testing.T) {
	for _, suffix := range []string{"00000000", "deadbeef", "0123abcd"} {
		if !isScannerContainerName(scanwire.ProbeNamePrefix + suffix) {
			t.Errorf("probe name %q is not recognised", scanwire.ProbeNamePrefix+suffix)
		}
	}
	for _, n := range []string{"tierplan-scanner-probe-", "tierplan-scanner-probe-DEADBEEF", "tierplan-scanner-probe-0123abcd0", "x-tierplan-scanner"} {
		if isScannerContainerName(n) {
			t.Errorf("%q is taken for a scanner name", n)
		}
	}
}
