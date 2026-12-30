// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/routemount"
	"github.com/ianglennon/tierplan/internal/updates"
)

// Difference is one setting of the new container that is not as the old one's (D-28). It has a name and no value,
// since the values can be secrets.
type Difference struct{ Field string }

// dataMountField names a difference of the mount that holds the data directory, which is told apart from the rest.
const dataMountField = "data mount"

// rule is what may differ in one setting.
type rule struct {
	why string
	// differ compares the old value with the new one in place of equality and reports what differs. Nil means that any
	// value of the new container is expected.
	differ differ
}

type differ func(c *comparison, field string, old, created reflect.Value)

// expected is the list of what may differ between the old container and the new one, by setting: a field of the
// inspect, "Config.", "HostConfig.", "Config.Healthcheck.", "NetworkSettings.", "Endpoint." (a network of the
// container) or "Endpoint.IPAMConfig." before it. Every other setting has to be equal, one that a later engine or a
// later version of the moby module adds included, where an empty list or map is the same as none.
var expected map[string]rule

func init() {
	expected = map[string]rule{
		"ID":                      {why: "the new container is another one"},
		"Created":                 {why: "it was made now"},
		"State":                   {why: "the new one has not run yet"},
		"RestartCount":            {why: "it counts the restarts of the old one"},
		"ExecIDs":                 {why: "the commands that run in the old one"},
		"HostnamePath":            {why: "a file the engine keeps for the container"},
		"HostsPath":               {why: "a file the engine keeps for the container"},
		"LogPath":                 {why: "a file the engine keeps for the container"},
		"ResolvConfPath":          {why: "a file the engine keeps for the container"},
		"Image":                   {why: "the other version; the helper checks it against the plan"},
		"ImageManifestDescriptor": {why: "of the other image"},
		"GraphDriver":             {why: "where the engine keeps this container's files"},
		"Storage":                 {why: "where the engine keeps this container's files"},
		"SizeRw":                  {why: "measured when asked for, not a setting"},
		"SizeRootFs":              {why: "measured when asked for, not a setting"},
		"Path":                    {why: "made from the entrypoint and the command, which are compared"},
		"Args":                    {why: "made from the entrypoint and the command, which are compared"},
		"MountLabel":              {why: "an SELinux label the engine picks for each container; a chosen one is in SecurityOpt"},
		"ProcessLabel":            {why: "an SELinux label the engine picks for each container; a chosen one is in SecurityOpt"},
		"AppArmorProfile": {
			why:    "empty before the first start; a chosen profile is in SecurityOpt",
			differ: on(func(c *comparison, field, old, created string) { c.check(field, created == "" || created == old) }),
		},
		"Config":          {why: "compared field by field", differ: on((*comparison).config)},
		"HostConfig":      {why: "compared field by field", differ: on((*comparison).hostConfig)},
		"Mounts":          {why: "compared by where they are mounted", differ: on((*comparison).mounts)},
		"NetworkSettings": {why: "compared network by network", differ: on((*comparison).networkSettings)},

		"Config.Image": {why: "it names the other version"},
		"Config.Hostname": {
			why: "a hostname that is the container's own short ID is the engine's default",
			differ: on(func(c *comparison, field, old, created string) {
				c.check(field, withoutDefault(old, c.old.ID) == withoutDefault(created, c.created.ID))
			}),
		},
		"Config.User":         fromImage(func(i *container.Config) string { return i.User }),
		"Config.WorkingDir":   fromImage(func(i *container.Config) string { return i.WorkingDir }),
		"Config.StopSignal":   fromImage(func(i *container.Config) string { return i.StopSignal }),
		"Config.Entrypoint":   {why: "the old image's may go and the new image's come", differ: on((*comparison).entrypoint)},
		"Config.Cmd":          {why: "the old image's may go and the new image's come", differ: on((*comparison).command)},
		"Config.Env":          {why: "the old image's variables may go and the new image's come", differ: on((*comparison).env)},
		"Config.Labels":       {why: "the old image's labels may go and the new image's come", differ: on((*comparison).labels)},
		"Config.Healthcheck":  {why: "each setting the person did not choose is the new image's", differ: on((*comparison).healthcheck)},
		"Config.ExposedPorts": {why: "the new image's ports may come", differ: on((*comparison).exposedPorts)},
		"Config.Volumes": {
			why:    "the new image's may come, and an anonymous volume of the old one is attached by its name",
			differ: on((*comparison).volumes),
		},

		"HostConfig.Binds":             {why: "in any order", differ: on((*comparison).set)},
		"HostConfig.CapAdd":            {why: "in any order, with or without CAP_", differ: on((*comparison).capabilities)},
		"HostConfig.CapDrop":           {why: "in any order, with or without CAP_", differ: on((*comparison).capabilities)},
		"HostConfig.DeviceCgroupRules": {why: "in any order", differ: on((*comparison).set)},
		"HostConfig.GroupAdd":          {why: "in any order", differ: on((*comparison).set)},
		"HostConfig.Links":             {why: "in any order", differ: on((*comparison).set)},
		"HostConfig.SecurityOpt":       {why: "in any order", differ: on((*comparison).set)},
		"HostConfig.VolumesFrom":       {why: "in any order", differ: on((*comparison).set)},
		"HostConfig.PortBindings":      {why: "in any order", differ: on((*comparison).portBindings)},
		"HostConfig.Mounts":            {why: "an anonymous volume of the old one is attached by its name", differ: on((*comparison).hostMounts)},
		"HostConfig.RestartPolicy":     {why: "no name is the policy no", differ: on((*comparison).restartPolicy)},
		"HostConfig.OomKillDisable":    {why: "not set is off", differ: on(func(c *comparison, field string, old, created *bool) { c.check(field, isTrue(old) == isTrue(created)) })},
		"HostConfig.MaskedPaths":       defaultPaths(updates.IsDefaultMaskedPaths),
		"HostConfig.ReadonlyPaths":     defaultPaths(updates.IsDefaultReadonlyPaths),
		"NetworkSettings.SandboxID":    {why: "the engine assigns it"},
		"NetworkSettings.SandboxKey":   {why: "the engine assigns it"},
		"NetworkSettings.Ports":        {why: "made at the start from the port bindings, which are compared"},
		"NetworkSettings.Networks":     {why: "compared network by network", differ: on((*comparison).networks)},
		"Endpoint.NetworkID":           {why: "the engine assigns it, at the start at the latest"},
		"Endpoint.EndpointID":          {why: "the engine assigns it"},
		"Endpoint.Gateway":             {why: "the engine assigns it"},
		"Endpoint.IPAddress":           {why: "the engine assigns it; a chosen one is in IPAMConfig"},
		"Endpoint.IPPrefixLen":         {why: "the engine assigns it"},
		"Endpoint.IPv6Gateway":         {why: "the engine assigns it"},
		"Endpoint.GlobalIPv6Address":   {why: "the engine assigns it; a chosen one is in IPAMConfig"},
		"Endpoint.GlobalIPv6PrefixLen": {why: "the engine assigns it"},
		"Endpoint.DNSNames":            {why: "made from the names and aliases"},
		"Endpoint.MacAddress":          {why: "the engine picks one, and does not show or ignores a chosen one in places; the helper logs that"},
		"Endpoint.IPAMConfig":          {why: "compared field by field", differ: on((*comparison).ipam)},
		"Endpoint.Links":               {why: "in any order", differ: on((*comparison).set)},
		"Endpoint.Aliases":             {why: "the container's own short ID is an alias the engine adds", differ: on((*comparison).aliases)},
		"Endpoint.IPAMConfig.LinkLocalIPs": {why: "in any order", differ: func(c *comparison, field string, old, created reflect.Value) {
			c.check(field, sameSet(texts(old), texts(created)))
		}},
	}
}

// comparison is one run of Compare.
type comparison struct {
	old, created       container.InspectResponse
	oldImage, newImage container.Config
	// dataDir is the data directory inside the containers, as a clean path.
	dataDir string
	found   map[string]bool
}

// Compare lists what of the created container is not as the old one's and is not on the list of expected differences.
// oldImage and newImage are the configurations of the images the two were made from, which say what neither was asked
// for, and dataDir is the data directory inside the containers. A part that is not there is a difference: what cannot be
// compared is not the same. The mount of the host's route file is left out of the new container (package routemount), so
// it is expected to be the old one without it: one that has the mount differs.
func Compare(old, created container.InspectResponse, oldImage, newImage *container.Config, dataDir string) []Difference {
	old, _ = routemount.Without(old)
	c := &comparison{old: old, created: created, found: map[string]bool{}}
	c.check("ID", created.ID != "" && created.ID != old.ID)
	c.check("Config", old.Config != nil && created.Config != nil)
	c.check("HostConfig", old.HostConfig != nil && created.HostConfig != nil)
	c.check("NetworkSettings", old.NetworkSettings != nil && created.NetworkSettings != nil)
	c.check("image", oldImage != nil && newImage != nil)
	c.check(dataMountField, dataDir != "")
	if len(c.found) == 0 {
		c.oldImage, c.newImage = *oldImage, *newImage
		c.dataMount(path.Clean(dataDir))
		c.fields("", reflect.ValueOf(old), reflect.ValueOf(created), "")
	}
	out := []Difference{}
	for _, field := range slices.Sorted(maps.Keys(c.found)) {
		out = append(out, Difference{Field: field})
	}
	return out
}

func (c *comparison) check(field string, same bool) {
	if !same {
		c.found[field] = true
	}
}

// fields compares two structs field by field, those of an embedded struct as their own. prefix is what a difference is
// reported under, and listed what the list of expected differences has the struct under.
func (c *comparison) fields(prefix string, old, created reflect.Value, listed string) {
	for _, f := range reflect.VisibleFields(old.Type()) {
		if f.Anonymous || !f.IsExported() {
			continue
		}
		field, a, b := prefix+f.Name, old.FieldByIndex(f.Index), created.FieldByIndex(f.Index)
		r, ok := expected[listed+f.Name]
		switch {
		case !ok:
			c.check(field, same(a, b))
		case r.differ != nil:
			r.differ(c, field, a, b)
		}
	}
}

func (c *comparison) config(field string, old, created *container.Config) {
	c.fields(field+".", reflect.ValueOf(*old), reflect.ValueOf(*created), "Config.")
}

func (c *comparison) hostConfig(field string, old, created *container.HostConfig) {
	c.fields(field+".", reflect.ValueOf(*old), reflect.ValueOf(*created), "HostConfig.")
}

// on is a differ for a setting of the type T. A setting that is no longer of that type, in a later version of the moby
// module, is compared as it is.
func on[T any](f func(c *comparison, field string, old, created T)) differ {
	return func(c *comparison, field string, old, created reflect.Value) {
		a, aok := old.Interface().(T)
		b, bok := created.Interface().(T)
		if !aok || !bok {
			c.check(field, same(old, created))
			return
		}
		f(c, field, a, b)
	}
}

// same says whether two values are equal, where a list or a map without entries is the same as none.
func same(a, b reflect.Value) bool {
	switch a.Kind() {
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			return false
		}
		for i := range a.Len() {
			if !same(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Map:
		if a.Len() != b.Len() {
			return false
		}
		for it := a.MapRange(); it.Next(); {
			other := b.MapIndex(it.Key())
			if !other.IsValid() || !same(it.Value(), other) {
				return false
			}
		}
		return true
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return same(a.Elem(), b.Elem())
	case reflect.Struct:
		for i := range a.NumField() {
			// A value with fields of its own that are not exported, an address for one, is compared whole.
			if !a.Type().Field(i).IsExported() {
				return reflect.DeepEqual(a.Interface(), b.Interface())
			}
		}
		for i := range a.NumField() {
			if !same(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a.Interface(), b.Interface())
	}
}

// texts are the entries of a list as they print, for a comparison in any order.
func texts(v reflect.Value) []string {
	out := []string{}
	for i := range v.Len() {
		s, ok := v.Index(i).Interface().(interface{ String() string })
		if ok {
			out = append(out, s.String())
		}
	}
	return out
}

// sameSet says whether two lists hold the same entries, each as often, in any order.
func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

func (c *comparison) set(field string, old, created []string) { c.check(field, sameSet(old, created)) }

func (c *comparison) capabilities(field string, old, created []string) {
	named := func(list []string) []string {
		out := make([]string, len(list))
		for i, name := range list {
			name = strings.ToUpper(name)
			if name != "ALL" && !strings.HasPrefix(name, "CAP_") {
				name = "CAP_" + name
			}
			out[i] = name
		}
		return out
	}
	c.check(field, sameSet(named(old), named(created)))
}

func isTrue(b *bool) bool { return b != nil && *b }

// defaultPaths is the rule of the masked and read-only paths: a create that names none has the engine's defaults, which
// an older engine of the same host had filled in with another list.
func defaultPaths(isDefault func([]string) bool) rule {
	return rule{
		why: "the engine's default paths, which are not the same list on every version of it",
		differ: on(func(c *comparison, field string, old, created []string) {
			c.check(field, sameSet(old, created) || (isDefault(old) && isDefault(created)))
		}),
	}
}

func (c *comparison) restartPolicy(field string, old, created container.RestartPolicy) {
	for _, p := range []*container.RestartPolicy{&old, &created} {
		if p.Name == "" {
			p.Name = container.RestartPolicyDisabled
		}
	}
	c.check(field, same(reflect.ValueOf(old), reflect.ValueOf(created)))
}

func (c *comparison) portBindings(field string, old, created network.PortMap) {
	bound := func(list []network.PortBinding) []string {
		out := make([]string, len(list))
		for i, b := range list {
			address := ""
			if b.HostIP.IsValid() {
				address = b.HostIP.String()
			}
			out[i] = address + " " + b.HostPort
		}
		return out
	}
	for port := range union(old, created) {
		a, aok := old[port]
		b, bok := created[port]
		c.check(field+"["+port.String()+"]", aok == bok && sameSet(bound(a), bound(b)))
	}
}

// union is the keys of two maps.
func union[K comparable, V any](a, b map[K]V) map[K]bool {
	out := map[K]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// What the person chose and what the image gave cannot be told apart where the two are equal: such a setting follows the
// new image, as updates.ForgetImageDefaults makes it.

// fromImage is the rule of a text that the image can give.
func fromImage(of func(*container.Config) string) rule {
	return rule{
		why: "what the old image gave may go and what the new image gives may come",
		differ: on(func(c *comparison, field, old, created string) {
			want := old
			if old == of(&c.oldImage) {
				want = of(&c.newImage)
			}
			c.check(field, created == want)
		}),
	}
}

func (c *comparison) ownEntrypoint() bool {
	return !slices.Equal(c.old.Config.Entrypoint, c.oldImage.Entrypoint)
}

func (c *comparison) entrypoint(field string, old, created []string) {
	want := old
	if !c.ownEntrypoint() {
		want = c.newImage.Entrypoint
	}
	c.check(field, slices.Equal(created, want))
}

// command: the image's command is taken only with the image's entrypoint.
func (c *comparison) command(field string, old, created []string) {
	want := old
	if !c.ownEntrypoint() && slices.Equal(old, c.oldImage.Cmd) {
		want = c.newImage.Cmd
	}
	c.check(field, slices.Equal(created, want))
}

// env reports a variable by its name only.
func (c *comparison) env(field string, old, created []string) {
	byName := func(list []string) map[string][]string {
		out := map[string][]string{}
		for _, entry := range list {
			name, _, _ := strings.Cut(entry, "=")
			out[name] = append(out[name], entry)
		}
		return out
	}
	want := byName(slices.DeleteFunc(slices.Clone(old), func(e string) bool { return slices.Contains(c.oldImage.Env, e) }))
	for name, entries := range byName(c.newImage.Env) {
		if _, own := want[name]; !own {
			want[name] = entries
		}
	}
	have := byName(created)
	for name := range union(want, have) {
		c.check(field+"["+name+"]", sameSet(want[name], have[name]))
	}
}

func (c *comparison) labels(field string, old, created map[string]string) {
	want := maps.Clone(c.newImage.Labels)
	if want == nil {
		want = map[string]string{}
	}
	for k, v := range old {
		if of, ok := c.oldImage.Labels[k]; !ok || of != v {
			want[k] = v
		}
	}
	maps.Copy(want, composeLabels(c.old))
	for k := range union(want, created) {
		a, aok := want[k]
		b, bok := created[k]
		c.check(field+"["+k+"]", aok == bok && a == b)
	}
}

// composeLabels are the labels that the new container of a compose project carries whatever the two images have:
// compose's own, unchanged, so that compose goes on seeing its container (D-22), and selfupdate.FileImageLabel with
// what the compose file said (D-26). There are none for a container that compose did not make.
func composeLabels(old container.InspectResponse) map[string]string {
	if old.Config == nil {
		return nil
	}
	out := selfupdate.ComposeLabels(old.Config.Labels)
	if file := selfupdate.FileImageOf(old.Config.Labels, old.Config.Image); file != "" {
		out[selfupdate.FileImageLabel] = file
	}
	return out
}

// healthcheck compares setting by setting, those a later version adds included (D-58). A setting that is empty was not
// chosen: an empty test is not "no health check".
func (c *comparison) healthcheck(field string, old, created *container.HealthConfig) {
	value := func(h *container.HealthConfig) reflect.Value {
		if h == nil {
			h = &container.HealthConfig{}
		}
		return reflect.ValueOf(*h)
	}
	a, b, oi, ni := value(old), value(created), value(c.oldImage.Healthcheck), value(c.newImage.Healthcheck)
	for _, f := range reflect.VisibleFields(a.Type()) {
		if f.Anonymous || !f.IsExported() {
			continue
		}
		own := a.FieldByIndex(f.Index)
		want := own
		if empty := own.IsZero() || (own.Kind() == reflect.Slice && own.Len() == 0); empty || same(own, oi.FieldByIndex(f.Index)) {
			want = ni.FieldByIndex(f.Index)
		}
		c.check(field+"."+f.Name, same(want, b.FieldByIndex(f.Index)))
	}
}

func (c *comparison) exposedPorts(field string, old, created network.PortSet) {
	want := union(old, c.newImage.ExposedPorts)
	for port := range union(want, union(created, nil)) {
		_, has := created[port]
		c.check(field+"["+port.String()+"]", want[port] == has)
	}
}

func (c *comparison) volumes(field string, old, created map[string]struct{}) {
	want := union(old, c.newImage.Volumes)
	for dir := range union(want, union(created, nil)) {
		_, has := created[dir]
		// A folder that a mount fills is not asked for as a volume: that would make a new, empty one.
		mounted := slices.ContainsFunc(c.created.Mounts, func(m container.MountPoint) bool { return m.Destination == dir })
		c.check(field+"["+dir+"]", (has && want[dir]) || (!has && mounted))
	}
}

// oldVolume is the name of the volume the old container holds at target, and whether it can write to it.
func (c *comparison) oldVolume(target string) (name string, rw, ok bool) {
	for _, m := range c.old.Mounts {
		if m.Type == mount.TypeVolume && m.Name != "" && path.Clean(m.Destination) == path.Clean(target) {
			return m.Name, m.RW, true
		}
	}
	return "", false, false
}

// hostMounts compares what was asked for with --mount, by target. A volume asked for without a name is asked for again
// by the name it got, and so is an anonymous volume that the old container was not asked for this way.
func (c *comparison) hostMounts(field string, old, created []mount.Mount) {
	byTarget := func(list []mount.Mount) map[string][]mount.Mount {
		out := map[string][]mount.Mount{}
		for _, m := range list {
			out[m.Target] = append(out[m.Target], m)
		}
		return out
	}
	a, b := byTarget(old), byTarget(created)
	for target := range union(a, b) {
		want, have := slices.Clone(a[target]), b[target]
		name, rw, held := c.oldVolume(target)
		for i := range want {
			if want[i].Type == mount.TypeVolume && want[i].Source == "" && held {
				want[i].Source = name
			}
		}
		if len(want) == 0 && held {
			want = []mount.Mount{{Type: mount.TypeVolume, Source: name, Target: target, ReadOnly: !rw}}
		}
		c.check(field+"["+target+"]", same(reflect.ValueOf(want), reflect.ValueOf(have)))
	}
}

func (c *comparison) mounts(field string, old, created []container.MountPoint) {
	byDestination := func(list []container.MountPoint) map[string]container.MountPoint {
		out := map[string]container.MountPoint{}
		for _, m := range list {
			// The engine's default for a volume is written z or not at all.
			if m.Type == mount.TypeVolume && m.Mode == "z" {
				m.Mode = ""
			}
			out[m.Destination] = m
		}
		return out
	}
	a, b := byDestination(old), byDestination(created)
	for dir := range union(a, b) {
		name := field + "[" + dir + "]"
		was, had := a[dir]
		is, has := b[dir]
		switch {
		case had && has:
			c.fields(name+".", reflect.ValueOf(was), reflect.ValueOf(is), "Mount.")
		case has && c.freshVolume(is):
		default:
			c.check(name, false)
		}
	}
}

// freshVolume says whether a mount that the old container did not have is the empty volume of a VOLUME line that only
// the new image has. One inside the data directory would hide a part of the data.
func (c *comparison) freshVolume(m container.MountPoint) bool {
	_, declared := c.newImage.Volumes[m.Destination]
	_, before := c.old.Config.Volumes[m.Destination]
	data := strings.TrimSuffix(c.dataDir, "/")
	return m.Type == mount.TypeVolume && declared && !before && m.Destination != c.dataDir && !strings.HasPrefix(m.Destination, data+"/")
}

// dataMount compares the mount that holds the data directory on its own (D-28). The new server must not start on
// another or an empty one, which would look like the loss of everything.
func (c *comparison) dataMount(dir string) {
	c.dataDir = dir
	was, had := selfupdate.DocumentDataMount(c.old, dir)
	is, has := selfupdate.DocumentDataMount(c.created, dir)
	// A folder in memory is empty in every new container.
	c.check(dataMountField, had && has && was.Type != mount.TypeTmpfs &&
		was.Type == is.Type && was.Name == is.Name && was.Source == is.Source && was.Destination == is.Destination && was.RW == is.RW)
}

func (c *comparison) networkSettings(field string, old, created *container.NetworkSettings) {
	c.fields(field+".", reflect.ValueOf(*old), reflect.ValueOf(*created), "NetworkSettings.")
}

// networks reports a network as Networks[name].
func (c *comparison) networks(_ string, old, created map[string]*network.EndpointSettings) {
	for network := range union(old, created) {
		name := "Networks[" + network + "]"
		a, b := old[network], created[network]
		if a == nil || b == nil {
			c.check(name, false)
			continue
		}
		c.fields(name+".", reflect.ValueOf(*a), reflect.ValueOf(*b), "Endpoint.")
	}
}

func (c *comparison) ipam(field string, old, created *network.EndpointIPAMConfig) {
	if old == nil {
		old = &network.EndpointIPAMConfig{}
	}
	if created == nil {
		created = &network.EndpointIPAMConfig{}
	}
	c.fields(field+".", reflect.ValueOf(*old), reflect.ValueOf(*created), "Endpoint.IPAMConfig.")
}

func (c *comparison) aliases(field string, old, created []string) {
	own := func(list []string, id string) []string {
		return slices.DeleteFunc(slices.Clone(list), func(a string) bool { return a == id || a == shortID(id) })
	}
	c.check(field, sameSet(own(old, c.old.ID), own(created, c.created.ID)))
}

func shortID(id string) string { return id[:min(len(id), shortIDLen)] }

func withoutDefault(hostname, id string) string {
	if hostname == shortID(id) {
		return ""
	}
	return hostname
}
