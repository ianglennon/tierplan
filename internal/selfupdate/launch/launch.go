// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package launch makes the container of TierPlan's update helper and keeps it alive. The old server starts the helper,
// and any server that waits for one brings it back when it is gone, or ends the update when that fails (D-22, D-74).
// The helper's own work is in the package helper.
package launch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// callTimeout bounds one call of the engine that does not end with its caller's context.
const callTimeout = time.Minute

// ErrStranger is that a container has the helper's name and is not this update's helper.
var ErrStranger = errors.New("a container with the update helper's name is not this update's helper")

// Start makes sure that the helper of plan's update runs, and returns its container's ID: a helper that is there is
// taken over and started when it stands, and else one is made and started. self is the inspect of the server that asks.
// A helper that was made and could not be started is removed again. Before one is made, those that earlier updates left
// behind are removed. ctx should have a time limit.
func Start(ctx context.Context, engine *dockerx.Client, plan selfupdatewire.Plan, self container.InspectResponse) (string, error) {
	// The mounts are looked up by the paths the data and the socket really have, as the capability check does.
	at := plan
	at.Server.DataDir, at.Server.SocketPath = resolved(plan.Server.DataDir), resolved(plan.Server.SocketPath)
	gid, err := socketGroup(at.Server.SocketPath)
	if err != nil {
		return "", fmt.Errorf("start the update helper: %w", err)
	}
	name, cfg, host, err := Spec(self, at, gid)
	if err != nil {
		return "", err
	}

	there, err := engine.ContainerInspectFull(ctx, name)
	switch {
	case err == nil:
		return takeOver(ctx, engine, plan, there)
	case !dockerx.IsNotFound(err):
		return "", fmt.Errorf("look for the update helper: %w", err)
	}
	removeLeft(ctx, engine, name, self, at.Server.DataDir)
	id, _, err := engine.ContainerCreate(ctx, name, cfg, host, nil)
	if dockerx.IsConflict(err) {
		// Another server was faster.
		there, err := engine.ContainerInspectFull(ctx, name)
		if err != nil {
			return "", fmt.Errorf("look for the update helper: %w", err)
		}
		return takeOver(ctx, engine, plan, there)
	}
	if err != nil {
		return "", fmt.Errorf("create the update helper: %w", err)
	}
	if err := engine.ContainerAction(ctx, id, dockerx.VerbStart, dockerx.ActionOptions{}); err != nil {
		if err := afterFailedStart(ctx, engine, id, err); err != nil {
			return "", err
		}
	}
	return id, nil
}

// removeLeft removes the helpers of other updates than the one whose helper is name: they have this data directory and
// the socket, and their policy starts them again. A helper is known by its label, its name and the data it mounts, since
// another TierPlan of the host can have one at work. One that stays is logged: it finds that its update is over.
func removeLeft(ctx context.Context, engine *dockerx.Client, name string, self container.InspectResponse, dataDir string) {
	data, ok := selfupdate.DocumentDataMount(self, dataDir)
	if !ok || data.Source == "" {
		return
	}
	// What a helper of this data directory has mounted (helperMounts).
	source := data.Source
	if sub := within(data, path.Clean(dataDir)); sub != "" {
		source = path.Join(source, sub)
	}
	rows, err := engine.ContainersWithLabel(ctx, scanwire.RoleLabel, updatehelper.Role)
	if err != nil {
		slog.Default().Warn("cannot look for update helpers that were left behind", "error", err)
		return
	}
	for _, row := range rows {
		if row.Name == name || !updatehelper.Is(row.Name, row.Labels) {
			continue
		}
		in, err := engine.ContainerInspectFull(ctx, row.ID)
		if err == nil && !slices.ContainsFunc(in.Mounts, func(m container.MountPoint) bool { return m.Type == data.Type && m.Source == source }) {
			continue
		}
		if err == nil {
			err = engine.ContainerRemove(ctx, row.ID, dockerx.RemoveOptions{Force: true})
		}
		switch {
		case err == nil:
			slog.Default().Info("removed an update helper that an earlier update left behind", "container", row.Name)
		case !dockerx.IsNotFound(err):
			slog.Default().Warn("cannot remove an update helper that an earlier update left behind", "container", row.Name, "error", err)
		}
	}
}

// Remove removes the helper of plan's update, running or not, for a server that has taken the update back. A helper
// that is not there is no error, and a container that only has its name stays: ErrStranger.
func Remove(ctx context.Context, engine *dockerx.Client, plan selfupdatewire.Plan) error {
	there, err := engine.ContainerInspectFull(ctx, updatehelper.NamePrefix+plan.UpdateID)
	switch {
	case dockerx.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("look for the update helper: %w", err)
	case !isHelper(there, plan):
		return ErrStranger
	}
	err = engine.ContainerRemove(ctx, there.ID, dockerx.RemoveOptions{Force: true})
	if err != nil && !dockerx.IsNotFound(err) {
		return fmt.Errorf("remove the update helper: %w", err)
	}
	return nil
}

// afterFailedStart removes the helper id that was made and did not start, and returns why it did not. One that runs all
// the same, its start's answer lost, stays and is no error: it may have claimed the update already. The removal is
// never forced, so that the engine keeps one that runs.
func afterFailedStart(ctx context.Context, engine *dockerx.Client, id string, startErr error) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
	defer cancel()
	if in, err := engine.ContainerInspectFull(cctx, id); err == nil && in.State != nil && in.State.Running {
		return nil
	}
	if err := engine.ContainerRemove(cctx, id, dockerx.RemoveOptions{}); err != nil && !dockerx.IsNotFound(err) {
		return fmt.Errorf("start the update helper: %w (and it could not be removed: %w)", startErr, err)
	}
	return fmt.Errorf("start the update helper: %w", startErr)
}

// isHelper says whether in is the helper of plan's update: its name, the helper's label and the old image, all three.
// A label and a name can be given to any container.
func isHelper(in container.InspectResponse, plan selfupdatewire.Plan) bool {
	return in.Config != nil && updatehelper.Is(in.Name, in.Config.Labels) &&
		strings.TrimPrefix(in.Name, "/") == updatehelper.NamePrefix+plan.UpdateID &&
		plan.From.ImageID != "" && in.Image == plan.From.ImageID
}

// takeOver is Start for a container that has the helper's name already.
func takeOver(ctx context.Context, engine *dockerx.Client, plan selfupdatewire.Plan, there container.InspectResponse) (string, error) {
	if !isHelper(there, plan) {
		return "", ErrStranger
	}
	if there.State != nil && there.State.Running {
		return there.ID, nil
	}
	if err := engine.ContainerAction(ctx, there.ID, dockerx.VerbStart, dockerx.ActionOptions{}); err != nil {
		return "", fmt.Errorf("start the update helper: %w", err)
	}
	return there.ID, nil
}

// resolved is p with its symbolic links followed, or p when they cannot be.
func resolved(p string) string {
	if target, err := filepath.EvalSymlinks(p); err == nil {
		return target
	}
	return p
}

// socketGroup is the group of the Docker socket as this process sees it, which is how the server itself reaches it.
func socketGroup(socket string) (uint32, error) {
	fi, err := os.Stat(socket)
	if err != nil {
		return 0, fmt.Errorf("read the group of the Docker socket: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("the group of the Docker socket %s cannot be read on this system", socket)
	}
	return st.Gid, nil
}
