// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"golang.org/x/mod/semver"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/internal/release"
)

// UpdateSpaceFactor is the multiple of the database, with its write-ahead log, that must be free before an update
// (D-18). One is for the snapshot that the update writes itself. Two are for the new server, whose store.Migrate asks
// for them (store.FreeSpaceFactor) and refuses to start without them, when the old server has already stopped.
const UpdateSpaceFactor = 3

// CheckID names one readiness check.
type CheckID string

// The checks (D-17).
const (
	// SocketCheck is that the server may write to the Docker socket, every kind of call an update needs included, and
	// the engine answers.
	SocketCheck CheckID = "socket"
	// SpaceCheck is that there is room for a snapshot of the database and for the new server's migration.
	SpaceCheck CheckID = "space"
	// IdleCheck is that no work is in progress that an update would interrupt.
	IdleCheck CheckID = "idle"
	// VerifiedCheck is that a release is offered and stored as verified.
	VerifiedCheck CheckID = "verified"
	// PulledCheck is that the engine holds the server image under exactly the verified digest.
	PulledCheck CheckID = "pulled"
	// SwarmCheck is that the swarm can carry an update of TierPlan's service out now (D-13).
	SwarmCheck CheckID = "swarm"
)

// CheckIDs are all the checks, in the order in which they are listed. An install has those that checksOf gives.
var CheckIDs = []CheckID{SocketCheck, SwarmCheck, SpaceCheck, IdleCheck, VerifiedCheck, PulledCheck}

// checksOf are the checks of the install in, in the order of CheckIDs. The swarm's is for a swarm service (D-13), and
// not for one on a worker, which cannot be asked about the swarm and is not updated from here anyway (D-14).
func checksOf(in Install) []CheckID {
	if (in.Shape == SwarmStack || in.Shape == SwarmService) && !onWorker(in.Capability) {
		return slices.Clone(CheckIDs)
	}
	return slices.DeleteFunc(slices.Clone(CheckIDs), func(id CheckID) bool { return id == SwarmCheck })
}

// onWorker reports whether c says that the server is on a swarm worker, which cannot be asked about the swarm or about
// a service.
func onWorker(c Capability) bool {
	return slices.ContainsFunc(c.Reasons, func(r CapabilityReason) bool { return r.Code == CodeSwarmWorker })
}

// State is how a check came out.
type State string

// The states (D-16). NotChecked is that the check could not be made, which is never Passed.
const (
	Passed     State = "passed"
	Failed     State = "failed"
	NotChecked State = "unknown"
)

// CheckReason says why a check did not pass.
type CheckReason string

// The reasons, a closed list. The caller words them.
const (
	// CheckSocketDenied is that this user may not open the socket, CheckChangesRefused that what answers on it refuses
	// a request that changes something, as a socket proxy does, and CheckSocketMissing that there is no socket.
	CheckSocketDenied   CheckReason = "socket_denied"
	CheckChangesRefused CheckReason = "changes_refused"
	CheckSocketMissing  CheckReason = "socket_missing"
	CheckNotEnoughSpace CheckReason = "not_enough_space"
	CheckBusy           CheckReason = "busy"
	CheckNotVerified    CheckReason = "not_verified"
	// CheckNoRelease is that there is no release to move to, and CheckReleaseUnreadable that whether there is one could
	// not be read.
	CheckNoRelease         CheckReason = "no_release"
	CheckReleaseUnreadable CheckReason = "release_unreadable"
	CheckNotPulled         CheckReason = "not_pulled"
	// CheckNoQuorum is that the swarm has no leader, CheckNodeNotReady and CheckNodeNotActive that swarm would not place
	// a new task on this node, CheckUpdateRunning that it is still updating the service, and CheckSpecNotRunning that
	// the server's task does not run what the service now names, so that going back would not start this server again.
	CheckNoQuorum       CheckReason = "no_quorum"
	CheckNodeNotReady   CheckReason = "node_not_ready"
	CheckNodeNotActive  CheckReason = "node_not_active"
	CheckUpdateRunning  CheckReason = "update_running"
	CheckSpecNotRunning CheckReason = "spec_not_running"
	// CheckEngineNoAnswer is that the engine did not answer as expected, and CheckUnreadable that something of the
	// server's own could not be read. The log says more.
	CheckEngineNoAnswer CheckReason = "engine_no_answer"
	CheckUnreadable     CheckReason = "unreadable"
)

// BusyKind is a kind of work in progress.
type BusyKind string

// The kinds of work in progress (D-19).
const (
	BusyJob           BusyKind = "job"
	BusyOperationLock BusyKind = "operation_lock"
	BusyRestore       BusyKind = "restore"
	BusyBackup        BusyKind = "backup"
	BusyACMEOrder     BusyKind = "acme_order"
	BusyAgentUpdate   BusyKind = "agent_update"
)

// Busy is how much of one kind of work is in progress. It has no field for the name of an environment, a stack or a
// person, and gets none: who may read this may not be allowed to see them (D-20).
type Busy struct {
	Kind  BusyKind
	Count int
}

// Check is the outcome of one check. A value that its reason does not use is empty.
type Check struct {
	ID    CheckID
	State State
	// Reason is empty for a check that passed.
	Reason CheckReason
	// Free and Needed are bytes, and Dir the data directory, of a volume without enough space.
	Free, Needed uint64
	Dir          string
	// Path is where a missing socket was looked for.
	Path string
	// Node is the swarm node on which an image that is not pulled has to be pulled, or the one that would not take the
	// new task of a swarm service. Command is the docker pull command, which there is for a verified release only.
	Node, Command string
	// Service is the swarm service that swarm is still updating, or whose spec the server does not run.
	Service string
	// Busy is what is in progress.
	Busy []Busy
}

// OfferedRelease is the release the checks are about.
type OfferedRelease struct {
	Version string
	// Skipped says that an admin passed the version over. It stays the release to move to.
	Skipped bool
}

// Preflight is what would stop an update at the moment it was read.
type Preflight struct {
	// Capability is whether this install can be updated in one click at all, so that Ready cannot disagree with a
	// refusal (D-52).
	Capability Capability
	// Shape is how TierPlan was installed, which says which checks there are.
	Shape Shape
	// Target is the release there is to move to, nil when there is none or it could not be read. NoTarget says why
	// there is none, and is empty when it could not be read.
	Target   *OfferedRelease
	NoTarget release.NoTarget
	// FileAfter is what the compose or stack file will name once the server runs Target (D-33).
	FileAfter Afterwards
	// Checks has every check of the install's shape, in the order of CheckIDs, passes included (D-16).
	Checks []Check
}

// Afterwards is what a compose or stack file will name once the server runs another version.
type Afterwards struct {
	State FileAfterState
	// Tag is the X.Y of that version without a v, which the file names or has to be changed to. It is empty for
	// AfterUnknown and AfterNone.
	Tag string
}

// afterwards is what the file of file will name once the server runs version. An install without a file has nothing to
// say, and a file that could not be read is one of which it is not known.
func afterwards(file *FileImage, version string) Afterwards {
	if file == nil {
		return Afterwards{State: AfterNone}
	}
	out := Afterwards{State: FileAfter(file.Image, version)}
	if out.State == AfterOlder || out.State == AfterStays {
		out.Tag = strings.TrimPrefix(semver.MajorMinor(version), "v")
	}
	return out
}

// Ready reports whether an update could start. It is the one place that decides (D-16): every check of the shape is
// there and passed, there is a release to move to and the install is known to be capable.
func (p Preflight) Ready() bool {
	want := checksOf(Install{Shape: p.Shape, Capability: p.Capability})
	if p.Target == nil || p.Capability.Verdict != Yes || len(p.Checks) != len(want) {
		return false
	}
	for i, c := range p.Checks {
		if c.ID != want[i] || c.State != Passed {
			return false
		}
	}
	return true
}

// Preflight answers whether an update could start now, and if not, everything that stands in the way (D-15). Every
// check is made whatever the others say. It returns no error: what could not be read is a check that is not passed.
// It changes nothing on a host: the requests it sends that are no reads are the questions of the socket check
// (helperCalls), each of something that cannot exist.
//
// An update must call Preflight again right before it starts, and not act on an answer a page was given (D-15). A
// passed answer is true for the moment it was read and for no later one. The idle check does not count a change that is
// one request to an engine, such as starting or removing a container, nor a write that lives only as long as its own
// request: no registry holds them, so whoever starts an update has to let them finish.
func (s *Service) Preflight(ctx context.Context) Preflight {
	// One time limit holds every read of the engine of this answer.
	engineCtx, cancel := context.WithTimeout(ctx, s.o.Timeout)
	defer cancel()
	in := s.identify(engineCtx)
	p := Preflight{Capability: in.Capability, Shape: in.Shape, FileAfter: Afterwards{State: AfterNone}}

	// The client makes no request until it is used.
	cli, err := dockerx.New(engine.LocalSocketTransport{Path: s.o.SocketPath})
	if err != nil {
		s.o.Log.Warn("the local engine cannot be asked", "step", "make the client", "error", err)
		cli = nil
	} else {
		defer func() { _ = cli.Close() }()
	}
	socket := s.checkSocket(engineCtx, cli, in)

	// The server's own reads have a time of their own, so that an engine that used all of the first does not hide them.
	ownCtx, cancelOwn := context.WithTimeout(ctx, s.o.Timeout)
	defer cancelOwn()
	space := s.checkSpace()

	verified := Check{ID: VerifiedCheck, State: Passed}
	pulled := Check{ID: PulledCheck}
	target, err := s.releaseTarget(ownCtx)
	switch {
	case err != nil:
		s.warnCheck(VerifiedCheck, "read the release to move to", err)
		verified.State, verified.Reason = NotChecked, CheckReleaseUnreadable
		pulled.State, pulled.Reason = NotChecked, CheckReleaseUnreadable
	case target.None != "":
		p.NoTarget = target.None
		verified.State, verified.Reason = NotChecked, CheckNoRelease
		pulled.State, pulled.Reason = NotChecked, CheckNoRelease
	default:
		p.Target = &OfferedRelease{Version: target.Version, Skipped: target.Skipped}
		if !target.Verified {
			verified.State, verified.Reason = Failed, CheckNotVerified
		}
		p.FileAfter = afterwards(in.FileImage, target.Version)
		pulled = s.checkPulled(engineCtx, cli, target, in.Node, socket.Reason == CheckSocketMissing)
	}

	// The swarm is asked after the image, so that a read of it that does not come back costs no other check its time.
	var ofSwarm []Check
	if slices.Contains(checksOf(in), SwarmCheck) {
		ofSwarm = []Check{s.checkSwarm(engineCtx, cli, in, socket.Reason == CheckSocketMissing)}
	}

	// Work is asked for last, so that what started while the engine was asked above is seen. The answer keeps the order
	// of CheckIDs.
	idleCtx, cancelIdle := context.WithTimeout(ctx, s.o.Timeout)
	defer cancelIdle()
	idle := s.checkIdle(idleCtx)

	p.Checks = append(append([]Check{socket}, ofSwarm...), space, idle, verified, pulled)
	return p
}

// warnCheck logs the step that kept a check from passing, for the pages that send an admin to the log.
func (s *Service) warnCheck(id CheckID, step string, err error) {
	s.warn("a readiness check did not pass", err, "check", id, "step", step)
}

// checkSocket asks whether this process may write to the socket and whether what answers on it lets through every kind
// of change an update of the install in makes (D-17, D-41, D-56, D-59). The mount's read-only flag is not looked at, since it does not stop
// writes to a socket.
func (s *Service) checkSocket(ctx context.Context, cli *dockerx.Client, in Install) Check {
	c := Check{ID: SocketCheck, State: NotChecked, Reason: CheckEngineNoAnswer}
	missing := Check{ID: SocketCheck, State: Failed, Reason: CheckSocketMissing, Path: s.o.SocketPath}
	if s.o.SocketPath == "" {
		return missing
	}
	// Whether this user may open the socket is asked of a dial of its own: the client's error for it wraps no
	// os.ErrPermission.
	conn, err := engine.LocalSocketTransport{Path: s.o.SocketPath}.DialContext(ctx, "", "")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.o.Log.Debug("there is no Docker socket", "socket", s.o.SocketPath)
		return missing
	case errors.Is(err, fs.ErrPermission):
		s.warnCheck(SocketCheck, "open the socket", err)
		c.State, c.Reason = Failed, CheckSocketDenied
		return c
	case err != nil:
		s.warnCheck(SocketCheck, "open the socket", err)
		return c
	}
	_ = conn.Close()
	if cli == nil {
		return c
	}

	// The worst answer counts. A refusal ends the questions at once. An answer that says neither is kept, and warned of
	// once, while the others are still asked, since one of them may be refused.
	unknown := false
	changes := helperCalls(in.Shape, onWorker(in.Capability))
	for i, call := range append(changes, helperReads(in)...) {
		err := call.ask(ctx, cli)
		step, read := "probe the socket with "+call.name, i >= len(changes)
		switch {
		case read && err == nil:
			continue
		case !read && (dockerx.IsNotFound(err) || cerrdefs.IsInvalidArgument(err)):
			// The engine read the request and found nothing to do it with: it is let through.
			continue
		case cerrdefs.IsPermissionDenied(err) || dockerx.IsMethodNotAllowed(err):
			s.warnCheck(SocketCheck, step, err)
			c.State, c.Reason = Failed, CheckChangesRefused
			return c
		case err == nil:
			// Whatever answers says that it changed something that cannot exist, so it is not to be believed.
			err = errors.New("the answer was a success")
		}
		if !unknown {
			s.warnCheck(SocketCheck, step, err)
			unknown = true
		}
		// With the time over, nothing more can be asked.
		if ctx.Err() != nil {
			break
		}
	}
	if unknown {
		return c
	}
	return Check{ID: SocketCheck, State: Passed}
}

// checkSpace asks whether the volume of the data directory has UpdateSpaceFactor times the database free (D-18).
// TIERPLAN_SKIP_PRE_MIGRATE_BACKUP changes nothing here: the snapshot of an update does not depend on it (D-23).
func (s *Service) checkSpace() Check {
	unreadable := func(step string, err error) Check {
		s.warnCheck(SpaceCheck, step, err)
		return Check{ID: SpaceCheck, State: NotChecked, Reason: CheckUnreadable}
	}
	if s.o.DatabaseSize == nil || s.o.FreeBytes == nil {
		return unreadable("measure the space", errors.New("this server has nothing to measure it with"))
	}
	// A size that comes with an error is a part of the whole, so it is not used.
	size, err := s.o.DatabaseSize()
	if err != nil {
		return unreadable("size the database", err)
	}
	free, err := s.o.FreeBytes(s.o.DataDir)
	if err != nil {
		return unreadable("measure the free space", err)
	}
	needed := uint64(max(size, 0)) * UpdateSpaceFactor
	if free < needed {
		return Check{ID: SpaceCheck, State: Failed, Reason: CheckNotEnoughSpace, Free: free, Needed: needed, Dir: s.o.DataDir}
	}
	return Check{ID: SpaceCheck, State: Passed}
}

// checkIdle asks what work is in progress (D-19).
func (s *Service) checkIdle(ctx context.Context) Check {
	busy, err := []Busy(nil), errors.New("this server has nothing that tells of work in progress")
	if s.o.Busy != nil {
		busy, err = s.o.Busy(ctx)
	}
	switch {
	case err != nil:
		s.warnCheck(IdleCheck, "ask for the work in progress", err)
		return Check{ID: IdleCheck, State: NotChecked, Reason: CheckUnreadable}
	case len(busy) > 0:
		return Check{ID: IdleCheck, State: Failed, Reason: CheckBusy, Busy: slices.Clone(busy)}
	}
	return Check{ID: IdleCheck, State: Passed}
}

// releaseTarget is the release to move to, as Options.Target says.
func (s *Service) releaseTarget(ctx context.Context) (release.Target, error) {
	if s.o.Target == nil {
		return release.Target{}, errors.New("this server has nothing that tells of releases")
	}
	return s.o.Target(ctx)
}

// checkPulled asks whether the engine holds the server image of target under exactly the verified digest (D-17.5). A
// tag alone does not count. A release that is not verified has no verified digest, so it is not looked for: its stored
// digest (Target.Pinned) proves nothing.
func (s *Service) checkPulled(ctx context.Context, cli *dockerx.Client, target release.Target, node *Node, noSocket bool) Check {
	c := Check{ID: PulledCheck, State: NotChecked}
	ref := target.Pinned()
	switch {
	case !target.Verified:
		c.Reason = CheckNotVerified
		return c
	case ref == "":
		s.warnCheck(PulledCheck, "name the image", errors.New("no digest is stored for the offered release"))
		c.Reason = CheckUnreadable
		return c
	case cli == nil || s.o.SocketPath == "":
		c.Reason = CheckEngineNoAnswer
		return c
	}
	image, err := cli.SelfImage(ctx, ref)
	switch {
	case err != nil && !dockerx.IsNotFound(err):
		// A socket that is not there is the socket check's to say, which it does without a warning.
		if !noSocket {
			s.warnCheck(PulledCheck, "inspect the image of the release", err)
		}
		c.Reason = CheckEngineNoAnswer
	case err == nil && slices.Contains(image.RepoDigests, ref):
		c.State = Passed
	default:
		c.State, c.Reason = Failed, CheckNotPulled
		if node != nil {
			c.Node = node.Name
		}
		if pinned := target.Image(); pinned != "" {
			c.Command = "docker pull " + pinned
		}
	}
	return c
}
