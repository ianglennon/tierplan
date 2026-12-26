// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates

import (
	"maps"
	"net"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

// A stopped container's inspect shows no MAC address, not even one somebody chose, so RecreateSpec of a container that has
// already stopped would lose it. Whoever stops it first records the addresses with ChosenMACs, and whoever copies it after the
// stop puts them back with WithMACs (D-60). Both are here because the rule for an address the engine derived (engineMAC) is, and
// there is one such rule.

// ChosenMACs are the MAC addresses of a running container that the engine did not derive from its IPv4 addresses, by network
// name, written as "02:aa:0a:14:00:05". The result is empty, never nil, when there are none.
//
// Docker 24 derives the address it generates, so what is returned was chosen. Docker 29 generates addresses at random and its
// inspect does not tell them from chosen ones: they are returned too, and the replacement then keeps the address the old
// container had, as RecreateSpec does when it copies a running container.
func ChosenMACs(in container.InspectResponse) map[string]string {
	out := map[string]string{}
	if in.NetworkSettings == nil {
		return out
	}
	for name, es := range in.NetworkSettings.Networks {
		if es != nil && len(es.MacAddress) > 0 && !engineMAC(es) {
			out[name] = es.MacAddress.String()
		}
	}
	return out
}

// WithMACs is a copy of in in which each network named in macs has that MAC address, for RecreateSpec to keep. A network the
// container does not have, and a value that is no address (the empty one included), change nothing. in is not written; what the
// copy does not change it shares with in.
//
// This puts the address into what the engine is asked, not into what it does. Measured: Docker 24 ignores the address of an
// endpoint, and Docker 29 takes it in a create but ignores it in a network connect, so a network that is connected after the
// create gets a generated one.
func WithMACs(in container.InspectResponse, macs map[string]string) container.InspectResponse {
	if in.NetworkSettings == nil {
		return in
	}
	settings := *in.NetworkSettings
	settings.Networks = maps.Clone(settings.Networks)
	for name, mac := range macs {
		es := settings.Networks[name]
		hw, err := net.ParseMAC(mac)
		if es == nil || err != nil {
			continue
		}
		with := *es
		with.MacAddress = network.HardwareAddr(hw)
		settings.Networks[name] = &with
	}
	in.NetworkSettings = &settings
	return in
}
