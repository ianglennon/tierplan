// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package launch

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/privdrop"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

const (
	// imageDataDir is the folder the image declares as a volume (Dockerfile).
	imageDataDir = "/data"
	// envDockerGID is the server's setting of the group it joins for the socket, in place of the socket's own.
	envDockerGID = "TIERPLAN_DOCKER_GID"
)

// Spec is the helper's container: what it is called, and what the engine is asked to create. It is the most powerful
// container that TierPlan makes, so it gets the least that works (D-20, D-55): the old image by its ID, the user
// TierPlan drops to with the socket's group, three variables, the mounts that cover the data directory and the socket (of
// a bind mount further up, the data directory's folder alone), no network, a read-only root, no capability and no health check. Nothing else of the server's container comes with it,
// but its label and AppArmor options and its user namespace, without which it may not reach the socket there.
//
// self is the inspect of the server that asks, plan's DataDir and SocketPath are paths inside it, and socketGID is the
// group of the socket file as it sees it.
func Spec(self container.InspectResponse, plan selfupdatewire.Plan, socketGID uint32) (string, *container.Config, *container.HostConfig, error) {
	refuse := func(format string, args ...any) (string, *container.Config, *container.HostConfig, error) {
		return "", nil, nil, fmt.Errorf("the update helper cannot be made: "+format, args...)
	}
	switch {
	case self.Config == nil || self.HostConfig == nil:
		return refuse("the inspect of the server's container has no configuration")
	case plan.UpdateID == "" || plan.From.ImageID == "":
		return refuse("the plan names no update or no image")
	case !path.IsAbs(plan.Server.DataDir) || !path.IsAbs(plan.Server.SocketPath):
		return refuse("the data directory %q or the socket %q is no absolute path", plan.Server.DataDir, plan.Server.SocketPath)
	}
	dataDir, socket := path.Clean(plan.Server.DataDir), path.Clean(plan.Server.SocketPath)
	mounts, err := helperMounts(self, dataDir, socket)
	if err != nil {
		return refuse("%w", err)
	}

	cfg := &container.Config{
		Image:      plan.From.ImageID,
		User:       strconv.Itoa(privdrop.UID) + ":" + strconv.Itoa(privdrop.GID),
		Entrypoint: []string{selfupdatewire.Binary},
		Cmd:        []string{selfupdatewire.HelperCommand},
		Env: []string{
			selfupdatewire.EnvDockerHost + "=unix://" + socket, selfupdatewire.EnvDataDir + "=" + dataDir,
			updatehelper.EnvUpdateID + "=" + plan.UpdateID,
		},
		// The keep label keeps the janitor and a filtered prune away from it.
		Labels: map[string]string{scanwire.RoleLabel: updatehelper.Role, scanwire.KeepLabel: "true"},
		// The image's health check asks a server, which the helper is not.
		Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
	}
	host := &container.HostConfig{
		NetworkMode:    "none",
		ReadonlyRootfs: true,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    securityOptions(self.HostConfig.SecurityOpt),
		UsernsMode:     self.HostConfig.UsernsMode,
		GroupAdd:       groups(self, socketGID),
		Binds:          mounts.binds,
		Mounts:         mounts.mounts,
		// unless-stopped, so that an engine or host restart brings the helper back (D-21, D-52).
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
	}
	// With the data somewhere else, the engine would give the helper a new anonymous volume for the image's.
	if dataDir != imageDataDir && !mounts.at[imageDataDir] {
		host.Tmpfs = map[string]string{imageDataDir: ""}
	}
	return updatehelper.NamePrefix + plan.UpdateID, cfg, host, nil
}

// securityOptions is what the helper is confined by: no new privileges, and the server's label and AppArmor options.
// Another option of the server, an unconfined seccomp among them, is not copied.
func securityOptions(server []string) []string {
	out := []string{"no-new-privileges"}
	for _, o := range server {
		// Engines take both label=... and the older label:...
		name, _, _ := strings.Cut(strings.ReplaceAll(o, ":", "="), "=")
		if name == "label" || name == "apparmor" {
			out = append(out, o)
		}
	}
	return out
}

// groups are the helper's supplementary groups: the socket's, the one the server is told to join in its place, and
// those its container was given.
func groups(self container.InspectResponse, socketGID uint32) []string {
	out := []string{strconv.FormatUint(uint64(socketGID), 10)}
	told := ""
	for _, e := range self.Config.Env {
		if value, ok := strings.CutPrefix(e, envDockerGID+"="); ok {
			told = value
		}
	}
	if gid, err := strconv.ParseUint(told, 10, 32); err == nil {
		out = append(out, strconv.FormatUint(gid, 10))
	}
	seen := map[string]bool{}
	return slices.DeleteFunc(append(out, self.HostConfig.GroupAdd...), func(g string) bool {
		had := seen[g]
		seen[g] = true
		return had
	})
}

// copiedMounts are the helper's mounts, in the form the server's were asked for in, and where they are.
type copiedMounts struct {
	binds  []string
	mounts []mount.Mount
	at     map[string]bool
}

// helperMounts are the mount that covers the data directory, the mount that covers the socket, and those inside the
// data directory, which are part of it: a snapshot written into backups of its own must be there for the helper too.
// Of a bind mount further up than the data directory, only the data directory's folder is mounted (D-39).
func helperMounts(self container.InspectResponse, dataDir, socket string) (copiedMounts, error) {
	out := copiedMounts{at: map[string]bool{}}
	data, ok := selfupdate.DocumentDataMount(self, dataDir)
	if !ok {
		return out, fmt.Errorf("no mount covers the data directory %s", dataDir)
	}
	sock, ok := selfupdate.DocumentDataMount(self, socket)
	if !ok {
		return out, fmt.Errorf("no mount covers the socket %s", socket)
	}
	switch {
	case data.Type == mount.TypeTmpfs || sock.Type == mount.TypeTmpfs:
		return out, errors.New("the data directory or the socket is in memory, which another container cannot have")
	case data.Destination == sock.Destination && data.Destination != dataDir:
		return out, fmt.Errorf("one mount at %s holds both the data directory and the socket, so it would give the helper more than the two",
			data.Destination)
	}

	// A folder in memory over one the two versions talk or go back through would leave the helper with an empty one.
	for at := range self.HostConfig.Tmpfs {
		if err := notOverExchange(path.Clean(at), dataDir); err != nil {
			return out, err
		}
	}
	wanted := []container.MountPoint{data, sock}
	for _, m := range self.Mounts {
		m.Destination = path.Clean(m.Destination)
		switch {
		case !below(m.Destination, dataDir):
		case m.Type == mount.TypeTmpfs:
			if err := notOverExchange(m.Destination, dataDir); err != nil {
				return out, err
			}
		default:
			wanted = append(wanted, m)
		}
	}
	for _, m := range wanted {
		sub := ""
		if m.Destination == data.Destination {
			sub = within(m, dataDir)
		}
		at := path.Join(m.Destination, sub)
		if out.at[at] {
			continue
		}
		if err := out.copy(self.HostConfig, m, sub); err != nil {
			return out, err
		}
		out.at[at] = true
	}
	return out, nil
}

func notOverExchange(at, dataDir string) error {
	for _, dir := range []string{selfupdatewire.Dir, selfupdatewire.BackupsDir} {
		if d := path.Join(dataDir, dir); at == d || below(at, d) {
			return fmt.Errorf("%s is in memory, which the helper cannot have", at)
		}
	}
	return nil
}

// below says whether p lies inside dir, both clean.
func below(p, dir string) bool {
	return p != dir && strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// within is the folder that dir is in the bind mount m, which covers it from further up, and empty when m is mounted at
// dir itself or is no bind mount. The rest of such a folder of the host is not the data, and the compose file and the
// other files of a project can be in it. A volume is mounted whole: it is one of TierPlan's data, and engines before 26
// cannot mount a folder of one.
func within(m container.MountPoint, dir string) string {
	if m.Type != mount.TypeBind || !below(dir, m.Destination) {
		return ""
	}
	return strings.TrimPrefix(strings.TrimPrefix(dir, m.Destination), "/")
}

// copy adds the mount the server has at m, or with sub that folder of it alone. It is copied from what the server's container was asked for with, so that an
// option such as a propagation or an SELinux flag is kept; a mount that was not asked for that way, one of
// --volumes-from, is made from what the engine says is there.
func (c *copiedMounts) copy(host *container.HostConfig, m container.MountPoint, sub string) error {
	target := path.Join(m.Destination, sub)
	for _, bind := range host.Binds {
		// source:target[:options]
		if parts := strings.Split(bind, ":"); len(parts) >= 2 && path.Clean(parts[1]) == m.Destination {
			if sub != "" {
				parts[0], parts[1] = path.Join(parts[0], sub), target
				bind = strings.Join(parts, ":")
			}
			c.binds = append(c.binds, bind)
			return nil
		}
	}
	for _, asked := range host.Mounts {
		if path.Clean(asked.Target) != m.Destination {
			continue
		}
		// A volume asked for without a name has one by now. Without it the engine would make a new, empty one.
		if asked.Type == mount.TypeVolume && asked.Source == "" {
			if m.Name == "" {
				return fmt.Errorf("the volume at %s has no name", m.Destination)
			}
			asked.Source = m.Name
		}
		if sub != "" {
			asked.Source, asked.Target = path.Join(asked.Source, sub), target
		}
		c.mounts = append(c.mounts, asked)
		return nil
	}

	made := mount.Mount{Type: m.Type, Target: target, ReadOnly: !m.RW}
	switch m.Type {
	case mount.TypeBind:
		made.Source = m.Source
		if sub != "" {
			made.Source = path.Join(m.Source, sub)
		}
		if m.Propagation != "" {
			made.BindOptions = &mount.BindOptions{Propagation: m.Propagation}
		}
	case mount.TypeVolume:
		made.Source = m.Name
	}
	if made.Source == "" {
		return fmt.Errorf("the mount at %s of type %s cannot be given to another container", m.Destination, m.Type)
	}
	c.mounts = append(c.mounts, made)
	return nil
}
