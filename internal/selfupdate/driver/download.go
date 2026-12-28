// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package driver

// The download gets the image of the release on offer onto the host while everything runs, so that what is slow and
// what depends on the network is done before an update starts (D-07). It verifies the signature, keeps it with the
// image that runs now, and pulls by the verified digest. It makes, changes, stops and starts no container.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/faults"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	// DownloadJobKind is the kind of the job that downloads the image of the release on offer. The job is of the whole
	// instance and has one item, whose ID is the version that is downloaded.
	DownloadJobKind = "self_update_download"

	// ResultPhase is the key of the result of the job's one item that says what is under way, PhaseSignature or
	// PhaseDownload.
	ResultPhase    = "phase"
	PhaseSignature = "signature"
	PhaseDownload  = "download"

	// PullLimit bounds the pull of the image, as long as one of the other pulls may take.
	PullLimit = 30 * time.Minute

	// downloadAuditLimit bounds the audit row of a download, which is written however the download ends.
	downloadAuditLimit = 5 * time.Second
	// cancelLimit is how long CancelDownload waits for a cancelled download to end.
	cancelLimit = 5 * time.Second
)

// The codes of a failed download. The others are those of a pull (dockerx) and CodeOfferChanged.
const (
	DownloadNotVerified          = "not_verified"
	DownloadSignatureUnavailable = "signature_unavailable"
	DownloadNoSpace              = "no_space"
	DownloadEngineUnreachable    = "engine_unreachable"
)

// downloadMessages are the sentences of the codes a pull does not have, and of those a download words its own way.
// Like the pull's they are built from the code alone, so nothing an engine or a registry said reaches a browser.
var downloadMessages = map[string]string{
	DownloadNotVerified:          "The image could not be shown to be signed as that release.",
	DownloadSignatureUnavailable: "The signature of the release could not be read from the registry.",
	DownloadNoSpace:              "The host doesn't have enough free space for the image.",
	DownloadEngineUnreachable:    "Docker didn't answer.",
	string(CodeOfferChanged):     "Another release is offered now.",
	dockerx.PullCodeCancelled:    "The download was cancelled.",
	dockerx.PullCodeFailed:       "The download failed. The server log has the error.",
}

// The codes of a download that ended well, as the audit row of a pull words them.
const (
	downloadPulled   = "pulled"
	downloadUpToDate = "up_to_date"
)

// DownloadRequest is one request for a download. It names no version and no image: what is downloaded is what is
// offered.
type DownloadRequest struct {
	// Actor is the person who asked.
	Actor selfupdatewire.Actor
	// IP and UserAgent are the client's, for the audit row.
	IP, UserAgent string
}

// Downloaded is the running or the last download of the release on offer.
type Downloaded struct {
	JobID, Version, State string
}

// Download starts the job that downloads the image of the release on offer and returns its ID. While one runs, that
// one is returned and nothing is started. A refusal is a *Refusal: shape_unsupported, install_unreadable,
// offer_changed when nothing is on offer, or update_in_progress. ctx carries what the hub is told of the request (jobs.WithRequest).
func (d *Driver) Download(ctx context.Context, req DownloadRequest) (string, error) {
	id, started, err := d.startDownload(ctx, req)
	var refused *Refusal
	if errors.As(err, &refused) {
		d.log.Info("a download for an update of TierPlan was refused", "code", string(refused.Code), "actor", req.Actor.Name)
	}
	if err != nil {
		return "", err
	}
	// So that whoever reads the job from now on is told what is under way.
	select {
	case <-started:
	case <-ctx.Done():
	}
	return id, nil
}

// startDownload is Download without the wait: started is closed once the job says what it is doing.
func (d *Driver) startDownload(ctx context.Context, req DownloadRequest) (string, <-chan struct{}, error) {
	if d.busy.Load() || d.o.Gate.Held() {
		return "", nil, refuse(CodeUpdateInProgress)
	}
	if unfinished, err := exchange.Unfinished(d.o.DataDir); unfinished {
		if err != nil {
			d.log.Warn("cannot tell whether an update of TierPlan is unfinished, so nothing is downloaded", "error", err)
		}
		return "", nil, refuse(CodeUpdateInProgress)
	}
	// One at a time: who asks while a download is being started is given it.
	d.downloads.Lock()
	defer d.downloads.Unlock()
	started := make(chan struct{})
	running := d.o.Jobs.List(func(j jobs.Job) bool { return j.Kind == DownloadJobKind && !j.Finished() })
	if len(running) > 0 {
		close(started)
		return running[0].ID, started, nil
	}
	if err := supported(d.o.Install.Install(ctx)); err != nil {
		return "", nil, err
	}
	target, err := d.o.Releases.Target(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("read the release to move to: %w", err)
	}
	if target.None != "" || target.Version == "" {
		return "", nil, refuse(CodeOfferChanged)
	}
	spec := jobs.Spec{
		Kind: DownloadJobKind, Owner: string(audit.ActorUser) + ":" + req.Actor.ID,
		Meta:  map[string]string{"version": target.Version, "digest": target.Digest, "ref": ImageRef(target)},
		Items: []jobs.ItemSpec{{ID: target.Version, Label: "TierPlan " + strings.TrimPrefix(target.Version, "v")}},
	}
	job, err := d.o.Jobs.StartFor(ctx, spec, func(ctx context.Context, r *jobs.Reporter) {
		ready := sync.OnceFunc(func() { close(started) })
		defer ready()
		phase(r, target.Version, PhaseSignature)
		ready()
		code, err := d.download(ctx, r, target)
		d.endDownload(ctx, r, req, target, code, err)
	})
	if errors.Is(err, jobs.ErrHeld) {
		return "", nil, refuse(CodeUpdateInProgress)
	}
	if err != nil {
		return "", nil, err
	}
	d.log.Info("the download of a release of TierPlan begins", "version", target.Version, "job", job.ID, "actor", req.Actor.Name)
	return job.ID, started, nil
}

// supported is nil for an install that TierPlan updates in one click, and the refusal of any other. What could not be
// read is told apart from what is not supported; a socket that is refused stays refused, so it is the latter. A test
// build takes every shape that is capable of it (faults.EveryShape).
func supported(in selfupdate.Install) error {
	switch {
	case in.Capability.Verdict == selfupdate.Yes && (in.Shape == selfupdate.DockerRun || faults.EveryShape):
		return nil
	case in.Shape == selfupdate.Unreadable && in.Reason != selfupdate.SocketRefused,
		in.Shape == selfupdate.DockerRun && in.Capability.Verdict == selfupdate.Unknown:
		return refuse(CodeInstallUnreadable)
	default:
		return refuse(CodeShapeUnsupported)
	}
}

// ImageRef names the image of target by its version and digest, as the audit rows of a download do. Target.Image is
// empty for a release that is not stored as verified, which is refused, and its row still names it.
func ImageRef(target release.Target) string {
	return release.ServerRepository + ":" + strings.TrimPrefix(target.Version, "v") + "@" + target.Digest
}

func phase(r *jobs.Reporter, itemID, p string) {
	r.Update(itemID, func(it *jobs.Item) {
		it.State = jobs.ItemRunning
		it.Result[ResultPhase] = p
	})
}

// download does the work of the job: it returns downloadPulled or downloadUpToDate with no error, or the code of what
// went wrong with its cause.
func (d *Driver) download(ctx context.Context, r *jobs.Reporter, target release.Target) (string, error) {
	if !target.Verified || target.Digest == "" {
		return DownloadNotVerified, errors.New("the release is not stored as verified")
	}
	bundles, err := d.evidence(ctx, target)
	switch {
	case errors.Is(err, release.ErrUnverified):
		return DownloadNotVerified, err
	case err != nil:
		return DownloadSignatureUnavailable, err
	}
	if code, err := d.stillOffered(ctx, target); err != nil {
		return code, err
	}

	cli, err := d.dial()
	if err != nil {
		return DownloadEngineUnreachable, err
	}
	defer func() { _ = cli.Close() }()
	running, err := d.runningImage(ctx, cli)
	if err != nil {
		return DownloadEngineUnreachable, err
	}
	// Before anything is pulled: the pull can move the tag of the running image, and an engine can then drop its digest.
	if err := d.folder.SaveSignatures(target.Version, target.Digest, bundles, running); err != nil {
		return writeFailure(err), err
	}
	there, err := holds(ctx, cli, target)
	switch {
	case dockerx.IsConnectionFailed(err):
		return DownloadEngineUnreachable, err
	case there:
		return downloadUpToDate, nil
	}

	phase(r, target.Version, PhaseDownload)
	pull, cancel := context.WithTimeout(ctx, PullLimit)
	defer cancel()
	layers := map[string]int{}
	_, err = cli.ImagePull(pull, target.Image(), dockerx.PullOptions{}, func(ev dockerx.PullEvent) {
		r.Update(target.Version, func(it *jobs.Item) { stackops.ApplyPullEvent(it, layers, ev) })
	})
	if err != nil {
		return pullFailure(pull, err), err
	}
	there, err = holds(ctx, cli, target)
	switch {
	case dockerx.IsConnectionFailed(err):
		return DownloadEngineUnreachable, err
	case !there:
		return dockerx.PullCodeFailed, errors.Join(errors.New("the engine does not hold the image under its digest after the pull"), err)
	}
	return downloadPulled, nil
}

// stillOffered asks again what is offered, so that nothing is kept or pulled of a release that no longer is.
func (d *Driver) stillOffered(ctx context.Context, target release.Target) (string, error) {
	now, err := d.o.Releases.Target(ctx)
	if err != nil {
		return dockerx.PullCodeFailed, fmt.Errorf("read the release to move to: %w", err)
	}
	if now.None != "" || now.Version != target.Version || now.Digest != target.Digest {
		return string(CodeOfferChanged), errors.New("another release is offered now")
	}
	return "", nil
}

// runningImage is the image of the server's own container, with its digest: the one the engine gives, or the one an
// earlier download recorded.
func (d *Driver) runningImage(ctx context.Context, cli *dockerx.Client) (exchange.RunningImage, error) {
	ctx, cancel := context.WithTimeout(ctx, engineLimit)
	defer cancel()
	self, _, err := cli.SelfInspect(ctx, d.o.SelfID)
	if err != nil {
		return exchange.RunningImage{}, err
	}
	image, _, err := cli.ImageDetail(ctx, self.Image)
	if err != nil {
		return exchange.RunningImage{}, err
	}
	return exchange.RunningImage{ID: self.Image, Digest: d.oldDigest(self.Image, image.RepoDigests)}, nil
}

// oldDigest is the digest of the running image imageID: the engine's, or without one the recorded one.
func (d *Driver) oldDigest(imageID string, repoDigests []string) string {
	return cmp.Or(serverDigest(repoDigests), d.folder.RunningDigest(imageID))
}

// holds says whether the engine holds the image of target under its digest.
func holds(ctx context.Context, cli *dockerx.Client, target release.Target) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, engineLimit)
	defer cancel()
	image, err := cli.SelfImage(ctx, target.Pinned())
	if err != nil {
		return false, err
	}
	return slices.Contains(image.RepoDigests, target.Pinned()), nil
}

// pullFailure is the code of a failed pull: that of the project's pull code, and two it has none for.
func pullFailure(ctx context.Context, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return dockerx.PullCodeFailed
	case dockerx.IsConnectionFailed(err):
		return DownloadEngineUnreachable
	}
	if code := writeFailure(err); code == DownloadNoSpace {
		return code
	}
	return stackops.PullErrorCode(err)
}

// writeFailure is the code of a write that failed, on the host or in the data directory.
func writeFailure(err error) string {
	if strings.Contains(strings.ToLower(err.Error()), "no space left on device") {
		return DownloadNoSpace
	}
	return dockerx.PullCodeFailed
}

// endDownload writes the audit row and ends the item. cause goes to the log only.
func (d *Driver) endDownload(ctx context.Context, r *jobs.Reporter, req DownloadRequest, target release.Target, code string, cause error) {
	state, result, reason := jobs.ItemDone, audit.ResultSuccess, ""
	itemCode, message := "", ""
	if cause != nil {
		state, result = jobs.ItemFailed, audit.ResultFailure
		if ctx.Err() != nil {
			// Cancelled, or the server stops, which the hub words as interrupted.
			state, code = jobs.ItemCancelled, dockerx.PullCodeCancelled
			if jobs.Closing(ctx) {
				code = jobs.CodeInterrupted
			}
		} else {
			d.log.Warn("the download of a release of TierPlan failed", "version", target.Version, "code", code, "error", cause)
		}
		reason, itemCode = code, code
		message = cmp.Or(downloadMessages[code], stackops.PullMessages[code])
	}

	audited, cancel := context.WithTimeout(context.WithoutCancel(ctx), downloadAuditLimit)
	defer cancel()
	ref := ImageRef(target)
	if err := d.o.Audit.Record(audited, audit.Entry{
		Actor:  audit.Actor{Type: audit.ActorUser, ID: req.Actor.ID, Name: req.Actor.Name},
		Action: audit.ActionImagePulled, TargetType: "image", TargetID: ref, Result: result, Reason: reason,
		IP: req.IP, UserAgent: req.UserAgent,
		Details: map[string]string{"ref": ref, "digest": target.Digest, "code": code, "bulk": r.JobID()},
	}); err != nil {
		d.log.Error("could not audit a download of TierPlan", "job", r.JobID(), "error", err)
	}
	r.Finish(target.Version, state, itemCode, message, nil)
}

// CancelDownload cancels the download with that job ID and returns it as it stands, normally ended. A job of another
// kind is jobs.ErrNotFound, so this ends no other job, and one that has ended is jobs.ErrFinished.
func (d *Driver) CancelDownload(ctx context.Context, jobID string) (jobs.Job, error) {
	job, ok := d.o.Jobs.Get(jobID)
	if !ok || job.Kind != DownloadJobKind {
		return jobs.Job{}, jobs.ErrNotFound
	}
	if err := d.o.Jobs.Cancel(jobID); err != nil {
		return jobs.Job{}, err
	}
	waited, cancel := context.WithTimeout(ctx, cancelLimit)
	defer cancel()
	if ended, err := d.o.Jobs.Wait(waited, jobID); err == nil {
		return ended, nil
	}
	if now, ok := d.o.Jobs.Get(jobID); ok {
		return now, nil
	}
	return job, nil
}

// LastDownload is the running or the last download of the release on offer, and false when there is none: what the hub
// holds, and after a restart or once the hub has forgotten it, what is on record.
func (d *Driver) LastDownload(ctx context.Context) (Downloaded, bool, error) {
	target, err := d.o.Releases.Target(ctx)
	if err != nil {
		return Downloaded{}, false, fmt.Errorf("read the release to move to: %w", err)
	}
	if target.None != "" || target.Version == "" {
		return Downloaded{}, false, nil
	}
	var last jobs.Job
	for _, job := range d.o.Jobs.List(func(j jobs.Job) bool { return j.Kind == DownloadJobKind }) {
		// The IDs are UUIDv7, so the newest job has the highest one.
		if job.ID > last.ID {
			last = job
		}
	}
	if last.ID == "" {
		recorded, there, err := d.o.JobStore.Latest(ctx, DownloadJobKind)
		if err != nil {
			return Downloaded{}, false, err
		}
		if !there {
			return Downloaded{}, false, nil
		}
		last = recorded
	}
	if len(last.Items) == 0 || last.Items[0].ID != target.Version {
		return Downloaded{}, false, nil
	}
	return Downloaded{JobID: last.ID, Version: target.Version, State: last.State}, true, nil
}

// evidence is the signatures of the offered image, verified: those that were kept when it was downloaded, or, without
// them or with ones that do not verify, those of the registry.
func (d *Driver) evidence(ctx context.Context, target release.Target) ([][]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, evidenceLimit)
	defer cancel()
	if bundles, kept := d.folder.Signatures(target.Version, target.Digest); kept {
		err := d.o.Releases.VerifyEvidence(ctx, release.Evidence{Version: target.Version, Digest: target.Digest, Bundles: bundles})
		if err == nil {
			return bundles, nil
		}
		d.log.Warn("the kept signatures do not verify; asking the registry", "version", target.Version, "error", err)
	}
	e, err := d.o.Releases.FetchEvidence(ctx, target.Version, target.Digest)
	return e.Bundles, err
}
