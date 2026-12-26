// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"context"
	"errors"
)

// ExecResult is how a command that ran in a container ended.
type ExecResult struct {
	// ExitCode is the command's exit code, as the engine told it.
	ExitCode int
	// Output is the end of what the command wrote, stdout and stderr together.
	Output string
}

// ExecOnce runs cmd in the running container and waits for it to end.
func (c *Client) ExecOnce(_ context.Context, _ string, _ []string) (ExecResult, error) {
	return ExecResult{}, errors.New("not implemented")
}
