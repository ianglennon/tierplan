// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"net"
	"net/netip"
)

// HostAddress is the address to show for the node and to compare it by. Docker can report a manager's Status.Addr
// as unspecified (seen on a swarm leader) while ManagerStatus.Addr holds the real one, so only then is the host of
// the manager address used. In every other case it is Status.Addr as reported. The raw Address field is the one the
// node.ip constraint is matched against.
func (n NodeRow) HostAddress() string {
	return hostAddress(n.Address, n.ManagerAddr)
}

// HostAddress is the address to show for the node and to compare it by. Docker can report a manager's Status.Addr
// as unspecified (seen on a swarm leader) while ManagerStatus.Addr holds the real one, so only then is the host of
// the manager address used. In every other case it is Status.Addr as reported. The raw Address field is the one the
// node.ip constraint is matched against.
func (d NodeDetail) HostAddress() string {
	return hostAddress(d.Address, d.ManagerAddr)
}

// AddressFromManager reports whether HostAddress came from the manager address because Docker reported
// Status.Addr as unspecified. Such an address is not the one swarm matches node.ip constraints against.
func (n NodeRow) AddressFromManager() bool {
	return n.HostAddress() != n.Address
}

// AddressFromManager reports whether HostAddress came from the manager address because Docker reported
// Status.Addr as unspecified. Such an address is not the one swarm matches node.ip constraints against.
func (d NodeDetail) AddressFromManager() bool {
	return d.HostAddress() != d.Address
}

// hostAddress is the host of the manager address when the status address is unspecified and the manager address
// carries a specified IP host, and the status address as reported otherwise.
func hostAddress(status, manager string) string {
	s, err := netip.ParseAddr(status)
	if err != nil || !s.Unmap().IsUnspecified() || manager == "" {
		return status
	}
	host, _, err := net.SplitHostPort(manager)
	if err != nil {
		return status
	}
	h, err := netip.ParseAddr(host)
	if err != nil || h.Unmap().IsUnspecified() {
		return status
	}
	return h.String()
}
