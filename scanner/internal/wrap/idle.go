// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// Idle is the scanner container's PID 1 (D-01). It makes sure the volume layout
// exists, sweeps the job scratch a previous run left (D-04; a scan the agent
// started before the sweep holds its directory's lock and is left), then only waits: it
// reaps every child on SIGCHLD, because the agent's exec of a scan leaves
// orphans re-parented to PID 1 and a zombie counts against the container's pids
// limit (T-30-30). It returns 0 on SIGTERM, SIGINT or when ctx ends. A layout or
// sweep error is printed to stderr and does not stop it: the container must stay
// up for the agent to exec into, and a scan reports its own volume errors.
func Idle(ctx context.Context, env Env) int {
	// Signals are caught before anything is made ready, so none can be missed.
	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs, syscall.SIGCHLD, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigs)

	if err := EnsureLayout(env.Root, env.JavaDB); err != nil {
		fmt.Fprintf(os.Stderr, "tierplan-scanner idle: %v\n", err)
	}
	if err := Sweep(env.Root); err != nil {
		fmt.Fprintf(os.Stderr, "tierplan-scanner idle: %v\n", err)
	}
	// Children that exited before the handler was installed are not signalled.
	reapChildren()
	if env.Ready != nil {
		env.Ready()
	}

	for {
		select {
		case <-ctx.Done():
			return 0
		case s := <-sigs:
			if s == syscall.SIGCHLD {
				reapChildren()
				continue
			}
			return 0
		}
	}
}

// reapChildren collects every child that has already exited, without blocking:
// Wait4(-1, WNOHANG) until it reports no one is left to collect (0) or there are
// no children (ECHILD).
func reapChildren() {
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case err != nil || pid <= 0:
			return
		}
	}
}
