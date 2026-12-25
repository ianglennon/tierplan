// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"context"
	"fmt"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// SelfInspect is the engine's inspect document of the container id names, which is the server's own. The document
// holds the values of the container's environment variables, the master key among them, so only internal/selfupdate
// calls this, and it never passes the document on or logs it.
func (c *Client) SelfInspect(ctx context.Context, id string) (container.InspectResponse, error) {
	res, err := c.cur().ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, fmt.Errorf("inspect TierPlan's own container on %s: %w", c.t.Describe(), err)
	}
	return res.Container, nil
}
