// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/helper"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	// engineLimit bounds the reads of the engine of one start, and evidenceLimit the check of the signatures.
	engineLimit   = time.Minute
	evidenceLimit = time.Minute
	// oldWatch is how long the helper watches the old server after it has put it back, and pageMargin what a page
	// waits on top of the limits of the plan, for the stop, the swap and the closing and starting of the servers.
	oldWatch   = 3 * time.Minute
	pageMargin = 5 * time.Minute
	// giveUpMost is the longest a page waits.
	giveUpMost = 45 * time.Minute
	// leastStop is the least the helper gives the old server to stop.
	leastStop = time.Minute
)

// Request is one start of an update. It names no version and no image: what runs is what is offered.
type Request struct {
	// Actor is the person who asked.
	Actor selfupdatewire.Actor
	// Confirmation is what Confirmation gave for the offer the person saw.
	Confirmation string
	// IP and UserAgent are the client's, for the audit row of the start.
	IP, UserAgent string
	// Own is how many requests that change something carry this start: 1 for a route, 0 for a call of its own.
	Own int
}

// Started is an update that has begun.
type Started struct {
	UpdateID, JobID string
	// GiveUpAfter is how long the page may wait for the update to end.
	GiveUpAfter time.Duration
}

// Start starts the update to what is offered, or refuses and changes nothing. A refusal is a *Refusal; any other error
// is a start that failed, which left nothing held either, and is ErrRecorded when it came after the update was recorded. A start that succeeds has recorded the update and asked the
// server to close: every change stays held from here on, and Drive does the rest. Start writes no audit row for a
// refusal; the caller does.
//
// What can be told without holding anything is asked first, and the list of what follows the server's update is made
// then, so that a host that is slow does not prolong the pause. Then, in this order: changes are held, the requests in
// flight end, the checks of the git repositories end, job starts are held, the readiness checks are made again, the
// update is recorded and the restart is asked for (D-54).
func (d *Driver) Start(ctx context.Context, req Request) (Started, error) {
	started, err := d.start(ctx, req)
	var refused *Refusal
	if errors.As(err, &refused) {
		d.log.Info("an update of TierPlan was refused", "code", string(refused.Code), "actor", req.Actor.Name)
	}
	return started, err
}

func (d *Driver) start(ctx context.Context, req Request) (Started, error) {
	if !d.busy.CompareAndSwap(false, true) {
		return Started{}, refuse(CodeUpdateInProgress)
	}
	done := false
	defer func() {
		if !done {
			d.busy.Store(false)
		}
	}()
	// A gate that is closed already is another's: a server that is starting, which this start must not open.
	if d.o.Gate.Held() {
		return Started{}, refuse(CodeUpdateInProgress)
	}
	if unfinished, err := exchange.Unfinished(d.o.DataDir); unfinished {
		if err != nil {
			d.log.Warn("cannot tell whether an update of TierPlan is unfinished, so none is started", "error", err)
		}
		return Started{}, refuse(CodeUpdateInProgress)
	}
	plan, err := d.prepare(ctx, req)
	if err != nil {
		return Started{}, err
	}
	var rows []rollout.Row
	if d.o.Rollout != nil {
		if rows, err = d.o.Rollout.Plan(ctx, plan.From.Version, plan.To.Version); err != nil {
			return Started{}, fmt.Errorf("list what the update covers: %w", err)
		}
	}

	d.o.Gate.Begin()
	defer func() {
		if !done {
			d.o.Jobs.ReleaseStarts()
			d.o.Gate.Lift()
		}
	}()
	if err := d.quiet(ctx, req.Own); err != nil {
		return Started{}, err
	}
	d.o.Jobs.HoldStarts()
	if err := d.checkAgain(ctx, req, &plan); err != nil {
		return Started{}, err
	}

	now := d.clock.Now().UTC()
	plan.Actor = req.Actor
	if err := d.identify(&plan, now); err != nil {
		return Started{}, err
	}
	record := outcome.Start{
		UpdateID: plan.UpdateID, JobID: plan.JobID, Actor: req.Actor, From: plan.From, To: plan.To, StartedAt: now,
		IP: req.IP, UserAgent: req.UserAgent, Service: plan.Server.Service != nil,
	}
	if d.o.Rollout != nil {
		job, err := uuid.NewV7()
		if err != nil {
			return Started{}, err
		}
		record.Rows, record.RolloutJobID = &rows, job.String()
	}
	records := d.records()
	if err := outcome.Begin(ctx, records, record); err != nil {
		// The record refuses too: a rollout that began to run after the last question is found here, with nothing written.
		if errors.Is(err, rollout.ErrRunning) {
			return Started{}, refuse(CodeRolloutRunning)
		}
		return Started{}, err
	}
	d.mu.Lock()
	d.plan = &plan
	d.mu.Unlock()
	if !d.o.Restart(d.Drive) {
		d.mu.Lock()
		d.plan = nil
		d.mu.Unlock()
		// The update is recorded, so its end is recorded too: the folder of an earlier one goes first.
		err := d.folder.Clear()
		if err == nil {
			err = outcome.SettleUnfinished(context.WithoutCancel(ctx), records)
		}
		return Started{}, errors.Join(errors.New("another restart of TierPlan was asked for first, so no update follows"), ErrRecorded, err)
	}
	done = true
	d.log.Info("an update of TierPlan begins; the server closes", "update", plan.UpdateID,
		"from", plan.From.Version, "to", plan.To.Version, "actor", req.Actor.Name)
	return Started{UpdateID: plan.UpdateID, JobID: plan.JobID, GiveUpAfter: giveUpAfter(plan, d.o.ClaimLimit)}, nil
}

// Pending is the plan of the update that this driver has begun. Drive writes the plan's file only after the server has
// closed, so until then this is all that says an update runs.
func (d *Driver) Pending() (selfupdatewire.Plan, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.plan == nil {
		return selfupdatewire.Plan{}, false
	}
	return *d.plan, true
}

// prepare asks everything that can be asked while nothing is held, and returns what of the plan is known then: the
// install and the server's own container, the offer, the old image, the data volume and the signature.
func (d *Driver) prepare(ctx context.Context, req Request) (selfupdatewire.Plan, error) {
	var none selfupdatewire.Plan
	in := d.o.Install.Install(ctx)
	if err := supported(in); err != nil {
		return none, err
	}
	if err := d.noneRunning(ctx); err != nil {
		return none, err
	}
	target, err := d.confirmed(ctx, req)
	if err != nil {
		return none, err
	}
	plan, err := d.readServer(ctx, in.Shape)
	if err != nil {
		return none, err
	}
	plan.To = selfupdatewire.Release{Version: target.Version, Image: target.Image(), Digest: target.Digest}
	size, err := d.o.DatabaseSize()
	if err != nil {
		return none, fmt.Errorf("read the size of the database: %w", err)
	}
	plan.DatabaseBytes = size
	if err := d.tryHardLink(); err != nil {
		d.log.Warn("the data volume cannot make a hard link, which the files of an update need", "data_dir", d.o.DataDir, "error", err)
		return none, refuse(CodeDataVolumeUnsupported)
	}
	if err := d.verify(ctx, target); err != nil {
		d.log.Warn("the offered image could not be shown to be signed as that release", "version", target.Version,
			"digest", target.Digest, "error", err)
		return none, refuse(CodeReleaseNotVerified)
	}
	return plan, nil
}

// noneRunning refuses a start while an update of the proxies and agents runs, which a second one would mix a third
// version into (D-45).
func (d *Driver) noneRunning(ctx context.Context) error {
	if d.o.Rollout == nil {
		return nil
	}
	running, err := d.o.Rollout.Running(ctx)
	switch {
	case err != nil:
		return fmt.Errorf("read whether an update of the proxies and agents runs: %w", err)
	case running:
		return refuse(CodeRolloutRunning)
	}
	return nil
}

// confirmed is what is offered, when it is what the person confirmed.
func (d *Driver) confirmed(ctx context.Context, req Request) (release.Target, error) {
	target, err := d.o.Releases.Target(ctx)
	if err != nil {
		return release.Target{}, fmt.Errorf("read the release to move to: %w", err)
	}
	if target.None != "" || target.Version == "" || req.Confirmation != Confirmation(target) {
		return release.Target{}, refuse(CodeOfferChanged)
	}
	return target, nil
}

// readServer is the part of the plan that the server's own container, its image and, for a task of a swarm service, the
// service say, read while it runs: a stopped container no longer shows the MAC address somebody chose (D-60).
func (d *Driver) readServer(ctx context.Context, shape selfupdate.Shape) (selfupdatewire.Plan, error) {
	var plan selfupdatewire.Plan
	ctx, cancel := context.WithTimeout(ctx, engineLimit)
	defer cancel()
	cli, err := d.dial()
	if err != nil {
		return plan, err
	}
	defer func() { _ = cli.Close() }()
	self, _, err := cli.SelfInspect(ctx, d.o.SelfID)
	if err != nil {
		return plan, err
	}
	if self.Config == nil || self.HostConfig == nil || self.Image == "" {
		return plan, errors.New("the engine does not describe TierPlan's own container")
	}

	// The helper needs the settings of the old image to tell what the person chose from what the image gave (D-27).
	image, raw, err := cli.ImageDetail(ctx, self.Image)
	if err == nil {
		var doc struct {
			Config *container.Config `json:"Config"`
		}
		err = json.Unmarshal(raw, &doc)
		if err == nil && doc.Config == nil {
			err = errors.New("the engine gives no configuration of the image")
		}
	}
	if err != nil {
		d.log.Warn("the settings of the running image cannot be read", "image", self.Image, "error", err)
		return plan, refuse(CodeImageSettingsUnreadable)
	}

	plan.From = selfupdatewire.Release{
		Version: d.o.RunningVersion, Image: self.Config.Image, ImageID: self.Image, Digest: d.oldDigest(self.Image, image.RepoDigests),
	}
	dataDir, err := filepath.EvalSymlinks(d.o.DataDir)
	if err != nil {
		return plan, fmt.Errorf("follow the links of the data directory: %w", err)
	}
	stop := 0
	if self.Config.StopTimeout != nil {
		stop = *self.Config.StopTimeout
	}
	plan.Server = selfupdatewire.Server{
		ContainerID: self.ID, Name: strings.TrimPrefix(self.Name, "/"),
		RestartPolicy: selfupdatewire.RestartPolicy{
			Name: string(self.HostConfig.RestartPolicy.Name), MaximumRetryCount: self.HostConfig.RestartPolicy.MaximumRetryCount,
		},
		StopTimeoutSeconds: stop, DataDir: dataDir, SocketPath: d.o.SocketPath, Networks: networks(self),
	}
	if shape == selfupdate.SwarmStack || shape == selfupdate.SwarmService {
		if plan.Server.Service, err = readService(ctx, cli, self, dataDir); err != nil {
			return plan, fmt.Errorf("read TierPlan's own service: %w", err)
		}
	}
	return plan, nil
}

// serviceIDLabel is the label swarm puts on a task's container with the ID of its service.
const serviceIDLabel = "com.docker.swarm.service.id"

// readService is what the plan says of the swarm service whose task the server's container self is. Of the service's
// spec it takes the image, the update settings, the replica count, the name and the fingerprint, and no value besides.
func readService(ctx context.Context, cli *dockerx.Client, self container.InspectResponse, dataDir string) (*selfupdatewire.Service, error) {
	id := self.Config.Labels[serviceIDLabel]
	if id == "" {
		return nil, errors.New("the container does not name its service")
	}
	detail, raw, err := cli.ServiceInspect(ctx, id)
	if err != nil {
		return nil, err
	}
	// Of the spec the plan gets the update settings and a fingerprint, which is made of no value of it (D-06).
	var doc struct{ Spec json.RawMessage }
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("read the service: %w", err)
	}
	settings, err := svcspec.Settings(doc.Spec)
	if err != nil {
		return nil, err
	}
	fingerprint, err := svcspec.Fingerprint(doc.Spec)
	if err != nil {
		return nil, fmt.Errorf("make the fingerprint of the service's spec: %w", err)
	}
	host, err := cli.SelfHost(ctx)
	if err != nil {
		return nil, err
	}
	data, ok := selfupdate.DocumentDataMount(self, dataDir)
	if !ok || host.NodeID == "" {
		return nil, errors.New("the engine does not say where the data is")
	}
	source := data.Name
	if source == "" {
		source = data.Source
	}
	return &selfupdatewire.Service{
		ID: detail.ID, Name: detail.Name, NodeID: host.NodeID, Image: detail.Image, Replicas: detail.Replicas, DataSource: source,
		UpdateSettings: settings, Fingerprint: fingerprint,
	}, nil
}

// serverDigest is the digest under which the engine holds an image of TierPlan's server, empty for one that was built
// or loaded on the host. The engine names it repo@digest, and Engine 29 repo:tag@digest for one that swarm pulled.
func serverDigest(repoDigests []string) string {
	for _, ref := range repoDigests {
		named, err := reference.ParseNormalizedNamed(ref)
		if err != nil || named.Name() != release.ServerRepository {
			continue
		}
		if digested, ok := named.(reference.Digested); ok {
			return digested.Digest().String()
		}
	}
	return ""
}

// networks are the server's networks in the order of their names, each with the MAC address somebody chose for it.
func networks(self container.InspectResponse) []selfupdatewire.Network {
	if self.NetworkSettings == nil {
		return nil
	}
	macs := updates.ChosenMACs(self)
	var names []string
	for name := range self.NetworkSettings.Networks {
		names = append(names, name)
	}
	slices.Sort(names)
	var out []selfupdatewire.Network
	for _, name := range names {
		out = append(out, selfupdatewire.Network{Name: name, MacAddress: macs[name]})
	}
	return out
}

func (d *Driver) dial() (*dockerx.Client, error) {
	cli, err := dockerx.New(engine.LocalSocketTransport{Path: d.o.SocketPath})
	if err != nil {
		return nil, fmt.Errorf("ask the local engine: %w", err)
	}
	return cli, nil
}

// tryHardLink makes and removes one hard link in the folder of the update: the claim and the first result are written
// with one, so that only one of the two sides can write them.
func (d *Driver) tryHardLink() error {
	dir := filepath.Dir(d.folder.Path(selfupdatewire.PlanFile))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".link-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }()
	if err := f.Close(); err != nil {
		return err
	}
	linked := name + ".linked"
	defer func() { _ = os.Remove(linked) }()
	return d.link(name, linked)
}

// verify checks the signature of the offered image again (D-08), as the download did.
func (d *Driver) verify(ctx context.Context, target release.Target) error {
	if !target.Verified || target.Digest == "" {
		return errors.New("the release is not stored as verified")
	}
	_, err := d.evidence(ctx, target)
	return err
}

// quiet waits, within one limit, for the requests that change something, but for the own ones that carry this start,
// and then for the checks of the git repositories.
func (d *Driver) quiet(ctx context.Context, own int) error {
	limited, cancel := context.WithTimeout(ctx, d.o.DrainLimit)
	defer cancel()
	err := d.o.Gate.Drain(limited, own)
	if err == nil && d.o.Git != nil {
		err = d.o.Git.Quiet(limited)
	}
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return refuse(CodeBusy)
}

// checkAgain makes the readiness checks with everything held, so that what they say stays true, and reads the offer and
// the new image once more.
func (d *Driver) checkAgain(ctx context.Context, req Request, plan *selfupdatewire.Plan) error {
	ready := d.o.Install.Preflight(ctx)
	if !ready.Ready() {
		return &Refusal{Code: CodeNotReady, Checks: ready.Checks}
	}
	// Again with changes held: Try again may have set a halted one running since the first question.
	if err := d.noneRunning(ctx); err != nil {
		return err
	}
	target, err := d.confirmed(ctx, req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, engineLimit)
	defer cancel()
	cli, err := d.dial()
	if err != nil {
		return err
	}
	defer func() { _ = cli.Close() }()
	image, err := cli.SelfImage(ctx, target.Pinned())
	if err != nil {
		return fmt.Errorf("read the image of the release: %w", err)
	}
	if !slices.Contains(image.RepoDigests, target.Pinned()) {
		return errors.New("the engine does not hold the image of the release under its verified digest")
	}
	plan.To.ImageID = image.ID
	return nil
}

// identify gives the plan the update's own names and limits.
func (d *Driver) identify(plan *selfupdatewire.Plan, now time.Time) error {
	update, err := uuid.NewV7()
	if err != nil {
		return err
	}
	job, err := uuid.NewV7()
	if err != nil {
		return err
	}
	plan.V, plan.UpdateID, plan.JobID, plan.CreatedAt = selfupdatewire.Version, update.String(), job.String(), now
	plan.Snapshot = backup.PreUpdateName(d.o.RunningVersion, now)
	plan.ReadyLimitSeconds = int(helper.ReadyLimit(plan.DatabaseBytes) / time.Second)
	plan.SoakSeconds = int(helper.Soak / time.Second)
	return nil
}

// giveUpAfter is how long the page may wait for the update of plan to end: the limits of the plan one after another,
// the claim and the watch of an old server that is put back included, with a margin.
func giveUpAfter(plan selfupdatewire.Plan, claim time.Duration) time.Duration {
	seconds := func(n int) time.Duration { return time.Duration(n) * time.Second }
	stop := max(leastStop, seconds(plan.Server.StopTimeoutSeconds))
	return min(giveUpMost, claim+stop+seconds(plan.ReadyLimitSeconds)+seconds(plan.SoakSeconds)+oldWatch+pageMargin)
}
