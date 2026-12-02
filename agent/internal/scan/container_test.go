// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/agent/internal/scan/pin"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

const (
	testRepo        = "ghcr.io/ianglennon/tierplan-scanner"
	testIndexDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testAmd64Config = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	testArm64Config = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	otherDigest     = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	testRef         = testRepo + "@" + testIndexDigest
)

func publishedPin() *pin.Pin {
	return &pin.Pin{
		V:           1,
		Repository:  testRepo,
		IndexDigest: testIndexDigest,
		ConfigDigests: map[string]string{
			"amd64": testAmd64Config,
			"arm64": testArm64Config,
		},
		TrivyVersion: "0.76.2",
		DBSchema:     2,
	}
}

func unpublishedPin() *pin.Pin {
	return &pin.Pin{V: 1, Repository: testRepo, ConfigDigests: map[string]string{}, TrivyVersion: "0.76.2", DBSchema: 2}
}

// pinnedImage is the local image a pull of the pinned reference leaves.
func pinnedImage() ImageInfo {
	return ImageInfo{ID: testAmd64Config, RepoDigests: []string{testRef}, Size: 100 << 20, Architecture: "amd64"}
}

func newTestService(t *testing.T, eng *fakeEngine, mod func(*Config)) *Service {
	t.Helper()
	cfg := Config{
		Version: "v0.3.0",
		On:      true,
		Arch:    "amd64",
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Engine:  eng,
		Pin:     publishedPin(),
	}
	if mod != nil {
		mod(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testLimits(t *testing.T) Effective {
	t.Helper()
	eff, err := Defaults(8<<30, 4)
	if err != nil {
		t.Fatalf("Defaults: %v", err)
	}
	return eff
}

// wantScanError asserts err is a *scanError with the code and returns it.
func wantScanError(t *testing.T, err error, code string) *scanError {
	t.Helper()
	var se *scanError
	if !errors.As(err, &se) {
		t.Fatalf("error %v is not a *scanError", err)
	}
	if se.Code != code {
		t.Fatalf("error code = %q, want %q (%v)", se.Code, code, err)
	}
	return se
}

func TestEnsureCreatesOneContainerWithTheProfile(t *testing.T) {
	eng := newFakeEngine()
	eng.images[testRef] = pinnedImage()
	s := newTestService(t, eng, nil)
	eff := testLimits(t)

	id, err := s.ensureContainer(testsupport.Context(t), eff)
	if err != nil {
		t.Fatalf("ensureContainer: %v", err)
	}
	if id == "" {
		t.Fatal("ensureContainer returned no ID")
	}
	if eng.creates != 1 || eng.starts != 1 {
		t.Fatalf("creates=%d starts=%d, want 1 and 1", eng.creates, eng.starts)
	}
	if eng.pulls != 0 {
		t.Errorf("pulled %d times, but the image was present", eng.pulls)
	}

	spec := eng.lastSpec
	if spec.Name != "tierplan-scanner" {
		t.Errorf("Name = %q", spec.Name)
	}
	cfg, hc := spec.Config, spec.HostConfig
	if cfg.Image != testRef {
		t.Errorf("Image = %q, want the pinned reference %q", cfg.Image, testRef)
	}
	if cfg.User != "65532:65532" {
		t.Errorf("User = %q", cfg.User)
	}
	if !slices.Contains(cfg.Env, "HOME=/home/nonroot") {
		t.Errorf("Env = %v, want HOME=/home/nonroot", cfg.Env)
	}
	if cfg.Labels[scanwire.RoleLabel] != scanwire.RoleScanner || cfg.Labels[scanwire.KeepLabel] != "true" {
		t.Errorf("Labels = %v, want tierplan.role=scanner and tierplan.keep=true", cfg.Labels)
	}
	if hc.NetworkMode != "none" {
		t.Errorf("NetworkMode = %q, want none", hc.NetworkMode)
	}
	if !hc.ReadonlyRootfs {
		t.Error("the root filesystem is not read-only")
	}
	if len(hc.CapDrop) != 1 || hc.CapDrop[0] != "ALL" || len(hc.CapAdd) != 0 {
		t.Errorf("CapDrop=%v CapAdd=%v, want [ALL] and none", hc.CapDrop, hc.CapAdd)
	}
	if !slices.Contains(hc.SecurityOpt, "no-new-privileges") {
		t.Errorf("SecurityOpt = %v, want no-new-privileges", hc.SecurityOpt)
	}
	if hc.Privileged {
		t.Error("the container is privileged")
	}
	if hc.Memory != eff.ContainerMemory || hc.MemorySwap != hc.Memory {
		t.Errorf("Memory=%d MemorySwap=%d, want both %d", hc.Memory, hc.MemorySwap, eff.ContainerMemory)
	}
	if hc.PidsLimit == nil || *hc.PidsLimit != 256 {
		t.Errorf("PidsLimit = %v, want 256", hc.PidsLimit)
	}
	if hc.NanoCPUs != eff.NanoCPUs {
		t.Errorf("NanoCPUs = %d, want %d", hc.NanoCPUs, eff.NanoCPUs)
	}
	if hc.CPUShares != 256 {
		t.Errorf("CPUShares = %d, want 256", hc.CPUShares)
	}
	if hc.BlkioWeight != 10 {
		t.Errorf("BlkioWeight = %d, want 10", hc.BlkioWeight)
	}
	if opts, ok := hc.Tmpfs["/home/nonroot"]; !ok || !strings.Contains(opts, "size=8m") {
		t.Errorf("Tmpfs = %v, want /home/nonroot with size=8m", hc.Tmpfs)
	}
	if len(hc.Binds) != 0 || len(hc.Devices) != 0 {
		t.Errorf("Binds=%v Devices=%v, want none", hc.Binds, hc.Devices)
	}
	if len(hc.Mounts) != 1 {
		t.Fatalf("Mounts = %v, want exactly the scanner volume", hc.Mounts)
	}
	m := hc.Mounts[0]
	if m.Type != mount.TypeVolume || m.Source != "tierplan-scanner" || m.Target != "/data" {
		t.Errorf("mount = %+v, want volume tierplan-scanner at /data", m)
	}
	if strings.Contains(m.Source, "docker.sock") || strings.Contains(m.Target, "docker.sock") {
		t.Error("the Docker socket is mounted into the scanner")
	}
	if m.VolumeOptions == nil ||
		m.VolumeOptions.Labels[scanwire.RoleLabel] != scanwire.RoleScanner ||
		m.VolumeOptions.Labels[scanwire.KeepLabel] != "true" {
		t.Errorf("volume options = %+v, want the scanner and keep labels", m.VolumeOptions)
	}
	if labels := eng.volumes["tierplan-scanner"]; labels[scanwire.KeepLabel] != "true" {
		t.Errorf("the volume was created with labels %v", labels)
	}
	if !eng.containers[id].running {
		t.Error("the container was not started")
	}
}

func TestEnsureReusesAMatchingRunningContainer(t *testing.T) {
	eng := newFakeEngine()
	eng.images[testRef] = pinnedImage()
	s := newTestService(t, eng, nil)
	eff := testLimits(t)

	first, err := s.ensureContainer(testsupport.Context(t), eff)
	if err != nil {
		t.Fatalf("first ensureContainer: %v", err)
	}
	second, err := s.ensureContainer(testsupport.Context(t), eff)
	if err != nil {
		t.Fatalf("second ensureContainer: %v", err)
	}
	if first != second {
		t.Errorf("second call returned %s, want the same container %s", second, first)
	}
	if eng.creates != 1 || eng.removes != 0 {
		t.Errorf("creates=%d removes=%d, want 1 and 0", eng.creates, eng.removes)
	}
}

func TestEnsureRecreatesADriftedContainer(t *testing.T) {
	eng := newFakeEngine()
	eng.images[testRef] = pinnedImage()
	eff := testLimits(t)
	old := containerSpec(testRef, eff)
	old.HostConfig.NetworkMode = "bridge"
	oldID := eng.seed(old, true)

	s := newTestService(t, eng, nil)
	id, err := s.ensureContainer(testsupport.Context(t), eff)
	if err != nil {
		t.Fatalf("ensureContainer: %v", err)
	}
	if id == oldID {
		t.Error("the drifted container was reused")
	}
	if eng.creates != 1 || eng.removes != 1 {
		t.Errorf("creates=%d removes=%d, want 1 and 1", eng.creates, eng.removes)
	}
	if got := eng.containers[id].spec.HostConfig.NetworkMode; got != "none" {
		t.Errorf("the new container's network = %q, want none", got)
	}
}

func TestEnsureRemovesAStoppedContainerBeforeCreating(t *testing.T) {
	eng := newFakeEngine()
	eng.images[testRef] = pinnedImage()
	eff := testLimits(t)
	eng.seed(containerSpec(testRef, eff), false)

	s := newTestService(t, eng, nil)
	if _, err := s.ensureContainer(testsupport.Context(t), eff); err != nil {
		t.Fatalf("ensureContainer: %v", err)
	}
	if eng.creates != 1 || eng.removes != 1 {
		t.Errorf("creates=%d removes=%d, want 1 and 1", eng.creates, eng.removes)
	}
}

func TestEnsureRecreatesOnceThenRefusesWithSandboxMismatch(t *testing.T) {
	eff := testLimits(t)
	wrongNetwork := func(in *container.InspectResponse) { in.HostConfig.NetworkMode = "bridge" }

	t.Run("one bad read-back is cured by one recreate", func(t *testing.T) {
		eng := newFakeEngine()
		eng.images[testRef] = pinnedImage()
		eng.corrupt(1, wrongNetwork)
		s := newTestService(t, eng, nil)
		if _, err := s.ensureContainer(testsupport.Context(t), eff); err != nil {
			t.Fatalf("ensureContainer: %v", err)
		}
		if eng.creates != 2 || eng.removes != 1 {
			t.Errorf("creates=%d removes=%d, want 2 and 1", eng.creates, eng.removes)
		}
	})

	t.Run("a second bad read-back refuses and names the field", func(t *testing.T) {
		eng := newFakeEngine()
		eng.images[testRef] = pinnedImage()
		eng.corrupt(2, wrongNetwork)
		s := newTestService(t, eng, nil)
		_, err := s.ensureContainer(testsupport.Context(t), eff)
		se := wantScanError(t, err, scanwire.ErrSandboxMismatch)
		if !strings.Contains(se.Detail, "HostConfig.NetworkMode") {
			t.Errorf("detail %q does not name the field", se.Detail)
		}
		if eng.creates != 2 {
			t.Errorf("creates = %d, want exactly one recreate", eng.creates)
		}
		if len(eng.containers) != 0 {
			t.Errorf("%d containers left behind, want none", len(eng.containers))
		}
	})
}

func TestEnsureRefusesDigestMismatch(t *testing.T) {
	eng := newFakeEngine()
	eng.images[testRef] = ImageInfo{
		ID:          "sha256:5555555555555555555555555555555555555555555555555555555555555555",
		RepoDigests: []string{testRepo + "@" + otherDigest},
	}
	s := newTestService(t, eng, nil)
	_, err := s.ensureContainer(testsupport.Context(t), testLimits(t))
	se := wantScanError(t, err, scanwire.ErrScannerDigestMismatch)
	if !strings.Contains(se.Detail, testRef) {
		t.Errorf("detail %q does not name the reference", se.Detail)
	}
	if eng.creates != 0 {
		t.Errorf("created %d containers from an unpinned image", eng.creates)
	}
}

func TestEnsureAcceptsAClassicStoreLoadedImage(t *testing.T) {
	for _, tc := range []struct{ arch, config string }{
		{"amd64", testAmd64Config},
		{"arm64", testArm64Config},
	} {
		t.Run(tc.arch, func(t *testing.T) {
			eng := newFakeEngine()
			eng.images[testRef] = ImageInfo{ID: tc.config, Architecture: tc.arch}
			s := newTestService(t, eng, func(c *Config) { c.Arch = tc.arch })
			if _, err := s.ensureContainer(testsupport.Context(t), testLimits(t)); err != nil {
				t.Fatalf("ensureContainer: %v", err)
			}
			if eng.creates != 1 {
				t.Errorf("creates = %d, want 1", eng.creates)
			}
		})
	}
}

func TestEnsureRefusesAnotherArchitecturesConfigDigest(t *testing.T) {
	eng := newFakeEngine()
	eng.images[testRef] = ImageInfo{ID: testArm64Config}
	s := newTestService(t, eng, func(c *Config) { c.Arch = "amd64" })
	_, err := s.ensureContainer(testsupport.Context(t), testLimits(t))
	_ = wantScanError(t, err, scanwire.ErrScannerDigestMismatch)
}

func TestEnsurePullsWhenMissing(t *testing.T) {
	eng := newFakeEngine()
	eng.pullable[testRef] = pinnedImage()
	s := newTestService(t, eng, nil)
	if _, err := s.ensureContainer(testsupport.Context(t), testLimits(t)); err != nil {
		t.Fatalf("ensureContainer: %v", err)
	}
	if len(eng.pullRefs) != 1 || eng.pullRefs[0] != testRef {
		t.Errorf("pulled %v, want exactly the pinned reference %s", eng.pullRefs, testRef)
	}
	if eng.creates != 1 {
		t.Errorf("creates = %d, want 1", eng.creates)
	}
}

func TestEnsurePullFailureIsUnavailableNamingTheReference(t *testing.T) {
	eng := newFakeEngine()
	s := newTestService(t, eng, nil)
	_, err := s.ensureContainer(testsupport.Context(t), testLimits(t))
	se := wantScanError(t, err, scanwire.ErrScannerUnavailable)
	if !strings.Contains(se.Detail, "pull "+testRef) {
		t.Errorf("detail %q does not name \"pull %s\"", se.Detail, testRef)
	}
	if se.Reason != wire.ScanReasonScannerUnavailable {
		t.Errorf("reason = %q, want %q", se.Reason, wire.ScanReasonScannerUnavailable)
	}
	if eng.creates != 0 {
		t.Errorf("created %d containers without an image", eng.creates)
	}
}

func TestEnsureUnpublishedPinInARelease(t *testing.T) {
	eng := newFakeEngine()
	s := newTestService(t, eng, func(c *Config) {
		c.Version = "v0.3.0"
		c.Pin = unpublishedPin()
		c.Override = "tierplan-scanner:dev" // a release build ignores the override
	})
	_, err := s.ensureContainer(testsupport.Context(t), testLimits(t))
	se := wantScanError(t, err, scanwire.ErrScannerUnavailable)
	if se.Reason != wire.ScanReasonScannerUnpublished {
		t.Errorf("reason = %q, want %q", se.Reason, wire.ScanReasonScannerUnpublished)
	}
	if eng.pulls != 0 || eng.creates != 0 {
		t.Errorf("pulls=%d creates=%d, want none", eng.pulls, eng.creates)
	}
}

func TestEnsureDevOverrideWithoutDigest(t *testing.T) {
	const override = "tierplan-scanner:dev"
	eng := newFakeEngine()
	eng.images[override] = ImageInfo{ID: "sha256:6666666666666666666666666666666666666666666666666666666666666666"}
	s := newTestService(t, eng, func(c *Config) {
		c.Version = "dev"
		c.Pin = unpublishedPin()
		c.Override = override
	})
	if _, err := s.ensureContainer(testsupport.Context(t), testLimits(t)); err != nil {
		t.Fatalf("ensureContainer: %v", err)
	}
	if got := eng.lastSpec.Config.Image; got != override {
		t.Errorf("created from %q, want the override %q", got, override)
	}
}

func TestEnsureCreateWarningsDoNotFail(t *testing.T) {
	eng := newFakeEngine()
	eng.images[testRef] = pinnedImage()
	eng.warnings = []string{"Your kernel does not support cgroup blkio weight_device"}
	s := newTestService(t, eng, nil)
	if _, err := s.ensureContainer(testsupport.Context(t), testLimits(t)); err != nil {
		t.Fatalf("a create warning failed the ensure: %v", err)
	}
}

// A kernel without a best-effort control makes dockerd warn and drop the value
// instead of failing the create (AG-01). The agent scans with what is left; the
// memory limit is not best effort.
func TestEnsureAcceptsBestEffortControlsTheEngineDiscarded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		warnings []string
	}{
		{"no swap limit", []string{warnNoSwap}},
		{"no CPU shares", []string{warnNoShares}},
		{"no pids limit", []string{warnNoPids}},
		{"no block I/O weight", []string{warnNoBlkio}},
		{"all four", []string{warnNoSwap, warnNoShares, warnNoPids, warnNoBlkio}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := newFakeEngine()
			eng.images[testRef] = pinnedImage()
			eng.warnings = tc.warnings
			s := newTestService(t, eng, nil)
			eff := testLimits(t)
			first, err := s.ensureContainer(testsupport.Context(t), eff)
			if err != nil {
				t.Fatalf("ensureContainer on a host that dropped a best-effort control: %v", err)
			}
			if eng.creates != 1 || eng.removes != 0 {
				t.Errorf("creates=%d removes=%d, want 1 and 0: the dropped control is not drift", eng.creates, eng.removes)
			}
			// The next job reuses the container: the read-back of a reuse accepts
			// what the create accepted.
			second, err := s.ensureContainer(testsupport.Context(t), eff)
			if err != nil || second != first {
				t.Fatalf("second ensureContainer = %s, %v, want the same container %s", second, err, first)
			}
			if eng.creates != 1 || eng.removes != 0 {
				t.Errorf("after a reuse creates=%d removes=%d, want 1 and 0", eng.creates, eng.removes)
			}
		})
	}
}

func TestEnsureRefusesAControlThatWasNotWarnedAbout(t *testing.T) {
	eff := testLimits(t)
	for _, tc := range []struct {
		name, field string
		warnings    []string
		mut         func(*container.InspectResponse)
	}{
		{"swap gone without a warning", "HostConfig.MemorySwap", nil, func(in *container.InspectResponse) { in.HostConfig.MemorySwap = -1 }},
		{"shares gone without a warning", "HostConfig.CPUShares", nil, func(in *container.InspectResponse) { in.HostConfig.CPUShares = 0 }},
		{"pids gone without a warning", "HostConfig.PidsLimit", nil, func(in *container.InspectResponse) { in.HostConfig.PidsLimit = nil }},
		{"weight gone without a warning", "HostConfig.BlkioWeight", nil, func(in *container.InspectResponse) { in.HostConfig.BlkioWeight = 0 }},
		{"another warning does not excuse it", "HostConfig.CPUShares", []string{warnNoSwap}, func(in *container.InspectResponse) { in.HostConfig.CPUShares = 0 }},
		{"a warned control raised, not dropped", "HostConfig.CPUShares", []string{warnNoShares}, func(in *container.InspectResponse) { in.HostConfig.CPUShares = 1024 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := newFakeEngine()
			eng.images[testRef] = pinnedImage()
			eng.warnings = tc.warnings
			eng.corrupt(2, tc.mut)
			s := newTestService(t, eng, nil)
			_, err := s.ensureContainer(testsupport.Context(t), eff)
			se := wantScanError(t, err, scanwire.ErrSandboxMismatch)
			if !strings.Contains(se.Detail, tc.field) {
				t.Errorf("detail %q does not name %s", se.Detail, tc.field)
			}
		})
	}

	t.Run("no memory limit is never accepted", func(t *testing.T) {
		eng := newFakeEngine()
		eng.images[testRef] = pinnedImage()
		eng.warnings = []string{warnNoMemory}
		s := newTestService(t, eng, nil)
		_, err := s.ensureContainer(testsupport.Context(t), eff)
		se := wantScanError(t, err, scanwire.ErrSandboxMismatch)
		if !strings.Contains(se.Detail, "HostConfig.Memory") {
			t.Errorf("detail %q does not name HostConfig.Memory", se.Detail)
		}
	})
}

// foreignSpec is a container that holds the scanner's name but is not the
// scanner's: it carries no tierplan.role=scanner label.
func foreignSpec(t *testing.T) ContainerSpec {
	t.Helper()
	spec := containerSpec(testRef, testLimits(t))
	spec.Config.Labels = map[string]string{"app": "someone-else"}
	return spec
}

// An object that holds the scanner's fixed name without its label is somebody
// else's: the agent neither reuses, mounts nor removes it (AG-04).
func TestEnsureLeavesAForeignContainerOfTheScannersName(t *testing.T) {
	for _, running := range []bool{true, false} {
		eng := newFakeEngine()
		eng.images[testRef] = pinnedImage()
		foreign := eng.seed(foreignSpec(t), running)
		s := newTestService(t, eng, nil)
		_, err := s.ensureContainer(testsupport.Context(t), testLimits(t))
		se := wantScanError(t, err, scanwire.ErrScannerError)
		if !strings.Contains(se.Detail, scanwire.ContainerName) || !strings.Contains(se.Detail, scanwire.RoleLabel) {
			t.Errorf("running=%v: detail %q does not name the container and the label", running, se.Detail)
		}
		if _, ok := eng.containers[foreign]; !ok || eng.removes != 0 || eng.creates != 0 {
			t.Errorf("running=%v: removes=%d creates=%d, foreign kept=%v: want the foreign container left alone", running, eng.removes, eng.creates, ok)
		}
	}
}

func TestEnsureRefusesToMountAForeignVolumeOfTheScannersName(t *testing.T) {
	eng := newFakeEngine()
	eng.images[testRef] = pinnedImage()
	eng.volumes[scanwire.VolumeName] = map[string]string{"app": "someone-else"}
	s := newTestService(t, eng, nil)
	_, err := s.ensureContainer(testsupport.Context(t), testLimits(t))
	se := wantScanError(t, err, scanwire.ErrScannerError)
	if !strings.Contains(se.Detail, scanwire.VolumeName) {
		t.Errorf("detail %q does not name the volume", se.Detail)
	}
	if eng.creates != 0 {
		t.Errorf("creates = %d, want 0: a foreign volume is not mounted into the scanner", eng.creates)
	}
}

// A container the ensure created and then gives up on is removed, so nothing runs
// that the agent does not track; the removal does not use the ensure's context,
// which may be the reason it gave up (AG-09).
func TestEnsureRemovesTheContainerItGivesUpOn(t *testing.T) {
	t.Run("inspect fails after the start", func(t *testing.T) {
		eng := newFakeEngine()
		eng.images[testRef] = pinnedImage()
		eng.inspectErrs = map[string]error{fmt.Sprintf("c%063d", 1): errInjected}
		s := newTestService(t, eng, nil)
		_, err := s.ensureContainer(testsupport.Context(t), testLimits(t))
		if !errors.Is(err, errInjected) {
			t.Fatalf("error = %v, want the inspect's", err)
		}
		if eng.creates != 1 || len(eng.containers) != 0 {
			t.Errorf("creates=%d, containers left=%d: want the started container removed", eng.creates, len(eng.containers))
		}
	})
	t.Run("start fails under a cancelled context", func(t *testing.T) {
		eng := newFakeEngine()
		eng.images[testRef] = pinnedImage()
		eng.errs["ContainerStart"] = errInjected
		s := newTestService(t, eng, nil)
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		cancel()
		if _, err := s.ensureContainer(ctx, testLimits(t)); !errors.Is(err, errInjected) {
			t.Fatalf("error = %v, want the start's", err)
		}
		if len(eng.containers) != 0 {
			t.Errorf("containers left = %d, want 0", len(eng.containers))
		}
		if n := len(eng.removeCtxErrs); n == 0 || eng.removeCtxErrs[n-1] != nil {
			t.Errorf("remove contexts = %v, want the removal on a live context", eng.removeCtxErrs)
		}
	})
}

func TestEnsureCreateErrorIsNotASandboxMismatch(t *testing.T) {
	eng := newFakeEngine()
	eng.images[testRef] = pinnedImage()
	eng.errs["ContainerCreate"] = errInjected
	s := newTestService(t, eng, nil)
	_, err := s.ensureContainer(testsupport.Context(t), testLimits(t))
	if !errors.Is(err, errInjected) {
		t.Fatalf("error = %v, want it to wrap the engine's", err)
	}
	var se *scanError
	if errors.As(err, &se) {
		t.Errorf("a create failure was reported as scan error %q", se.Code)
	}
}
