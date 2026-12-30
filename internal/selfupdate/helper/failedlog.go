// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/redact"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
)

// The log of the version that failed (D-41). It is read before the container is removed, without the secrets of the
// container's own environment, and written into the exchange folder. No line of it goes into the helper's own log.

const (
	// The last failedLogLines lines are kept, and of those as many as fit failedLogBytes.
	failedLogLines = exchange.FailedLogLines
	failedLogBytes = exchange.FailedLogBytes
	// failedLogHeld is how much of the end of the log is held while it is read, before the secrets are masked. It is
	// more than failedLogBytes, so that the lines can be cut after the mask and never through a secret.
	failedLogHeld = 1 << 20
)

// saveFailedLog writes failed.log from the log of the container id, whose inspect in is. A log that cannot be read or
// written is logged and nothing more: it never stops the way back. A container that is gone, as swarm removes that of a
// task of a service scaled to zero, has no log, and a failed.log that was written before stays. The error is errEnded or
// the end of ctx.
func (r *run) saveFailedLog(ctx context.Context, id string, in container.InspectResponse) error {
	var raw logTail
	err := r.wait(ctx, callTimeout, func(ctx context.Context) error {
		rc, tty, err := r.Engine.ContainerLogs(ctx, id, dockerx.LogOptions{Tail: strconv.Itoa(failedLogLines)})
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		if tty {
			_, err = io.Copy(&raw, rc)
		} else {
			// Both streams into one, in the order the engine sends them.
			_, err = stdcopy.StdCopy(&raw, &raw, rc)
		}
		return err
	})
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case dockerx.IsNotFound(err):
		r.Log.Info("the container of the version that failed is gone, and its log with it")
	case err != nil:
		r.Log.Warn("cannot read the log of the version that failed", "error", err)
	}
	var env []string
	if in.Config != nil {
		env = in.Config.Env
	}
	text := raw.lastLines(redact.SecretEnvValues(env))
	if len(text) == 0 {
		return nil
	}
	// Nothing is written into a folder that is no longer this update's.
	if err := r.look(ctx); err != nil {
		return err
	}
	if err := r.Folder.WriteFailedLog(text); err != nil {
		r.Log.Warn("cannot keep the log of the version that failed", "error", err)
	}
	return nil
}

// logTail keeps the end of what is written into it.
type logTail struct {
	b []byte
	// cut says that the start was dropped, so that the first line held is not a whole one.
	cut bool
}

func (t *logTail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 2*failedLogHeld {
		t.b = append(t.b[:0], t.b[len(t.b)-failedLogHeld:]...)
		t.cut = true
	}
	return len(p), nil
}

// lastLines are the last lines held, each with its secrets masked and without control characters: at most
// failedLogLines of them and at most failedLogBytes together, whole lines from the end.
func (t *logTail) lastLines(secrets []string) []byte {
	lines := strings.Split(strings.TrimSuffix(string(t.b), "\n"), "\n")
	if t.cut {
		lines = lines[1:]
	}
	lines = lines[max(len(lines)-failedLogLines, 0):]
	var kept []string
	size := 0
	for _, line := range slices.Backward(lines) {
		masked, _ := redact.MaskLogLine(line, secrets)
		if size += len(masked) + 1; size > failedLogBytes {
			break
		}
		kept = append(kept, masked)
	}
	if !slices.ContainsFunc(kept, func(line string) bool { return line != "" }) {
		return nil
	}
	slices.Reverse(kept)
	return []byte(strings.Join(kept, "\n") + "\n")
}
