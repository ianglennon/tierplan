// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scantest

import (
	"os"
	"os/exec"
)

// fakeEnv is the environment variable that turns a test binary into the fake
// scanner: when it is "1", MaybeRunFake runs Run on the process's own stdin,
// stdout and stderr and exits.
const fakeEnv = "TIERPLAN_FAKE_SCANNER"

// MaybeRunFake is the helper-process hook. A package whose tests launch the
// fake as a real process calls it first in TestMain:
//
//	func TestMain(m *testing.M) {
//		scantest.MaybeRunFake()
//		os.Exit(m.Run())
//	}
//
// In a normal test run it returns at once. When the test binary was started by
// Command it never returns: it runs the fake with the process arguments and
// exits with its status.
func MaybeRunFake() {
	if os.Getenv(fakeEnv) != "1" {
		return
	}
	os.Exit(Run(os.Stdin, os.Args[1:], os.Stdout, os.Stderr))
}

// Command returns a command that runs the fake scanner as a subprocess: it
// re-runs the current test binary with args, and the binary's MaybeRunFake
// answers instead of the tests. Exec-based and attach-based code can launch
// it where it would launch the real scanner. The caller sets Stdin, Stdout and
// Stderr as for any exec.Cmd.
func Command(args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...) //nolint:gosec // G204: re-runs this test binary with the arguments the test gave
	cmd.Env = append(os.Environ(), fakeEnv+"=1")
	return cmd
}
