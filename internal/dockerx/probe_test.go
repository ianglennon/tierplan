// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx_test

import (
	"context"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// The store kind is what a holder's inspect ID stands for (D-04a): the config digest on the
// classic store, the index or manifest digest on the containerd store. Only the engine's own
// /info says which, so an answer that is missing or unfamiliar must read as unknown, never classic.
func TestProbeStoreKind(t *testing.T) {
	cases := []struct {
		name     string
		cfg      dockertest.FakeConfig
		wantKind string
	}{
		{"containerd snapshotter", dockertest.FakeConfig{DriverStatus: [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}}}, dockerx.StoreKindContainerd},
		{"graphdriver with no driver-type pair", dockertest.FakeConfig{}, dockerx.StoreKindClassic},
		{"graphdriver with other status lines", dockertest.FakeConfig{DriverStatus: [][2]string{{"Backing Filesystem", "extfs"}}}, dockerx.StoreKindClassic},
		{"adjacent snapshotter version v2 is unknown", dockertest.FakeConfig{DriverStatus: [][2]string{{"driver-type", "io.containerd.snapshotter.v2"}}}, ""},
		{"empty driver-type value is unknown", dockertest.FakeConfig{DriverStatus: [][2]string{{"driver-type", ""}}}, ""},
		{"failed info read is unknown", dockertest.FakeConfig{FailInfo: true, DriverStatus: [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.APIVersion, cfg.Version = "1.52", "29.1.0"
			res, _ := newClient(t, dockertest.NewFake(t, cfg)).Probe(context.Background())
			if res.StoreKind != tc.wantKind {
				t.Fatalf("StoreKind = %q, want %q", res.StoreKind, tc.wantKind)
			}
		})
	}
}

// An engine below the API floor is never asked for /info, so its store kind is unknown.
func TestProbeStoreKindIsUnknownBelowTheFloor(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{APIVersion: "1.41", Version: "20.10.24"})
	res, err := newClient(t, fake).Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if res.StoreKind != "" {
		t.Fatalf("StoreKind = %q, want empty for an engine below the floor", res.StoreKind)
	}
}
