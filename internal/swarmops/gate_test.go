// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package swarmops_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/swarmops"
)

// The scan-before-switch seam of a service write (phase 35, Gap 1, GATE-01, GATE-05, D-20): Deps.Gate is asked once, after the
// image is pinned and before anything is written, and only by a write that switches the service to a new digest.

// gateProbe records what Deps.Gate was asked and how many writes the daemon had had at that moment.
type gateProbe struct {
	asked  []swarmops.ImageSwitch
	writes []int
	// err is what the gate answers.
	err error
}

// install sets the probe as the rig's gate. writes counts the writes of the fake daemon.
func (g *gateProbe) install(o *rig) {
	o.deps.Gate = func(_ context.Context, sw swarmops.ImageSwitch) error {
		g.asked = append(g.asked, sw)
		g.writes = append(g.writes, len(o.fake.Writes()))
		return g.err
	}
}

func TestGateCreateIsAskedOnceWithThePinnedRefBeforeAnyWrite(t *testing.T) {
	o := newObjectRig(t)
	var g gateProbe
	g.install(o.rig)
	res, err := o.create(o.adminReveal, chatSpec(withRefs), staged()...)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	pinned := chatImage + "@" + dockertest.FakeDigestOf(chatImage)
	if len(g.asked) != 1 || g.asked[0].Ref != pinned || g.asked[0].Service != "chat" {
		t.Fatalf("the gate was asked %+v, want once for chat with %s", g.asked, pinned)
	}
	if g.writes[0] != 0 {
		t.Errorf("the daemon had %d writes at the gate, want none: no object and no service is made before it", g.writes[0])
	}
	if res.Image.Ref != pinned || len(o.fake.ServiceCreates()) != 1 {
		t.Errorf("result = %+v, creates = %d, want the pinned image created once", res.Image, len(o.fake.ServiceCreates()))
	}
}

func TestGateApplyThatMovesTheTagToANewDigestIsAskedOnce(t *testing.T) {
	r := newRig(t)
	var g gateProbe
	g.install(r)
	if _, err := r.apply(r.operator, 5, edit(t, newTagAndEnv)); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	pinned := "localhost:5000/app/api:2@" + dockertest.FakeDigestOf("localhost:5000/app/api:2")
	if len(g.asked) != 1 || g.asked[0].Ref != pinned || g.asked[0].Service != "api" || g.writes[0] != 0 {
		t.Fatalf("the gate was asked %+v at %v writes, want once for api with %s before any write", g.asked, g.writes, pinned)
	}
	if ups := r.fake.ServiceUpdates(); len(ups) != 1 || ups[0].Spec.TaskTemplate.ContainerSpec.Image != pinned {
		t.Errorf("updates = %+v, want one that carries the judged reference", ups)
	}
}

func TestGateApplyThatRetypesTheTagOfARunningDigestIsNotAsked(t *testing.T) {
	digest := dockertest.FakeDigestOf(apiImage)
	r := newRig(t, func(cfg *dockertest.FakeConfig) {
		cfg.ServiceRows[0].Spec.TaskTemplate.ContainerSpec.Image = apiImage + "@" + digest
	})
	var g gateProbe
	g.install(r)
	// The editor holds the tag without its digest: the text differs from the running image, the digest it resolves to does not.
	if _, err := r.apply(r.operator, 5, edit(t, func(s *swarm.ServiceSpec) {
		s.TaskTemplate.ContainerSpec.Image = apiImage
		s.TaskTemplate.ContainerSpec.Env = []string{"DB=<hidden>", "LEVEL=debug"}
	})); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(g.asked) != 0 {
		t.Errorf("the gate was asked %+v, want no question for a tag that resolves to the running digest", g.asked)
	}
	if ups := r.fake.ServiceUpdates(); len(ups) != 1 {
		t.Errorf("updates = %+v, want the write made", ups)
	}
}

func TestGateApplyThatChangesOnlyEnvIsNotAsked(t *testing.T) {
	r := newRig(t)
	var g gateProbe
	g.install(r)
	if _, err := r.apply(r.operator, 5, edit(t, func(s *swarm.ServiceSpec) { s.TaskTemplate.ContainerSpec.Env = []string{"DB=<hidden>", "LEVEL=debug"} })); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(g.asked) != 0 {
		t.Errorf("the gate was asked %+v, want no question when the image is the same", g.asked)
	}
}

func TestGateApplyFromAnImageWithNoDigestToADifferentReferenceIsAsked(t *testing.T) {
	r := newRig(t)
	var g gateProbe
	g.install(r)
	// The service runs api:1 with no digest. The new reference names a digest: the texts differ and only one has a digest.
	withDigest := apiImage + "@" + dockertest.FakeDigestOf(apiImage)
	if _, err := r.apply(r.operator, 5, edit(t, func(s *swarm.ServiceSpec) {
		s.TaskTemplate.ContainerSpec.Image = withDigest
		s.TaskTemplate.ContainerSpec.Env = []string{"DB=<hidden>", "LEVEL=debug"}
	})); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(g.asked) != 1 || g.asked[0].Ref != withDigest {
		t.Errorf("the gate was asked %+v, want once for %s", g.asked, withDigest)
	}
}

func TestGateErrorStopsApplyAndCreateBeforeAnyWrite(t *testing.T) {
	boom := errors.New("the gate says wait")
	t.Run("apply", func(t *testing.T) {
		r := newRig(t)
		g := gateProbe{err: boom}
		g.install(r)
		res, err := r.apply(r.operator, 5, edit(t, newTagAndEnv))
		if !errors.Is(err, boom) {
			t.Fatalf("Apply = %v, want the gate's error unchanged", err)
		}
		if w := r.fake.Writes(); len(w) != 0 {
			t.Errorf("writes = %v, want none", w)
		}
		states := []string{}
		for _, s := range res.Steps {
			states = append(states, s.Step+"/"+s.State)
		}
		if !slices.Equal(states, []string{"image/done", "service/skipped"}) {
			t.Errorf("steps = %v, want the image done and the service still waiting", states)
		}
	})
	t.Run("create with staged objects", func(t *testing.T) {
		o := newObjectRig(t)
		g := gateProbe{err: boom}
		g.install(o.rig)
		res, err := o.create(o.adminReveal, chatSpec(withRefs), staged()...)
		if !errors.Is(err, boom) {
			t.Fatalf("Create = %v, want the gate's error unchanged", err)
		}
		if w := o.fake.Writes(); len(w) != 0 {
			t.Errorf("writes = %v, want no service, network, secret or config", w)
		}
		if res.Cleanup.Removed != nil || res.Cleanup.NotRemoved != nil {
			t.Errorf("cleanup = %+v, nothing was made so nothing is removed", res.Cleanup)
		}
	})
}

func TestGateIsNeverAskedByARotation(t *testing.T) {
	o := newRotateRig(t)
	g := gateProbe{err: errors.New("a gate that refuses everything")}
	g.install(o.rig)
	res, err := o.rotateSecret(o.adminReveal)
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if len(g.asked) != 0 || res.Updated == 0 {
		t.Errorf("the gate was asked %d times and %d services were updated, want a rotation that never asks", len(g.asked), res.Updated)
	}
}

// WR-01 of the gap review: the write gets its whole WriteBudget from the moment the gate lets go, however long what came before
// it took. The gate here waits until the caller's deadline has passed, as a slow lookup and scan would, and then lets the
// write go on.
func TestGateWriteGetsItsOwnBudgetAfterTheGate(t *testing.T) {
	slowGate := func(o *objectRig) {
		o.deps.Gate = func(ctx context.Context, _ swarmops.ImageSwitch) error {
			<-ctx.Done()
			return nil
		}
	}
	create := func(o *objectRig) (swarmops.CreateResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		return swarmops.Create(ctx, o.deps, swarmops.CreateInput{EnvID: envID, Client: o.client, Spec: chatSpec(), Caller: o.admin})
	}

	t.Run("with a budget", func(t *testing.T) {
		o := newObjectRig(t)
		slowGate(o)
		o.deps.WriteBudget = time.Minute
		res, err := create(o)
		if err != nil {
			t.Fatalf("Create: %v, want the write to run on its own budget after the gate", err)
		}
		if res.ServiceID == "" || len(o.fake.ServiceCreates()) != 1 {
			t.Errorf("result = %+v, creates = %d, want the service created once", res, len(o.fake.ServiceCreates()))
		}
	})

	t.Run("without one the caller's deadline still rules", func(t *testing.T) {
		o := newObjectRig(t)
		slowGate(o)
		if _, err := create(o); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Create: %v, want the caller's deadline", err)
		}
		if len(o.fake.ServiceCreates()) != 0 {
			t.Errorf("creates = %d, want none", len(o.fake.ServiceCreates()))
		}
	})
}
