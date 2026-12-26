// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// execOnceOutput is how much of the end of a command's output ExecOnce keeps.
const execOnceOutput = 4096

// ExecResult is how a command that ran in a container ended.
type ExecResult struct {
	// ExitCode is the command's exit code, as the engine told it.
	ExitCode int
	// Output is the end of what the command wrote, stdout and stderr together, at most 4 KiB.
	Output string
}

// ExecOnce runs cmd in the running container, without a terminal, without input, with the container's own user,
// directory and environment and without privileges, and waits for it to end.
//
// The error is only for a command that could not be run or watched: a container that is not there (IsNotFound) or does
// not run (IsConflict), a call the engine refused or did not answer, a context that ended. A non-zero exit code is no
// error, the 126 or 127 of an executable that is not in the image among them. An exit code the engine did not tell is
// never reported as 0 (T-52-05). Nothing is retried. A command that still runs when ctx ends goes on running: the
// engine has no call to end it.
func (c *Client) ExecOnce(ctx context.Context, containerID string, cmd []string) (ExecResult, error) {
	if containerID == "" {
		return ExecResult{}, fmt.Errorf("exec on %s: no container", c.t.Describe())
	}
	if len(cmd) == 0 {
		return ExecResult{}, fmt.Errorf("exec on %s: no command", c.t.Describe())
	}
	cli := c.cur()
	created, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{AttachStdout: true, AttachStderr: true, Cmd: cmd})
	if err != nil {
		return ExecResult{}, fmt.Errorf("create exec on %s: %w", c.t.Describe(), err)
	}
	att, err := attachExec(ctx, cli, created.ID)
	if err != nil {
		return ExecResult{}, fmt.Errorf("start exec on %s: %w", c.t.Describe(), err)
	}
	defer att.Close()
	// A read of the hijacked connection knows no context, so the end of ctx closes it.
	stop := context.AfterFunc(ctx, att.Close)
	defer stop()

	out := &tailBuffer{size: execOnceOutput}
	_, err = stdcopy.StdCopy(out, out, att.Reader)
	if ctx.Err() != nil {
		return ExecResult{}, fmt.Errorf("wait for exec on %s: %w", c.t.Describe(), ctx.Err())
	}
	if err != nil {
		return ExecResult{}, fmt.Errorf("read the output of exec on %s: %w", c.t.Describe(), err)
	}

	// The stream may end a moment before the engine has the exit code.
	t := time.NewTicker(waitPoll)
	defer t.Stop()
	for {
		res, err := cli.ExecInspect(ctx, created.ID, client.ExecInspectOptions{})
		if err != nil {
			return ExecResult{}, fmt.Errorf("inspect exec on %s: %w", c.t.Describe(), err)
		}
		if !res.Running {
			// The client reads an exit code the engine does not have as 0. Without a process there is none.
			if res.PID == 0 && res.ExitCode == 0 {
				return ExecResult{}, fmt.Errorf("exec on %s: %w", c.t.Describe(),
					errors.New("the engine does not say how the command ended"))
			}
			return ExecResult{ExitCode: res.ExitCode, Output: string(out.data)}, nil
		}
		select {
		case <-ctx.Done():
			return ExecResult{}, fmt.Errorf("wait for exec on %s: %w", c.t.Describe(), ctx.Err())
		case <-t.C:
		}
	}
}

// attachExec starts the exec and returns its output stream. The client waits for the engine's answer to the start
// without looking at ctx, so the wait is here: a start that is given up is closed whenever its answer comes.
func attachExec(ctx context.Context, cli *client.Client, id string) (client.ExecAttachResult, error) {
	type attached struct {
		res client.ExecAttachResult
		err error
	}
	done := make(chan attached, 1)
	go func() {
		res, err := cli.ExecAttach(ctx, id, client.ExecAttachOptions{})
		done <- attached{res, err}
	}()
	select {
	case a := <-done:
		return a.res, a.err
	case <-ctx.Done():
		go func() {
			if a := <-done; a.err == nil {
				a.res.Close()
			}
		}()
		return client.ExecAttachResult{}, ctx.Err()
	}
}

// tailBuffer keeps the last size bytes written to it.
type tailBuffer struct {
	size int
	data []byte
}

// Write implements io.Writer and takes all of p.
func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= t.size {
		t.data = append(t.data[:0], p[len(p)-t.size:]...)
		return n, nil
	}
	if over := len(t.data) + len(p) - t.size; over > 0 {
		t.data = append(t.data[:0], t.data[over:]...)
	}
	t.data = append(t.data, p...)
	return n, nil
}
