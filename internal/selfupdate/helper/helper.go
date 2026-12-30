// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package helper is the run of TierPlan's update helper: a container from the image of the server that is running,
// which puts the new version in the server's place (D-20). It reads what to do from the exchange folder, claims the
// update before its first change, writes each step down before it makes it, and ends with a result.
//
// Whatever fails once the old server is stopped, and whatever the new server does not pass, leads back: the old server
// runs again on the database from just before the update (rollback.go). The helper removes its own container as its
// last step (D-21), so that its restart policy, which is for a helper that was cut off, does not start it again.
package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/faults"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Options are what Run works with.
type Options struct {
	// Engine is the Docker engine of the server's own host, reached through the server's socket.
	Engine *dockerx.Client
	// Folder is the exchange folder of the server's data directory.
	Folder *exchange.Folder
	// UpdateID is the update this helper was made for. With another one's plan in the folder, or none, it removes itself
	// and does nothing else. Empty means whichever the plan is of.
	UpdateID string
	// Clock is what the helper waits by. Nil means the wall clock.
	Clock stackops.Clock
	// Timing is how often the helper looks.
	Timing Timing
	// Log receives one line per step. Nil means slog.Default().
	Log *slog.Logger
	// beforeLook, when set, runs right before the helper asks whether a change is still its own. It is for the tests.
	beforeLook func()
	// beforeResult, when set, runs between that question and the writing of the result updated. It is for the tests.
	beforeResult func()
	// After, when set, is called after each write of the journal and of the result, and before and after each change of a
	// container or of the data. An error from it ends the run there, with nothing more done or written, as a crash would. It is for the
	// tests, and for a test build (faults.HelperStop).
	After func(step string) error
	// BootID names the run of the host that the helper is in. Empty means the kernel's own.
	BootID string
}

// Timing is the helper's intervals. A field that is zero has the value named with it.
type Timing struct {
	// Poll is how often the helper looks for a file or a state: 1 second.
	Poll time.Duration
	// CheckEvery is the pause between two checks of the new server's health: 5 seconds.
	CheckEvery time.Duration
	// BeatEvery is the pause between two signs of the helper in the journal: 10 seconds.
	BeatEvery time.Duration
}

func (t Timing) withDefaults() Timing {
	if t.Poll <= 0 {
		t.Poll = time.Second
	}
	if t.CheckEvery <= 0 {
		t.CheckEvery = 5 * time.Second
	}
	if t.BeatEvery <= 0 {
		t.BeatEvery = 10 * time.Second
	}
	return t
}

// The bounds of one call of the engine, so that a call that never answers does not look like a helper at work. A stop
// has the server's stop time and stopMargin.
const (
	callTimeout   = time.Minute
	createTimeout = 5 * time.Minute
	stopMargin    = 30 * time.Second
)

var (
	// ErrNoPlan is that the folder holds no plan, so that there is nothing to do.
	ErrNoPlan = errors.New("there is no plan of an update")
	// ErrAnotherHelper is that another run of the helper is at work on this data directory.
	ErrAnotherHelper = errors.New("another update helper is at work")
	// errNotThePlans is that the container the plan names is not there as the plan describes it.
	errNotThePlans = errors.New("the server's container is not the one the plan names")
)

type run struct {
	Options
	plan selfupdatewire.Plan
	// again says that the watch over the new server is one that was taken up again (takeUp).
	again bool
	// sight, set for a server that is a task of a service, is what the service's tasks say at one look of the watch over
	// the container watched: whether swarm has made another since, and a verdict of their own. Nil for a container.
	sight func(ctx context.Context, watched string) (newer bool, v *Verdict, err error)
	// pending is the place the last write of the service is to bring it to, until a look shows it there, and left the
	// spec that look read. Both are of this start of the helper only.
	pending places
	left    json.RawMessage
	// heldBoot is the boot the journal names when the host has started again since the helper was at work on a service,
	// and empty otherwise. The journal goes on naming it until the watch is on a container of this boot, so that a
	// helper that is cut off before then knows it too.
	heldBoot string
	// serviceSpec is the service's spec as last read, for what of it no text kept may hold, taskError swarm's last word
	// on a new task, without that, and swarmUpdate the state of the service's update that was last logged.
	serviceSpec swarm.ServiceSpec
	taskError   string
	// before is what the service had before the helper's first write of it, nil when nothing was written down, and
	// beforeRead says that this run knows which: it has read it, or written it (recorded).
	before     *tasksBefore
	beforeRead bool
	// final says that a swarm service's update is final, so that the new image with the owner's update settings is a
	// place of it.
	final       bool
	swarmUpdate string
	// unheard says that this run took up an update and has not heard from the engine yet (sign).
	unheard atomic.Bool
	// mu guards journal, which only record writes.
	mu      sync.Mutex
	journal selfupdatewire.Journal
}

// Run carries out the update the folder's plan describes. It returns nil when the helper has done its part, and an
// error when the update failed or the helper could not go on, among others because the engine is away (away.go): the
// restart policy then starts it again. A cancelled context ends it between two steps, with the
// journal as it is.
//
// It may be run again after it was cut off anywhere, and goes on from what the engine and the files show (resume.go).
// Only one run acts on a data directory at a time; another returns ErrAnotherHelper.
func Run(ctx context.Context, o Options) (err error) {
	if o.Clock == nil {
		o.Clock = stackops.RealClock()
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	o.Timing = o.Timing.withDefaults()
	if o.BootID == "" {
		o.BootID = bootID()
	}
	// A test build can be told to stop after a step and wait to be killed. No published binary can (faults).
	if o.After == nil {
		o.After = faults.HelperStop(filepath.Dir(o.Folder.Path(selfupdatewire.PlanFile)))
	}
	r := &run{Options: o}

	plan, there, err := o.Folder.ReadPlan()
	switch {
	case err != nil:
		return err
	case o.UpdateID != "" && (!there || plan.UpdateID != o.UpdateID):
		// An earlier update left it behind, and another helper has the plan that is there.
		r.plan.UpdateID = o.UpdateID
		o.Log.Warn("this helper's update is over; it removes itself and changes nothing", "update", o.UpdateID, "plan_of", plan.UpdateID)
		return r.removeSelf(ctx)
	case !there:
		return ErrNoPlan
	}
	r.plan = plan
	r.Log = o.Log.With("update", plan.UpdateID)

	// The lock of the exchange folder, which goes with the process however it ends.
	release, err := datadir.Lock(filepath.Dir(o.Folder.Path(selfupdatewire.PlanFile)))
	switch {
	case errors.Is(err, datadir.ErrLocked):
		return ErrAnotherHelper
	case err != nil:
		return fmt.Errorf("make sure that no other update helper is at work: %w", err)
	}
	defer func() { _ = release() }()
	defer func() {
		if v := recover(); v != nil {
			c, ok := v.(crash)
			if !ok {
				panic(v)
			}
			err = c.err
		}
	}()

	err = r.carryOut(ctx)
	if errors.Is(err, errEnded) {
		// Whoever ended it has said what became of the update. The helper's own removal is all that is left.
		r.Log.Info("a server ended this update; the helper removes itself and changes nothing more")
		return r.removeSelf(ctx)
	}
	if errors.Is(err, errEngineAway) || errors.Is(err, errTryLater) {
		r.givenUp(err)
	}
	return err
}

// givenUp logs a run that ends with nothing more decided, to be taken up by the helper that is started again. One that
// never gets through has to be finished by a person, so for a service the log says each time where things stand
// (A2-IN-02).
func (r *run) givenUp(err error) {
	said := "the update cannot go on yet: the helper ends, and goes on when it is started again"
	if errors.Is(err, errEngineAway) {
		said = "the engine is away: the helper ends, and goes on when it is started again"
	}
	about := []any{"step", r.standsAt()}
	if r.plan.Server.Service != nil {
		about = append(about, r.serviceStandsSo()...)
	}
	r.Log.Warn(said, append(about, "error", err, "guide", guide)...)
}

// serviceStandsSo is where the update of a service stands, as far as this run knows, in a log's pairs: the data, the
// snapshot, the service as it was last read, and, once the data is back, the command that starts the old server.
func (r *run) serviceStandsSo() []any {
	state := r.restoreState()
	back := state == backup.MarkerRolledBack || state == backup.MarkerRollingBack && r.allMoved()
	data := "the data from before the update is not put back"
	switch {
	case back:
		data = "the data from before the update is put back and is the live database"
	case state == backup.MarkerRollingBack:
		data = "the data from before the update is half put back"
	}
	about := []any{"data", data}
	if r.plan.Snapshot != "" {
		snapshot := selfupdatewire.BackupsDir + "/" + filepath.Base(r.plan.Snapshot)
		switch {
		case r.snapshotThere():
		case state != "":
			snapshot += " has been moved into the database's place"
		default:
			snapshot += " is not there"
		}
		about = append(about, "snapshot", snapshot)
	}
	svc := r.plan.Server.Service
	old, oldErr := svcspec.RollbackImage(svc.Image, r.plan.From.ImageID)
	runs := false
	if c := r.serviceSpec.TaskTemplate.ContainerSpec; c != nil {
		replicas := uint64(1)
		if m := r.serviceSpec.Mode.Replicated; m != nil && m.Replicas != nil {
			replicas = *m.Replicas
		}
		about = append(about, "service", fmt.Sprintf("%s, last read with %d replicas of %s", svc.Name, replicas, c.Image))
		runs = c.Image == old && replicas > 0
	}
	if back && !runs && oldErr == nil {
		about = append(about, "command", "docker service update --replicas 1 --image "+old+" "+svc.Name)
	}
	return about
}

// bootID names the run of the host's kernel, which is another one after every reboot. It is empty when the kernel does
// not say.
func bootID() string {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// step writes down what the helper does next, before it does it. A cancelled context makes no step.
func (r *run) step(ctx context.Context, s selfupdatewire.Step) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.record(func(j *selfupdatewire.Journal) { j.Step = s }); err != nil {
		return fmt.Errorf("write the step %s: %w", s, err)
	}
	r.Log.Info("update step", "step", s)
	return nil
}

// result is the result of this helper's update.
func (r *run) result(outcome selfupdatewire.Outcome, step selfupdatewire.Step, reason selfupdatewire.Reason) selfupdatewire.Result {
	return selfupdatewire.Result{
		UpdateID: r.plan.UpdateID, Outcome: outcome, By: selfupdatewire.PartyHelper, Step: step, Reason: reason,
		From: r.plan.From, To: r.plan.To, JobID: r.plan.JobID, Actor: r.plan.Actor,
		StartedAt: r.plan.CreatedAt, FinishedAt: r.now(),
		Service: r.plan.Server.Service != nil,
	}
}

// fail ends the update as failed, with nothing put back. nothingChanged is true only when the server, its container and
// its data are as before. A change that was not made because a server ended the update, or because the helper is told
// to stop, is no failure of the update.
func (r *run) fail(ctx context.Context, step selfupdatewire.Step, reason selfupdatewire.Reason, exitCode *int,
	nothingChanged bool, cause error,
) error {
	if passes(ctx, cause) {
		return cause
	}
	r.Log.Error("the update failed", "step", step, "reason", reason, "error", cause)
	// No result is written into a folder that is no longer this update's.
	if err := r.look(ctx); err != nil {
		return err
	}
	if err := r.record(func(j *selfupdatewire.Journal) { j.Reason, j.ExitCode = reason, exitCode }); err != nil {
		r.Log.Warn("cannot write why the update failed into the journal", "error", err)
	}
	res := r.result(selfupdatewire.OutcomeFailed, step, reason)
	res.ExitCode, res.NothingChanged, res.TaskError = exitCode, nothingChanged, r.taskError
	// A service that somebody else has changed is left as it is, with nothing put back: whoever reads this needs the
	// snapshot's name (D-07). So does whoever reads that the data of a service was not put back, while the snapshot is
	// still where it was.
	foreign := errors.Is(cause, errForeign)
	if !nothingChanged && r.plan.Snapshot != "" && (foreign || r.plan.Server.Service != nil && r.snapshotThere()) {
		res.Snapshot = filepath.Base(r.plan.Snapshot)
		if foreign {
			r.Log.Error("the service is left as the other change made it. The data from before the update is in the snapshot",
				"snapshot", selfupdatewire.BackupsDir+"/"+res.Snapshot, "guide", guide)
		}
	}
	if _, err := r.Folder.WriteFirstResult(res); err != nil {
		return fmt.Errorf("write the result of the failed update: %w", err)
	}
	return errors.Join(fmt.Errorf("the update failed at %s (%s): %w", step, reason, cause), r.removeSelf(ctx))
}

// snapshotThere says whether the plan's snapshot is still among the backups.
func (r *run) snapshotThere() bool {
	info, err := os.Stat(filepath.Join(r.dataDir(), selfupdatewire.BackupsDir, filepath.Base(r.plan.Snapshot)))
	return err == nil && info.Mode().IsRegular()
}

func (r *run) now() time.Time { return r.Clock.Now().UTC() }

// bounded is the context of one call of the engine. It does not end with the caller's: a step that was begun is
// finished, and a stop signal is looked at between two steps.
func bounded(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}
