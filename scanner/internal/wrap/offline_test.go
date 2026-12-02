// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"errors"
	"os"
	"slices"
	"syscall"
	"testing"
)

// expectOfflineEnv is set by make test-offline, which runs this package's test
// binary in a container with no network (D-22).
const expectOfflineEnv = "TIERPLAN_EXPECT_OFFLINE"

// TestNetworkIsBlocked proves that the run it is part of has no network, so the
// offline step cannot pass with the network silently present. Outside that step
// it skips; make test-offline fails unless it reports a PASS for this test. It is
// the scanner module's copy of proto/scantest's probe, and like the wrapper it
// does not import net: it connects with a raw socket and reads the interfaces
// from /sys/class/net. There is no lookup to try: with no interface but lo there
// is no resolver to reach, and the wrapper never resolves a name.
func TestNetworkIsBlocked(t *testing.T) {
	if os.Getenv(expectOfflineEnv) != "1" {
		t.Skipf("%s is not 1: this probe runs only in make test-offline", expectOfflineEnv)
	}

	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("opening a TCP socket: %v", err)
	}
	defer func() { _ = syscall.Close(fd) }()
	// Non-blocking, so a run with a network does not wait for a handshake: it
	// answers EINPROGRESS or success at once. Without one the route is missing.
	err = syscall.Connect(fd, &syscall.SockaddrInet4{Port: 443, Addr: [4]byte{1, 1, 1, 1}})
	switch {
	case err == nil || errors.Is(err, syscall.EINPROGRESS):
		t.Errorf("a TCP connect to 1.1.1.1:443 was attempted (%v); the step must run with the network removed", err)
	case errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.EADDRNOTAVAIL):
		t.Logf("TCP connect refused as expected: %v", err)
	default:
		t.Errorf("TCP connect to 1.1.1.1:443 failed with %v, not an unreachable network", err)
	}

	if got := interfaces(DefaultSysNet); !slices.Equal(got, []string{"lo"}) {
		t.Errorf("network interfaces = %v; only lo may exist, as docker run --network none gives", got)
	}
}
