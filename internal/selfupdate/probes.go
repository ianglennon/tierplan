// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// probeName is what every question of the socket check asks the engine about. No container can have it: a container
// name cannot start with a dot, and an ID has only hexadecimal digits, as the ID of an exec has. So no question can
// change anything, and the answer still says whether a request that changes something is let through (D-41, D-59):
//   - start, stop, update, exec and remove are of a container that is not there;
//   - rename would give that same container the name it asks about, and there is nothing to rename;
//   - the start of an exec is of an exec that is not there;
//   - connect would put that container on a network of that name. A network may be named so, but the container may
//     not, so there is nothing to connect;
//   - create asks for that name, which the engine does not give, from probeImage, which it does not have.
const probeName = ".tierplan-readiness-probe"

// probeImage is the image the question about a create names: a digest of zeros, which no image has, in a registry that
// cannot exist (.invalid, RFC 6761). The engine does not pull for a create.
const probeImage = "tierplan-readiness-probe.invalid/probe@sha256:" +
	"0000000000000000000000000000000000000000000000000000000000000000"

// helperCall is one kind of call an update needs the socket to let through.
type helperCall struct {
	// name is the request as a socket proxy's rules would name it, for the log.
	name string
	ask  func(context.Context, *dockerx.Client) error
}

// helperCalls is one question per kind of call the update and its helper make that changes something, in the order in
// which they are asked (D-47, D-59). A new kind of call of the helper gets its question here, and the request its
// entry in the list of TestReadsOnly.
func helperCalls(Shape, bool) []helperCall {
	return []helperCall{
		{"POST /containers/create", askCreate},
		{"POST /containers/" + probeName + "/start", askAction(dockerx.VerbStart)},
		{"POST /containers/" + probeName + "/stop", askAction(dockerx.VerbStop)},
		// A server that waits for the helper restarts one that gives no sign.
		{"POST /containers/" + probeName + "/restart", askAction(dockerx.VerbRestart)},
		{"POST /containers/" + probeName + "/rename", func(ctx context.Context, cli *dockerx.Client) error {
			return cli.ContainerRename(ctx, probeName, probeName)
		}},
		{"POST /containers/" + probeName + "/update", func(ctx context.Context, cli *dockerx.Client) error {
			// A policy with no name is sent as "no".
			return cli.ContainerRestartPolicy(ctx, probeName, container.RestartPolicy{})
		}},
		{"POST /containers/" + probeName + "/exec", func(ctx context.Context, cli *dockerx.Client) error {
			return cli.ProbeExecCreate(ctx, probeName)
		}},
		// The helper's exec is two requests, and a proxy's rules by path can let the first through and not the second.
		{"POST /exec/" + probeName + "/start", func(ctx context.Context, cli *dockerx.Client) error {
			return cli.ProbeExecStart(ctx, probeName)
		}},
		{"POST /networks/" + probeName + "/connect", func(ctx context.Context, cli *dockerx.Client) error {
			return cli.NetworkConnectEndpoint(ctx, probeName, probeName, nil)
		}},
		{"DELETE /containers/" + probeName, func(ctx context.Context, cli *dockerx.Client) error {
			return cli.ContainerRemove(ctx, probeName, dockerx.RemoveOptions{})
		}},
	}
}

// askCreate asks whether a create is let through.
func askCreate(ctx context.Context, cli *dockerx.Client) error {
	_, _, err := cli.ContainerCreate(ctx, probeName, &container.Config{Image: probeImage}, nil, nil)
	return err
}

// askAction asks whether verb is let through.
func askAction(verb dockerx.ContainerVerb) func(context.Context, *dockerx.Client) error {
	return func(ctx context.Context, cli *dockerx.Client) error {
		return cli.ContainerAction(ctx, probeName, verb, dockerx.ActionOptions{})
	}
}
