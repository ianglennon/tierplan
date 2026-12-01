// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

import (
	"testing"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// LoadScanFixture loads the scan fixture image (scantest.FixtureTar) into the node's
// engine with ImageLoad, so a scan test never pulls it or reaches a registry (CONTEXT
// D-19), and returns the engine's image ID for scantest.FixtureRef. It passes no
// platform option, which needs API 1.48, so it works on every supported engine. The ID
// is what the engine calls the image: on the containerd store it is not the identity a
// scanner reports, which is scantest.FixtureIdentity.
func LoadScanFixture(t testing.TB, n *Node) string {
	t.Helper()
	cli := n.Client(t)
	if err := loadInto(testsupport.Context(t), cli, scantest.FixtureTar(), scantest.FixtureRef, ""); err != nil {
		t.Fatalf("load the scan fixture into %s: %v", n.Hostname, err)
	}
	img, err := cli.ImageInspect(testsupport.Context(t), scantest.FixtureRef)
	if err != nil {
		t.Fatalf("inspect %s on %s after the load: %v", scantest.FixtureRef, n.Hostname, err)
	}
	return img.ID
}
