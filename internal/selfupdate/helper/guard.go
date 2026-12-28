// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// A server that waits for a helper and hears nothing from it declares it lost, writes the result and starts again
// (D-74). A helper that was only slow, or cut off and started again, must not go on to change containers or data under
// that server. Every change of the helper therefore goes through change, and the journal through record.

var (
	// errEnded is that a server has ended the update: the helper has no part in it any more.
	errEnded = errors.New("a server has ended this update")
	// errNoAnswer is that a call of the engine was waited for to its limit.
	errNoAnswer = errors.New("no answer")
)

// crash is how a run ends at a point where Options.After asks for it, as a process that dies there would: it unwinds to
// Run, and nothing is done or written on the way.
type crash struct{ err error }

func (c crash) Error() string { return c.err.Error() }

// point tells Options.After that the run is here.
func (r *run) point(at string) {
	if r.After == nil {
		return
	}
	if err := r.After(at); err != nil {
		panic(crash{err})
	}
}

// standsAt is the step the journal says.
func (r *run) standsAt() selfupdatewire.Step {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.journal.Step
}

// change makes one change of a container or of the data. In this order: a sign in the journal, a look whether the
// update is still the helper's, the change. The sign comes before the look on purpose: a server that ends the update
// writes its result first and reads the sign afterwards, so one of the two always sees the other.
func (r *run) change(ctx context.Context, limit time.Duration, do func(context.Context) error) error {
	step := string(r.standsAt())
	r.point("before " + step)
	if err := r.look(ctx); err != nil {
		return err
	}
	err := r.wait(ctx, limit, do)
	r.point("after " + step)
	return err
}

// wait runs do, a call of the engine, and repeats the sign until it returns. do gets a context that ends at limit, by
// the helper's clock. It does not end with ctx: a change that was begun is finished. A change goes through change, not
// straight here.
func (r *run) wait(ctx context.Context, limit time.Duration, do func(context.Context) error) error {
	cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	// The next sign is due BeatEvery after the last, not after the call began. One that is due within a poll is given now.
	first := r.Timing.BeatEvery - r.sinceBeat()
	if first <= r.Timing.Poll {
		r.sign()
		first = r.Timing.BeatEvery
	}
	// Both waits are armed before the call goes out.
	end, next := r.Clock.After(limit), r.Clock.After(first)
	done := make(chan error, 1)
	go func() {
		// A point inside the call ends the run like any other, on the goroutine that runs it.
		defer func() {
			if v := recover(); v != nil {
				c, ok := v.(crash)
				if !ok {
					panic(v)
				}
				done <- c
			}
		}()
		done <- do(cctx)
	}()
	answered := func(err error) error {
		var c crash
		if errors.As(err, &c) {
			panic(c)
		}
		if !silent(err) {
			r.unheard.Store(false)
		}
		return err
	}
	for {
		select {
		case err := <-done:
			return answered(err)
		case <-next:
			r.sign()
			next = r.Clock.After(r.Timing.BeatEvery)
		case <-end:
			cancel()
			err := answered(<-done)
			if err == nil || errors.Is(err, errEnded) {
				return err
			}
			return fmt.Errorf("%w within %s: %w", errNoAnswer, limit, err)
		}
	}
}

// look returns nil while the update is still the helper's and errEnded when it is not. What cannot be read is no
// permission: it looks again until it can, or until ctx ends.
func (r *run) look(ctx context.Context) error {
	for told := false; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.beat()
		if r.beforeLook != nil {
			r.beforeLook()
		}
		ended, err := r.Folder.EndedByOther(r.plan.UpdateID)
		switch {
		case err == nil && ended:
			return errEnded
		case err == nil:
			return nil
		case !told:
			told = true
			r.Log.Warn("cannot read whether the update is still the helper's; nothing is changed until it can", "error", err)
		}
		if err := r.pause(ctx); err != nil {
			return err
		}
	}
}

// pause waits for the next poll.
func (r *run) pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.Clock.After(r.Timing.Poll):
		return nil
	}
}

// record is the one writer of the journal, so that a sign never takes back a step that was written at the same time.
// set, when set, changes the journal first. Nothing is written when the plan is gone or is of another update: a helper
// that comes too late leaves no trace in the folder of the next one.
func (r *run) record(set func(*selfupdatewire.Journal)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if set != nil {
		set(&r.journal)
	}
	plan, there, err := r.Folder.ReadPlan()
	if err != nil {
		return err
	}
	if !there || plan.UpdateID != r.plan.UpdateID {
		return nil
	}
	r.journal.UpdateID, r.journal.BeatAt, r.journal.BootID = r.plan.UpdateID, r.now(), cmp.Or(r.heldBoot, r.BootID)
	if err := r.Folder.WriteJournal(r.journal); err != nil {
		return err
	}
	r.point("journal " + string(r.journal.Step))
	return nil
}

// sinceBeat is how long ago the helper last wrote the journal, and with it its sign.
func (r *run) sinceBeat() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now().Sub(r.journal.BeatAt)
}

// beat is the helper's sign that it is at work. One that cannot be written is logged and changes nothing else: a server
// that does not see it ends the update, and the look before the next change sees that.
func (r *run) beat() {
	if err := r.record(nil); err != nil {
		r.Log.Warn("cannot write the helper's sign into the journal", "error", err)
	}
}

// stopServer stops a container of TierPlan and looks that it is stopped. It looks once more whether the update is still
// the helper's when the stop has returned: a server that ended it while the stop was out is not left stopped. The
// container is started again, which takes back only this crossed stop: one that did not run before it, such as a new
// server that was never started, is not started.
func (r *run) stopServer(ctx context.Context, id string, seconds int) error {
	return r.change(ctx, time.Duration(seconds)*time.Second+stopMargin, func(ctx context.Context) error {
		// An engine that cannot say whether it runs is taken to say that it does.
		before, err := r.Engine.ContainerInspectFull(ctx, id)
		ran := err != nil || running(before)
		stopErr := r.Engine.ContainerAction(ctx, id, dockerx.VerbStop, dockerx.ActionOptions{Timeout: &seconds})
		for {
			ended, err := r.Folder.EndedByOther(r.plan.UpdateID)
			if err == nil && !ended {
				break
			}
			if err == nil {
				if !ran {
					return errEnded
				}
				sctx, cancel := bounded(ctx, createTimeout)
				defer cancel()
				if err := r.Engine.ContainerAction(sctx, id, dockerx.VerbStart, dockerx.ActionOptions{}); err != nil {
					r.Log.Error("cannot start the server again that was stopped as the update ended", "error", err)
				}
				return errEnded
			}
			if perr := r.pause(ctx); perr != nil {
				return errors.Join(stopErr, err, perr)
			}
		}
		if stopErr != nil {
			return stopErr
		}
		in, err := r.Engine.ContainerInspectFull(ctx, id)
		if err != nil {
			return err
		}
		if in.State == nil || in.State.Running || in.State.Restarting {
			return errors.New("the server's container still runs after the stop")
		}
		return nil
	})
}
