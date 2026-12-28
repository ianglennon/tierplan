// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates_test

import (
	"maps"
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/updates"
)

// The MAC address somebody chose for a container survives its stop (D-60): it is read while the container runs and put back on
// the inspect that no longer shows it.

// runningWithMACs is oldContainer with a third network whose MAC address is the one the engine derives from the IPv4 address:
// front has an address somebody chose, back has none.
func runningWithMACs() container.InspectResponse {
	in := oldContainer()
	in.NetworkSettings.Networks["derived"] = &network.EndpointSettings{
		NetworkID: "net-derived-id", IPAddress: netip.MustParseAddr("10.40.0.9"), MacAddress: network.HardwareAddr{0x02, 0x42, 10, 40, 0, 9},
	}
	return in
}

// stopped is the inspect of the same container after its stop: the engine shows no address it handed out, and no MAC address.
func stopped(in container.InspectResponse) container.InspectResponse {
	networks := map[string]*network.EndpointSettings{}
	for name, es := range in.NetworkSettings.Networks {
		off := *es
		off.MacAddress, off.IPAddress, off.Gateway, off.EndpointID, off.IPPrefixLen = nil, netip.Addr{}, netip.Addr{}, "", 0
		networks[name] = &off
	}
	in.NetworkSettings = &container.NetworkSettings{Networks: networks}
	return in
}

// endpointMACs are the MAC addresses of every endpoint RecreateSpec gives for in, by network name, "" for none.
func endpointMACs(in container.InspectResponse) map[string]string {
	_, _, first, more := updates.RecreateSpec(in, "app:2")
	out := map[string]string{}
	if first != nil {
		for name, es := range first.EndpointsConfig {
			out[name] = es.MacAddress.String()
		}
	}
	for name, es := range more {
		out[name] = es.MacAddress.String()
	}
	return out
}

func TestChosenMACs(t *testing.T) {
	t.Parallel()
	want := map[string]string{"front": "02:aa:0a:14:00:05"}
	if got := updates.ChosenMACs(runningWithMACs()); !maps.Equal(got, want) {
		t.Errorf("chosen = %v, want %v: not the derived one, and nothing for a network without one", got, want)
	}

	// An address in the engine's range that is not this endpoint's own is somebody's.
	in := runningWithMACs()
	in.NetworkSettings.Networks["derived"].MacAddress = network.HardwareAddr{0x02, 0x42, 10, 40, 0, 10}
	want["derived"] = "02:42:0a:28:00:0a"
	if got := updates.ChosenMACs(in); !maps.Equal(got, want) {
		t.Errorf("chosen = %v, want %v", got, want)
	}

	for name, in := range map[string]container.InspectResponse{
		"no network settings": {},
		"no networks":         {NetworkSettings: &container.NetworkSettings{}},
		"a nil endpoint":      {NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{"host": nil}}},
	} {
		if got := updates.ChosenMACs(in); got == nil || len(got) != 0 {
			t.Errorf("%s: chosen = %#v, want an empty result", name, got)
		}
	}
}

func TestWithMACs(t *testing.T) {
	t.Parallel()
	running := runningWithMACs()
	off := stopped(running)
	none := map[string]string{"front": "", "back": "", "derived": ""}
	if got := endpointMACs(off); !maps.Equal(got, none) {
		t.Fatalf("endpoints of the stopped container = %v, want none with a MAC address", got)
	}

	before := asJSON(t, off)
	got := endpointMACs(updates.WithMACs(off, updates.ChosenMACs(running)))
	want := map[string]string{"front": "02:aa:0a:14:00:05", "back": "", "derived": ""}
	if !maps.Equal(got, want) {
		t.Errorf("endpoints = %v, want %v", got, want)
	}
	if after := asJSON(t, off); after != before {
		t.Errorf("the inspect given was written:\n%s\nwas\n%s", after, before)
	}

	// Nothing changes for a network the container does not have, for one with no address recorded, as the plan file lists those
	// the engine chose, and for text that is no address.
	for name, macs := range map[string]map[string]string{
		"an unknown network": {"gone": "02:aa:0a:14:00:05"},
		"none recorded":      {"front": ""},
		"not an address":     {"front": "front"},
		"nothing":            nil,
	} {
		if got := asJSON(t, updates.WithMACs(off, macs)); got != before {
			t.Errorf("%s: inspect = %s, want it as it was: %s", name, got, before)
		}
	}
	if got := updates.WithMACs(container.InspectResponse{}, map[string]string{"front": "02:aa:0a:14:00:05"}); got.NetworkSettings != nil {
		t.Errorf("network settings = %+v for a container without any", got.NetworkSettings)
	}
}
