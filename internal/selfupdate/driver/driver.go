// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package driver is the old server's part of a one-click update. Start checks everything again, holds every change,
// records the update and asks the server to close. Drive then runs with the database closed: it saves the database,
// hands over to the update helper and waits, so that no other TierPlan starts on the data meanwhile (D-22, D-54).
package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/internal/selfupdate/quiesce"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	// DrainLimit is how long a start waits for the requests that change something and for the git checks.
	DrainLimit = 30 * time.Second
	// ClaimLimit is how long the helper has to take the update after it was started.
	ClaimLimit = 60 * time.Second
)

// Gate is the gate that keeps changes out (httpx.Hold).
type Gate interface {
	Held() bool
	Begin()
	Drain(ctx context.Context, own int) error
	Lift()
}

// Jobs is the part of the job hub that stops new work and that runs the download (jobs.Hub).
type Jobs interface {
	HoldStarts()
	ReleaseStarts()
	StartFor(ctx context.Context, spec jobs.Spec, run func(context.Context, *jobs.Reporter)) (jobs.Job, error)
	Get(id string) (jobs.Job, bool)
	List(keep func(jobs.Job) bool) []jobs.Job
	Cancel(id string) error
	Wait(ctx context.Context, id string) (jobs.Job, error)
}

// Git is the part of the git service that says when no check of a repository runs any more (gitsync.Service).
type Git interface {
	Quiet(ctx context.Context) error
}

// Releases is the part of the release service that says what there is to move to and that it is signed
// (release.Service).
type Releases interface {
	Target(ctx context.Context) (release.Target, error)
	VerifyEvidence(ctx context.Context, e release.Evidence) error
	FetchEvidence(ctx context.Context, version, digest string) (release.Evidence, error)
}

// Install is the part of the self-update service that reads TierPlan's own install (selfupdate.Service).
type Install interface {
	Install(ctx context.Context) selfupdate.Install
	Preflight(ctx context.Context) selfupdate.Preflight
}

// Rollout is the update of the proxies and agents that follows the server's own: the store of the rollouts, which the
// record of the update writes it with, and the planner that makes its list.
type Rollout interface {
	outcome.Rollout
	// Running says that a rollout is at the server stage or running, so that no other update can begin.
	Running(ctx context.Context) (bool, error)
	// Plan is the list of what an update from one version to another covers, each with its v. It only reads, it does not
	// wait long for a host, and what a host did not answer is in the list as unreachable.
	Plan(ctx context.Context, from, to string) ([]rollout.Row, error)
}

// Options are what a Driver works with. Every field is needed but Git, Rollout, Clock, Log and the two limits.
type Options struct {
	Install  Install
	Releases Releases
	Gate     Gate
	Jobs     Jobs
	Git      Git
	// Rollout is what follows the server's update. Nil means that nothing does.
	Rollout Rollout
	// Store, Audit and JobStore are what the update is recorded with.
	Store    *store.Store
	Audit    *audit.Writer
	JobStore *jobstore.Store
	// DataDir is the data directory, SocketPath the Docker socket of the server's own host, SelfID the ID of the
	// container the server runs in and RunningVersion the server's version, with its v.
	DataDir        string
	SocketPath     string
	SelfID         string
	RunningVersion string
	// DatabaseSize is the size of the database with its write-ahead log (store.Store.DiskSize).
	DatabaseSize func() (int64, error)
	// Restart asks the running server to close, to call drive and then to start again or to end, as drive's answer
	// says. It is false when another restart was asked for first.
	Restart func(drive func(context.Context) error) bool
	// Clock dates the update and counts the waits of Drive. Nil means the wall clock.
	Clock stackops.Clock
	// Log receives what the update does. Nil means slog.Default().
	Log *slog.Logger
	// DrainLimit and ClaimLimit are the constants of the same names when zero.
	DrainLimit, ClaimLimit time.Duration
}

// Driver runs one update at most: once a Start has succeeded, every later one is refused.
type Driver struct {
	o      Options
	folder *exchange.Folder
	clock  stackops.Clock
	log    *slog.Logger

	// busy is set while a start runs, and for good once one has succeeded.
	busy atomic.Bool

	// downloads is held while a download is started.
	downloads sync.Mutex
	// mu guards plan.
	mu sync.Mutex
	// plan is what Start recorded, for Drive.
	plan *selfupdatewire.Plan

	// link makes the hard link of the check of the data volume.
	link func(oldname, newname string) error
	// noteClock dates and renews the note that the server is alive while Drive runs. It is the wall clock and not
	// Options.Clock, since `tierplan healthcheck`, a process of its own, holds the note against the wall clock. Only a test
	// replaces it.
	noteClock quiesce.Clock
	// beforeSnapshot, beforePlan and beforeWithdraw, when set by a test, run before the snapshot, between the snapshot
	// and the plan, and before the update is taken back from the helper.
	beforeSnapshot, beforePlan, beforeWithdraw func()
}

// New makes a Driver. It makes no request and writes nothing.
func New(o Options) *Driver {
	if o.DrainLimit <= 0 {
		o.DrainLimit = DrainLimit
	}
	if o.ClaimLimit <= 0 {
		o.ClaimLimit = ClaimLimit
	}
	d := &Driver{
		o: o, folder: exchange.Open(o.DataDir), clock: o.Clock, log: o.Log, link: os.Link, noteClock: stackops.RealClock(),
	}
	if d.clock == nil {
		d.clock = stackops.RealClock()
	}
	if d.log == nil {
		d.log = slog.Default()
	}
	return d
}

func (d *Driver) records() outcome.Deps {
	return outcome.Deps{
		Store: d.o.Store, Audit: d.o.Audit, Jobs: d.o.JobStore, Folder: d.folder,
		Now: d.clock.Now, Log: d.log, Rollout: d.o.Rollout,
	}
}

// Code says why a start was refused.
type Code string

// ErrRecorded marks a failed Start that had recorded the update already, with update.started in the audit log. Any other
// failed Start left no row there.
var ErrRecorded = errors.New("the start of the update is recorded")

// The refusals, a closed list. The page words them.
const (
	// CodeShapeUnsupported is that TierPlan cannot update this kind of install in one click.
	CodeShapeUnsupported Code = "shape_unsupported"
	// CodeInstallUnreadable is that the engine did not give what says how TierPlan is installed. The next try can
	// succeed, so it is not told as a kind of install.
	CodeInstallUnreadable Code = "install_unreadable"
	// CodeOfferChanged is that what was confirmed is not what is offered now.
	CodeOfferChanged Code = "offer_changed"
	// CodeImageSettingsUnreadable is that the engine does not give the settings of the running image, without which
	// what the person chose cannot be told from what the image gave.
	CodeImageSettingsUnreadable Code = "image_settings_unreadable"
	// CodeDataVolumeUnsupported is that the data volume cannot do what the files of the update need.
	CodeDataVolumeUnsupported Code = "data_volume_unsupported"
	// CodeReleaseNotVerified is that the offered image could not be shown to be signed as that release.
	CodeReleaseNotVerified Code = "release_not_verified"
	// CodeBusy is that a request or a git check did not end in time.
	CodeBusy Code = "busy"
	// CodeNotReady is that a readiness check did not pass.
	CodeNotReady Code = "not_ready"
	// CodeUpdateInProgress is that an update runs already.
	CodeUpdateInProgress Code = "update_in_progress"
	// CodeRolloutRunning is that an update of the proxies and agents is still running.
	CodeRolloutRunning Code = "rollout_running"
)

// Refusal is a start that was refused. Nothing was changed.
type Refusal struct {
	Code Code
	// Checks are the readiness checks, for CodeNotReady.
	Checks []selfupdate.Check
}

func (r *Refusal) Error() string { return "the update of TierPlan was refused: " + string(r.Code) }

func refuse(c Code) error { return &Refusal{Code: c} }

// Confirmation is what a person confirms: the offered version with its digest, so that a start never moves to
// something other than the page showed. It is empty when nothing is offered.
func Confirmation(target release.Target) string {
	if target.Version == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("tierplan/update-confirmation\x00" + target.Version + "\x00" + target.Digest))
	return "update-" + hex.EncodeToString(sum[:])
}
