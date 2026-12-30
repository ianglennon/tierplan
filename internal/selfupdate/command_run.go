// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate/routemount"
)

// runStep is the docker run command that makes the server's container again from another image, and what it lacks.
type runStep struct {
	// Command is for a POSIX shell, one option per line. While something is missing from it, the shell stops with a
	// message before docker starts.
	Command string
	// MissingEnv are the names of the variables the person set. MissingOptions is everything else that is set and not
	// written, by its docker run option where there is one. Both are sorted, never nil, and hold no value.
	MissingEnv, MissingOptions []string
	// Networks are the networks the container is attached to besides the one the command names, each to be connected
	// afterwards. It is sorted and never nil.
	Networks []string
}

// The guards. A POSIX shell that finds the variable of ${NAME:?message} unset or empty, or that of ${NAME?message}
// unset, prints the message and does not run the command the expansion is part of.
const (
	runGuard = `"${COMPLETE_THIS_COMMAND:?add the missing options listed above, then delete this line}"`
	// envOption takes a variable's name. The value is typed by the person and never read by the server (D-54). It may
	// be empty, as the container's can be: only a variable that was not given stops the shell.
	envOption = `-e %[1]s="${SET_%[1]s?type the value of %[1]s}"`
)

// shellName is a name that a shell can have a variable of.
var shellName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// hostOptions is the docker run option of each field of the engine's host config that the command does not write. A
// field that is set and not in here is named by its own name.
var hostOptions = map[string]string{
	"Annotations": "--annotation", "AutoRemove": "--rm", "BlkioDeviceReadBps": "--device-read-bps",
	"BlkioDeviceReadIOps": "--device-read-iops", "BlkioDeviceWriteBps": "--device-write-bps",
	"BlkioDeviceWriteIOps": "--device-write-iops", "BlkioWeight": "--blkio-weight",
	"BlkioWeightDevice": "--blkio-weight-device", "CapAdd": "--cap-add", "CapDrop": "--cap-drop",
	"CgroupParent": "--cgroup-parent", "CgroupnsMode": "--cgroupns", "ContainerIDFile": "--cidfile",
	"CpuCount": "--cpu-count", "CpuPercent": "--cpu-percent", "CpuPeriod": "--cpu-period", "CpuQuota": "--cpu-quota",
	"CpuRealtimePeriod": "--cpu-rt-period", "CpuRealtimeRuntime": "--cpu-rt-runtime", "CpuShares": "--cpu-shares",
	"CpusetCpus": "--cpuset-cpus", "CpusetMems": "--cpuset-mems", "DeviceCgroupRules": "--device-cgroup-rule",
	"DeviceRequests": "--gpus", "Devices": "--device", "Dns": "--dns", "DnsOptions": "--dns-option",
	"DnsSearch": "--dns-search", "ExtraHosts": "--add-host", "IOMaximumBandwidth": "--io-maxbandwidth",
	"IOMaximumIOps": "--io-maxiops", "IpcMode": "--ipc", "Isolation": "--isolation", "Links": "--link",
	"Memory": "--memory", "MemoryReservation": "--memory-reservation", "MemorySwap": "--memory-swap",
	"MemorySwappiness": "--memory-swappiness", "NanoCpus": "--cpus", "OomKillDisable": "--oom-kill-disable",
	"OomScoreAdj": "--oom-score-adj", "PidMode": "--pid", "PidsLimit": "--pids-limit", "Privileged": "--privileged",
	"PublishAllPorts": "--publish-all", "ReadonlyRootfs": "--read-only", "Runtime": "--runtime",
	"SecurityOpt": "--security-opt", "ShmSize": "--shm-size", "StorageOpt": "--storage-opt", "Sysctls": "--sysctl",
	"Tmpfs": "--tmpfs", "UTSMode": "--uts", "Ulimits": "--ulimit", "UsernsMode": "--userns",
	"VolumeDriver": "--volume-driver", "VolumesFrom": "--volumes-from",
}

// The host config of a plain docker run: a field is not set when it is empty, or has the value here (Engine 24 to 29).
var (
	emptyHost = []string{`null`, `false`, `0`, `""`, `[]`, `{}`, `[0,0]`}
	plainHost = map[string]string{
		"CgroupnsMode": `"private"`, "IpcMode": `"private"`, "Isolation": `"default"`, "MemorySwappiness": `-1`,
		"Runtime": `"runc"`, "ShmSize": `67108864`,
	}
)

// runBuilder collects the option lines of a command and the names of what could not be written.
type runBuilder struct {
	options []string
	missing map[string]bool
}

func (b *runBuilder) miss(name string) { b.missing[name] = true }

// option writes flag with value as one argument, or names it when the value cannot be written.
func (b *runBuilder) option(flag, name, value string) {
	quoted, ok := quote(value)
	if !ok {
		b.miss(name)
		return
	}
	b.options = append(b.options, flag+" "+quoted)
}

// runCommand writes the docker run command of the server's container with the image ref (D-12). document is the
// engine's inspect answer for the container, as it was sent. image is what the container's own image gives it; the
// zero value, for an image that could not be read, names everything that could have come from it. data is what the
// data directory is mounted from.
//
// It writes the name, the restart policy, the published ports, the volumes and bind mounts, the network and the added
// groups. A bind of the host's route file gets no line (package routemount). Everything else that is set is named and
// not written, and no value of a variable, a label or a log option is read into the answer. While anything is missing
// the command does not run (D-44, D-54). Every value from Docker passes the quoter (D-13).
func runCommand(document []byte, image dockerx.ImageConfig, data dataMount, ref string) (runStep, error) {
	var doc container.InspectResponse
	// The host config is read a second time as a map, so that a field a newer engine adds is named and not dropped.
	var sent struct{ HostConfig map[string]json.RawMessage }
	if err := errors.Join(json.Unmarshal(document, &doc), json.Unmarshal(document, &sent)); err != nil {
		return runStep{}, fmt.Errorf("read the inspect of TierPlan's own container: %w", err)
	}
	if doc.Config == nil || doc.HostConfig == nil {
		return runStep{}, errors.New("the inspect of TierPlan's own container has no configuration")
	}
	target, ok := positional(ref)
	if !ok {
		return runStep{}, errors.New("the image reference cannot be written into a command")
	}

	b := &runBuilder{missing: map[string]bool{}}
	if name := strings.TrimPrefix(doc.Name, "/"); name == "" {
		b.miss("--name")
	} else {
		b.option("--name", "--name", name)
	}
	b.restart(doc.HostConfig.RestartPolicy)
	b.ports(doc.HostConfig.PortBindings)
	b.mounts(doc, image, data)
	further := b.networks(doc)
	for _, group := range doc.HostConfig.GroupAdd {
		b.option("--group-add", "--group-add", group)
	}
	env := b.env(doc.Config.Env, image.Env)
	b.nameConfig(doc, image)
	b.nameHost(sent.HostConfig, doc.HostConfig)

	step := runStep{
		MissingEnv:     env,
		MissingOptions: append([]string{}, slices.Sorted(maps.Keys(b.missing))...),
		Networks:       further,
	}
	if len(step.MissingEnv)+len(step.MissingOptions) > 0 {
		b.options = append(b.options, runGuard)
	}
	var text strings.Builder
	text.WriteString("docker run -d \\\n")
	for _, o := range b.options {
		text.WriteString("  " + o + " \\\n")
	}
	text.WriteString("  " + target)
	step.Command = text.String()
	return step, nil
}

// noRestart is the restart policy of a container that has none.
const noRestart = string(container.RestartPolicyDisabled)

// restartValue is a restart policy as docker takes it, noRestart for one that was never set.
func restartValue(p container.RestartPolicy) string {
	switch {
	case p.Name == "":
		return noRestart
	case p.Name == container.RestartPolicyOnFailure && p.MaximumRetryCount > 0:
		return string(p.Name) + ":" + strconv.Itoa(p.MaximumRetryCount)
	}
	return string(p.Name)
}

func (b *runBuilder) restart(p container.RestartPolicy) {
	if value := restartValue(p); value != noRestart {
		b.option("--restart", "--restart", value)
	}
}

// ports writes what was asked for, from the host config: the network settings hold what the engine chose.
func (b *runBuilder) ports(bindings network.PortMap) {
	ports := slices.SortedFunc(maps.Keys(bindings), func(x, y network.Port) int {
		return cmp.Or(cmp.Compare(x.Num(), y.Num()), cmp.Compare(x.Proto(), y.Proto()))
	})
	for _, port := range ports {
		inside := strconv.Itoa(int(port.Num()))
		if port.Proto() != network.TCP {
			inside += "/" + string(port.Proto())
		}
		for _, to := range bindings[port] {
			spec := inside
			switch {
			case to.HostIP.Is6():
				spec = "[" + to.HostIP.String() + "]:" + to.HostPort + ":" + inside
			case to.HostIP.IsValid():
				spec = to.HostIP.String() + ":" + to.HostPort + ":" + inside
			case to.HostPort != "":
				spec = to.HostPort + ":" + inside
			}
			b.option("-p", "--publish", spec)
		}
	}
}

// runMount is one volume or bind mount of the command.
type runMount struct {
	kind           mount.Type
	source, target string
	readOnly       bool
	// label is z or Z, the SELinux label a -v can ask for.
	label string
}

// mounts writes the volumes and bind mounts that were asked for, and the data mount also when it was not asked for by
// one of them, a volume by its name even when the engine chose that name, so that the new container has the data
// (D-37). A mount of a part of a volume gets no line, because -v would mount the whole volume.
func (b *runBuilder) mounts(doc container.InspectResponse, image dockerx.ImageConfig, data dataMount) {
	mounts := b.binds(doc.HostConfig.Binds)
	// The folders for which no line is written on purpose, so that none is made up for them below.
	left := map[string]bool{}
	for _, m := range doc.HostConfig.Mounts {
		// The mount of the host's route file is left out on purpose, and is not missing (package routemount).
		if routemount.Is(m.Type, m.Source) {
			continue
		}
		if m.Type != mount.TypeBind && m.Type != mount.TypeVolume {
			name := "--mount"
			switch m.Type {
			case mount.TypeTmpfs, mount.TypeCluster, mount.TypeImage, mount.TypeNamedPipe:
				name += " type=" + string(m.Type)
			case mount.TypeBind, mount.TypeVolume:
			}
			b.miss(name)
			continue
		}
		b.mountOptions(m)
		if m.VolumeOptions != nil && m.VolumeOptions.Subpath != "" {
			left[path.Clean(m.Target)] = true
			continue
		}
		source := m.Source
		if source == "" && data.Kind == mountVolume && path.Clean(m.Target) == data.Destination {
			source = data.Name
		}
		if source == "" {
			b.miss("--volume")
			continue
		}
		mounts = append(mounts, runMount{kind: m.Type, source: source, target: m.Target, readOnly: m.ReadOnly})
	}
	mounted := func(dir string) bool {
		return left[dir] || slices.ContainsFunc(mounts, func(m runMount) bool { return path.Clean(m.target) == dir })
	}
	// --volumes-from carries a subpath without saying so, and only the server's own mount shows it.
	if data.Inside && !mounted(data.Destination) {
		b.miss("--mount volume-subpath")
		left[data.Destination] = true
	}
	// The image's VOLUME, -v with a folder alone and --volumes-from leave no mount in what was asked for.
	if (data.Kind == mountVolume || data.Kind == mountBind) && !mounted(data.Destination) {
		own := runMount{kind: mount.TypeVolume, source: data.Name, target: data.Destination}
		if data.Kind == mountBind {
			own.kind, own.source = mount.TypeBind, data.Source
		}
		own.readOnly = slices.ContainsFunc(doc.Mounts, func(p container.MountPoint) bool {
			return path.Clean(p.Destination) == data.Destination && !p.RW
		})
		if own.source == "" {
			b.miss("--volume")
		} else {
			mounts = slices.Insert(mounts, 0, own)
		}
	}
	for _, m := range mounts {
		b.mount(m)
	}
	// A volume the person added without a name, anywhere else.
	for dir := range doc.Config.Volumes {
		d := path.Clean(dir)
		ofImage := slices.ContainsFunc(image.Volumes, func(v string) bool { return path.Clean(v) == d })
		if !ofImage && d != data.Destination && !mounted(d) {
			b.miss("--volume")
		}
	}
}

// binds reads the -v options: source:destination, and the options after a second colon.
func (b *runBuilder) binds(binds []string) []runMount {
	var mounts []runMount
	for _, bind := range binds {
		if routemount.IsBind(bind) {
			continue
		}
		parts := strings.SplitN(bind, ":", 3)
		if len(parts) < 2 {
			b.miss("--volume")
			continue
		}
		m := runMount{source: parts[0], target: parts[1]}
		if len(parts) == 3 {
			for o := range strings.SplitSeq(parts[2], ",") {
				switch o {
				case "ro":
					m.readOnly = true
				case "z", "Z":
					m.label = o
				case "", "rw", "rprivate", "cached", "delegated", "consistent": // what a mount is without them
				case "shared", "slave", "private", "rshared", "rslave":
					b.miss("--mount bind-propagation")
				case "nocopy":
					b.miss("--mount volume-nocopy")
				default:
					b.miss("--volume")
				}
			}
		}
		mounts = append(mounts, m)
	}
	return mounts
}

// mountOptions names the options of a --mount that a -v cannot carry.
func (b *runBuilder) mountOptions(m mount.Mount) {
	if o := m.BindOptions; o != nil {
		if o.Propagation != "" && o.Propagation != mount.PropagationRPrivate {
			b.miss("--mount bind-propagation")
		}
		if o.NonRecursive {
			b.miss("--mount bind-nonrecursive")
		}
		if o.ReadOnlyNonRecursive || o.ReadOnlyForceRecursive {
			b.miss("--mount bind-recursive")
		}
	}
	if o := m.VolumeOptions; o != nil {
		if o.NoCopy {
			b.miss("--mount volume-nocopy")
		}
		if len(o.Labels) > 0 {
			b.miss("--mount volume-label")
		}
		if o.Subpath != "" {
			b.miss("--mount volume-subpath")
		}
		if d := o.DriverConfig; d != nil {
			if d.Name != "" && d.Name != dockerx.DriverLocal {
				b.miss("--mount volume-driver")
			}
			if len(d.Options) > 0 {
				b.miss("--mount volume-opt")
			}
		}
	}
}

// mount writes one mount: as -v, and as --mount when a path holds a colon, at which -v would split it.
func (b *runBuilder) mount(m runMount) {
	if !strings.Contains(m.source+m.target, ":") {
		var options []string
		if m.readOnly {
			options = append(options, "ro")
		}
		if m.label != "" {
			options = append(options, m.label)
		}
		spec := m.source + ":" + m.target
		if len(options) > 0 {
			spec += ":" + strings.Join(options, ",")
		}
		b.option("-v", "--volume", spec)
		return
	}
	// --mount takes comma-separated values, which these characters would change.
	if strings.ContainsAny(m.source+m.target, ",\"\n") {
		b.miss("--mount")
		return
	}
	spec := "type=" + string(m.kind) + ",source=" + m.source + ",target=" + m.target
	if m.readOnly {
		spec += ",readonly"
	}
	b.option("--mount", "--mount", spec)
}

// networks writes the network the container was started on, when it is not the default bridge, names what was set on
// its attachments and returns the further networks.
func (b *runBuilder) networks(doc container.InspectResponse) []string {
	var attached map[string]*network.EndpointSettings
	if doc.NetworkSettings != nil {
		attached = doc.NetworkSettings.Networks
	}
	mode := doc.HostConfig.NetworkMode
	first := string(mode)
	switch {
	case mode == "" || mode.IsDefault() || mode == network.NetworkBridge:
		first = network.NetworkBridge
		// The command attaches it by itself, also to a container that was disconnected from it since.
		if _, on := attached[network.NetworkBridge]; !on && len(attached) > 0 {
			b.miss("--network")
		}
	case mode.IsHost() || mode.IsNone() || mode.IsContainer():
		b.option("--network", "--network", first)
	default:
		// The mode can hold the network's ID. A network that is gone from the attachments was disconnected since.
		if first = attachedName(attached, first); first == "" {
			b.miss("--network")
		} else {
			b.option("--network", "--network", first)
		}
	}
	further := []string{}
	for _, name := range slices.Sorted(maps.Keys(attached)) {
		b.endpoint(doc, attached[name])
		if name == first {
			continue
		}
		if _, ok := positional(name); ok {
			further = append(further, name)
		} else {
			b.miss("--network")
		}
	}
	return further
}

// attachedName is the name of the attached network that mode names, by its name or its ID, or empty.
func attachedName(attached map[string]*network.EndpointSettings, mode string) string {
	if _, ok := attached[mode]; ok {
		return mode
	}
	for name, e := range attached {
		if e != nil && len(mode) >= 12 && strings.HasPrefix(e.NetworkID, mode) {
			return name
		}
	}
	return ""
}

// endpoint names what a person set on one attachment to a network.
func (b *runBuilder) endpoint(doc container.InspectResponse, e *network.EndpointSettings) {
	if e == nil {
		return
	}
	if c := e.IPAMConfig; c != nil {
		if c.IPv4Address.IsValid() {
			b.miss("--ip")
		}
		if c.IPv6Address.IsValid() {
			b.miss("--ip6")
		}
		if len(c.LinkLocalIPs) > 0 {
			b.miss("--link-local-ip")
		}
	}
	// Older engines list the container's short ID among the aliases by themselves.
	short, name := shortID(doc.ID), strings.TrimPrefix(doc.Name, "/")
	if slices.ContainsFunc(e.Aliases, func(a string) bool { return a != short && a != name }) {
		b.miss("--network-alias")
	}
	if len(e.DriverOpts) > 0 {
		b.miss("--network driver-opt")
	}
	if e.GwPriority != 0 {
		b.miss("--network gw-priority")
	}
	if len(e.Links) > 0 {
		b.miss("--link")
	}
}

// shortID is the first twelve characters of a container's ID, which is its host name unless one was given.
func shortID(id string) string { return id[:min(len(id), 12)] }

// env writes a guarded line for each variable that the image does not set with the same value, and returns their names,
// sorted and never nil. A name that no shell can have a variable of is returned and not written. An entry without =,
// which removes a variable of the image, has no name that is known to be one, so only its option is named.
func (b *runBuilder) env(own, image []string) []string {
	set := map[string]bool{}
	for _, entry := range own {
		if slices.Contains(image, entry) {
			continue
		}
		if name, _, found := strings.Cut(entry, "="); found && name != "" {
			set[name] = true
		} else {
			b.miss("--env")
		}
	}
	names := append([]string{}, slices.Sorted(maps.Keys(set))...)
	for _, name := range names {
		if shellName.MatchString(name) {
			b.options = append(b.options, fmt.Sprintf(envOption, name))
		}
	}
	return names
}

// nameConfig names what the container's configuration has that its image does not give it.
func (b *runBuilder) nameConfig(doc container.InspectResponse, image dockerx.ImageConfig) {
	c := doc.Config
	entrypoint := !slices.Equal(c.Entrypoint, image.Entrypoint)
	for name, set := range map[string]bool{
		"--hostname":    c.Hostname != "" && c.Hostname != shortID(doc.ID),
		"--domainname":  c.Domainname != "",
		"--user":        c.User != image.User,
		"--tty":         c.Tty,
		"--interactive": c.OpenStdin,
		"--workdir":     c.WorkingDir != image.WorkingDir,
		"--entrypoint":  entrypoint,
		// --entrypoint drops the image's command by itself.
		"command":         !slices.Equal(c.Cmd, image.Cmd) && (len(c.Cmd) > 0 || !entrypoint),
		"--stop-signal":   c.StopSignal != "" && c.StopSignal != image.StopSignal,
		"--stop-timeout":  c.StopTimeout != nil,
		"NetworkDisabled": c.NetworkDisabled,
	} {
		if set {
			b.miss(name)
		}
	}
	if c.Healthcheck != nil {
		b.nameHealth(dockerx.HealthCheck(*c.Healthcheck), image.Healthcheck)
	}
	for key, value := range c.Labels {
		if given, ok := image.Labels[key]; ok && given == value {
			continue
		}
		// The key is shown, the value never.
		if _, ok := quote(key); ok {
			b.miss("--label " + key)
		} else {
			b.miss("--label")
		}
	}
	exposed := map[network.Port]bool{}
	for _, text := range image.ExposedPorts {
		if port, err := network.ParsePort(text); err == nil {
			exposed[port] = true
		}
	}
	for port := range c.ExposedPorts {
		if _, published := doc.HostConfig.PortBindings[port]; !published && !exposed[port] {
			b.miss("--expose")
		}
	}
}

// nameHealth names the health check options that differ from the image's.
func (b *runBuilder) nameHealth(own dockerx.HealthCheck, image *dockerx.HealthCheck) {
	var given dockerx.HealthCheck
	if image != nil {
		given = *image
	}
	if !slices.Equal(own.Test, given.Test) {
		if slices.Equal(own.Test, []string{"NONE"}) {
			b.miss("--no-healthcheck")
		} else {
			b.miss("--health-cmd")
		}
	}
	for name, differs := range map[string]bool{
		"--health-interval":       own.Interval != given.Interval,
		"--health-timeout":        own.Timeout != given.Timeout,
		"--health-start-period":   own.StartPeriod != given.StartPeriod,
		"--health-start-interval": own.StartInterval != given.StartInterval,
		"--health-retries":        own.Retries != given.Retries,
	} {
		if differs {
			b.miss(name)
		}
	}
}

// nameHost names every field of the host config that is set and not written. sent is the engine's answer, field by
// field, and hc the same as this build reads it.
func (b *runBuilder) nameHost(sent map[string]json.RawMessage, hc *container.HostConfig) {
	for field, raw := range sent {
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			b.miss(field)
			continue
		}
		value := compact.String()
		switch field {
		case "Binds", "Mounts", "PortBindings", "RestartPolicy", "NetworkMode", "GroupAdd": // written
		case "ConsoleSize": // the size of the terminal it was started from
		case "LogConfig":
			if hc.LogConfig.Type != "" && hc.LogConfig.Type != "json-file" {
				b.miss("--log-driver")
			}
			if len(hc.LogConfig.Config) > 0 {
				b.miss("--log-opt")
			}
		case "MaskedPaths", "ReadonlyPaths":
			// The engine's own lists, which differ between versions. An empty one is what
			// --security-opt systempaths=unconfined leaves.
			if value == "[]" {
				b.miss("--security-opt")
			}
		case "MemorySwappiness":
			// 0 is a setting of its own here, unlike in the fields that are empty with it.
			if value != "null" && value != plainHost[field] {
				b.miss(hostOptions[field])
			}
		case "Init":
			// false is set too: --init=false.
			if value != "null" {
				b.miss("--init")
			}
		default:
			if slices.Contains(emptyHost, value) || value == plainHost[field] {
				continue
			}
			// The engine sets this by itself along with --memory.
			if field == "MemorySwap" && hc.MemorySwap == 2*hc.Memory {
				continue
			}
			b.miss(cmp.Or(hostOptions[field], field))
		}
	}
}
