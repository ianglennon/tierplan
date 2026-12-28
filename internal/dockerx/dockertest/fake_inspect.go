// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
)

var _ = registerFakeHandler((*Fake).serveInspect)

// inspectContainer matches /containers/{id}/json.
var inspectContainer = regexp.MustCompile(`^/containers/([^/]+)/json$`)

// FakeInspect is what a FakeContainer reports only when it is inspected. The zero
// value is a container with no variables, no command and the default log driver.
type FakeInspect struct {
	// Env is the "NAME=value" strings of Config.Env. A container whose Env is nil
	// reports DB_PASSWORD=hunter2, so a test that must never see a value can prove it.
	Env        []string
	Cmd        []string
	Entrypoint []string
	WorkingDir string
	User       string
	Tty        bool
	// Healthcheck is Config.Healthcheck of the inspect: the container's health check, nil for none.
	Healthcheck *container.HealthConfig
	// ExitCode, StartedAt, FinishedAt, OOMKilled, Error and RestartCount are State and
	// RestartCount of the inspect document.
	ExitCode     int
	StartedAt    string
	FinishedAt   string
	OOMKilled    bool
	Error        string
	RestartCount int
	// SizeRw is the size of the container's writable layer. The inspect carries it only when the
	// request asks for the size (size=1), and zero sends none, as an engine that did not measure.
	SizeRw int64
	// MemoryBytes and NanoCPUs are the container's own limits, HostConfig.Memory and
	// HostConfig.NanoCPUs; zero is no limit.
	MemoryBytes, NanoCPUs int64
	// LogType and LogOptions are HostConfig.LogConfig.
	LogType    string
	LogOptions map[string]string
	// MountModes maps a Mounts entry to its Mode ("ro", "z"); a mode with ro in it makes the
	// mount read-only in the list as well.
	MountModes map[string]string
	// MountTargets maps a Mounts entry to where it appears in the container; the default
	// is /mnt.
	MountTargets map[string]string
	// ImageID is the ID of the image the container was created from, as the inspect shows it in Image.
	// The default is a made-up ID that no image of the fake has.
	ImageID string
	// Document, when set, is the inspect document the container answers, as the engine would document a
	// container made from a compose service (a test builds it from the prepared service). The ID, the
	// state and the container's own labels, which the FakeContainer carries, are put into it when it
	// leaves them empty, so one fake container can stand for a whole stack.
	Document *container.InspectResponse
	// Files are the files whose stat the container answers, by their path (fake_archive.go). ArchiveStatus, when set,
	// is the status every such question gets instead, as a socket proxy refuses it. OnArchiveStat, when set, runs
	// before each answer.
	Files         map[string]FakeFile
	ArchiveStatus int
	OnArchiveStat func()
}

// serveInspect answers GET /containers/{id}/json with the restart policy, the
// variables (a secret by default, to prove it is never read unmasked), labels,
// mounts, networks with their aliases, the log config and the health. An ID the
// daemon does not know, and that has no restart policy either, is the 404 a real one
// gives.
func (f *Fake) serveInspect(w http.ResponseWriter, r *http.Request, p string, cfg FakeConfig) bool {
	m := inspectContainer.FindStringSubmatch(p)
	if m == nil || m[1] == "json" || r.Method != http.MethodGet {
		return false
	}
	id := m[1]
	found, known := cfg.resolveContainer(id)
	if known {
		id = found.ID
	}
	policy, hasPolicy := cfg.RestartPolicies[id]
	if !known && !hasPolicy {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "No such container: " + id})
		return true
	}
	name, retries, _ := strings.Cut(policy, ":")
	max, _ := strconv.Atoi(retries)
	resp := container.InspectResponse{
		ID:   id,
		Name: "/" + id,
		Config: &container.Config{
			Env: []string{"DB_PASSWORD=hunter2"},
		},
		HostConfig: &container.HostConfig{
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyMode(name), MaximumRetryCount: max},
			Resources:     container.Resources{Memory: found.Inspect.MemoryBytes, NanoCPUs: found.Inspect.NanoCPUs},
		},
		State: &container.State{},
	}
	if known {
		in := found.Inspect
		resp.Image = "sha256:" + strings.Repeat("0", 12) + found.ID
		if in.ImageID != "" {
			resp.Image = in.ImageID
		}
		resp.Config.Image = found.Image
		resp.Config.Labels = found.Labels
		resp.Config.StopTimeout = found.StopTimeout
		resp.Config.StopSignal = found.StopSignal
		if in.Env != nil {
			resp.Config.Env = in.Env
		}
		resp.Config.Cmd, resp.Config.Entrypoint = in.Cmd, in.Entrypoint
		resp.Config.WorkingDir, resp.Config.User, resp.Config.Tty = in.WorkingDir, in.User, in.Tty
		resp.Config.Healthcheck = in.Healthcheck
		resp.RestartCount = in.RestartCount
		resp.State.Running = found.State == "running"
		resp.State.Paused = found.State == "paused"
		resp.State.Status = container.ContainerState(found.State)
		resp.State.ExitCode, resp.State.StartedAt, resp.State.FinishedAt = in.ExitCode, in.StartedAt, in.FinishedAt
		resp.State.OOMKilled, resp.State.Error = in.OOMKilled, in.Error
		if found.Health != "" {
			resp.State.Health = &container.Health{Status: container.HealthStatus(found.Health)}
		}
		if len(found.Names) > 0 {
			resp.Name = found.Names[0]
		}
		if in.LogType != "" {
			resp.HostConfig.LogConfig = container.LogConfig{Type: in.LogType, Config: in.LogOptions}
		}
		for _, mn := range found.Mounts {
			mp := container.MountPoint{Type: mount.TypeVolume, Name: mn, Source: "/var/lib/docker/volumes/" + mn + "/_data", Destination: "/mnt", RW: true}
			if strings.HasPrefix(mn, "/") {
				mp = container.MountPoint{Type: mount.TypeBind, Source: mn, Destination: "/mnt", RW: true}
			}
			mp.Mode = in.MountModes[mn]
			if to := in.MountTargets[mn]; to != "" {
				mp.Destination = to
			}
			mp.RW = !strings.Contains(mp.Mode, "ro")
			resp.Mounts = append(resp.Mounts, mp)
		}
		resp.NetworkSettings = &container.NetworkSettings{Ports: network.PortMap{}, Networks: map[string]*network.EndpointSettings{}}
		for _, fp := range found.Ports {
			if fp.Public == 0 {
				continue
			}
			port, err := network.ParsePort(strconv.Itoa(int(fp.Private)) + "/" + fp.Type)
			if err != nil {
				continue
			}
			b := network.PortBinding{HostPort: strconv.Itoa(int(fp.Public))}
			if fp.IP != "" {
				b.HostIP = netip.MustParseAddr(fp.IP)
			}
			resp.NetworkSettings.Ports[port] = append(resp.NetworkSettings.Ports[port], b)
		}
		for netName, ep := range found.Networks {
			es := &network.EndpointSettings{NetworkID: ep.NetworkID, Aliases: ep.Aliases}
			if ep.IPv4 != "" {
				es.IPAddress = netip.MustParseAddr(ep.IPv4)
			}
			if ep.IPv6 != "" {
				es.GlobalIPv6Address = netip.MustParseAddr(ep.IPv6)
			}
			if ep.MAC != "" {
				_ = es.MacAddress.UnmarshalText([]byte(ep.MAC))
			}
			resp.NetworkSettings.Networks[netName] = es
		}
	}
	if known && r.URL.Query().Get("size") == "1" && found.Inspect.SizeRw != 0 {
		size := found.Inspect.SizeRw
		resp.SizeRw = &size
	}
	if known {
		found.document(&resp)
	}
	if known && found.Inspect.Document != nil {
		live := resp.HostConfig.RestartPolicy
		resp = found.Inspect.documentFor(resp)
		if !alive(found.State) {
			resp.NetworkSettings = whileDown(resp.NetworkSettings, found.State == "created")
		}
		// A restart policy that cfg names, or a write gave, is the one the engine shows.
		if hasPolicy && resp.HostConfig != nil {
			host := *resp.HostConfig
			host.RestartPolicy = live
			resp.HostConfig = &host
		}
	}
	if cfg.AlterInspect != nil {
		cfg.AlterInspect(&resp)
	}
	writeJSON(w, http.StatusOK, resp)
	return true
}

// neverStarted is the time the engine gives for what has not happened.
const neverStarted = "0001-01-01T00:00:00Z"

// document adds to resp what only a container made through the fake, or one the fake did something to, has: the
// configuration, mounts and published ports of its create, the endpoint settings that were asked for, the health
// checks, and, as on the engine, no address or endpoint on a network while it does not run. Nor a MAC address, so a
// stopped container no longer shows a chosen one (D-60). One that never ran does show the MAC address that was chosen
// for it, as Engine 29 does (Engine 24 does not).
func (c FakeContainer) document(resp *container.InspectResponse) {
	up := alive(c.State)
	started := c.run != nil && c.run.startedAt != ""
	if c.run != nil && c.run.checked && resp.State.Health != nil {
		resp.State.Health.FailingStreak, resp.State.Health.Log = c.run.failing, c.run.health
	}
	if c.made != nil {
		cfg := jsonCopy(c.made.config)
		cfg.Image = c.Image
		resp.Config = &cfg
		host := jsonCopy(c.made.host)
		host.RestartPolicy = resp.HostConfig.RestartPolicy
		host.RestartPolicy.Name = cmp.Or(host.RestartPolicy.Name, container.RestartPolicyDisabled)
		resp.HostConfig = &host
		resp.Mounts = c.made.mounts(resp.ID)
		if up {
			resp.NetworkSettings.Ports = c.made.ports()
		}
		resp.State.StartedAt = cmp.Or(resp.State.StartedAt, neverStarted)
		resp.State.FinishedAt = cmp.Or(resp.State.FinishedAt, neverStarted)
	}
	for i, name := range slices.Sorted(maps.Keys(resp.NetworkSettings.Networks)) {
		es := resp.NetworkSettings.Networks[name]
		if asked := c.Networks[name].asked; asked != nil {
			es.IPAMConfig, es.Links, es.DriverOpts, es.GwPriority = asked.IPAMConfig, asked.Links, asked.DriverOpts, asked.GwPriority
		}
		switch {
		case !up && (c.made != nil || c.run != nil):
			es.IPAddress, es.GlobalIPv6Address, es.EndpointID = netip.Addr{}, netip.Addr{}, ""
			if c.made != nil && !started {
				// Its MacAddress is the chosen one or none.
				es.NetworkID = ""
			} else {
				es.MacAddress = nil
			}
		case c.made != nil:
			es.EndpointID = hexName(resp.ID, name)
			if len(es.MacAddress) == 0 {
				es.MacAddress = network.HardwareAddr{0x02, 0x42, 0x0a, 0x63, 0x00, byte(i + 2)}
			}
		}
	}
}

// whileDown is what an engine shows of s for a container that does not run: no address, endpoint or published port, and
// no MAC address, so a chosen one is gone once it has stopped (D-60). One that never ran keeps the chosen address, as on
// Engine 29. s is the test's document and is not written to.
func whileDown(s *container.NetworkSettings, neverRan bool) *container.NetworkSettings {
	if s == nil {
		return nil
	}
	out := jsonCopy(*s)
	out.Ports = network.PortMap{}
	for _, es := range out.Networks {
		es.IPAddress, es.GlobalIPv6Address, es.EndpointID = netip.Addr{}, netip.Addr{}, ""
		if !neverRan {
			es.MacAddress = nil
		}
	}
	return &out
}

// mounts is the Mounts of a container made through the fake: its binds, its mounts and an anonymous volume for every
// folder of Config.Volumes that neither of them fills.
func (m *fakeMade) mounts(id string) []container.MountPoint {
	volumeAt := func(name, target string) container.MountPoint {
		return container.MountPoint{
			Type: mount.TypeVolume, Name: name, Source: "/var/lib/docker/volumes/" + name + "/_data", Destination: target,
			Driver: "local", RW: true,
		}
	}
	var out []container.MountPoint
	for _, bind := range m.host.Binds {
		source, rest, ok := strings.Cut(bind, ":")
		if !ok {
			continue
		}
		target, mode, _ := strings.Cut(rest, ":")
		mp := container.MountPoint{Type: mount.TypeBind, Source: source, Destination: target, Propagation: mount.PropagationRPrivate}
		if !strings.HasPrefix(source, "/") {
			mp = volumeAt(source, target)
			mode = cmp.Or(mode, "z")
		}
		mp.Mode, mp.RW = mode, !slices.Contains(strings.Split(mode, ","), "ro")
		out = append(out, mp)
	}
	for _, mt := range m.host.Mounts {
		mp := container.MountPoint{Type: mt.Type, Source: mt.Source, Destination: mt.Target}
		switch mt.Type {
		case mount.TypeVolume:
			mp = volumeAt(cmp.Or(mt.Source, hexName(id, mt.Target)), mt.Target)
			mp.Mode = "z"
		case mount.TypeBind:
			mp.Propagation = mount.PropagationRPrivate
		}
		mp.RW = !mt.ReadOnly
		out = append(out, mp)
	}
	for _, target := range slices.Sorted(maps.Keys(m.config.Volumes)) {
		if !slices.ContainsFunc(out, func(mp container.MountPoint) bool { return mp.Destination == target }) {
			out = append(out, volumeAt(hexName(id, target), target))
		}
	}
	return out
}

// ports is NetworkSettings.Ports of a running container made through the fake: the exposed ports, and for each
// published one its bindings, on both address families where no address was asked for.
func (m *fakeMade) ports() network.PortMap {
	out := network.PortMap{}
	for port := range m.config.ExposedPorts {
		out[port] = nil
	}
	free := 32768
	for _, port := range slices.SortedFunc(maps.Keys(m.host.PortBindings), func(a, b network.Port) int { return strings.Compare(a.String(), b.String()) }) {
		for _, b := range m.host.PortBindings[port] {
			if b.HostPort == "" {
				b.HostPort = strconv.Itoa(free)
				free++
			}
			if b.HostIP.IsValid() {
				out[port] = append(out[port], b)
				continue
			}
			for _, ip := range []netip.Addr{netip.IPv4Unspecified(), netip.IPv6Unspecified()} {
				out[port] = append(out[port], network.PortBinding{HostIP: ip, HostPort: b.HostPort})
			}
		}
	}
	return out
}

// hexName is a 64 character hex name that stays the same for the same parts, as the engine names an anonymous volume
// or an endpoint.
func hexName(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(parts, "/"))))
}

// documentFor is the document a FakeInspect.Document stands for, with what the document leaves out taken
// from base (the ID, the name, the image ID, the state and the labels of the container).
func (in FakeInspect) documentFor(base container.InspectResponse) container.InspectResponse {
	doc := *in.Document
	doc.ID = base.ID
	if doc.Name == "" {
		doc.Name = base.Name
	}
	if doc.Image == "" {
		doc.Image = base.Image
	}
	if in.ImageID != "" {
		doc.Image = in.ImageID
	}
	if doc.State == nil {
		doc.State = base.State
	}
	cfg := container.Config{}
	if doc.Config != nil {
		cfg = *doc.Config
	}
	labels := map[string]string{}
	for k, v := range cfg.Labels {
		labels[k] = v
	}
	for k, v := range base.Config.Labels {
		labels[k] = v
	}
	cfg.Labels = labels
	doc.Config = &cfg
	return doc
}
