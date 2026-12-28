// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package gitsync_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/gitsync"
	"github.com/ianglennon/tierplan/internal/gitx"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Quiet (SELF-08, D-11, D-54): before the server closes for an update of TierPlan it waits for the git checks that run
// apart from their requests, and it can go on afterwards, since nothing may come of the update.

// waitContext tells the test when Quiet has found work to wait for: it asks for Done only as it begins to wait.
type waitContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *waitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

// quiet calls Quiet on a goroutine of its own, returns once it waits, and gives the channel its answer comes on.
func quiet(t *testing.T, svc *gitsync.Service, ctx context.Context) <-chan error {
	t.Helper()
	w := &waitContext{Context: ctx, waiting: make(chan struct{})}
	answer := make(chan error, 1)
	go func() { answer <- svc.Quiet(w) }()
	select {
	case <-w.waiting:
	case err := <-answer:
		t.Fatalf("Quiet = %v at once, want it to wait", err)
	case <-testsupport.Context(t).Done():
		t.Fatal("Quiet neither waited nor returned")
	}
	return answer
}

// quietNow is what Quiet answers with no time to wait: nil when nothing runs.
func quietNow(svc *gitsync.Service) error {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return svc.Quiet(ctx)
}

// heldCheck is a deployed stack with one check of it held at its fetch. release lets that fetch, or the next one, go on.
func heldCheck(t *testing.T) (f *checkFixture, gate *gateClient, done <-chan error) {
	t.Helper()
	gate = newGateClient()
	f = newCheckFixture(t, func(c gitx.Client) gitx.Client { gate.Client = c; return gate }, nil)
	f.deploy(t)
	gate.on.Store(true)
	checked := make(chan error, 1)
	go func() {
		_, err := f.svc.Check(context.Background(), "env-1", f.stackID, gitsync.TriggerManual)
		checked <- err
	}()
	testsupport.Await(t, "the check to reach the fetch", gate.entered)
	return f, gate, checked
}

func TestQuiet(t *testing.T) {
	t.Parallel()

	t.Run("nothing runs", func(t *testing.T) {
		t.Parallel()
		f := newCheckFixture(t, nil, nil)
		if err := f.svc.Quiet(testsupport.Context(t)); err != nil {
			t.Errorf("Quiet = %v, want nil", err)
		}
		// It does not even look at the context: there is nothing to wait for.
		if err := quietNow(f.svc); err != nil {
			t.Errorf("Quiet with no time = %v, want nil", err)
		}
	})

	t.Run("a running check", func(t *testing.T) {
		t.Parallel()
		f, gate, checked := heldCheck(t)
		if err := quietNow(f.svc); !errors.Is(err, context.Canceled) {
			t.Fatalf("Quiet with no time while a check runs = %v, want the context's error", err)
		}
		first := quiet(t, f.svc, testsupport.Context(t))
		second := quiet(t, f.svc, testsupport.Context(t))
		gate.release <- struct{}{}
		for _, answer := range []<-chan error{first, second} {
			if err := testsupport.Await(t, "Quiet to return", answer); err != nil {
				t.Errorf("Quiet = %v, want nil", err)
			}
		}
		if f.svc.InFlight(f.stackID) {
			t.Error("the check is still in flight after Quiet returned")
		}
		if err := testsupport.Await(t, "the check to answer", checked); err != nil {
			t.Errorf("Check = %v", err)
		}
	})

	t.Run("a trigger with one more check to come", func(t *testing.T) {
		t.Parallel()
		gate := newGateClient()
		var f *checkFixture
		between, ended := make(chan error, 1), make(chan struct{})
		f = newCheckFixtureDeps(t, func(c gitx.Client) gitx.Client { gate.Client = c; return gate }, func(d *gitsync.Deps) {
			d.Triggered = func(_ string, _ gitsync.Outcome, _ error, more bool) {
				if more {
					between <- quietNow(f.svc) // no check is in flight here, and another is still to come
					return
				}
				close(ended)
			}
		}, nil)
		f.deploy(t)
		gate.on.Store(true)

		f.svc.Trigger("env-1", f.stackID, gitsync.TriggerWebhook)
		testsupport.Await(t, "the first check to reach the fetch", gate.entered)
		f.svc.Trigger("env-1", f.stackID, gitsync.TriggerWebhook)
		answer := quiet(t, f.svc, testsupport.Context(t))

		gate.release <- struct{}{}
		if err := testsupport.Await(t, "the answer between the two checks", between); !errors.Is(err, context.Canceled) {
			t.Errorf("Quiet between a check and its trailing one = %v, want it still waiting", err)
		}
		testsupport.Await(t, "the trailing check to reach the fetch", gate.entered)
		select {
		case err := <-answer:
			t.Fatalf("Quiet = %v while the trailing check runs, want it waiting", err)
		default:
		}
		gate.release <- struct{}{}
		if err := testsupport.Await(t, "Quiet to return", answer); err != nil {
			t.Errorf("Quiet = %v, want nil", err)
		}
		testsupport.Await(t, "the triggered checks to end", ended)
	})

	t.Run("the deploy a check starts", func(t *testing.T) {
		t.Parallel()
		a := newAutoFixture(t, "operator")
		reached, release := make(chan struct{}), make(chan struct{})
		a.dep.set(func(d *fakeDeployer) {
			d.whileWorkingOut = func() { // after the pull, before the deploy starts
				close(reached)
				<-release
			}
		})
		a.changeWeb(t, "1")
		a.svc.Trigger("env-1", a.stackID, gitsync.TriggerWebhook)
		testsupport.Await(t, "the automatic deploy to be on its way", reached)

		answer := quiet(t, a.svc, testsupport.Context(t))
		close(release)
		if err := testsupport.Await(t, "Quiet to return", answer); err != nil {
			t.Fatalf("Quiet = %v, want nil", err)
		}
		if n := a.dep.count(); n != 1 {
			t.Errorf("deploys handed over when Quiet returned = %d, want 1", n)
		}
	})
}

func TestQuietTime(t *testing.T) {
	t.Parallel()
	f, gate, checked := heldCheck(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	short := quiet(t, f.svc, ctx)
	long := quiet(t, f.svc, testsupport.Context(t))

	cancel()
	if err := testsupport.Await(t, "Quiet to give up", short); !errors.Is(err, context.Canceled) {
		t.Errorf("Quiet = %v, want the context's error", err)
	}
	if !f.svc.InFlight(f.stackID) {
		t.Fatal("the check is not in flight after Quiet gave up, want it left running")
	}
	gate.release <- struct{}{}
	if err := testsupport.Await(t, "the check to answer", checked); err != nil {
		t.Errorf("Check = %v, want it to end well", err)
	}
	// One caller giving up takes nothing from another.
	if err := testsupport.Await(t, "the other Quiet to return", long); err != nil {
		t.Errorf("Quiet = %v, want nil", err)
	}
}

func TestQuietIsNoShutdown(t *testing.T) {
	t.Parallel()
	gate := newGateClient()
	f := newPollFixture(t, func(c gitx.Client) gitx.Client { gate.Client = c; return gate })
	ended := make(chan error, 4)
	triggered := newCheckFixtureDeps(t, nil, func(d *gitsync.Deps) {
		d.Triggered = func(_ string, _ gitsync.Outcome, err error, _ bool) { ended <- err }
	}, nil)
	triggered.deploy(t)

	// Both services have waited for a check and gone quiet, more than once.
	for range 2 {
		gate.on.Store(true)
		checked := make(chan error, 1)
		go func() {
			_, err := f.svc.Check(context.Background(), "env-1", f.stackID, gitsync.TriggerManual)
			checked <- err
		}()
		testsupport.Await(t, "the check to reach the fetch", gate.entered)
		answer := quiet(t, f.svc, testsupport.Context(t))
		gate.release <- struct{}{}
		if err := testsupport.Await(t, "Quiet to return", answer); err != nil {
			t.Fatalf("Quiet = %v, want nil", err)
		}
		if err := testsupport.Await(t, "the check to answer", checked); err != nil {
			t.Fatalf("Check = %v", err)
		}
		gate.on.Store(false)
	}
	if err := triggered.svc.Quiet(testsupport.Context(t)); err != nil {
		t.Fatalf("Quiet = %v", err)
	}

	triggered.svc.Trigger("env-1", triggered.stackID, gitsync.TriggerWebhook)
	if err := testsupport.Await(t, "a triggered check to end", ended); err != nil {
		t.Errorf("the triggered check = %v", err)
	}
	f.changeWeb(t, "1")
	f.start(t, gitsync.PollerDeps{Rand: constRand(0.5)})
	f.pc.Tick(t, 5*time.Minute)
	if got := f.awaitChecked(t, 1); got[0].outcome != string(gitsync.OutcomeBehind) {
		t.Errorf("the poller reported %+v after Quiet, want the stack behind", got)
	}
}
