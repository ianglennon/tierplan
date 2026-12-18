// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// dbFile is where the probe reads the DB's metadata, relative to the volume.
const dbFile = "db/trivy/metadata.json"

// fixtureMetadata is the fixture DB's metadata.json as the engine would copy it,
// and the schema and build time the facts must show for it.
func fixtureMetadata(t *testing.T) (body []byte, schema int, updatedAt string) {
	t.Helper()
	md, err := scantest.FixtureDBMetadata()
	if err != nil {
		t.Fatal(err)
	}
	body, err = json.Marshal(md)
	if err != nil {
		t.Fatal(err)
	}
	return body, md.Version, md.UpdatedAt.UTC().Format(time.RFC3339)
}

// probeRig is a service on a fake engine that holds the pinned scanner image.
func probeRig(t *testing.T, mod func(*Config)) (*Service, *fakeEngine) {
	t.Helper()
	eng := newFakeEngine()
	eng.images[testRef] = pinnedImage()
	return newTestService(t, eng, mod), eng
}

// refreshed runs a full Refresh with a bounded context.
func refreshed(t *testing.T, s *Service) *wire.ScanFacts {
	t.Helper()
	s.Refresh(testsupport.Context(t))
	return s.Facts()
}

func (f *fakeEngine) counts() (creates, starts, removes, pulls, containers int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates, f.starts, f.removes, f.pulls, len(f.containers)
}

func TestProbeReadsDBFromAStoppedVolume(t *testing.T) {
	s, eng := probeRig(t, nil)
	body, schema, updatedAt := fixtureMetadata(t)
	eng.putVolumeFile(scanwire.VolumeName, dbFile, body)

	facts := refreshed(t, s)

	if facts.DB != wire.ScanDBPresent || facts.DBSchema != schema || facts.DBUpdatedAt != updatedAt {
		t.Fatalf("facts DB = %q schema %d updatedAt %q, want present, %d, %q", facts.DB, facts.DBSchema, facts.DBUpdatedAt, schema, updatedAt)
	}
	if schema != 2 {
		t.Errorf("the fixture DB schema is %d, the plan expects 2", schema)
	}
	if !facts.Volume || facts.Container {
		t.Errorf("facts volume=%v container=%v, want the volume and no container", facts.Volume, facts.Container)
	}

	creates, starts, removes, pulls, left := eng.counts()
	if creates != 1 || starts != 0 || removes != 1 || pulls != 0 || left != 0 {
		t.Errorf("creates=%d starts=%d removes=%d pulls=%d left=%d, want one probe container created, never started, removed, no pull",
			creates, starts, removes, pulls, left)
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	spec := eng.lastSpec
	if !strings.HasPrefix(spec.Name, scanwire.ProbeNamePrefix) || len(spec.Name) != len(scanwire.ProbeNamePrefix)+8 {
		t.Errorf("probe container name = %q, want %s and 8 hex characters", spec.Name, scanwire.ProbeNamePrefix)
	}
	if spec.Config.Labels[scanwire.RoleLabel] != scanwire.RoleScanner || spec.Config.Labels[scanwire.KeepLabel] != "true" {
		t.Errorf("probe labels = %v, want the scanner's role and keep labels so the sweep finds a leftover", spec.Config.Labels)
	}
	hc := spec.HostConfig
	if hc.NetworkMode != "none" || !hc.ReadonlyRootfs || len(hc.CapDrop) != 1 || hc.CapDrop[0] != "ALL" {
		t.Errorf("probe host config = %+v, want no network, a read-only root and no capabilities", hc)
	}
	if len(hc.Mounts) != 1 || hc.Mounts[0].Type != mount.TypeVolume || hc.Mounts[0].Source != scanwire.VolumeName || !hc.Mounts[0].ReadOnly || hc.Mounts[0].VolumeOptions != nil {
		t.Errorf("probe mounts = %+v, want the scanner volume read-only and no volume options", hc.Mounts)
	}
	if len(eng.copies) != 1 {
		t.Errorf("CopyFromContainer was called %d times, want once", len(eng.copies))
	}
}

func TestFactsMakesNoEngineCall(t *testing.T) {
	s, eng := probeRig(t, nil)
	body, _, _ := fixtureMetadata(t)
	eng.putVolumeFile(scanwire.VolumeName, dbFile, body)
	refreshed(t, s)

	eng.mu.Lock()
	before := len(eng.calls)
	eng.mu.Unlock()
	for range 3 {
		s.Facts()
	}
	eng.mu.Lock()
	after := len(eng.calls)
	eng.mu.Unlock()
	if after != before {
		t.Errorf("Facts made %d engine calls, want none", after-before)
	}
}

func TestProbeUsesTheRunningContainer(t *testing.T) {
	s, eng := probeRig(t, nil)
	body, schema, _ := fixtureMetadata(t)
	eng.putVolumeFile(scanwire.VolumeName, dbFile, body)
	id := eng.seed(containerSpec(testRef, testLimits(t)), true)

	facts := refreshed(t, s)

	if facts.DB != wire.ScanDBPresent || facts.DBSchema != schema {
		t.Errorf("facts DB = %q schema %d, want present, %d", facts.DB, facts.DBSchema, schema)
	}
	if !facts.Container || !facts.Volume {
		t.Errorf("facts container=%v volume=%v, want both", facts.Container, facts.Volume)
	}
	creates, starts, _, _, _ := eng.counts()
	if creates != 0 || starts != 0 {
		t.Errorf("creates=%d starts=%d, want none: the running container is read directly", creates, starts)
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if len(eng.copies) != 1 || eng.copies[0] != id {
		t.Errorf("copies = %v, want one from the running scanner container %s", eng.copies, id)
	}
}

func TestProbeNoVolumeIsAbsentAndCreatesNothing(t *testing.T) {
	s, eng := probeRig(t, nil)

	facts := refreshed(t, s)

	if facts.DB != wire.ScanDBAbsent || facts.Volume || facts.Container {
		t.Errorf("facts DB=%q volume=%v container=%v, want absent and neither", facts.DB, facts.Volume, facts.Container)
	}
	creates, starts, _, pulls, _ := eng.counts()
	if creates != 0 || starts != 0 || pulls != 0 {
		t.Errorf("creates=%d starts=%d pulls=%d, want none: a missing volume is reported, not made", creates, starts, pulls)
	}
	if n := len(eng.volumeNames()); n != 0 {
		t.Errorf("the probe left %d volumes, want none", n)
	}
}

func TestProbeMissingMetadataIsAbsent(t *testing.T) {
	s, eng := probeRig(t, nil)
	eng.mu.Lock()
	eng.volumes[scanwire.VolumeName] = map[string]string{scanwire.RoleLabel: scanwire.RoleScanner}
	eng.mu.Unlock()

	facts := refreshed(t, s)

	if facts.DB != wire.ScanDBAbsent || !facts.Volume {
		t.Errorf("facts DB=%q volume=%v, want absent on a volume that exists", facts.DB, facts.Volume)
	}
	if _, _, removes, _, left := eng.counts(); removes != 1 || left != 0 {
		t.Errorf("removes=%d left=%d, want the probe container removed", removes, left)
	}
}

// bigMetadata is a metadata.json larger than the probe reads.
func bigMetadata() []byte {
	return []byte(`{"Version":2,"UpdatedAt":"2026-11-30T18:59:40Z","Pad":"` + strings.Repeat("x", maxMetadataBytes) + `"}`)
}

func TestProbeFailureIsUnknownNeverAbsent(t *testing.T) {
	body, _, _ := fixtureMetadata(t)
	rows := []struct {
		name  string
		setup func(*fakeEngine)
	}{
		{"the copy fails with a server error", func(e *fakeEngine) {
			e.putVolumeFile(scanwire.VolumeName, dbFile, body)
			e.errs["CopyFromContainer"] = errors.New("Error response from daemon: 500 internal")
		}},
		{"the scanner image is not on the host", func(e *fakeEngine) {
			e.putVolumeFile(scanwire.VolumeName, dbFile, body)
			delete(e.images, testRef)
			e.pullable[testRef] = pinnedImage()
		}},
		{"the metadata is not JSON", func(e *fakeEngine) {
			e.putVolumeFile(scanwire.VolumeName, dbFile, []byte("<html>not json"))
		}},
		{"the metadata names no schema", func(e *fakeEngine) {
			e.putVolumeFile(scanwire.VolumeName, dbFile, []byte(`{"UpdatedAt":"2026-11-30T18:59:40Z"}`))
		}},
		{"the metadata is larger than the probe reads", func(e *fakeEngine) {
			e.putVolumeFile(scanwire.VolumeName, dbFile, bigMetadata())
		}},
		{"the volume cannot be inspected", func(e *fakeEngine) {
			e.putVolumeFile(scanwire.VolumeName, dbFile, body)
			e.errs["VolumeInspect"] = errors.New("Error response from daemon: 500 internal")
		}},
		{"the probe container cannot be created", func(e *fakeEngine) {
			e.putVolumeFile(scanwire.VolumeName, dbFile, body)
			e.errs["ContainerCreate"] = errors.New("Error response from daemon: 500 internal")
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			s, eng := probeRig(t, nil)
			row.setup(eng)

			facts := refreshed(t, s)

			if facts.DB != wire.ScanDBUnknown {
				t.Errorf("facts DB = %q, want unknown: a probe that could not look must not say the DB is gone", facts.DB)
			}
			if _, starts, _, pulls, left := eng.counts(); starts != 0 || pulls != 0 || left != 0 {
				t.Errorf("starts=%d pulls=%d left=%d, want no start, no pull and no container left", starts, pulls, left)
			}
		})
	}
}

func TestProbeLeavesNoContainerOnCopyFailure(t *testing.T) {
	s, eng := probeRig(t, nil)
	body, _, _ := fixtureMetadata(t)
	eng.putVolumeFile(scanwire.VolumeName, dbFile, body)
	eng.errs["CopyFromContainer"] = errInjected

	refreshed(t, s)

	creates, starts, removes, _, left := eng.counts()
	if creates != 1 || starts != 0 || removes != 1 || left != 0 {
		t.Errorf("creates=%d starts=%d removes=%d left=%d, want the probe container created, never started and removed after the failed copy",
			creates, starts, removes, left)
	}
}

func TestProbeRemovalDoesNotUseTheProbeContext(t *testing.T) {
	s, eng := probeRig(t, nil)
	body, _, _ := fixtureMetadata(t)
	eng.putVolumeFile(scanwire.VolumeName, dbFile, body)

	// The probe's context ends while the file is being copied, as when the agent
	// is stopping: the container must still be removed, on a context of its own.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	eng.mu.Lock()
	eng.onCopy = cancel
	eng.mu.Unlock()

	s.Refresh(ctx)

	eng.mu.Lock()
	defer eng.mu.Unlock()
	if len(eng.removeCtxErrs) != 1 || eng.removeCtxErrs[0] != nil {
		t.Errorf("the probe container's removal ran on contexts with errors %v, want one removal on a live context", eng.removeCtxErrs)
	}
	if len(eng.containers) != 0 {
		t.Errorf("%d containers left, want none", len(eng.containers))
	}
}

// removeEvents counts the "remove" events the fake recorded.
func (f *fakeEngine) removeEvents() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, e := range f.events {
		if e == "remove" {
			n++
		}
	}
	return n
}

// refreshInBackground runs a full Refresh on its own goroutine and returns a
// channel that closes when it ends, for tests that must drive the fake clock.
func refreshInBackground(t *testing.T, s *Service) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	ctx := testsupport.Context(t)
	go func() {
		defer close(done)
		s.Refresh(ctx)
	}()
	return done
}

func TestProbeRemovesAContainerAFailedCreateLeft(t *testing.T) {
	body, _, _ := fixtureMetadata(t)
	rows := []struct {
		name string
		err  error
		// cancel makes the create also end the context the test passed to Refresh.
		cancel bool
	}{
		{"the create hit its deadline", context.DeadlineExceeded, false},
		{"the create was cancelled", context.Canceled, true},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			s, eng := probeRig(t, nil)
			eng.putVolumeFile(scanwire.VolumeName, dbFile, body)
			ctx, cancel := context.WithCancel(testsupport.Context(t))
			defer cancel()
			eng.mu.Lock()
			eng.lateCreateErr = row.err
			if row.cancel {
				eng.onCreate = cancel
			}
			eng.mu.Unlock()

			s.Refresh(ctx)

			if got := s.Facts().DB; got != wire.ScanDBUnknown {
				t.Errorf("facts DB = %q, want unknown", got)
			}
			creates, starts, removes, _, left := eng.counts()
			if creates != 1 || starts != 0 || removes != 1 || left != 0 {
				t.Errorf("creates=%d starts=%d removes=%d left=%d, want the container the failed create made removed", creates, starts, removes, left)
			}
			eng.mu.Lock()
			defer eng.mu.Unlock()
			if len(eng.removeCtxErrs) != 1 || eng.removeCtxErrs[0] != nil {
				t.Errorf("the removal ran on contexts with errors %v, want one removal on a live context", eng.removeCtxErrs)
			}
		})
	}
}

func TestProbeRemovesALateCreateOnARetry(t *testing.T) {
	body, _, _ := fixtureMetadata(t)
	clk := newFakeClock()
	s, eng := probeRig(t, func(c *Config) { c.Clock = clk })
	eng.putVolumeFile(scanwire.VolumeName, dbFile, body)
	eng.mu.Lock()
	eng.errs["ContainerCreate"] = context.DeadlineExceeded
	var calls atomic.Int32
	// The engine finishes the create while the agent waits between tries.
	eng.onRemove = func(name string) {
		if calls.Add(1) == 2 {
			seedContainer(eng, name, scannerLabels(), false)
		}
	}
	eng.mu.Unlock()

	done := refreshInBackground(t, s)
	clk.awaitHeld(t, probeLateCreatePause, 1)
	clk.fireFor(probeLateCreatePause)
	testsupport.Await(t, "the refresh to end", done)

	if _, _, removes, _, left := eng.counts(); removes != 1 || left != 0 {
		t.Errorf("removes=%d left=%d, want the late container removed and none left", removes, left)
	}
	if n := eng.removeEvents(); n != 2 {
		t.Errorf("%d removal tries, want 2", n)
	}
}

func TestProbeGivesUpOnALateCreateThatNeverComes(t *testing.T) {
	body, _, _ := fixtureMetadata(t)
	clk := newFakeClock()
	s, eng := probeRig(t, func(c *Config) { c.Clock = clk })
	eng.putVolumeFile(scanwire.VolumeName, dbFile, body)
	eng.mu.Lock()
	eng.errs["ContainerCreate"] = context.DeadlineExceeded
	eng.mu.Unlock()

	done := refreshInBackground(t, s)
	for range probeLateCreateTries - 1 {
		clk.awaitHeld(t, probeLateCreatePause, 1)
		clk.fireFor(probeLateCreatePause)
	}
	testsupport.Await(t, "the refresh to end", done)

	if n := eng.removeEvents(); n != probeLateCreateTries {
		t.Errorf("%d removal tries, want %d", n, probeLateCreateTries)
	}
	_, asked := clk.waits()
	pauses := 0
	for _, d := range asked {
		if d == probeLateCreatePause {
			pauses++
		}
	}
	if pauses != probeLateCreateTries-1 {
		t.Errorf("%d pauses, want %d", pauses, probeLateCreateTries-1)
	}
	if got := s.Facts().DB; got != wire.ScanDBUnknown {
		t.Errorf("facts DB = %q, want unknown", got)
	}
}

func TestProbeTriesOnceWhenTheEngineAnsweredTheCreate(t *testing.T) {
	body, _, _ := fixtureMetadata(t)
	clk := newFakeClock()
	s, eng := probeRig(t, func(c *Config) { c.Clock = clk })
	eng.putVolumeFile(scanwire.VolumeName, dbFile, body)
	eng.mu.Lock()
	eng.errs["ContainerCreate"] = errors.New("Error response from daemon: 500 internal")
	eng.mu.Unlock()

	done := refreshInBackground(t, s)
	testsupport.Await(t, "the refresh to end without a pause", done)

	if n := eng.removeEvents(); n != 1 {
		t.Errorf("%d removal tries, want 1", n)
	}
	_, asked := clk.waits()
	if slices.Contains(asked, probeLateCreatePause) {
		t.Errorf("the agent waited %v between tries, want no wait after an answered create", probeLateCreatePause)
	}
}

// seedStaleProbeHost holds the volume file, a stale probe and the two lookalikes
// the sweep must leave: a labelled name that is not a probe's, and a probe's name
// without the scanner label.
func seedStaleProbeHost(t *testing.T, eng *fakeEngine) {
	t.Helper()
	body, _, _ := fixtureMetadata(t)
	eng.putVolumeFile(scanwire.VolumeName, dbFile, body)
	seedContainer(eng, scanwire.ProbeNamePrefix+"0123abcd", scannerLabels(), false)
	seedContainer(eng, scanwire.ProbeNamePrefix+"xyz", scannerLabels(), false)
	seedContainer(eng, scanwire.ProbeNamePrefix+"feedf00d", nil, false)
}

// lookalikeNames are the containers seedStaleProbeHost seeds that must survive.
func lookalikeNames() []string {
	return []string{scanwire.ProbeNamePrefix + "feedf00d", scanwire.ProbeNamePrefix + "xyz"}
}

func TestRefreshSweepsAStaleProbe(t *testing.T) {
	s, eng := probeRig(t, nil)
	seedStaleProbeHost(t, eng)

	facts := refreshed(t, s)

	if facts.DB != wire.ScanDBPresent {
		t.Errorf("facts DB = %q, want present", facts.DB)
	}
	got := eng.containerNames()
	slices.Sort(got)
	if want := lookalikeNames(); !slices.Equal(got, want) {
		t.Errorf("containers left = %v, want only the lookalikes %v", got, want)
	}
	if creates, _, _, _, _ := eng.counts(); creates != 1 {
		t.Errorf("creates=%d, want 1: the new probe was made and removed", creates)
	}
}

func TestLightRefreshSweepsAStaleProbe(t *testing.T) {
	s, eng := probeRig(t, nil)
	seedStaleProbeHost(t, eng)

	s.refresh(testsupport.Context(t), true)

	got := eng.containerNames()
	slices.Sort(got)
	if want := lookalikeNames(); !slices.Equal(got, want) {
		t.Errorf("containers left = %v, want only the lookalikes %v", got, want)
	}
	if creates, _, _, _, _ := eng.counts(); creates != 0 {
		t.Errorf("creates=%d, want none from a light refresh", creates)
	}
}

func TestReadOnlyRefreshLeavesAStaleProbe(t *testing.T) {
	s, eng := probeRig(t, func(c *Config) { c.ReadOnly = true })
	seedStaleProbeHost(t, eng)

	refreshed(t, s)

	if !slices.Contains(eng.containerNames(), scanwire.ProbeNamePrefix+"0123abcd") {
		t.Errorf("containers = %v, want the stale probe left: a read-only agent removes nothing", eng.containerNames())
	}
	if len(eng.containerNames()) != 3 {
		t.Errorf("containers = %v, want the three seeded ones and the agent's own probe gone", eng.containerNames())
	}
}

func TestRefreshCarriesOnWhenTheProbeListFails(t *testing.T) {
	s, eng := probeRig(t, nil)
	seedStaleProbeHost(t, eng)
	eng.mu.Lock()
	eng.errs["ContainerList"] = errInjected
	eng.mu.Unlock()

	facts := refreshed(t, s)

	if facts.DB != wire.ScanDBPresent {
		t.Errorf("facts DB = %q, want present: a failed list must not stop the refresh", facts.DB)
	}
	if !slices.Contains(eng.containerNames(), scanwire.ProbeNamePrefix+"0123abcd") {
		t.Errorf("containers = %v, want the stale probe left when the list failed", eng.containerNames())
	}
}

func TestParseMetadata(t *testing.T) {
	tarOf := func(typ byte, body string) *bytes.Reader {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{Name: "metadata.json", Typeflag: typ, Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write([]byte(body))
		_ = tw.Close()
		return bytes.NewReader(buf.Bytes())
	}
	good := `{"Version":2,"NextUpdate":"2026-12-01T18:59:40Z","UpdatedAt":"2026-11-30T18:59:40.775Z"}`

	schema, at, err := parseMetadata(tarOf(tar.TypeReg, good))
	if err != nil || schema != 2 || !at.Equal(time.Date(2026, 11, 30, 18, 59, 40, 775_000_000, time.UTC)) {
		t.Errorf("parseMetadata(good) = %d, %v, %v", schema, at, err)
	}
	for name, r := range map[string]*bytes.Reader{
		"a directory":       tarOf(tar.TypeDir, ""),
		"a symlink":         tarOf(tar.TypeSymlink, ""),
		"not a tar":         bytes.NewReader([]byte("plain text, not a tar archive")),
		"an empty archive":  bytes.NewReader(nil),
		"an array":          tarOf(tar.TypeReg, `[2]`),
		"a bad time":        tarOf(tar.TypeReg, `{"Version":2,"UpdatedAt":"yesterday"}`),
		"a negative schema": tarOf(tar.TypeReg, `{"Version":-1,"UpdatedAt":"2026-11-30T18:59:40Z"}`),
	} {
		if _, _, err := parseMetadata(r); err == nil {
			t.Errorf("parseMetadata(%s) succeeded, want an error", name)
		}
	}
}
