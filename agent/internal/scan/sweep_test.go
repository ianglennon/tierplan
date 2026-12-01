// SPDX-License-Identifier: AGPL-3.0-or-later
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
func seedHost(eng *fakeEngine) {
	seedContainer(eng, "scanner-running", scannerLabels(), true)
	seedContainer(eng, "scanner-exited", scannerLabels(), false)
	seedContainer(eng, "someone-elses", map[string]string{"app": "web"}, true)
	eng.mu.Lock()
	defer eng.mu.Unlock()
	eng.volumes[scanwire.VolumeName] = scannerLabels()
	eng.volumes["tierplan-scanner-old"] = scannerLabels()
	eng.volumes["someone-elses-data"] = map[string]string{"app": "web"}
}

func TestSweepRemovesStrayContainersAndOldVolumes(t *testing.T) {
	eng := newFakeEngine()
	svc := newTestService(t, eng, nil)
	seedHost(eng)

	if err := svc.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if got, want := eng.containerNames(), []string{"someone-elses"}; !slices.Equal(got, want) {
		t.Errorf("containers left = %v, want %v: the labelled ones go in every state and the unlabelled one stays", got, want)
	}
	if got, want := eng.volumeNames(), []string{"someone-elses-data", scanwire.VolumeName}; !slices.Equal(got, want) {
		t.Errorf("volumes left = %v, want %v: the current volume and the unlabelled one stay", got, want)
	}
	if got := eng.volumeRemoves; !slices.Equal(got, []string{"tierplan-scanner-old"}) {
		t.Errorf("VolumeRemove calls = %v, want only the old labelled volume", got)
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
	if got := eng.volumeNames(); !slices.Equal(got, []string{"someone-elses-data", scanwire.VolumeName}) {
		t.Errorf("volumes left = %v: the volume sweep must go on after a container failed", got)
	}

	// The engine recovers and the next start finishes the job.
	eng.mu.Lock()
	delete(eng.errs, "ContainerRemove")
	eng.mu.Unlock()
	if err := svc.Sweep(t.Context()); err != nil {
		t.Fatalf("second Sweep: %v", err)
	}
	if got := eng.containerNames(); !slices.Equal(got, []string{"someone-elses"}) {
		t.Errorf("containers left = %v, want only the unlabelled one", got)
	}
}

func TestStartupCleanupOnAHostWithScanningOffKeepsTheVolume(t *testing.T) {
	eng := newFakeEngine()
	svc := newTestService(t, eng, func(c *Config) { c.On, c.OffReason = false, "host_off" })
	seedHost(eng)

	if err := svc.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if got := eng.containerNames(); !slices.Equal(got, []string{"someone-elses"}) {
		t.Errorf("containers left = %v, want no scanner container", got)
	}
	if got := eng.volumeNames(); !slices.Contains(got, scanwire.VolumeName) {
		t.Errorf("volumes left = %v, want the current volume kept", got)
	}
}
