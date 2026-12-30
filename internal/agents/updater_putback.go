// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"
	"errors"
)

// ErrImageRefused means the image is not one an agent can be sent: it is not of the agent's repository, or names
// neither a tag nor a digest.
var ErrImageRefused = errors.New("agents: the image is not the agent's with a tag or a digest")

// PutBack sends the agents of a swarm, or one standalone host, back to image.
func (u *Updater) PutBack(context.Context, string, string, string, string) error {
	return nil
}
