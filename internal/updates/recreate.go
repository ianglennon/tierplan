// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates

import (
	"bytes"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
)

// shortIDLen is how many characters of its ID the engine uses as a container's default
// hostname and as its automatic network alias.
const shortIDLen = 12

// OldNameMark and NewNameMark are in the names the update of a container gives the two containers of the swap, each
// followed by the replaced container's short ID: the old one, which is kept as the way back, and the replacement. A
// bulk remove of containers leaves both alone while an update runs (Phase 48, D-19).
const (
	OldNameMark = "-tierplan-old-"
	NewNameMark = "-tierplan-new-"
)

// The engine's default masked and read-only paths, as its daemon/pkg/oci (before 29, oci) has them.
// The read-only ones are the same from 24.0.0 on. The masked ones grew: every engine has those of
// maskedAlways, and maskedLater came with 24.0.9 and 28. From 28 on an engine adds one for each CPU
// that has it. 29 lists them in another order.
var (
	maskedAlways = []string{
		"/proc/acpi", "/proc/asound", "/proc/kcore", "/proc/keys", "/proc/latency_stats", "/proc/sched_debug",
		"/proc/scsi", "/proc/timer_list", "/proc/timer_stats", "/sys/firmware",
	}
	maskedLater     = []string{"/proc/interrupts", "/sys/devices/virtual/powercap"}
	maskedCPU       = regexp.MustCompile(`^/sys/devices/system/cpu/cpu[0-9]+/thermal_throttle$`)
	readonlyDefault = []string{"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"}
)

// IsDefaultMaskedPaths reports whether paths are the masked paths some engine from 24 on gives a container
// nobody chose any for. A default this does not know is taken as chosen and kept, so an agent refuses
// it and nothing is loosened.
func IsDefaultMaskedPaths(paths []string) bool {
	return containsAll(paths, maskedAlways) && !slices.ContainsFunc(paths, func(p string) bool {
		return !slices.Contains(maskedAlways, p) && !slices.Contains(maskedLater, p) && !maskedCPU.MatchString(p)
	})
}

// IsDefaultReadonlyPaths reports whether paths are the engine's default read-only paths.
func IsDefaultReadonlyPaths(paths []string) bool {
	return containsAll(paths, readonlyDefault) && containsAll(readonlyDefault, paths)
}

// containsAll reports whether every one of want is in have.
func containsAll(have, want []string) bool {
	return !slices.ContainsFunc(want, func(p string) bool { return !slices.Contains(have, p) })
}

// RecreateSpec derives the create document of a plain container's replacement from the inspect
// of the container it replaces, with only Config.Image changed (D-07). It is pure: it reads
// its arguments and nothing else, and it never modifies old.
//
// Everything the inspect carries is kept as it is: labels, environment, command, entrypoint,
// user, working directory, restart policy, healthcheck, published ports, named volumes, bind
// mounts, limits and the rest of the host configuration. What the inspect reports as runtime
// state is not: the addresses, gateways and endpoint IDs the engine handed out are left for it
// to hand out again, while the settings somebody chose (aliases, static addresses, MAC address,
// links, driver options) are kept per network.
//
// The old container's anonymous volumes are attached again by their names and dropped from
// Config.Volumes, because Config.Volumes would make the engine create new, empty ones and the
// data would stay behind in the old container's volumes (RESEARCH Pitfall 11). A hostname equal
// to the old container's short ID is the engine's default, so it is reset and the replacement
// gets its own; a hostname somebody set is kept. The old short ID is also taken off every
// network alias, for the same reason.
//
// The masked and read-only paths are left out, each on its own, when they are the engine's defaults:
// an inspect names those for every container, and a create that names any is one the agent's policy
// refuses. The engine then applies its own defaults. Which masked paths a default has depends on the
// engine's version and the host's CPUs, so any list of all of maskedAlways and nothing outside
// maskedLater and the CPU paths is taken for one. A list somebody chose in that shape, for example to
// unmask only /proc/interrupts, is therefore not kept: the replacement gets the engine's default,
// which is usually stricter and may break the workload, and is looser only where that default lacks a
// path the list had. Every other list somebody chose is kept, the empty ones of
// systempaths=unconfined included.
//
// first is the endpoint of the one network the create may carry (Engine 24 takes only one):
// the network the container's network mode names, or the first by name. more holds every other
// network, by network name, for the caller to connect before it starts the replacement. The
// caller treats the returned values as read-only apart from Config.Image: they share their
// maps and slices with old wherever RecreateSpec did not have to change them.
func RecreateSpec(old container.InspectResponse, image string) (cfg *container.Config, host *container.HostConfig, first *network.NetworkingConfig, more map[string]*network.EndpointSettings) {
	oldCfg := container.Config{}
	if old.Config != nil {
		oldCfg = *old.Config
	}
	oldHost := container.HostConfig{}
	if old.HostConfig != nil {
		oldHost = *old.HostConfig
	}
	cfg, host = &oldCfg, &oldHost
	cfg.Image = image

	shortID := old.ID
	if len(shortID) > shortIDLen {
		shortID = shortID[:shortIDLen]
	}
	if shortID != "" && cfg.Hostname == shortID {
		cfg.Hostname = ""
	}

	if IsDefaultMaskedPaths(host.MaskedPaths) {
		host.MaskedPaths = nil
	}
	if IsDefaultReadonlyPaths(host.ReadonlyPaths) {
		host.ReadonlyPaths = nil
	}

	reattachAnonymousVolumes(old, cfg, host)

	more = map[string]*network.EndpointSettings{}
	names := []string{}
	if old.NetworkSettings != nil {
		for name := range old.NetworkSettings.Networks {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return cfg, host, nil, more
	}
	primary := primaryNetwork(string(host.NetworkMode), names)
	for _, name := range names {
		es := keptEndpoint(old.NetworkSettings.Networks[name], old.ID, shortID)
		if name == primary {
			first = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{name: es}}
			continue
		}
		more[name] = es
	}
	return cfg, host, first, more
}

// reattachAnonymousVolumes turns each volume the old container holds without having been asked
// for it by a bind or a mount into an explicit mount of that same volume, and takes its target
// off cfg.Volumes. A mount that asked for a volume without naming one is given the name of the
// volume it got, since as it is it would make a new, empty one. A volume the container reaches
// through VolumesFrom is not in Config.Volumes and is left to VolumesFrom. cfg and host are
// copies of the old container's: only the map and the slice that change are cloned.
func reattachAnonymousVolumes(old container.InspectResponse, cfg *container.Config, host *container.HostConfig) {
	nameUnnamedMounts(old, host)
	asked := map[string]bool{}
	for _, b := range host.Binds {
		if t, ok := bindTarget(b); ok {
			asked[t] = true
		}
	}
	for _, m := range host.Mounts {
		asked[m.Target] = true
	}
	cfg.Volumes = maps.Clone(cfg.Volumes)
	for _, mp := range old.Mounts {
		if mp.Type != mount.TypeVolume || mp.Name == "" || asked[mp.Destination] {
			continue
		}
		if _, declared := cfg.Volumes[mp.Destination]; !declared {
			continue
		}
		host.Mounts = append(slices.Clone(host.Mounts), mount.Mount{
			Type: mount.TypeVolume, Source: mp.Name, Target: mp.Destination, ReadOnly: !mp.RW,
		})
		delete(cfg.Volumes, mp.Destination)
		asked[mp.Destination] = true
	}
}

// nameUnnamedMounts puts into each volume mount of host that names no volume the name of the one the old container has
// at its target (--mount type=volume,target=/data).
func nameUnnamedMounts(old container.InspectResponse, host *container.HostConfig) {
	cloned := false
	for i, m := range host.Mounts {
		if m.Type != mount.TypeVolume || m.Source != "" {
			continue
		}
		at := slices.IndexFunc(old.Mounts, func(mp container.MountPoint) bool {
			return mp.Type == mount.TypeVolume && mp.Name != "" && path.Clean(mp.Destination) == path.Clean(m.Target)
		})
		if at < 0 {
			continue
		}
		if !cloned {
			host.Mounts, cloned = slices.Clone(host.Mounts), true
		}
		host.Mounts[i].Source = old.Mounts[at].Name
	}
}

// bindTarget is the container path of a "source:target[:options]" bind, and false for a bind
// that does not have one.
func bindTarget(b string) (string, bool) {
	parts := strings.Split(b, ":")
	if len(parts) < 2 {
		return "", false
	}
	return parts[1], true
}

// primaryNetwork picks the network the create carries: the one the network mode names ("default"
// is the bridge), else the first of names, which is sorted.
func primaryNetwork(mode string, names []string) string {
	if mode == "default" {
		mode = "bridge"
	}
	if slices.Contains(names, mode) {
		return mode
	}
	return names[0]
}

// keptEndpoint is the part of an attachment somebody chose, as a fresh value: the aliases but
// the old container's ID, the static addresses, the MAC address somebody set, the links, the
// driver options and the gateway priority. The addresses and IDs the engine assigned are left
// out, and so is a MAC address the engine derived from the old address (engineMAC): kept, it
// would no longer match the replacement's own address and could be handed out a second time to
// the next container that takes the old one's.
func keptEndpoint(in *network.EndpointSettings, id, shortID string) *network.EndpointSettings {
	out := &network.EndpointSettings{}
	if in == nil {
		return out
	}
	out.IPAMConfig = in.IPAMConfig.Copy()
	out.Links = slices.Clone(in.Links)
	out.DriverOpts = maps.Clone(in.DriverOpts)
	out.GwPriority = in.GwPriority
	if !engineMAC(in) {
		out.MacAddress = slices.Clone(in.MacAddress)
	}
	for _, a := range in.Aliases {
		if a == id || (shortID != "" && a == shortID) {
			continue
		}
		out.Aliases = append(out.Aliases, a)
	}
	return out
}

// engineMAC reports whether the endpoint's MAC address is one the engine derived from an IPv4
// address: 02:42 followed by the four bytes of the address. The address is the one the endpoint
// has now, or the static one it asks for when the container is stopped. A MAC address somebody
// set is never read as derived unless it is exactly that, and one whose address is not known is
// kept.
func engineMAC(es *network.EndpointSettings) bool {
	mac := []byte(es.MacAddress)
	if len(mac) != 6 || mac[0] != 0x02 || mac[1] != 0x42 {
		return false
	}
	ip := es.IPAddress
	if !ip.IsValid() && es.IPAMConfig != nil {
		ip = es.IPAMConfig.IPv4Address
	}
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	return bytes.Equal(mac[2:], b[:])
}

// ForgetImageDefaults takes out of cfg what the old image contributed and the person did not
// choose, so the replacement takes it from the new image instead of keeping the old image's
// value. image is the config of the image the old container ran, which the inspect of that image
// gives. A value counts as the image's when it is exactly what the image has: the same
// environment entries, the same labels, the same entrypoint and command, the same settings of the
// health check, working directory, user and stop signal. cfg is a copy of the old container's
// config (RecreateSpec); only fields are replaced here and the old container's own maps, slices
// and health check are never written.
//
// The health check is compared setting by setting (D-58). The inspect carries it as the engine
// merged it from what the person set and what the image has, so to keep it whole because one
// setting is the person's would carry all the old image's other settings to the new image.
//
// What the inspect cannot tell is a value the person set to the very value the image had: it is
// read as the image's and follows the new image. A command the person gave stays, and so does an
// entrypoint that is not the image's. The image's exposed ports are not taken out, since a
// published port is also exposed and the two cannot be told apart from the config alone.
func ForgetImageDefaults(cfg, image *container.Config) {
	if cfg == nil || image == nil {
		return
	}
	// The engine takes the image's command only when the container sets no entrypoint, so a
	// command is the image's only while the entrypoint is.
	if slices.Equal(cfg.Entrypoint, image.Entrypoint) {
		cfg.Entrypoint = nil
		if slices.Equal(cfg.Cmd, image.Cmd) {
			cfg.Cmd = nil
		}
	}
	if len(cfg.Env) > 0 && len(image.Env) > 0 {
		baked := make(map[string]bool, len(image.Env))
		for _, e := range image.Env {
			baked[e] = true
		}
		kept := make([]string, 0, len(cfg.Env))
		for _, e := range cfg.Env {
			if !baked[e] {
				kept = append(kept, e)
			}
		}
		cfg.Env = kept
	}
	if len(cfg.Labels) > 0 && len(image.Labels) > 0 {
		kept := make(map[string]string, len(cfg.Labels))
		for k, v := range cfg.Labels {
			if iv, ok := image.Labels[k]; ok && iv == v {
				continue
			}
			kept[k] = v
		}
		cfg.Labels = kept
	}
	cfg.Healthcheck = ownHealthcheck(cfg.Healthcheck, image.Healthcheck)
	if cfg.WorkingDir == image.WorkingDir {
		cfg.WorkingDir = ""
	}
	if cfg.User == image.User {
		cfg.User = ""
	}
	if cfg.StopSignal == image.StopSignal {
		cfg.StopSignal = ""
	}
}

// ownHealthcheck is what of the health check hc is not the image's: a copy with every setting that equals the image's left
// empty, which the engine takes from the image of a create, and nil when no setting is left. hc is not written.
func ownHealthcheck(hc, image *container.HealthConfig) *container.HealthConfig {
	if hc == nil || image == nil {
		return hc
	}
	own := *hc
	if slices.Equal(own.Test, image.Test) {
		own.Test = nil
	}
	if own.Interval == image.Interval {
		own.Interval = 0
	}
	if own.Timeout == image.Timeout {
		own.Timeout = 0
	}
	if own.StartPeriod == image.StartPeriod {
		own.StartPeriod = 0
	}
	if own.StartInterval == image.StartInterval {
		own.StartInterval = 0
	}
	if own.Retries == image.Retries {
		own.Retries = 0
	}
	if len(own.Test) == 0 && own.Interval == 0 && own.Timeout == 0 && own.StartPeriod == 0 && own.StartInterval == 0 && own.Retries == 0 {
		return nil
	}
	return &own
}
