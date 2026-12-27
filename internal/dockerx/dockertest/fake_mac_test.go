// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest_test

import (
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const chosenMAC = "02:aa:00:00:00:07"

// A container that answers a whole inspect document shows no address and no MAC address while it does not run, as on
// Engines 24 and 29 (D-60). The document a test gave is not written to, so that a start shows it again.
func TestFakeStoppedDocumentHasNoAddress(t *testing.T) {
	mac := network.HardwareAddr{0x02, 0xaa, 0, 0, 0, 0x07}
	address := netip.MustParseAddr("10.0.0.5")
	doc := &container.InspectResponse{
		Config: &container.Config{Image: "app:1"},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{"front": {
			NetworkID: "n-front", IPAddress: address, MacAddress: mac, EndpointID: "e1",
			IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: address},
		}}},
	}
	web, gone := running("web-id", "web"), running("gone-id", "gone")
	gone.State = "exited"
	web.Inspect.Document, gone.Inspect.Document = doc, doc
	c, _ := lifecycleFake(t, dockertest.FakeConfig{Containers: []dockertest.FakeContainer{web, gone}})

	shown := func(state, ref string, up bool) {
		t.Helper()
		es := inspect(t, c, ref).NetworkSettings.Networks["front"]
		if up != (es.MacAddress.String() == chosenMAC) || up != es.IPAddress.IsValid() || up != (es.EndpointID != "") {
			t.Errorf("%s: MAC %q, address %v, endpoint %q", state, es.MacAddress, es.IPAddress, es.EndpointID)
		}
		if es.IPAMConfig == nil || es.IPAMConfig.IPv4Address != address || es.NetworkID != "n-front" {
			t.Errorf("%s: what was asked for is lost: %+v", state, es)
		}
	}
	shown("running", "web", true)
	shown("seeded as exited", "gone", false)
	act(t, c, "web-id", dockerx.VerbStop)
	shown("stopped", "web", false)
	act(t, c, "web-id", dockerx.VerbStart)
	shown("started again", "web", true)
}

// What Engines 24 and 29 do with the MAC address of an endpoint: 24 ignores it in a create and in a network connect,
// 29 applies it in a create and ignores it in a connect (measured, 52-03).
func TestFakeMACAsTheEnginesApplyIt(t *testing.T) {
	for api, applied := range map[string]bool{"1.43": false, "1.44": true, "1.52": true} {
		t.Run(api, func(t *testing.T) {
			c, _ := lifecycleFake(t, dockertest.FakeConfig{
				APIVersion: api,
				Images:     []dockertest.FakeImage{{ID: "sha256:aa", RepoTags: []string{"app:2"}}},
				Networks: []dockertest.FakeNetwork{
					{ID: "n-front", Name: "front", Driver: "bridge", Scope: "local"},
					{ID: "n-back", Name: "back", Driver: "bridge", Scope: "local"},
				},
			})
			ctx := testsupport.Context(t)
			mac := network.HardwareAddr{0x02, 0xaa, 0, 0, 0, 0x07}
			id, _, err := c.ContainerCreate(ctx, "new", &container.Config{Image: "app:2"}, nil,
				&network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{"front": {MacAddress: mac}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.NetworkConnectEndpoint(ctx, "back", id, &network.EndpointSettings{MacAddress: mac}); err != nil {
				t.Fatal(err)
			}
			act(t, c, id, dockerx.VerbStart)
			nets := inspect(t, c, id).NetworkSettings.Networks
			if got := nets["front"].MacAddress.String(); (got == chosenMAC) != applied || got == "" {
				t.Errorf("after the create: MAC %q, want the chosen one: %v", got, applied)
			}
			if got := nets["back"].MacAddress.String(); got == chosenMAC || got == "" {
				t.Errorf("after the connect: MAC %q, want one of the engine's own", got)
			}
		})
	}
}
