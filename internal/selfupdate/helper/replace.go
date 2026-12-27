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
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	// leastStopTimeout is the least time the old server is given to stop (D-60).
	leastStopTimeout = 60
	// answerLimit is how long the helper asks an engine that does not answer, before it gives up the update while
	// nothing has been touched yet.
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

// replace swaps the server's container for one of the new image and waits for the new server. Each step is written
// down before it is made, and each change goes through change (D-74). The new container is the old one with another
// image, or it is not started. What fails once the old server's restart policy is taken leads back (rollback.go).
func (r *run) replace(ctx context.Context, old container.InspectResponse) error {
	if err := r.step(ctx, selfupdatewire.StepClaim); err != nil {
		return err
	}
	r.holdRoom()
	from, err := r.prepare(ctx, old)
	if err != nil {
		return r.fail(ctx, selfupdatewire.StepClaim, selfupdatewire.ReasonStateChanged, nil, true, err)
	}
	// The MAC addresses that somebody chose come from the plan: a container that has stopped no longer shows them (D-60).
	macs := map[string]string{}
	for _, n := range r.plan.Server.Networks {
		macs[n.Name] = n.MacAddress
	}
	cfg, host, first, more := updates.RecreateSpec(updates.WithMACs(old, macs), from.ref)
	updates.ForgetImageDefaults(cfg, from.oldImage)
	if from.allEndpoints && first != nil {
		maps.Copy(first.EndpointsConfig, more)
		more = nil
	}

	// The old container must not be started again by the engine once it is stopped.
	if err := r.step(ctx, selfupdatewire.StepRestartOff); err != nil {
		return err
	}
	err = r.change(ctx, callTimeout, func(ctx context.Context) error {
		return r.Engine.ContainerRestartPolicy(ctx, old.ID, container.RestartPolicy{Name: container.RestartPolicyDisabled})
	})
	if err != nil {
		return r.keepOld(ctx, selfupdatewire.StepRestartOff, err)
	}

	if err := r.step(ctx, selfupdatewire.StepStopped); err != nil {
		return r.keepOld(ctx, selfupdatewire.StepStopped, err)
	}
	if err := r.stopServer(ctx, old.ID, max(leastStopTimeout, r.plan.Server.StopTimeoutSeconds)); err != nil {
		return r.keepOld(ctx, selfupdatewire.StepStopped, err)
	}

	// The old server is stopped: from here on every failure puts it back.
	back := func(step selfupdatewire.Step, reason selfupdatewire.Reason, err error) error {
		return r.rollback(ctx, failure{step: step, reason: reason, cause: err})
	}

	if err := r.step(ctx, selfupdatewire.StepRenamed); err != nil {
		return back(selfupdatewire.StepRenamed, selfupdatewire.ReasonCreateFailed, err)
	}
	err = r.change(ctx, callTimeout, func(ctx context.Context) error {
		return r.Engine.ContainerRename(ctx, old.ID, r.plan.Server.Name+"-"+r.plan.UpdateID)
	})
	if err != nil {
		return back(selfupdatewire.StepRenamed, selfupdatewire.ReasonCreateFailed, err)
	}

	if err := r.step(ctx, selfupdatewire.StepCreated); err != nil {
		return back(selfupdatewire.StepCreated, selfupdatewire.ReasonCreateFailed, err)
	}
	id, err := r.create(ctx, cfg, host, first)
	if err != nil {
		return back(selfupdatewire.StepCreated, selfupdatewire.ReasonCreateFailed, err)
	}
	if err := r.record(func(j *selfupdatewire.Journal) { j.NewContainerID = id }); err != nil {
		return back(selfupdatewire.StepCreated, selfupdatewire.ReasonCreateFailed, err)
	}

	if err := r.step(ctx, selfupdatewire.StepConnected); err != nil {
		return back(selfupdatewire.StepConnected, selfupdatewire.ReasonConnectFailed, err)
	}
	for _, name := range slices.Sorted(maps.Keys(more)) {
		err := r.change(ctx, callTimeout, func(ctx context.Context) error {
			return r.Engine.NetworkConnectEndpoint(ctx, name, id, more[name])
		})
		if err != nil {
			return back(selfupdatewire.StepConnected, selfupdatewire.ReasonConnectFailed, err)
		}
	}

	if err := r.step(ctx, selfupdatewire.StepCompared); err != nil {
		return back(selfupdatewire.StepCompared, selfupdatewire.ReasonConfigDiffers, err)
	}
	if err := r.compare(ctx, old, id, from); err != nil {
		return back(selfupdatewire.StepCompared, selfupdatewire.ReasonConfigDiffers, err)
	}

	if err := r.step(ctx, selfupdatewire.StepStarted); err != nil {
		return back(selfupdatewire.StepStarted, selfupdatewire.ReasonStartFailed, err)
	}
	err = r.change(ctx, createTimeout, func(ctx context.Context) error {
		return r.Engine.ContainerAction(ctx, id, dockerx.VerbStart, dockerx.ActionOptions{})
	})
	if err != nil {
		return back(selfupdatewire.StepStarted, selfupdatewire.ReasonStartFailed, err)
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
// repeated. That there is no such thing is an answer.
func (r *run) asked(ctx context.Context, read func(context.Context) error) error {
	for deadline := r.now().Add(answerLimit); ; {
		err := r.wait(ctx, callTimeout, read)
		if err == nil || dockerx.IsNotFound(err) || !r.now().Before(deadline) {
			return err
		}
		r.Log.Warn("the engine does not answer; asking again", "error", err)
		r.beat()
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

func (r *run) create(ctx context.Context, cfg *container.Config, host *container.HostConfig, first *network.NetworkingConfig) (string, error) {
	var id string
	var warnings []string
	err := r.change(ctx, createTimeout, func(ctx context.Context) (err error) {
		id, warnings, err = r.Engine.ContainerCreate(ctx, r.plan.Server.Name, cfg, host, first)
		return err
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
