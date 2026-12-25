// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// mountKind is what kind of thing a data directory is mounted from.
type mountKind string

const (
	mountNone   mountKind = "none"
	mountVolume mountKind = "volume"
	mountBind   mountKind = "bind"
	mountTmpfs  mountKind = "tmpfs"
)

// dataMount is what the data directory is mounted from.
type dataMount struct {
	Kind                      mountKind
	Name, Source, Destination string
	Anonymous, AnonymousKnown bool
}

// dataMountOf says what the data directory is mounted from.
func (s *Service) dataMountOf(context.Context, *dockerx.Client, container.InspectResponse, string) dataMount {
	return dataMount{}
}
