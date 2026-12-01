// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/agent/internal/scan/pin"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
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
