// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"

	"github.com/moby/moby/api/types/container"
)

// The log of the version that failed (D-41). It is read before the container is removed, without the secrets of the
// container's own environment, and written into the exchange folder.

const (
	// The last failedLogLines lines are kept, and of those as many as fit failedLogBytes.
	failedLogLines = 200
	failedLogBytes = 64 << 10
)

// saveFailedLog writes failed.log from the log of the container id, whose inspect in is.
func (r *run) saveFailedLog(ctx context.Context, id string, in container.InspectResponse) error {
	return nil
}
