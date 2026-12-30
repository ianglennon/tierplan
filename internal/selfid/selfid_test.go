// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfid_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/selfid"
	"github.com/ianglennon/tierplan/internal/stacks"
)

const ownContainer = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// TestIdentity: only the whole service ID is TierPlan's service, so a service that copies its name or labels is not (T-53-16);
// a container follows the 12-character rule of the container routes; what is not known owns nothing (D-55).
func TestIdentity(t *testing.T) {
	t.Parallel()
	id := selfid.Identity{ContainerID: ownContainer[:12], ServiceID: "svc1abcdefgh", ServiceName: "tierplan_tierplan", StackNamespace: "tierplan"}

	for _, tc := range []struct {
		service string
		want    bool
	}{
		{"svc1abcdefgh", true}, {"", false}, {"svc1", false}, {"svc1abcdefghi", false}, {"svc2abcdefgh", false}, {"tierplan_tierplan", false},
	} {
		if got := id.OwnsService(tc.service); got != tc.want {
			t.Errorf("OwnsService(%q) = %v, want %v", tc.service, got, tc.want)
		}
	}
	for _, tc := range []struct {
		container string
		want      bool
	}{
		{ownContainer, true}, {ownContainer[:12], true}, {ownContainer[:11], false}, {"", false}, {"f" + ownContainer[1:], false},
	} {
		if got := id.OwnsContainer(tc.container); got != tc.want {
			t.Errorf("OwnsContainer(%q) = %v, want %v", tc.container, got, tc.want)
		}
	}
	short := selfid.Identity{ContainerID: ownContainer[:11]}
	if short.OwnsContainer(ownContainer) {
		t.Error("an own ID of 11 characters owns a container, want at least 12")
	}
	var empty selfid.Identity
	if empty.OwnsService("") || empty.OwnsService("svc1") || empty.OwnsContainer("") || empty.OwnsContainer(ownContainer) {
		t.Error("an empty identity owns something")
	}
	var none *selfid.Source
	if none.OwnsService("svc1") || none.OwnsContainer(ownContainer) || none.Identity() != (selfid.Identity{}) {
		t.Error("no source owns something")
	}
}

// TestIdentityReadsAgain: an engine that did not answer at start is asked again by a later question, at most once in 30
// seconds; until it answers nothing is owned. An answer, one without labels too, is not read again.
func TestIdentityReadsAgain(t *testing.T) {
	t.Parallel()

	t.Run("the engine did not answer", func(t *testing.T) {
		t.Parallel()
		start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		now := start
		reads, answers := 0, false
		full := selfid.Identity{ContainerID: ownContainer, ServiceID: "svc1"}
		s := selfid.NewSource(t.Context(), func(context.Context) (selfid.Identity, error) {
			reads++
			if !answers {
				return selfid.Identity{}, errors.New("the engine did not answer")
			}
			return full, nil
		}, func() time.Time { return now })
		if reads != 1 {
			t.Fatalf("reads at start = %d, want 1", reads)
		}
		ask := func(at time.Duration, wantOwn bool, wantReads int) {
			t.Helper()
			now = start.Add(at)
			if got := s.OwnsService("svc1"); got != wantOwn {
				t.Errorf("at %s: OwnsService = %v, want %v", at, got, wantOwn)
			}
			if got := s.OwnsContainer(ownContainer); got != wantOwn {
				t.Errorf("at %s: OwnsContainer = %v, want %v", at, got, wantOwn)
			}
			if reads != wantReads {
				t.Errorf("at %s: reads = %d, want %d", at, reads, wantReads)
			}
		}
		ask(0, false, 1)
		ask(selfid.RetryAfter-time.Nanosecond, false, 1)
		ask(selfid.RetryAfter, false, 2)
		ask(selfid.RetryAfter+time.Second, false, 2)
		answers = true
		ask(2*selfid.RetryAfter-time.Nanosecond, false, 2)
		ask(2*selfid.RetryAfter, true, 3)
		ask(time.Hour, true, 3)
		if got := s.Identity(); got != full {
			t.Errorf("identity = %+v, want %+v", got, full)
		}
		if selfid.RetryAfter != 30*time.Second {
			t.Errorf("RetryAfter = %s, want 30s", selfid.RetryAfter)
		}
	})

	t.Run("a container without labels is an answer", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		reads := 0
		s := selfid.NewSource(t.Context(), func(context.Context) (selfid.Identity, error) {
			reads++
			return selfid.Identity{ContainerID: ownContainer}, nil
		}, func() time.Time { return now })
		now = now.Add(time.Hour)
		if s.OwnsService("") || s.OwnsService("svc1") || !s.OwnsContainer(ownContainer) {
			t.Error("want the own container and no service")
		}
		if reads != 1 {
			t.Errorf("reads = %d, want the one at start", reads)
		}
	})
}

// scriptedStacks answers the two questions of an environment from what the test says it holds, and counts them.
type scriptedStacks struct {
	// services is the stack of each swarm service, projects the containers of each Compose project, both by environment.
	services map[string]map[string]string
	projects map[string]map[string][]string
	err      error
	asked    int
}

func (s *scriptedStacks) ServiceStack(_ context.Context, envID, serviceID string) (string, error) {
	s.asked++
	return s.services[envID][serviceID], s.err
}

func (s *scriptedStacks) ProjectContainers(_ context.Context, envID, project string) ([]string, error) {
	s.asked++
	return s.projects[envID][project], s.err
}

// TestOwnStack: a swarm stack is TierPlan's when its name is the own namespace and the environment's swarm holds the own
// service under that label; a Compose project when its name is the own project and the environment has the own container.
// A stack of the same name elsewhere is not, and for any other name nothing is read (D-55).
func TestOwnStack(t *testing.T) {
	t.Parallel()
	const other = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	swarm := selfid.Identity{ContainerID: ownContainer, ServiceID: "svc1", ServiceName: "tp_tierplan", StackNamespace: "tp"}
	compose := selfid.Identity{ContainerID: ownContainer[:12], ComposeProject: "tp", ComposeService: "tierplan"}
	holds := func() *scriptedStacks {
		return &scriptedStacks{
			services: map[string]map[string]string{"home": {"svc1": "tp"}, "moved": {"svc1": "else"}, "twin": {"svc2": "tp"}},
			projects: map[string]map[string][]string{"home": {"tp": {other, ownContainer}}, "twin": {"tp": {other}}},
		}
	}

	for name, tc := range map[string]struct {
		id     selfid.Identity
		env    string
		target stacks.Target
		stack  string
		want   bool
		asked  int
	}{
		"the own swarm stack":                        {swarm, "home", stacks.TargetSwarm, "tp", true, 1},
		"a swarm with no such service":               {swarm, "twin", stacks.TargetSwarm, "tp", false, 1},
		"the own service in another stack":           {swarm, "moved", stacks.TargetSwarm, "tp", false, 1},
		"another swarm stack":                        {swarm, "home", stacks.TargetSwarm, "shop", false, 0},
		"a swarm stack that differs in case":         {swarm, "home", stacks.TargetSwarm, "TP", false, 0},
		"a standalone stack of the swarm's name":     {swarm, "home", stacks.TargetStandalone, "tp", false, 0},
		"the own compose project":                    {compose, "home", stacks.TargetStandalone, "tp", true, 1},
		"a project without the own container":        {compose, "twin", stacks.TargetStandalone, "tp", false, 1},
		"an environment with nothing of that name":   {compose, "away", stacks.TargetStandalone, "tp", false, 1},
		"another compose project":                    {compose, "home", stacks.TargetStandalone, "shop", false, 0},
		"a swarm stack of the project's name":        {compose, "home", stacks.TargetSwarm, "tp", false, 0},
		"an empty identity":                          {selfid.Identity{}, "home", stacks.TargetSwarm, "tp", false, 0},
		"an empty identity and no name":              {selfid.Identity{}, "home", stacks.TargetStandalone, "", false, 0},
		"a namespace and no service":                 {selfid.Identity{StackNamespace: "tp"}, "home", stacks.TargetSwarm, "tp", false, 0},
		"a project and too little of a container ID": {selfid.Identity{ContainerID: ownContainer[:11], ComposeProject: "tp"}, "home", stacks.TargetStandalone, "tp", false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reads := holds()
			got, err := tc.id.OwnsStack(t.Context(), reads, tc.env, tc.target, tc.stack)
			if err != nil || got != tc.want {
				t.Errorf("OwnsStack(%s, %s, %q) = %v, %v, want %v", tc.env, tc.target, tc.stack, got, err, tc.want)
			}
			if reads.asked != tc.asked {
				t.Errorf("asked the environment %d times, want %d", reads.asked, tc.asked)
			}
		})
	}

	// A question that gets no answer says so: the caller must not take it for "not mine".
	for _, tc := range []struct {
		id     selfid.Identity
		target stacks.Target
	}{{swarm, stacks.TargetSwarm}, {compose, stacks.TargetStandalone}} {
		reads := holds()
		reads.err = errors.New("no answer")
		if got, err := tc.id.OwnsStack(t.Context(), reads, "home", tc.target, "tp"); got || !errors.Is(err, reads.err) {
			t.Errorf("OwnsStack(%s) of a read that fails = %v, %v, want its error", tc.target, got, err)
		}
	}
}
