// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package scan runs the agent's image scans: it keeps the one sandboxed scanner
// container, exports an image into it and reads back the normalised report.
//
// Everything the package asks of the Docker engine goes through the narrow Engine
// interface, so the logic (limits, the pin check, the isolation read-back) is
// tested without Docker. The production adapter is dockerEngine; the scan worker
// holds its own client and never uses the agent's allowlisting proxy (D-10).
package scan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// ErrNotFound is returned (wrapped) by an Engine when the engine answers that
// the object does not exist.
var ErrNotFound = errors.New("scan: not found")

// ImageInfo is the part of an image inspect the scan code needs.
type ImageInfo struct {
	ID           string
	RepoDigests  []string
	Size         int64
	Architecture string
}

// ContainerSpec is what the agent asks the engine to create.
type ContainerSpec struct {
	Name       string
	Config     *container.Config
	HostConfig *container.HostConfig
}

// ContainerRef is one entry of a container list.
type ContainerRef struct {
	ID    string
	Name  string
	State string
}

// ExecConn is the hijacked connection of an attached exec. Read yields the
// multiplexed stdout and stderr (demultiplex it with stdcopy), Write feeds the
// process's stdin, CloseWrite ends the stdin without closing the output, and Close
// drops the connection.
type ExecConn interface {
	io.Reader
	io.Writer
	CloseWrite() error
	Close() error
}

// Engine is the Docker engine as the scan package uses it.
type Engine interface {
	// Ping returns the API version the client negotiated with the engine.
	Ping(ctx context.Context) (apiVersion string, err error)
	// Info returns the host's total memory and CPU count.
	Info(ctx context.Context) (memTotal int64, ncpu int, err error)
	ImageInspect(ctx context.Context, ref string) (ImageInfo, error)
	// ImagePull pulls ref and drains the progress stream.
	ImagePull(ctx context.Context, ref string) error
	ContainerCreate(ctx context.Context, spec ContainerSpec) (id string, warnings []string, err error)
	ContainerStart(ctx context.Context, id string) error
	// ContainerInspect accepts an ID or a name.
	ContainerInspect(ctx context.Context, idOrName string) (container.InspectResponse, error)
	// ContainerList lists containers in every state that carry the label key=value.
	ContainerList(ctx context.Context, label string) ([]ContainerRef, error)
	ContainerKill(ctx context.Context, id string) error
	ContainerRemove(ctx context.Context, id string, force bool) error
	VolumeInspect(ctx context.Context, name string) (labels map[string]string, err error)
	// VolumeList lists the names of the volumes that carry the label key=value.
	VolumeList(ctx context.Context, label string) ([]string, error)
	VolumeRemove(ctx context.Context, name string) error

	// ImageSave exports an image as a docker-archive tar. platform is passed only
	// when the engine's API version allows it (see saveOptions). This is the only
	// image export in the agent: it goes straight to the engine's own socket and
	// never through the allowlisting proxy (D-10).
	ImageSave(ctx context.Context, ref string, platform *ocispec.Platform) (io.ReadCloser, error)
	// CopyFromContainer returns a tar of path in the container, which may be
	// stopped or never started. ErrNotFound means the path or the container is not
	// there.
	CopyFromContainer(ctx context.Context, id, path string) (io.ReadCloser, error)
	// ExecCreate creates an exec in a running container with stdin, stdout and
	// stderr attached and no TTY.
	ExecCreate(ctx context.Context, containerID string, cmd, env []string) (execID string, err error)
	// ExecAttach starts the exec and returns its hijacked connection.
	ExecAttach(ctx context.Context, execID string) (ExecConn, error)
	// ExecInspect says whether the exec still runs. The exit code means something
	// only when running is false: a running exec reports 0.
	ExecInspect(ctx context.Context, execID string) (running bool, exit int, err error)
}

// dockerEngine is the production Engine, over the engine's Unix socket.
type dockerEngine struct {
	cli *client.Client
}

var _ Engine = (*dockerEngine)(nil)

// newDockerEngine builds a client on the socket only: the container's stdin must
// be hijacked, which needs a Unix connection (CloseWrite). The client negotiates
// the API version at the first Ping.
func newDockerEngine(socket string) (*dockerEngine, error) {
	cli, err := client.New(client.WithHost("unix://" + socket))
	if err != nil {
		return nil, fmt.Errorf("scan: build the Docker client: %w", err)
	}
	return &dockerEngine{cli: cli}, nil
}

// Close releases the client.
func (e *dockerEngine) Close() error { return e.cli.Close() }

// wrap marks an engine "not found" answer with ErrNotFound and leaves every other
// error as it is.
func wrap(err error) error {
	if err != nil && cerrdefs.IsNotFound(err) {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

func (e *dockerEngine) Ping(ctx context.Context) (string, error) {
	if _, err := e.cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		return "", err
	}
	return e.cli.ClientVersion(), nil
}

func (e *dockerEngine) Info(ctx context.Context) (int64, int, error) {
	res, err := e.cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return 0, 0, err
	}
	return res.Info.MemTotal, res.Info.NCPU, nil
}

func (e *dockerEngine) ImageInspect(ctx context.Context, ref string) (ImageInfo, error) {
	res, err := e.cli.ImageInspect(ctx, ref)
	if err != nil {
		return ImageInfo{}, wrap(err)
	}
	return ImageInfo{
		ID:           res.ID,
		RepoDigests:  res.RepoDigests,
		Size:         res.Size,
		Architecture: res.Architecture,
	}, nil
}

func (e *dockerEngine) ImagePull(ctx context.Context, ref string) error {
	resp, err := e.cli.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Close() }()
	return resp.Wait(ctx)
}

func (e *dockerEngine) ContainerCreate(ctx context.Context, spec ContainerSpec) (string, []string, error) {
	res, err := e.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     spec.Config,
		HostConfig: spec.HostConfig,
		Name:       spec.Name,
	})
	if err != nil {
		return "", nil, wrap(err)
	}
	return res.ID, res.Warnings, nil
}

func (e *dockerEngine) ContainerStart(ctx context.Context, id string) error {
	_, err := e.cli.ContainerStart(ctx, id, client.ContainerStartOptions{})
	return wrap(err)
}

func (e *dockerEngine) ContainerInspect(ctx context.Context, idOrName string) (container.InspectResponse, error) {
	res, err := e.cli.ContainerInspect(ctx, idOrName, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, wrap(err)
	}
	return res.Container, nil
}

func (e *dockerEngine) ContainerList(ctx context.Context, label string) ([]ContainerRef, error) {
	res, err := e.cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", label),
	})
	if err != nil {
		return nil, err
	}
	refs := make([]ContainerRef, 0, len(res.Items))
	for _, c := range res.Items {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		refs = append(refs, ContainerRef{ID: c.ID, Name: name, State: string(c.State)})
	}
	return refs, nil
}

func (e *dockerEngine) ContainerKill(ctx context.Context, id string) error {
	_, err := e.cli.ContainerKill(ctx, id, client.ContainerKillOptions{})
	return wrap(err)
}

func (e *dockerEngine) ContainerRemove(ctx context.Context, id string, force bool) error {
	_, err := e.cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: force})
	return wrap(err)
}

func (e *dockerEngine) VolumeInspect(ctx context.Context, name string) (map[string]string, error) {
	res, err := e.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err != nil {
		return nil, wrap(err)
	}
	return res.Volume.Labels, nil
}

func (e *dockerEngine) VolumeList(ctx context.Context, label string) ([]string, error) {
	res, err := e.cli.VolumeList(ctx, client.VolumeListOptions{
		Filters: make(client.Filters).Add("label", label),
	})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(res.Items))
	for _, v := range res.Items {
		names = append(names, v.Name)
	}
	return names, nil
}

func (e *dockerEngine) VolumeRemove(ctx context.Context, name string) error {
	_, err := e.cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{})
	return wrap(err)
}

func (e *dockerEngine) ImageSave(ctx context.Context, ref string, platform *ocispec.Platform) (io.ReadCloser, error) {
	var opts []client.ImageSaveOption
	if platform != nil {
		opts = append(opts, client.ImageSaveWithPlatforms(*platform))
	}
	res, err := e.cli.ImageSave(ctx, []string{ref}, opts...)
	if err != nil {
		return nil, wrap(err)
	}
	return res, nil
}

func (e *dockerEngine) CopyFromContainer(ctx context.Context, id, path string) (io.ReadCloser, error) {
	res, err := e.cli.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: path})
	if err != nil {
		return nil, wrap(err)
	}
	return res.Content, nil
}

func (e *dockerEngine) ExecCreate(ctx context.Context, containerID string, cmd, env []string) (string, error) {
	res, err := e.cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Env:          env,
		Cmd:          cmd,
	})
	if err != nil {
		return "", wrap(err)
	}
	return res.ID, nil
}

// hijacked adapts the client's hijacked response to ExecConn.
type hijacked struct {
	resp client.HijackedResponse
}

func (h *hijacked) Read(p []byte) (int, error)  { return h.resp.Reader.Read(p) }
func (h *hijacked) Write(p []byte) (int, error) { return h.resp.Conn.Write(p) }
func (h *hijacked) CloseWrite() error           { return h.resp.CloseWrite() }
func (h *hijacked) Close() error                { h.resp.Close(); return nil }

func (e *dockerEngine) ExecAttach(ctx context.Context, execID string) (ExecConn, error) {
	res, err := e.cli.ExecAttach(ctx, execID, client.ExecAttachOptions{})
	if err != nil {
		return nil, wrap(err)
	}
	return &hijacked{resp: res.HijackedResponse}, nil
}

func (e *dockerEngine) ExecInspect(ctx context.Context, execID string) (bool, int, error) {
	res, err := e.cli.ExecInspect(ctx, execID, client.ExecInspectOptions{})
	if err != nil {
		return false, 0, wrap(err)
	}
	return res.Running, res.ExitCode, nil
}
