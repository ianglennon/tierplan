// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate/routemount"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	// leastStopTimeout is the least time the old server is given to stop (D-60).
	leastStopTimeout = 60
	// answerLimit is how long the helper asks an engine that does not answer. After it the run ends (away.go), and
	// while nothing has been touched yet the update with it.
	answerLimit = 5 * time.Minute
	// allEndpointsAPI is the API version from which a create takes every network of the container.
	allEndpointsAPI = "1.44"
)

// errNoImageConfig is that the engine has the old image and gives no configuration of it.
var errNoImageConfig = errors.New("the old image has no configuration to read")

// prepared is what the new container is made from and compared with, all of it read before the old server is touched
// (D-27).
type prepared struct {
	oldImage, newImage *container.Config
	// ref is how the new container names its image.
	ref string
	// allEndpoints says that the create takes every network.
	allEndpoints bool
}

// replace swaps the server's container for one of the new image and waits for the new server, from the step the update
// stands at. Each step looks at the engine first, so that one that was made is not made again, is written down before it
// is made, and each change goes through change (D-74). The new container is the old one with another image and without
// the host's route file mount (package routemount), or it is not started. The old one keeps it. What fails once the old
// server's restart policy is taken leads back (rollback.go).
func (r *run) replace(ctx context.Context, at standing) error {
	if r.standsAt() == "" {
		if err := r.step(ctx, selfupdatewire.StepClaim); err != nil {
			return err
		}
	}
	todo := func(s selfupdatewire.Step) bool { return reaches(s, at.next) }
	old := r.asItWas(at.old)

	var from prepared
	var cfg *container.Config
	var host *container.HostConfig
	var first *network.NetworkingConfig
	var more map[string]*network.EndpointSettings
	// leftOut says that the new container is made without the host's route file mount, which the old one has.
	var leftOut bool
	if todo(selfupdatewire.StepCompared) {
		// Room is held only while the update is still the helper's.
		if ended, err := r.Folder.EndedByOther(r.plan.UpdateID); err == nil && !ended {
			r.holdRoom()
		}
		var err error
		if from, err = r.prepare(ctx, old); err != nil {
			return r.abandon(ctx, at, err)
		}
		// The MAC addresses that somebody chose come from the plan: a container that has stopped no longer shows them (D-60).
		macs := map[string]string{}
		for _, n := range r.plan.Server.Networks {
			macs[n.Name] = n.MacAddress
		}
		var wanted container.InspectResponse
		wanted, leftOut = routemount.Without(old)
		cfg, host, first, more = updates.RecreateSpec(updates.WithMACs(wanted, macs), from.ref)
		updates.ForgetImageDefaults(cfg, from.oldImage)
		keepForCompose(cfg, old)
		if from.allEndpoints && first != nil {
			maps.Copy(first.EndpointsConfig, more)
			more = nil
		}
	}

	// The old server could not be stopped. With a new container made already, only the way back puts things in order.
	unstopped := func(step selfupdatewire.Step, err error) error {
		if at.made != nil {
			return r.rollback(ctx, failure{step: step, reason: selfupdatewire.ReasonStopFailed, cause: err})
		}
		return r.keepOld(ctx, step, err)
	}
	oldID := r.plan.Server.ContainerID

	// The old container must not be started again by the engine once it is stopped.
	if todo(selfupdatewire.StepRestartOff) {
		if err := r.step(ctx, selfupdatewire.StepRestartOff); err != nil {
			return err
		}
		err := r.insist(ctx, r.shows(oldID, hasNoPolicy), func(ctx context.Context) error {
			return r.change(ctx, callTimeout, func(ctx context.Context) error {
				return r.Engine.ContainerRestartPolicy(ctx, oldID, container.RestartPolicy{Name: container.RestartPolicyDisabled})
			})
		})
		if err != nil {
			return unstopped(selfupdatewire.StepRestartOff, err)
		}
	}

	if todo(selfupdatewire.StepStopped) {
		if err := r.step(ctx, selfupdatewire.StepStopped); err != nil {
			return unstopped(selfupdatewire.StepStopped, err)
		}
		stopped := r.shows(oldID, func(in container.InspectResponse) bool { return !running(in) })
		err := r.insist(ctx, stopped, func(ctx context.Context) error {
			return r.stopServer(ctx, oldID, max(leastStopTimeout, r.plan.Server.StopTimeoutSeconds))
		})
		if err != nil {
			return unstopped(selfupdatewire.StepStopped, err)
		}
	}

	// The old server is stopped: from here on every failure puts it back.
	back := func(step selfupdatewire.Step, reason selfupdatewire.Reason, err error) error {
		return r.rollback(ctx, failure{step: step, reason: reason, cause: err})
	}

	if todo(selfupdatewire.StepRenamed) {
		if err := r.step(ctx, selfupdatewire.StepRenamed); err != nil {
			return back(selfupdatewire.StepRenamed, selfupdatewire.ReasonCreateFailed, err)
		}
		if err := r.rename(ctx, oldID, r.markedName()); err != nil {
			return back(selfupdatewire.StepRenamed, selfupdatewire.ReasonCreateFailed, err)
		}
	}

	id := ""
	if at.made != nil {
		id = at.made.ID
	}
	if id == "" {
		if err := r.step(ctx, selfupdatewire.StepCreated); err != nil {
			return back(selfupdatewire.StepCreated, selfupdatewire.ReasonCreateFailed, err)
		}
		if leftOut {
			r.Log.Warn(routemount.Warning)
		}
		made, err := r.create(ctx, cfg, host, first)
		if err != nil {
			return back(selfupdatewire.StepCreated, selfupdatewire.ReasonCreateFailed, err)
		}
		id = made
	}
	if err := r.record(func(j *selfupdatewire.Journal) { j.NewContainerID = id }); err != nil {
		return back(selfupdatewire.StepCreated, selfupdatewire.ReasonCreateFailed, err)
	}

	if todo(selfupdatewire.StepConnected) {
		if err := r.step(ctx, selfupdatewire.StepConnected); err != nil {
			return back(selfupdatewire.StepConnected, selfupdatewire.ReasonConnectFailed, err)
		}
		for _, name := range slices.Sorted(maps.Keys(more)) {
			connected := r.shows(id, func(in container.InspectResponse) bool {
				return in.NetworkSettings != nil && in.NetworkSettings.Networks[name] != nil
			})
			err := r.insist(ctx, connected, func(ctx context.Context) error {
				return r.change(ctx, callTimeout, func(ctx context.Context) error {
					return r.Engine.NetworkConnectEndpoint(ctx, name, id, more[name])
				})
			})
			if err != nil {
				return back(selfupdatewire.StepConnected, selfupdatewire.ReasonConnectFailed, err)
			}
		}
	}

	// A server that has run was compared before its start.
	if todo(selfupdatewire.StepCompared) && !at.ranBefore() {
		if err := r.step(ctx, selfupdatewire.StepCompared); err != nil {
			return back(selfupdatewire.StepCompared, selfupdatewire.ReasonConfigDiffers, err)
		}
		if err := r.compare(ctx, old, id, from); err != nil {
			return back(selfupdatewire.StepCompared, selfupdatewire.ReasonConfigDiffers, err)
		}
	}

	switch {
	case at.ranBefore():
		v, err := r.takeUp(ctx, *at.made)
		if err != nil {
			return err
		}
		if v != nil {
			return r.rollback(ctx, failure{step: selfupdatewire.StepObserving, reason: v.Reason, exitCode: v.ExitCode, cause: v.Cause})
		}
	case todo(selfupdatewire.StepStarted):
		if err := r.step(ctx, selfupdatewire.StepStarted); err != nil {
			return back(selfupdatewire.StepStarted, selfupdatewire.ReasonStartFailed, err)
		}
		started := r.shows(id, func(in container.InspectResponse) bool { return !neverStarted(in) })
		if err := r.startNew(ctx, id, started); err != nil {
			return back(selfupdatewire.StepStarted, selfupdatewire.ReasonStartFailed, err)
		}
	}

	if err := r.step(ctx, selfupdatewire.StepObserving); err != nil {
		return back(selfupdatewire.StepObserving, selfupdatewire.ReasonStateChanged, err)
	}
	v, err := r.Observe(ctx, id)
	if err != nil {
		return err
	}
	if v != nil {
		return r.rollback(ctx, failure{step: selfupdatewire.StepObserving, reason: v.Reason, exitCode: v.ExitCode, cause: v.Cause})
	}

	return r.makeFinal(ctx)
}

// keepForCompose gives cfg, the configuration of the new container, the labels of a compose project (composeLabels),
// selfupdate.FileImageLabel among them. The labels of cfg can be the old container's own map, which is not written.
func keepForCompose(cfg *container.Config, old container.InspectResponse) {
	kept := composeLabels(old)
	if len(kept) == 0 {
		return
	}
	labels := map[string]string{}
	maps.Copy(labels, cfg.Labels)
	maps.Copy(labels, kept)
	cfg.Labels = labels
}

// asItWas is the old server's container as it was before the helper took its restart policy and its name, which the
// plan says.
func (r *run) asItWas(old container.InspectResponse) container.InspectResponse {
	old.Name = "/" + r.plan.Server.Name
	if old.HostConfig != nil {
		host := *old.HostConfig
		p := r.plan.Server.RestartPolicy
		if p.Name == "" {
			p.Name = string(container.RestartPolicyDisabled)
		}
		host.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyMode(p.Name), MaximumRetryCount: p.MaximumRetryCount}
		old.HostConfig = &host
	}
	return old
}

// abandon ends an update for which what the new container is made from cannot be read. While the old server was not
// stopped, it stays and gets its restart policy back; after that only the way back does. Only before the first change
// does an engine that is away end it.
func (r *run) abandon(ctx context.Context, at standing, cause error) error {
	if passes(ctx, cause) && !errors.Is(cause, errEngineAway) {
		return cause
	}
	if at.made != nil || !reaches(selfupdatewire.StepStopped, at.next) {
		return r.rollback(ctx, failure{step: selfupdatewire.StepCreated, reason: selfupdatewire.ReasonStateChanged, cause: cause})
	}
	unchanged := true
	if !r.hasItsPolicy(at.old) {
		if passes(ctx, cause) {
			return cause
		}
		if err := r.givePolicyBack(ctx); err != nil {
			return err
		}
		old, err := r.read(ctx, r.plan.Server.ContainerID)
		unchanged = err == nil && r.hasItsPolicy(old)
	}
	return r.fail(ctx, selfupdatewire.StepClaim, selfupdatewire.ReasonStateChanged, nil, unchanged, untouched(cause))
}

// untouched is the cause of a failure before the first change, which an engine that is away may be: the old server runs
// as before, and it is told so and goes on.
func untouched(cause error) error {
	if errors.Is(cause, errEngineAway) {
		return errors.New(cause.Error())
	}
	return cause
}

// oldContainer reads the container the plan names. errNotThePlans is that it is not there under its ID and name, or
// runs another image.
func (r *run) oldContainer(ctx context.Context) (container.InspectResponse, error) {
	cctx, cancel := bounded(ctx, callTimeout)
	defer cancel()
	s := r.plan.Server
	old, err := r.Engine.ContainerInspectFull(cctx, s.ContainerID)
	switch {
	case dockerx.IsNotFound(err):
		return old, fmt.Errorf("%w: there is no container with its ID", errNotThePlans)
	case err != nil:
		return old, err
	case old.ID != s.ContainerID:
		return old, fmt.Errorf("%w: it has another ID", errNotThePlans)
	case s.Name == "" || strings.TrimPrefix(old.Name, "/") != s.Name:
		return old, fmt.Errorf("%w: it has another name", errNotThePlans)
	case r.plan.From.ImageID == "" || old.Image != r.plan.From.ImageID:
		return old, fmt.Errorf("%w: it runs another image", errNotThePlans)
	}
	return old, nil
}

// asked runs a read of the engine until the engine has answered it, for at most answerLimit and with the helper's sign
// repeated. That there is no such thing is an answer. errEngineAway is that there was none at the end.
func (r *run) asked(ctx context.Context, read func(context.Context) error) error {
	told := false
	for deadline := r.now().Add(answerLimit); ; {
		err := r.wait(ctx, callTimeout, read)
		switch {
		case err == nil || dockerx.IsNotFound(err):
			return err
		case !r.now().Before(deadline) && silent(err):
			return engineAway(err)
		case !r.now().Before(deadline):
			return err
		case !told:
			told = true
			r.Log.Warn("the engine does not answer; asking again", "error", err)
		}
		r.sign()
		if err := r.pause(ctx); err != nil {
			return err
		}
	}
}

// image reads an image of the engine and its configuration.
func (r *run) image(ctx context.Context, ref string) (dockerx.ImageDetail, *container.Config, error) {
	var detail dockerx.ImageDetail
	var raw []byte
	err := r.asked(ctx, func(ctx context.Context) (err error) {
		detail, raw, err = r.Engine.ImageDetail(ctx, ref)
		return err
	})
	if err != nil {
		return detail, nil, err
	}
	var doc struct {
		Config *container.Config `json:"Config"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return detail, nil, err
	}
	return detail, doc.Config, nil
}

// prepare reads what the new container is made from. An old image that the engine no longer has, or gives no
// configuration of, ends the update: without it, what the person chose cannot be told from what the image gave (D-27).
func (r *run) prepare(ctx context.Context, old container.InspectResponse) (prepared, error) {
	var from prepared
	var probe dockerx.ProbeResult
	err := r.asked(ctx, func(ctx context.Context) (err error) {
		probe, err = r.Engine.Probe(ctx)
		return err
	})
	if err != nil {
		return from, fmt.Errorf("ask the engine for its version: %w", err)
	}
	from.allEndpoints = probe.NegotiatedAtLeast(allEndpointsAPI)

	_, from.oldImage, err = r.image(ctx, old.Image)
	if err == nil && from.oldImage == nil {
		err = errNoImageConfig
	}
	if err != nil {
		return from, fmt.Errorf("read the configuration of the old image: %w", err)
	}
	_, from.newImage, err = r.image(ctx, r.plan.To.ImageID)
	if err == nil && from.newImage == nil {
		from.newImage = &container.Config{}
	}
	if err != nil {
		return from, fmt.Errorf("read the new image: %w", err)
	}

	from.ref, err = r.imageName(ctx)
	return from, err
}

// imageName is how the new container names its image: by the release's name and digest when the engine resolves that
// to the image that was verified, so that docker ps, About and the next update see a name, else by the image's ID.
func (r *run) imageName(ctx context.Context) (string, error) {
	name := r.plan.To.Image
	if name == "" {
		return r.plan.To.ImageID, nil
	}
	detail, _, err := r.image(ctx, name)
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err == nil && detail.ID == r.plan.To.ImageID:
		return name, nil
	}
	r.Log.Info("the release's name does not stand for its image here; the new container names the image by its ID",
		"image", name, "error", err)
	return r.plan.To.ImageID, nil
}

// create makes the new container, or takes up the one of the new image that has the server's name already: an earlier
// try may have made it without its answer arriving.
func (r *run) create(ctx context.Context, cfg *container.Config, host *container.HostConfig, first *network.NetworkingConfig) (string, error) {
	var id string
	var warnings []string
	there := func(ctx context.Context) (bool, error) {
		in, err := r.peek(ctx, r.plan.Server.Name)
		if err != nil || in.ID == r.plan.Server.ContainerID || in.Image != r.plan.To.ImageID {
			return false, err
		}
		id = in.ID
		return true, nil
	}
	err := r.insist(ctx, there, func(ctx context.Context) error {
		return r.change(ctx, createTimeout, func(ctx context.Context) (err error) {
			id, warnings, err = r.Engine.ContainerCreate(ctx, r.plan.Server.Name, cfg, host, first)
			return err
		})
	})
	if err != nil {
		return "", err
	}
	for _, w := range warnings {
		r.Log.Warn("the engine warned about the new container", "warning", w)
	}
	return id, nil
}

// compare reads the created container and compares it with the old one, before it is ever started (D-28). The log names
// each setting that differs and never a value.
func (r *run) compare(ctx context.Context, old container.InspectResponse, id string, from prepared) error {
	var created container.InspectResponse
	err := r.asked(ctx, func(ctx context.Context) (err error) {
		created, err = r.Engine.ContainerInspectFull(ctx, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("read the new container: %w", err)
	}
	if created.Image != r.plan.To.ImageID {
		return errors.New("the new container was made from another image than the one that was verified")
	}
	differences := Compare(old, created, from.oldImage, from.newImage, r.plan.Server.DataDir)
	for _, d := range differences {
		r.Log.Error("the new container is not set like the old one", "setting", d.Field)
	}
	if len(differences) > 0 {
		return fmt.Errorf("the new container differs from the old one in %d settings", len(differences))
	}
	r.tellMACs(created)
	return nil
}

// tellMACs logs each chosen MAC address that the new container does not show. Engines differ in what they take and
// show of one, so it does not end the update.
func (r *run) tellMACs(created container.InspectResponse) {
	for _, n := range r.plan.Server.Networks {
		if n.MacAddress == "" || created.NetworkSettings == nil {
			continue
		}
		es := created.NetworkSettings.Networks[n.Name]
		if es == nil || !strings.EqualFold(es.MacAddress.String(), n.MacAddress) {
			r.Log.Warn("the engine does not show the chosen MAC address on the new container; it may get another one", "network", n.Name)
		}
	}
}
