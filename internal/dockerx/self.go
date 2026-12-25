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

// SelfHost is what /info says of the host the server runs on, as far as an install needs it.
type SelfHost struct {
	// Name is the engine's host name and NodeID the ID of its swarm node.
	Name, NodeID string
	// SwarmState is the node's state in its swarm, "active" for a member that works.
	SwarmState string
	// Control is true when the node serves the swarm's management API: an active manager.
	Control bool
}

// SelfHost reads /info of the server's own host, and nothing else. Probe reads the same and more, but it also asks for
// /version, which nothing about the server's own install needs: the list of what is read for it is kept short (D-42).
func (c *Client) SelfHost(ctx context.Context) (SelfHost, error) {
	res, err := c.cur().Info(ctx, client.InfoOptions{})
	if err != nil {
		return SelfHost{}, fmt.Errorf("read the engine info from %s: %w", c.t.Describe(), err)
	}
	sw := res.Info.Swarm
	return SelfHost{Name: res.Info.Name, NodeID: sw.NodeID, SwarmState: string(sw.LocalNodeState), Control: sw.ControlAvailable}, nil
}
