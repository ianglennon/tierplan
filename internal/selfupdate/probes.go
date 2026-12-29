// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"encoding/json"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// probeName is what the questions of the socket check ask the engine about. No container can have it, and no service: a
// container name and a service name cannot start with a dot, and an ID has no dot in it, as the ID of an exec has none.
// So no question can change anything, and the answer still says whether a request that changes something is let through
// (D-41, D-59):
//   - start, stop, update, exec and remove are of a container that is not there;
//   - rename would give that same container the name it asks about, and there is nothing to rename;
//   - the start of an exec is of an exec that is not there;
//   - connect would put that container on a network of that name. A network may be named so, but the container may
//     not, so there is nothing to connect;
//   - create asks for that name, which the engine does not give, from probeImage, which it does not have;
//   - the update of a service is of a service that is not there (D-56).
//
// The one question that names no container and no service is the tag of an image, which is given by probeImageID.
const probeName = ".tierplan-readiness-probe"

// zeroDigest is a digest of zeros, which no image has.
const zeroDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// probeImage is the image the questions about a create and about a service name: a digest of zeros in a registry that
// cannot exist (.invalid, RFC 6761). The engine does not pull for a create.
const probeImage = "tierplan-readiness-probe.invalid/probe@" + zeroDigest

// The question about a tag names the image by its ID, as ImageTag takes it: an ID of zeros, which no image has, and a
// name in the registry that cannot exist, so that there is no tag to move (D-56).
const (
	probeImageID = zeroDigest
	probeTag     = "tierplan-readiness-probe.invalid/probe:probe"
)

// probeServiceSpec is what the question about a service sends: the reserved name, one replicated task and probeImage. It
// is a spec, since an engine answers an empty one with 400 before it looks for the service, and one that could start
// nothing, so that even an engine that took it would run nothing.
const probeServiceSpec = `{"Name":"` + probeName + `",` +
	`"TaskTemplate":{"ContainerSpec":{"Image":"` + probeImage + `"}},` +
	`"Mode":{"Replicated":{"Replicas":1}}}`

// helperCall is one kind of call an update needs the socket to let through.
type helperCall struct {
	// name is the request as a socket proxy's rules would name it, for the log.
	name string
	ask  func(context.Context, *dockerx.Client) error
}

// helperCalls is one question per kind of call that the update of an install of this shape, and its helper, make that
// changes something, in the order in which they are asked (D-47, D-59). A new kind of call of the helper gets its
// question here, and the request its entry in the list of TestReadsOnly.
//
// The calls of a container are asked of every shape. A compose project is asked for the tag of an image too, and a swarm
// service for the update of a service (D-36, D-56). The latter is asked of no other install: outside a swarm, and on a
// worker, the engine answers it with 503, which would fail the check of a socket that is in order.
func helperCalls(shape Shape, worker bool) []helperCall {
	calls := []helperCall{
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
	switch {
	case shape == Compose:
		calls = append(calls, helperCall{"POST /images/" + probeImageID + "/tag", askImageTag})
	case (shape == SwarmStack || shape == SwarmService) && !worker:
		calls = append(calls, helperCall{"POST /services/" + probeName + "/update", askServiceUpdate})
	}
	return calls
}

// helperReads is one call per list that the update of a swarm service goes by and that nothing else asks for before the
// start: the service's tasks, which say what became of the new server, and its containers on this node. Without either
// the helper cannot tell that no server runs any more, so it could neither end a good update nor put the data back. They
// are the helper's own calls, of TierPlan's own service, and let through only when they are answered.
func helperReads(in Install) []helperCall {
	if in.serviceID == "" || onWorker(in.Capability) {
		return nil
	}
	return []helperCall{
		{"GET /tasks", func(ctx context.Context, cli *dockerx.Client) error {
			_, err := cli.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{in.serviceID}})
			return err
		}},
		{"GET /containers/json", func(ctx context.Context, cli *dockerx.Client) error {
			_, err := cli.ContainersWithLabel(ctx, labelSwarmServiceID, in.serviceID)
			return err
		}},
	}
}

// askCreate asks whether a create is let through.
func askCreate(ctx context.Context, cli *dockerx.Client) error {
	_, _, err := cli.ContainerCreate(ctx, probeName, &container.Config{Image: probeImage}, nil, nil)
	return err
}

// askImageTag asks whether the tag of an image is let through.
func askImageTag(ctx context.Context, cli *dockerx.Client) error {
	return cli.ImageTag(ctx, probeImageID, probeTag)
}

// askServiceUpdate asks whether the update of a service is let through.
func askServiceUpdate(ctx context.Context, cli *dockerx.Client) error {
	return cli.ServiceSpecUpdate(ctx, probeName, 1, json.RawMessage(probeServiceSpec))
}

// askAction asks whether verb is let through.
func askAction(verb dockerx.ContainerVerb) func(context.Context, *dockerx.Client) error {
	return func(ctx context.Context, cli *dockerx.Client) error {
		return cli.ContainerAction(ctx, probeName, verb, dockerx.ActionOptions{})
	}
}
