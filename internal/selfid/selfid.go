// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package selfid is what TierPlan knows of the container it runs in: its swarm service, stack and Compose project. What would
// stop or replace the server from inside is refused by it (D-55).
package selfid

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/stacks"
)

// Identity is what TierPlan knows of its own container. A field it does not know is empty, and the zero Identity owns nothing.
type Identity struct {
	// ContainerID is the ID of TierPlan's own container, whole or its first 12 characters or more.
	ContainerID string
	// ServiceID, ServiceName and StackNamespace are the swarm task labels of that container; they are empty for a container
	// that is no swarm task, and the namespace for a service that is in no stack.
	ServiceID, ServiceName, StackNamespace string
	// ComposeProject and ComposeService are its Compose labels; they are empty for a container Compose did not make.
	ComposeProject, ComposeService string
}

// minContainerIDLen is the shortest prefix of the own container ID that identifies it.
const minContainerIDLen = 12

// OwnsService says whether id is the swarm service TierPlan runs in. Only the whole ID counts: a name and labels another
// service can carry too.
func (i Identity) OwnsService(id string) bool { return id != "" && id == i.ServiceID }

// OwnsContainer says whether id is the container TierPlan runs in.
func (i Identity) OwnsContainer(id string) bool {
	return len(i.ContainerID) >= minContainerIDLen && strings.HasPrefix(id, i.ContainerID)
}

// StackReads are the two questions about an environment that say whether it holds what TierPlan runs in.
type StackReads interface {
	// ServiceStack is the swarm stack of the service serviceID of the environment's swarm, empty when the swarm has no
	// service of that ID or the service is in no stack.
	ServiceStack(ctx context.Context, envID, serviceID string) (string, error)
	// ProjectContainers are the IDs of the containers of the Compose project on the environment's host.
	ProjectContainers(ctx context.Context, envID, project string) ([]string, error)
}

// OwnsStack says whether the stack name of the environment envID is the one TierPlan runs in: a swarm stack when the name is
// the own namespace and the environment's swarm holds the own service under that label, a Compose project when the name is the
// own project and the environment has the own container. Both are asked, so a stack of the same name in another environment is
// not TierPlan's. For any other name nothing is read. An error means that there was no answer: whoever is about to change the
// stack must not take it for "not mine".
func (i Identity) OwnsStack(ctx context.Context, reads StackReads, envID string, target stacks.Target, name string) (bool, error) {
	if name == "" {
		return false, nil
	}
	switch target {
	case stacks.TargetSwarm:
		if name != i.StackNamespace || i.ServiceID == "" {
			return false, nil
		}
		stack, err := reads.ServiceStack(ctx, envID, i.ServiceID)
		return err == nil && stack == name, err
	case stacks.TargetStandalone:
		if name != i.ComposeProject || len(i.ContainerID) < minContainerIDLen {
			return false, nil
		}
		ids, err := reads.ProjectContainers(ctx, envID, name)
		return err == nil && slices.ContainsFunc(ids, i.OwnsContainer), err
	}
	return false, nil
}

// RetryAfter is how long a Source waits after a read that failed before a question reads again.
const RetryAfter = 30 * time.Second

// Reader reads the identity from the engine and bounds its own call. An error means that there was no answer; an identity
// with no label in it is an answer.
type Reader func(ctx context.Context) (Identity, error)

// Source holds the identity of the running server: read once at start, and again by a later question for as long as no read
// has answered. A nil Source owns nothing.
type Source struct {
	read Reader
	now  func() time.Time

	// mu is held through a read, so that a question never answers "not mine" while another one is finding out.
	mu    sync.Mutex
	id    Identity
	known bool
	tried time.Time
}

// NewSource reads the identity once. now is the clock the waits between later reads are measured on.
func NewSource(ctx context.Context, read Reader, now func() time.Time) *Source {
	s := &Source{read: read, now: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readLocked(ctx)
	return s
}

func (s *Source) readLocked(ctx context.Context) {
	s.tried = s.now()
	id, err := s.read(ctx)
	if err != nil {
		return
	}
	s.id, s.known = id, true
}

// Identity is what is known now. While nothing is known it reads again, at most once in RetryAfter.
func (s *Source) Identity() Identity {
	if s == nil {
		return Identity{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.known && s.now().Sub(s.tried) >= RetryAfter {
		// A question carries no context: the answer is for every caller that comes after, and the reader bounds its call.
		s.readLocked(context.Background())
	}
	return s.id
}

// OwnsService is Identity.OwnsService of what is known now.
func (s *Source) OwnsService(id string) bool { return s.Identity().OwnsService(id) }

// OwnsContainer is Identity.OwnsContainer of what is known now.
func (s *Source) OwnsContainer(id string) bool { return s.Identity().OwnsContainer(id) }
