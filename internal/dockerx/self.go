// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/containerd/errdefs/pkg/errhttp"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// IsMethodNotAllowed reports whether err is an answer 405, which a socket proxy gives to a method it does not let
// through. The client makes no error class of it, so it is told by its status.
func IsMethodNotAllowed(err error) bool {
	return errors.Is(err, errhttp.ToNative(http.StatusMethodNotAllowed))
}

// The two calls below ask whether an exec would be let through, for the server's readiness check. They take only a
// name that starts with a dot, which no container or exec can have, so neither can make or run anything.

// ProbeExecCreate asks for an exec in the container name, which cannot exist, and returns the engine's answer.
func (c *Client) ProbeExecCreate(ctx context.Context, name string) error {
	if !strings.HasPrefix(name, ".") {
		return fmt.Errorf("ask about an exec on %s: %q could be a container", c.t.Describe(), name)
	}
	if _, err := c.cur().ExecCreate(ctx, name, client.ExecCreateOptions{Cmd: []string{"true"}}); err != nil {
		return fmt.Errorf("ask about an exec on %s: %w", c.t.Describe(), err)
	}
	return nil
}

// ProbeExecStart asks for the start of the exec name, which cannot exist, and returns the engine's answer.
func (c *Client) ProbeExecStart(ctx context.Context, name string) error {
	if !strings.HasPrefix(name, ".") {
		return fmt.Errorf("ask about the start of an exec on %s: %q could be an exec", c.t.Describe(), name)
	}
	if _, err := c.cur().ExecStart(ctx, name, client.ExecStartOptions{Detach: true}); err != nil {
		return fmt.Errorf("ask about the start of an exec on %s: %w", c.t.Describe(), err)
	}
	return nil
}

// SelfInspect is the engine's inspect document of the container id names, which is the server's own: read into this
// build's types, and as the engine sent it, which also has the fields these types do not know. Both hold the values of
// the container's environment variables, the master key among them, so only internal/selfupdate calls this, and it
// never passes them on or logs them.
func (c *Client) SelfInspect(ctx context.Context, id string) (container.InspectResponse, []byte, error) {
	res, err := c.cur().ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, nil, fmt.Errorf("inspect TierPlan's own container on %s: %w", c.t.Describe(), err)
	}
	return res.Container, res.Raw, nil
}

// SelfFile is what the engine says of one file of a container.
type SelfFile struct {
	Size    int64
	ModTime time.Time
	// LinkTarget is set for a symbolic link.
	LinkTarget string
}

// SelfFileStat asks for the size and the time of change of the file at path in the container id, which the engine
// answered TierPlan's own ID with (internal/selfupdate). It reads a header and nothing of the file. The engine makes the
// container's mounts to answer, and with them a deleted folder of a -v mount. A file the engine does not see is an error IsNotFound reports, which a file on a tmpfs also is.
func (c *Client) SelfFileStat(ctx context.Context, id, path string) (SelfFile, error) {
	res, err := c.cur().ContainerStatPath(ctx, id, client.ContainerStatPathOptions{Path: path})
	if err != nil {
		return SelfFile{}, fmt.Errorf("stat a file of TierPlan's own container on %s: %w", c.t.Describe(), err)
	}
	return SelfFile{Size: res.Stat.Size, ModTime: res.Stat.Mtime, LinkTarget: res.Stat.LinkTarget}, nil
}

// SelfImage is an image as far as the server's own container is made from it, or could be.
type SelfImage struct {
	ID string
	// RepoDigests are the repo@sha256 names of the image, never nil.
	RepoDigests []string
	Config      ImageConfig
}

// ImageConfig is what an image gives every container made from it. Env holds "NAME=value" strings, ExposedPorts
// "number/protocol" ones and Volumes the folders of the VOLUME lines; the last two are sorted.
type ImageConfig struct {
	Env, Entrypoint, Cmd         []string
	User, WorkingDir, StopSignal string
	Labels                       map[string]string
	ExposedPorts, Volumes        []string
	Healthcheck                  *HealthCheck
}

// HealthCheck is a health check as an image or a container has it.
type HealthCheck struct {
	Test                                          []string
	Interval, Timeout, StartPeriod, StartInterval time.Duration
	Retries                                       int
}

// SelfImage reads the image ref names, an image ID or a reference with a tag or a digest, and nothing from a registry.
// An image the engine does not have is an error IsNotFound reports.
func (c *Client) SelfImage(ctx context.Context, ref string) (SelfImage, error) {
	res, err := c.cur().ImageInspect(ctx, ref)
	if err != nil {
		return SelfImage{}, fmt.Errorf("inspect TierPlan's image on %s: %w", c.t.Describe(), err)
	}
	img := SelfImage{ID: res.ID, RepoDigests: append([]string{}, res.RepoDigests...)}
	cfg := res.Config
	if cfg == nil {
		return img, nil
	}
	img.Config = ImageConfig{
		Env: cfg.Env, Entrypoint: cfg.Entrypoint, Cmd: cfg.Cmd, User: cfg.User, WorkingDir: cfg.WorkingDir,
		StopSignal: cfg.StopSignal, Labels: cfg.Labels,
		ExposedPorts: slices.Sorted(maps.Keys(cfg.ExposedPorts)), Volumes: slices.Sorted(maps.Keys(cfg.Volumes)),
	}
	if cfg.Healthcheck != nil {
		h := HealthCheck(*cfg.Healthcheck)
		img.Config.Healthcheck = &h
	}
	return img, nil
}

// SelfHost is what /info says of the host the server runs on, as far as an install needs it.
type SelfHost struct {
	// Name is the engine's host name and NodeID the ID of its swarm node.
	Name, NodeID string
	// SwarmState is the node's state in its swarm, "active" for a member that works.
	SwarmState string
	// Control is true when the node serves the swarm's management API: an active manager.
	Control bool
	// SwarmError is what the engine says is wrong with its swarm, empty when nothing is. A manager that controls its
	// swarm has one when the swarm has no leader.
	SwarmError string
}

// SelfHost reads /info of the server's own host, and nothing else. Probe reads the same and more, but it also asks for
// /version, which nothing about the server's own install needs: the list of what is read for it is kept short (D-42).
func (c *Client) SelfHost(ctx context.Context) (SelfHost, error) {
	res, err := c.cur().Info(ctx, client.InfoOptions{})
	if err != nil {
		return SelfHost{}, fmt.Errorf("read the engine info from %s: %w", c.t.Describe(), err)
	}
	sw := res.Info.Swarm
	return SelfHost{Name: res.Info.Name, NodeID: sw.NodeID, SwarmState: string(sw.LocalNodeState), Control: sw.ControlAvailable, SwarmError: sw.Error}, nil
}
