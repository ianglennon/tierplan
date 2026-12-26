// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package launch

import (
	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Spec is the helper's container: what it is called and what the engine is asked to create.
func Spec(container.InspectResponse, selfupdatewire.Plan, uint32) (string, *container.Config, *container.HostConfig, error) {
	return "", &container.Config{}, &container.HostConfig{}, nil
}
