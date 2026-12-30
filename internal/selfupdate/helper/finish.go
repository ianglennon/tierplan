// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// The end of an update. The result updated is the one moment that makes it final (D-34): it is written before anything
// is removed, and from then on the helper never goes back, whatever fails and however often it is started again. What is
// left then is tidying: a compose project's local tag moves to the new image (filetag.go), the old container goes,
// without its volumes, or a service gets its update settings back; the older snapshots go, and last the helper's own
// container. The old image stays (D-38).

// tidyTries is how often each thing that is left is tried.
const tidyTries = 5

// makeFinal writes the result updated and does what is left. A result that somebody else has written first stands, and
// the run ends as after any other end by a server (D-74): errEnded, and nothing but the helper is removed.
func (r *run) makeFinal(ctx context.Context) error {
	if err := r.step(ctx, selfupdatewire.StepUpdated); err != nil {
		return err
	}
	if err := r.look(ctx); err != nil {
		return err
	}
	if r.beforeResult != nil {
		r.beforeResult()
	}
	won, err := r.Folder.WriteFirstResult(r.result(selfupdatewire.OutcomeUpdated, selfupdatewire.StepUpdated, ""))
	if err != nil {
		// Nothing is removed for a result that may not be on the disk. The helper is started again and looks.
		return fmt.Errorf("write the result of the update: %w", err)
	}
	r.point("result written")
	if !won {
		r.Log.Warn("someone else has ended the update; the helper changes nothing more")
		return errEnded
	}
	r.Log.Info("the update is final", "version", r.plan.To.Version)
	return r.finish(ctx, true)
}

// finish does what is left after a result: after a good update the old container and the older snapshots go, and in
// every case the helper's own container. What cannot be removed is logged and stays; the update is as final as before.
func (r *run) finish(ctx context.Context, updated bool) error {
	if updated {
		// A service has no old container to remove: swarm removes that of the old task. What is left of it instead are
		// the update settings the switch wrote.
		var err error
		if r.plan.Server.Service == nil {
			// A compose project's tag first (D-25): a helper that is cut off here comes back to it.
			if err = r.moveFileTag(ctx); err == nil {
				err = r.removeOld(ctx)
			}
		} else {
			err = r.settingsBack(ctx, true)
		}
		if err != nil {
			return err
		}
		dataDir := r.dataDir()
		err = r.tidy(ctx, "the update worked, but older snapshots could not be removed", func(ctx context.Context) error {
			return r.change(ctx, callTimeout, func(context.Context) error {
				return backup.PrunePreUpdate(dataDir, backup.KeepPreUpdate, r.plan.Snapshot)
			})
		})
		if err != nil {
			return err
		}
	}
	return r.removeSelf(ctx)
}

// removeOld removes the old server's container.
func (r *run) removeOld(ctx context.Context) error {
	return r.tidy(ctx, "the update worked, but the old container could not be removed", func(ctx context.Context) error {
		return r.change(ctx, callTimeout, func(ctx context.Context) error {
			// Without its volumes (D-30), and by its ID: nothing else can have it.
			err := r.Engine.ContainerRemove(ctx, r.plan.Server.ContainerID, dockerx.RemoveOptions{})
			if dockerx.IsNotFound(err) {
				return nil
			}
			return err
		})
	}, "container", r.plan.Server.Name+"-"+r.plan.UpdateID)
}

// tidy tries one thing that is left, and logs failed when it cannot be done. It returns an error only when the helper
// has to leave the rest alone or for its next start: a server has ended the update, the helper is told to stop, or the
// engine is away.
func (r *run) tidy(ctx context.Context, failed string, do func(context.Context) error, about ...any) error {
	err := r.tries(ctx, do)
	switch {
	case errors.Is(err, errEnded), errors.Is(err, errEngineAway):
		return err
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		r.Log.Warn(failed, append(about, "error", err)...)
	}
	return nil
}

// tries runs do until it succeeds, at most tidyTries times with CheckEvery between two. A server's end of the update and
// the end of ctx end it at once. An engine that is away is waited out (waitOut).
func (r *run) tries(ctx context.Context, do func(context.Context) error) error {
	var gone time.Time
	for n := 1; ; n++ {
		began := r.now()
		err := do(ctx)
		if err == nil || errors.Is(err, errEnded) {
			return err
		}
		if away, lost := r.waitOut(ctx, &gone, began, err); lost != nil {
			return lost
		} else if away {
			n--
		} else if n == tidyTries {
			return err
		}
		if err := r.sleep(ctx, r.Timing.CheckEvery); err != nil {
			return err
		}
	}
}

// sleep waits for d, a poll at a time.
func (r *run) sleep(ctx context.Context, d time.Duration) error {
	for until := r.now().Add(d); r.now().Before(until); {
		if err := r.pause(ctx); err != nil {
			return err
		}
	}
	return nil
}

// removeSelf removes the helper's own container, which is the last thing it does. Its name carries the update's ID;
// a container of that name without the helper's label is someone else's and stays. When it cannot be removed the run
// ends with the error, the engine starts the helper again, and it tries again. The reserve goes with it.
func (r *run) removeSelf(ctx context.Context) error {
	r.dropReserve()
	r.point("before remove helper")
	err := r.tries(ctx, func(ctx context.Context) error {
		cctx, cancel := bounded(ctx, callTimeout)
		defer cancel()
		own, err := r.Engine.ContainerOwnership(cctx, updatehelper.NamePrefix+r.plan.UpdateID)
		switch {
		case dockerx.IsNotFound(err):
			return nil
		case err != nil:
			return err
		case !updatehelper.Is(own.Name, own.Labels):
			r.Log.Warn("the container with the helper's name is not a helper and stays", "container", own.Name)
			return nil
		}
		r.Log.Info("removing the helper")
		if err := r.Engine.ContainerRemove(cctx, own.ID, dockerx.RemoveOptions{Force: true}); !dockerx.IsNotFound(err) {
			return err
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("remove the helper: %w", err)
	}
	return nil
}
