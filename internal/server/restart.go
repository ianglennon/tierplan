// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"syscall"

	"github.com/ianglennon/tierplan/internal/config"
)

// The two ways TierPlan restarts after a restore from the web UI
// (TIERPLAN_RESTORE_RESTART).
const (
	// RestartExec replaces the process image with a new TierPlan, so the container's
	// PID 1 survives and no restart policy is needed.
	RestartExec = config.RestoreRestartExec
	// RestartExit exits 0 after the swap and leaves the start to the container's
	// restart policy. It is the fallback for an image where exec does not work.
	RestartExit = config.RestoreRestartExit
)

// ErrRestart is what Run returns when a restore or an update of TierPlan asked for
// a restart: the server has stopped serving and closed its database, and still
// holds the data-directory lock. errors.As to *RestartError for the request, then call Restart.
var ErrRestart = errors.New("tierplan: restart requested")

// RestartRequest is what a restore or an update of TierPlan hands the process to
// finish after the server has stopped. A restore sets Swap, or nothing when there
// is nothing to do; an update sets Drive.
type RestartRequest struct {
	// Swap replaces the database while nothing has it open and nothing else can
	// take the data-directory lock.
	Swap func(context.Context) error
	// Drive carries an update of TierPlan on while nothing has the database open
	// (driver.Driver.Drive): it saves the database, starts the update helper and
	// waits. It returns when TierPlan is to start again, or with its context's end.
	Drive func(context.Context) error
}

// RestartError carries the request out of Run. errors.Is(err, ErrRestart) is true.
type RestartError struct{ Request RestartRequest }

func (e *RestartError) Error() string { return ErrRestart.Error() }

// Is makes errors.Is(err, ErrRestart) true.
func (e *RestartError) Is(target error) bool { return target == ErrRestart }

// restarter holds the one restart a server can be asked for, by a restore or by an update: the first wins.
type restarter struct {
	mu   sync.Mutex
	req  *RestartRequest
	done chan struct{}
}

func newRestarter() *restarter { return &restarter{done: make(chan struct{})} }

// request accepts the first request and refuses any later one.
func (r *restarter) request(req RestartRequest) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.req != nil {
		return false
	}
	r.req = &req
	close(r.done)
	return true
}

// requested is closed once a restart has been requested.
func (r *restarter) requested() <-chan struct{} { return r.done }

// pending reports whether a restart has been requested.
func (r *restarter) pending() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// take returns the request, if there is one.
func (r *restarter) take() (RestartRequest, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.req == nil {
		return RestartRequest{}, false
	}
	return *r.req, true
}

// RequestRestart asks Run to stop serving, close the database (keeping the
// data-directory lock) and return a *RestartError carrying req. Only the first
// request is accepted; it reports false for a later one.
func (s *Server) RequestRestart(req RestartRequest) bool { return s.restart.request(req) }

// execImage replaces the process image. Tests replace it; nothing else does.
var execImage = syscall.Exec

// Restart finishes what asked Run to return ErrRestart. ctx is the context of the
// process's stop signal.
//
// For a restore it runs the swap, then in mode "exec" replaces the process with a
// new TierPlan (same arguments and environment, same PID), which opens the
// restored database from scratch, so no part of the old state survives. The
// data-directory lock is on a close-on-exec descriptor, so it is held until that
// moment and released by it. In mode "exit" it returns nil and the caller exits 0,
// leaving the start to a restart policy.
//
// For an update it runs Drive and then replaces the process in either mode: the
// helper may have taken the container's restart policy away, so an exit could
// leave nothing running. A stop signal, which is how the helper ends the old
// server, ends the process instead: it returns nil and starts nothing.
func Restart(ctx context.Context, mode string, req RestartRequest) error {
	if req.Drive != nil {
		return drive(ctx, req.Drive)
	}
	if req.Swap != nil {
		// The process is going away either way, so a cancelled signal context must
		// not stop the swap half way.
		if err := req.Swap(context.WithoutCancel(ctx)); err != nil {
			return fmt.Errorf("swap the restored database in: %w", err)
		}
	}
	if mode == RestartExit {
		return nil
	}
	if err := replaceProcess(); err != nil {
		return fmt.Errorf("restart TierPlan (TIERPLAN_RESTORE_RESTART=exit exits instead): %w", err)
	}
	return nil // not reached: a successful exec does not return
}

// drive is Restart for an update.
func drive(ctx context.Context, carryOn func(context.Context) error) error {
	err := carryOn(ctx)
	if ctx.Err() != nil {
		slog.Info("TierPlan stops while it is being updated; the update goes on without it")
		return nil
	}
	if err != nil {
		slog.Error("the update of TierPlan could not be carried out; TierPlan starts again", "error", err)
	}
	if err := replaceProcess(); err != nil {
		return fmt.Errorf("restart TierPlan after an update: %w", err)
	}
	return nil // not reached
}

// replaceProcess execs this TierPlan again, with the same arguments and environment.
func replaceProcess() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find the TierPlan executable: %w", err)
	}
	return execImage(exe, os.Args, os.Environ())
}
