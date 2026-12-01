// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scantest

import (
	"net"
	"os"
	"testing"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// expectOfflineEnv is set by make test-offline, which runs this package's test
// binary in a container with no network (D-22).
const expectOfflineEnv = "TIERPLAN_EXPECT_OFFLINE"

// TestNetworkIsBlocked proves that the run it is part of has no network, so the
// offline step cannot pass with the network silently present. Outside that step
// it skips; make test-offline fails unless it reports a PASS for this test. Run
// with the variable set on a machine with a network, it fails (the fail-first
// check in docs/testing.md "Scan tests run offline").
func TestNetworkIsBlocked(t *testing.T) {
	if os.Getenv(expectOfflineEnv) != "1" {
		t.Skipf("%s is not 1: this probe runs only in make test-offline", expectOfflineEnv)
	}

	// With the network removed both fail at once ("network is unreachable", and no
	// resolver to ask). The context only bounds a run where the network is present.
	var d net.Dialer
	if conn, err := d.DialContext(testsupport.Context(t), "tcp", "1.1.1.1:443"); err == nil {
		_ = conn.Close()
		t.Error("a TCP dial to 1.1.1.1:443 succeeded; the step must run with the network removed")
	} else {
		t.Logf("TCP dial refused as expected: %v", err)
	}
	if addrs, err := net.DefaultResolver.LookupHost(testsupport.Context(t), "example.com"); err == nil {
		t.Errorf("a DNS lookup of example.com succeeded (%v); the step must run with the network removed", addrs)
	} else {
		t.Logf("DNS lookup failed as expected: %v", err)
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("listing the network interfaces: %v", err)
	}
	loopback := false
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		if ifc.Flags&net.FlagLoopback == 0 {
			t.Errorf("interface %s is up and is not loopback (flags %v); only lo may be up", ifc.Name, ifc.Flags)
			continue
		}
		loopback = true
	}
	if !loopback {
		t.Error("no loopback interface is up; the probe expects exactly lo, as docker run --network none gives")
	}
}
