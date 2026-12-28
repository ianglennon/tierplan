// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Whether the new server is good is decided here (D-31). It has to say in ready.json that it runs, and then run for the
// soak without an exit, a restart or a failed check. Docker's own word on its health is not enough: a server that is
// migrating a large database is unhealthy to Docker long before it is ready, and Engine 24 says healthy late (D-53).

// Soak is how long the new server must run without a fault after it has said that it is ready (D-31).
const Soak = 30 * time.Second

const (
	// The limit to become ready: readyBase, a second for every readyBytesPerSecond of the database, at most readyMost.
	readyBase           = 3 * time.Minute
	readyMost           = 30 * time.Minute
	readyBytesPerSecond = 5_000_000
	// shortIDLen is the length of the short form of a container ID, which is what a server knows of itself when its
	// mounts do not give the whole one.
	shortIDLen = 12
)

// ReadyLimit is how long the new server may take to say that it is ready: 3 minutes, a second more for every 5 MB of
// database that it may have to migrate, and at most 30 minutes (D-32). A size below zero counts as none.
func ReadyLimit(databaseBytes int64) time.Duration {
	bytes := max(databaseBytes, 0)
	more := bytes / readyBytesPerSecond
	if bytes%readyBytesPerSecond != 0 {
		more++
	}
	if more >= int64((readyMost-readyBase)/time.Second) {
		return readyMost
	}
	return readyBase + time.Duration(more)*time.Second
}

// Verdict is why the new server did not pass: a reason of the result, the exit code of a server that ended, and what was
// seen, for the log.
type Verdict struct {
	Reason   selfupdatewire.Reason
	ExitCode *int
	Cause    error
}

// watch is what Observe knows of the new server between two looks.
type watch struct {
	// startedAt is the server's start as the first look saw it, empty before.
	startedAt string
	// again says that the watch was taken up again, so that what the server wrote may be of an earlier run of it.
	again bool
	// deadline is until when the server may say that it is ready, and seen the last look that the engine answered.
	deadline, seen time.Time
	away           bool
	// readyAt is when the server wrote that it is ready, zero until it has, and soakEnd until when it is watched then.
	readyAt, soakEnd time.Time
	// nextCheck is when the health command is run next, passed when the last run that succeeded began, and unasked
	// since when it could not be run.
	nextCheck, passed, unasked time.Time
}

// Observe watches the new server id until it is known to be good or not. It is good when ready.json names this update's
// target, the plan's soak has then passed without an exit, a restart or a failed check, and the health command has
// answered at its end. Until the server has said that it is ready, only an exit, a restart or the plan's limit counts
// (D-53). While the engine does not answer nothing is decided, and that time is added to the limit. After answerLimit of
// it the watch ends undecided: errEngineAway.
//
// Observe changes no container and no data. Both results nil is that the server passed; a Verdict is that it did not;
// an error is one that passes: errEnded, that a server has ended the update, errEngineAway, or the end of ctx. The helper's signs go on all the while
// (D-74).
//
// A helper that was started again calls it once more: a new first look, a new window and a new soak. The server may
// have been restarted since it wrote ready.json, so the health command has to answer once before that word counts, and
// a failure until then is no more than not being ready.
func (r *run) Observe(ctx context.Context, id string) (*Verdict, error) {
	start := r.now()
	w := watch{again: r.again, seen: start, deadline: start.Add(time.Duration(r.plan.ReadyLimitSeconds) * time.Second)}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A folder that cannot be read does not say that the update was ended; each check and each change asks again.
		if ended, err := r.Folder.EndedByOther(r.plan.UpdateID); err == nil && ended {
			return nil, errEnded
		}
		if r.sinceBeat() >= r.Timing.BeatEvery {
			r.beat()
		}
		passed, verdict, err := r.examine(ctx, id, &w)
		if passed || verdict != nil || err != nil {
			return verdict, err
		}
		if err := r.pause(ctx); err != nil {
			return nil, err
		}
	}
}

// examine is one look at the new server. A server that is a task of a service is looked at in two parts: what the
// service's tasks say (sight), and then its container. In this order, so that a task that is seen to have been made
// after this one finds its container ended.
func (r *run) examine(ctx context.Context, id string, w *watch) (passed bool, v *Verdict, err error) {
	var (
		in    container.InspectResponse
		newer bool
		seen  *Verdict
	)
	if r.sight != nil {
		newer, seen, err = r.sight(ctx, id)
	}
	// gone says that a service's container is not there, which is an answer.
	gone := false
	if err == nil && seen == nil {
		err = r.once(ctx, func(ctx context.Context) (err error) {
			in, err = r.Engine.ContainerInspectFull(ctx, id)
			return err
		})
		if dockerx.IsNotFound(err) {
			if r.sight == nil {
				return false, &Verdict{Reason: selfupdatewire.ReasonStateChanged, Cause: errors.New("the new container is gone")}, ctx.Err()
			}
			gone, err = true, nil
		}
	}
	now := r.now()
	switch {
	case ctx.Err() != nil:
		return false, nil, ctx.Err()
	case errors.Is(err, errEnded):
		return false, nil, err
	case err != nil:
		if !w.away {
			w.away = true
			r.Log.Warn("the engine does not answer; nothing is decided until it does", "error", err)
		}
		w.unasked = time.Time{}
		// It may never answer this helper again: a new start of it, and with it a new mount of the socket, may help.
		if now.Sub(w.seen) >= answerLimit {
			return false, nil, engineAway(err)
		}
		return false, nil, nil
	}
	if w.away {
		w.away = false
		w.deadline = w.deadline.Add(now.Sub(w.seen))
	}
	w.seen = now

	switch {
	case seen != nil:
		return false, seen, nil
	case !gone:
	case newer:
		return false, &Verdict{Reason: selfupdatewire.ReasonRestarted, Cause: errors.New("the new server's task was replaced")}, nil
	case now.Before(w.deadline) || now.Before(w.soakEnd):
		// Swarm may still make another task.
		return false, nil, nil
	case w.readyAt.IsZero():
		return false, &Verdict{Reason: selfupdatewire.ReasonStartFailed, Cause: errors.New("the new container is gone")}, nil
	default:
		return false, &Verdict{Reason: selfupdatewire.ReasonExited, Cause: errors.New("the new container is gone")}, nil
	}

	if w.startedAt == "" && in.State != nil {
		w.startedAt = in.State.StartedAt
		at, _ := time.Parse(time.RFC3339Nano, w.startedAt)
		if err := r.record(func(j *selfupdatewire.Journal) { j.StartedAt, j.RestartCount = at, in.RestartCount }); err != nil {
			r.Log.Warn("cannot write when the new server was started", "error", err)
		}
	}
	if v := fault(in, w.startedAt); v != nil {
		return false, v, nil
	}
	// A second task of the new version is a restart, also while the first container runs (D-16).
	if newer {
		return false, &Verdict{Reason: selfupdatewire.ReasonRestarted, Cause: errors.New("swarm made a second task of the new version")}, nil
	}

	if w.readyAt.IsZero() {
		ready, said := r.ready(id, r.plan.To.Version)
		if said && w.again {
			said = false
			if !now.Before(w.nextCheck) {
				res, err := r.healthCheck(ctx, id)
				switch {
				case errors.Is(err, errEnded):
					return false, nil, err
				case ctx.Err() != nil:
					return false, nil, ctx.Err()
				}
				said, ready.At, w.nextCheck = err == nil && res.ExitCode == 0, now, now.Add(r.Timing.CheckEvery)
			}
		}
		switch {
		case said:
			r.Log.Info("the new server is ready; watching it", "seconds", r.plan.SoakSeconds)
			w.readyAt, w.soakEnd, w.nextCheck = ready.At, now.Add(time.Duration(r.plan.SoakSeconds)*time.Second), now
			if w.readyAt.IsZero() {
				w.readyAt = now
			}
		case !now.Before(w.deadline):
			return false, &Verdict{Reason: selfupdatewire.ReasonReadyTimeout, Cause: errors.New("the new server did not become ready in time")}, nil
		default:
			return false, nil, nil
		}
	}

	switch {
	case saysUnhealthy(in, w.readyAt):
		return false, &Verdict{Reason: selfupdatewire.ReasonUnhealthy, Cause: errors.New("the new server is unhealthy, says Docker")}, nil
	case !w.passed.IsZero() && !w.passed.Before(w.soakEnd):
		// This look is after the check, so what ended the server during the check has been seen.
		return true, nil, nil
	case now.Before(w.nextCheck):
		return false, nil, nil
	}

	res, err := r.healthCheck(ctx, id)
	switch {
	case errors.Is(err, errEnded):
		return false, nil, err
	case ctx.Err() != nil:
		return false, nil, ctx.Err()
	case err != nil:
		// A check that could not be asked has not failed. An engine that goes on reading the container and never runs
		// the command ends the watch after answerLimit: nothing would else.
		if w.unasked.IsZero() {
			w.unasked = now
			r.Log.Warn("cannot run the health command; trying again", "error", err)
		} else if now.Sub(w.unasked) >= answerLimit {
			return false, &Verdict{Reason: selfupdatewire.ReasonStateChanged, Cause: fmt.Errorf("the health command cannot be run: %w", err)}, nil
		}
	case res.ExitCode != 0:
		return false, &Verdict{Reason: selfupdatewire.ReasonUnhealthy, Cause: fmt.Errorf("the health command ended with %d", res.ExitCode)}, nil
	default:
		w.passed, w.unasked = now, time.Time{}
	}
	w.nextCheck = now.Add(r.Timing.CheckEvery)
	// The soak's last check is at its end, not after it.
	if now.Before(w.soakEnd) && w.nextCheck.After(w.soakEnd) {
		w.nextCheck = w.soakEnd
	}
	return false, nil, nil
}

// healthCheck runs the health command in the new container. It goes the way of a change, though it changes nothing: the
// helper looks first whether the update is still its own (D-74), and gives its sign while the command is out.
func (r *run) healthCheck(ctx context.Context, id string) (res dockerx.ExecResult, err error) {
	err = r.change(ctx, callTimeout, func(ctx context.Context) (err error) {
		res, err = r.Engine.ExecOnce(ctx, id, []string{selfupdatewire.Binary, selfupdatewire.HealthCommand})
		return err
	})
	return res, err
}

// saysUnhealthy is Docker's word that the server is unhealthy, by a check that began after since. The result of a check
// that began while the server was still starting stays for a while and says nothing (D-53).
func saysUnhealthy(in container.InspectResponse, since time.Time) bool {
	h := in.State.Health
	return h != nil && h.Status == container.Unhealthy && slices.ContainsFunc(h.Log, func(c *container.HealthcheckResult) bool {
		return c != nil && c.ExitCode != 0 && c.Start.After(since)
	})
}

// fault is what of the new container ends the update: any exit and any restart (D-29).
func fault(in container.InspectResponse, startedAt string) *Verdict {
	if in.State == nil {
		return &Verdict{Reason: selfupdatewire.ReasonExited, Cause: errors.New("the new container has no state")}
	}
	// A server that runs again shows no exit code of the run that ended.
	var code *int
	if in.State.Restarting || !in.State.Running {
		code = &in.State.ExitCode
	}
	switch {
	case in.State.Restarting || in.RestartCount > 0 || in.State.StartedAt != startedAt:
		return &Verdict{Reason: selfupdatewire.ReasonRestarted, ExitCode: code, Cause: errors.New("the new server was restarted")}
	case !in.State.Running:
		return &Verdict{Reason: selfupdatewire.ReasonExited, ExitCode: code, Cause: errors.New("the new server stopped")}
	}
	return nil
}

// ready is what ready.json says, and whether it is the server's that is watched: this update, the version and the
// container id, which a server that does not know its own ID leaves empty. A server that knows only the short ID names
// it that way.
func (r *run) ready(id, version string) (selfupdatewire.Ready, bool) {
	ready, there, err := r.Folder.ReadReady()
	if err != nil {
		r.Log.Warn("cannot read what the server wrote", "error", err)
		return ready, false
	}
	if !there || ready.UpdateID != r.plan.UpdateID || ready.Version != version {
		return ready, false
	}
	return ready, ready.ContainerID == "" || ready.ContainerID == id ||
		(len(ready.ContainerID) == shortIDLen && strings.HasPrefix(id, ready.ContainerID))
}
