// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package selfid is what TierPlan knows of the container it runs in: its swarm service, stack and Compose project.
package selfid

import (
	"context"
	"time"
)

// Identity is what TierPlan knows of its own container.
type Identity struct {
	ContainerID                            string
	ServiceID, ServiceName, StackNamespace string
	ComposeProject, ComposeService         string
}

// OwnsService says whether id is the swarm service TierPlan runs in.
func (i Identity) OwnsService(string) bool { return false }

// OwnsContainer says whether id is the container TierPlan runs in.
func (i Identity) OwnsContainer(string) bool { return false }

// RetryAfter is how long a Source waits after a read that failed before a question reads again.
const RetryAfter = 30 * time.Second

// Reader reads the identity from the engine.
type Reader func(ctx context.Context) (Identity, error)

// Source holds the identity of the running server.
type Source struct{}

// NewSource reads the identity once.
func NewSource(context.Context, Reader, func() time.Time) *Source { return &Source{} }

// Identity is what is known now.
func (s *Source) Identity() Identity { return Identity{} }

// OwnsService is Identity.OwnsService of what is known now.
func (s *Source) OwnsService(string) bool { return false }

// OwnsContainer is Identity.OwnsContainer of what is known now.
func (s *Source) OwnsContainer(string) bool { return false }
