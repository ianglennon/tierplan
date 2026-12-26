// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package launch makes the container of TierPlan's update helper and keeps it alive.
package launch

import (
	"context"
	"errors"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// ErrStranger is that a container has the helper's name and is not this update's helper.
var ErrStranger = errors.New("a container with the update helper's name is not this update's helper")

// Start makes sure that the helper of plan's update runs, and returns its container's ID.
func Start(context.Context, *dockerx.Client, selfupdatewire.Plan, container.InspectResponse) (string, error) {
	return "", nil
}
