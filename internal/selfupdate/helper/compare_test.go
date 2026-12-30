// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"encoding/json"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/selfupdate"
)

// The files testdata/inspect-24.json and testdata/inspect-29.json are pairs recorded on 2026-12-26 from throwaway
// privileged docker:24-dind (24.0.9, API 1.43) and docker:29-dind (29.10.0, API 1.56) engines, which were removed
// afterwards. Inside each, two small images were built from alpine: tp:old and tp:new, with TierPlan's shape (an
// entrypoint, a command, VOLUME /data, a health check, labels and variables) and, on purpose, another value of each in
// the new one, and a second VOLUME. An old server was started from tp:old, inspected while it ran, stopped and renamed,
// and its successor was created from tp:new with updates.RecreateSpec, ForgetImageDefaults and the chosen MAC
// addresses, as the helper does it (every network in the create from API 1.44 on, the others connected below it), and
// inspected before any start. The documents are the engine's own JSON; the old image's and the new image's are their
// Config. The values in them are made up.
//
// The pairs: documented is docker run with the options of README.md and docs/upgrade.md and every other one that
// TierPlan's install shapes allow (two networks with a static address, an alias and a chosen MAC address, limits,
// capabilities, a read-only root and so on), smallest is docker run with the image alone, mountflags has anonymous
// volumes asked for by --mount and -v and a data directory of its own, and hostnet is the host's network with a
// hostname, a command and a health check of the person's own.
type recordedPair struct {
	DataDir  string                    `json:"dataDir"`
	Old      container.InspectResponse `json:"old"`
	Created  container.InspectResponse `json:"created"`
	OldImage container.Config          `json:"oldImage"`
	NewImage container.Config          `json:"newImage"`
}

var recordedEngines = []string{"24", "29"}

// recorded are the pairs with the new container as the helper makes it today: the documented pair was recorded when the
// mount of /proc/1/net/route was carried over, and it is taken out of its new container (routemount_test.go).
func recorded(t *testing.T, engine string) map[string]recordedPair {
	t.Helper()
	pairs := recordedAsItWas(t, engine)
	for name, p := range pairs {
		withoutRouteBind(&p.Created)
		pairs[name] = p
	}
	return pairs
}

// recordedAsItWas are the pairs as the engines answered.
func recordedAsItWas(t *testing.T, engine string) map[string]recordedPair {
	t.Helper()
	raw, err := os.ReadFile("testdata/inspect-" + engine + ".json") //nolint:gosec // a file of the repository
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Pairs map[string]recordedPair `json:"pairs"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Pairs
}

func clone[T any](t *testing.T, v T) (out T) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (p recordedPair) compare() []string {
	return fields(Compare(p.Old, p.Created, &p.OldImage, &p.NewImage, p.DataDir))
}

func fields(ds []Difference) []string {
	out := []string{}
	for _, d := range ds {
		out = append(out, d.Field)
	}
	return out
}

// named says whether a difference is of the field, of a part of it or of an entry of it.
func named(found []string, field string) bool {
	return slices.ContainsFunc(found, func(f string) bool {
		rest, ok := strings.CutPrefix(f, field)
		return ok && (rest == "" || rest[0] == '.' || rest[0] == '[')
	})
}

func TestCompareRecorded(t *testing.T) {
	for _, engine := range recordedEngines {
		pairs := recorded(t, engine)
		if len(pairs) != 4 {
			t.Fatalf("engine %s: %d recorded pairs", engine, len(pairs))
		}
		for name, p := range pairs {
			t.Run(engine+"/"+name, func(t *testing.T) {
				if got := p.compare(); len(got) != 0 {
					t.Errorf("differences: %v", got)
				}
			})
		}
	}
}

// another gives v a value it did not have.
func another(t *testing.T, v reflect.Value) {
	t.Helper()
	if v.Type() == reflect.TypeFor[netip.Addr]() {
		v.Set(reflect.ValueOf(netip.AddrFrom4([4]byte{10, 9, 9, 9})))
		return
	}
	if v.Type() == reflect.TypeFor[network.Port]() {
		v.Set(reflect.ValueOf(network.MustParsePort("9/tcp")))
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(v.String() + "x")
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(v.Int() + 1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(v.Uint() + 1)
	case reflect.Slice:
		el := reflect.New(v.Type().Elem()).Elem()
		another(t, el)
		v.Set(reflect.Append(v, el))
	case reflect.Array:
		another(t, v.Index(0))
	case reflect.Map:
		if v.IsNil() {
			v.Set(reflect.MakeMap(v.Type()))
		}
		key := reflect.New(v.Type().Key()).Elem()
		another(t, key)
		v.SetMapIndex(key, reflect.Zero(v.Type().Elem()))
	case reflect.Pointer:
		el := reflect.New(v.Type().Elem())
		if !v.IsNil() {
			el.Elem().Set(v.Elem())
		}
		another(t, el.Elem())
		v.Set(el)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				another(t, v.Field(i))
				return
			}
		}
		t.Fatalf("no value to change in %s", v.Type())
	default:
		t.Fatalf("no other value for a %s", v.Type())
	}
}

// everyField changes each field of the struct that in picks out of the created container, one at a time, and asks that
// the change is reported under prefix, unless the list expects any value there.
func everyField(t *testing.T, base recordedPair, typ reflect.Type, prefix, listed string, in func(*container.InspectResponse) reflect.Value) {
	t.Helper()
	for _, f := range reflect.VisibleFields(typ) {
		// The parts that are gone through field by field have a call of their own below.
		if f.Anonymous || !f.IsExported() || slices.Contains([]string{"Config", "HostConfig", "NetworkSettings"}, prefix+f.Name) {
			continue
		}
		p := base
		p.Created = clone(t, base.Created)
		another(t, in(&p.Created).FieldByIndex(f.Index))
		got := p.compare()
		if r, ok := expected[listed+f.Name]; ok && r.differ == nil {
			if len(got) != 0 {
				t.Errorf("%s%s is on the list of expected differences, and is reported: %v", prefix, f.Name, got)
			}
			continue
		}
		want := prefix + f.Name
		if want == "NetworkSettings.Networks" {
			want = "Networks"
		}
		if !named(got, want) {
			t.Errorf("a change of %s%s is not reported by its name: %v", prefix, f.Name, got)
		}
	}
}

func TestCompareEveryField(t *testing.T) {
	base := recorded(t, "29")["documented"]
	if got := base.compare(); len(got) != 0 {
		t.Fatalf("the pair to start from differs: %v", got)
	}
	for name, why := range expected {
		if why.why == "" {
			t.Errorf("%s is expected for no reason", name)
		}
	}
	everyField(t, base, reflect.TypeFor[container.InspectResponse](), "", "", func(d *container.InspectResponse) reflect.Value {
		return reflect.ValueOf(d).Elem()
	})
	everyField(t, base, reflect.TypeFor[container.Config](), "Config.", "Config.", func(d *container.InspectResponse) reflect.Value {
		return reflect.ValueOf(d.Config).Elem()
	})
	everyField(t, base, reflect.TypeFor[container.HostConfig](), "HostConfig.", "HostConfig.", func(d *container.InspectResponse) reflect.Value {
		return reflect.ValueOf(d.HostConfig).Elem()
	})
	everyField(t, base, reflect.TypeFor[container.HealthConfig](), "Config.Healthcheck.", "Config.Healthcheck.", func(d *container.InspectResponse) reflect.Value {
		return reflect.ValueOf(d.Config.Healthcheck).Elem()
	})
	everyField(t, base, reflect.TypeFor[container.NetworkSettings](), "NetworkSettings.", "NetworkSettings.", func(d *container.InspectResponse) reflect.Value {
		return reflect.ValueOf(d.NetworkSettings).Elem()
	})
	everyField(t, base, reflect.TypeFor[network.EndpointSettings](), "Networks[front].", "Endpoint.", func(d *container.InspectResponse) reflect.Value {
		return reflect.ValueOf(d.NetworkSettings.Networks["front"]).Elem()
	})
	everyField(t, base, reflect.TypeFor[network.EndpointIPAMConfig](), "Networks[front].IPAMConfig.", "Endpoint.IPAMConfig.", func(d *container.InspectResponse) reflect.Value {
		return reflect.ValueOf(d.NetworkSettings.Networks["front"].IPAMConfig).Elem()
	})
	socket := slices.IndexFunc(base.Created.Mounts, func(m container.MountPoint) bool { return m.Destination == "/var/run/docker.sock" })
	for _, f := range reflect.VisibleFields(reflect.TypeFor[container.MountPoint]()) {
		p := base
		p.Created = clone(t, base.Created)
		another(t, reflect.ValueOf(&p.Created.Mounts[socket]).Elem().FieldByIndex(f.Index))
		if got := p.compare(); !named(got, "Mounts") {
			t.Errorf("a change of a mount's %s is not reported: %v", f.Name, got)
		}
	}
}

func dataMountOf(t *testing.T, d *container.InspectResponse) *container.MountPoint {
	t.Helper()
	i := slices.IndexFunc(d.Mounts, func(m container.MountPoint) bool { return m.Destination == "/data" })
	if i < 0 {
		t.Fatal("no mount at /data")
	}
	return &d.Mounts[i]
}

func TestCompareDataMount(t *testing.T) {
	base := recorded(t, "29")["documented"]
	for name, change := range map[string]func(*container.MountPoint){
		"another type":   func(m *container.MountPoint) { m.Type = mount.TypeBind },
		"another name":   func(m *container.MountPoint) { m.Name = "tierplan-data2" },
		"another source": func(m *container.MountPoint) { m.Source = "/var/lib/docker/volumes/other/_data" },
		"another target": func(m *container.MountPoint) { m.Destination = "/data2" },
		"read only":      func(m *container.MountPoint) { m.RW = false },
	} {
		t.Run(name, func(t *testing.T) {
			p := base
			p.Created = clone(t, base.Created)
			change(dataMountOf(t, &p.Created))
			if got := p.compare(); !slices.Contains(got, "data mount") {
				t.Errorf("not reported as the data mount: %v", got)
			}
		})
	}
	t.Run("the mount above the data directory", func(t *testing.T) {
		p := base
		p.DataDir = "/data/inner"
		p.Created = clone(t, base.Created)
		if got := p.compare(); len(got) != 0 {
			t.Fatalf("differences: %v", got)
		}
		dataMountOf(t, &p.Created).Name = "other"
		if got := p.compare(); !slices.Contains(got, "data mount") {
			t.Errorf("not reported as the data mount: %v", got)
		}
	})
	t.Run("no mount holds the data", func(t *testing.T) {
		p := base
		p.DataDir = "/elsewhere"
		if got := p.compare(); !slices.Equal(got, []string{"data mount"}) {
			t.Errorf("differences: %v", got)
		}
	})
	t.Run("the data is in memory", func(t *testing.T) {
		p := base
		p.DataDir = "/tmp/tierplan"
		if got := p.compare(); !slices.Contains(got, "data mount") {
			t.Errorf("a new tmpfs is empty, and is not reported: %v", got)
		}
	})
	t.Run("a volume of the new image inside the data directory", func(t *testing.T) {
		p := base
		p.Created = clone(t, base.Created)
		p.NewImage = clone(t, base.NewImage)
		p.NewImage.Volumes["/data/cache"] = struct{}{}
		p.Created.Config.Volumes["/data/cache"] = struct{}{}
		p.Created.Mounts = append(p.Created.Mounts, container.MountPoint{Type: mount.TypeVolume, Name: "fresh", Destination: "/data/cache", RW: true})
		if got := p.compare(); !named(got, "Mounts") {
			t.Errorf("an empty volume hides a part of the data, and is not reported: %v", got)
		}
	})
}

func TestCompareOrder(t *testing.T) {
	base := recorded(t, "29")["documented"]
	port := network.MustParsePort("7480/tcp")
	turned := base
	turned.Created = clone(t, base.Created)
	c := &turned.Created
	slices.Reverse(c.Mounts)
	slices.Reverse(c.Config.Env)
	h := c.HostConfig
	slices.Reverse(h.CapAdd)
	for i, name := range h.CapAdd {
		h.CapAdd[i] = strings.TrimPrefix(name, "CAP_")
	}
	slices.Reverse(h.GroupAdd)
	slices.Reverse(h.Binds)
	slices.Reverse(h.PortBindings[port])
	for _, es := range c.NetworkSettings.Networks {
		slices.Reverse(es.Aliases)
	}
	if got := turned.compare(); len(got) != 0 {
		t.Errorf("another order is a difference: %v", got)
	}

	for name, change := range map[string]struct {
		field string
		do    func(*container.InspectResponse)
	}{
		"a mount less": {"Mounts[/var/run/docker.sock]", func(d *container.InspectResponse) {
			d.Mounts = slices.DeleteFunc(d.Mounts, func(m container.MountPoint) bool { return m.Destination == "/var/run/docker.sock" })
		}},
		"a network less":    {"Networks[back]", func(d *container.InspectResponse) { delete(d.NetworkSettings.Networks, "back") }},
		"a network more":    {"Networks[extra]", func(d *container.InspectResponse) { d.NetworkSettings.Networks["extra"] = &network.EndpointSettings{} }},
		"a capability less": {"HostConfig.CapAdd", func(d *container.InspectResponse) { d.HostConfig.CapAdd = d.HostConfig.CapAdd[1:] }},
		"a capability more": {"HostConfig.CapAdd", func(d *container.InspectResponse) { d.HostConfig.CapAdd = append(d.HostConfig.CapAdd, "SYS_ADMIN") }},
		"a group less":      {"HostConfig.GroupAdd", func(d *container.InspectResponse) { d.HostConfig.GroupAdd = d.HostConfig.GroupAdd[1:] }},
		"a group more":      {"HostConfig.GroupAdd", func(d *container.InspectResponse) { d.HostConfig.GroupAdd = append(d.HostConfig.GroupAdd, "0") }},
		"a variable less": {"Config.Env[MULTI]", func(d *container.InspectResponse) {
			d.Config.Env = slices.DeleteFunc(d.Config.Env, func(e string) bool { return strings.HasPrefix(e, "MULTI=") })
		}},
		"a variable more": {"Config.Env[EXTRA]", func(d *container.InspectResponse) { d.Config.Env = append(d.Config.Env, "EXTRA=1") }},
		"a port less": {"HostConfig.PortBindings[7480/tcp]", func(d *container.InspectResponse) {
			d.HostConfig.PortBindings[port] = d.HostConfig.PortBindings[port][1:]
		}},
		"a port more": {"HostConfig.PortBindings[9/tcp]", func(d *container.InspectResponse) {
			d.HostConfig.PortBindings[network.MustParsePort("9/tcp")] = []network.PortBinding{{HostPort: "9"}}
		}},
		"an alias less": {"Networks[front].Aliases", func(d *container.InspectResponse) { d.NetworkSettings.Networks["front"].Aliases = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			p := base
			p.Created = clone(t, base.Created)
			change.do(&p.Created)
			if got := p.compare(); !slices.Contains(got, change.field) {
				t.Errorf("want %s, got %v", change.field, got)
			}
		})
	}
}

// defaultsPair is a server with one setting of its own for each the image can give, and its successor as it should be.
func defaultsPair() recordedPair {
	oldImage := container.Config{
		Env: []string{"A=old", "B=old", "GONE=1"}, Labels: map[string]string{"v": "1", "gone": "1", "mine": "image"},
		Entrypoint: []string{"/old"}, Cmd: []string{"serve-old"}, User: "1", WorkingDir: "/old", StopSignal: "SIGINT",
		Healthcheck:  &container.HealthConfig{Test: []string{"CMD", "old"}, Interval: 10, Timeout: 2, Retries: 3},
		ExposedPorts: network.PortSet{network.MustParsePort("1/tcp"): {}}, Volumes: map[string]struct{}{"/data": {}},
	}
	newImage := container.Config{
		Env: []string{"A=new", "B=new", "NEW=1"}, Labels: map[string]string{"v": "2", "new": "1", "mine": "image2"},
		Entrypoint: []string{"/new"}, Cmd: []string{"serve-new"}, User: "2", WorkingDir: "/new", StopSignal: "SIGQUIT",
		Healthcheck:  &container.HealthConfig{Test: []string{"CMD", "new"}, Interval: 20, Timeout: 4, Retries: 5, StartPeriod: 7},
		ExposedPorts: network.PortSet{network.MustParsePort("2/tcp"): {}}, Volumes: map[string]struct{}{"/data": {}},
	}
	doc := func(id string, cfg container.Config) container.InspectResponse {
		return container.InspectResponse{
			ID: strings.Repeat(id, 64), Name: "/tierplan", Config: &cfg,
			HostConfig:      &container.HostConfig{},
			Mounts:          []container.MountPoint{{Type: mount.TypeVolume, Name: "data", Destination: "/data", RW: true}},
			NetworkSettings: &container.NetworkSettings{},
		}
	}
	old := oldImage
	old.Hostname = strings.Repeat("a", 12)
	old.Env = []string{"A=old", "B=mine", "GONE=1", "OWN=1"}
	old.Labels = map[string]string{"v": "1", "gone": "1", "mine": "me"}
	old.Healthcheck = &container.HealthConfig{Test: []string{"CMD", "old"}, Interval: 99, Timeout: 2, Retries: 3}
	old.ExposedPorts = network.PortSet{network.MustParsePort("1/tcp"): {}, network.MustParsePort("9/tcp"): {}}
	created := newImage
	created.Hostname = strings.Repeat("b", 12)
	created.Env = []string{"A=new", "B=mine", "NEW=1", "OWN=1"}
	created.Labels = map[string]string{"v": "2", "new": "1", "mine": "me"}
	created.Healthcheck = &container.HealthConfig{Test: []string{"CMD", "new"}, Interval: 99, Timeout: 4, Retries: 5, StartPeriod: 7}
	created.ExposedPorts = network.PortSet{network.MustParsePort("1/tcp"): {}, network.MustParsePort("2/tcp"): {}, network.MustParsePort("9/tcp"): {}}
	return recordedPair{DataDir: "/data", Old: doc("a", old), Created: doc("b", created), OldImage: oldImage, NewImage: newImage}
}

func TestCompareImageDefaults(t *testing.T) {
	base := defaultsPair()
	if got := base.compare(); len(got) != 0 {
		t.Fatalf("what the old image gave may go and what the new one gives may come: %v", got)
	}
	for name, lost := range map[string]struct {
		field string
		do    func(old, created *container.Config)
	}{
		"a variable of the user": {"Config.Env[OWN]", func(_, c *container.Config) {
			c.Env = slices.DeleteFunc(c.Env, func(e string) bool { return e == "OWN=1" })
		}},
		"a value of the user":                          {"Config.Env[B]", func(_, c *container.Config) { c.Env[1] = "B=new" }},
		"a variable of the old image that stays":       {"Config.Env[GONE]", func(_, c *container.Config) { c.Env = append(c.Env, "GONE=1") }},
		"a label of the user":                          {"Config.Labels[mine]", func(_, c *container.Config) { c.Labels["mine"] = "image2" }},
		"a label of the old image":                     {"Config.Labels[gone]", func(_, c *container.Config) { c.Labels["gone"] = "1" }},
		"a command of the user":                        {"Config.Cmd", func(o, _ *container.Config) { o.Cmd = []string{"mine"} }},
		"an entrypoint of the user":                    {"Config.Entrypoint", func(o, _ *container.Config) { o.Entrypoint = []string{"/mine"} }},
		"a user of the user":                           {"Config.User", func(o, _ *container.Config) { o.User = "7" }},
		"a folder of the user":                         {"Config.WorkingDir", func(o, _ *container.Config) { o.WorkingDir = "/mine" }},
		"a signal of the user":                         {"Config.StopSignal", func(o, _ *container.Config) { o.StopSignal = "SIGHUP" }},
		"a health setting of the user":                 {"Config.Healthcheck.Interval", func(_, c *container.Config) { c.Healthcheck.Interval = 20 }},
		"a health setting of the old image that stays": {"Config.Healthcheck.Timeout", func(_, c *container.Config) { c.Healthcheck.Timeout = 2 }},
		"the health check switched off":                {"Config.Healthcheck.Test", func(o, _ *container.Config) { o.Healthcheck = &container.HealthConfig{Test: []string{"NONE"}} }},
		"an exposed port of the user":                  {"Config.ExposedPorts[9/tcp]", func(_, c *container.Config) { delete(c.ExposedPorts, network.MustParsePort("9/tcp")) }},
	} {
		t.Run(name, func(t *testing.T) {
			p := defaultsPair()
			lost.do(p.Old.Config, p.Created.Config)
			if got := p.compare(); !slices.Contains(got, lost.field) {
				t.Errorf("want %s, got %v", lost.field, got)
			}
		})
	}
	// A health check with no command of its own is still the image's command with the user's settings.
	p := defaultsPair()
	p.Old.Config.Healthcheck = &container.HealthConfig{Interval: 99}
	if got := p.compare(); len(got) != 0 {
		t.Errorf("an empty test is not \"no health check\": %v", got)
	}
	// A command of the user stays when the new image has another entrypoint.
	p = defaultsPair()
	p.Old.Config.Cmd, p.Created.Config.Cmd = []string{"mine"}, []string{"mine"}
	if got := p.compare(); len(got) != 0 {
		t.Errorf("differences: %v", got)
	}
}

func TestCompareUnknownIsADifference(t *testing.T) {
	for name, do := range map[string]func(*recordedPair) (old, created *container.InspectResponse, oi, ni *container.Config){
		"no host config of the old": func(p *recordedPair) (_, _ *container.InspectResponse, _, _ *container.Config) {
			p.Old.HostConfig = nil
			return
		},
		"no host config of the new": func(p *recordedPair) (_, _ *container.InspectResponse, _, _ *container.Config) {
			p.Created.HostConfig = nil
			return
		},
		"no host config of either": func(p *recordedPair) (_, _ *container.InspectResponse, _, _ *container.Config) {
			p.Old.HostConfig, p.Created.HostConfig = nil, nil
			return
		},
		"no config of either": func(p *recordedPair) (_, _ *container.InspectResponse, _, _ *container.Config) {
			p.Old.Config, p.Created.Config = nil, nil
			return
		},
		"no networks of either": func(p *recordedPair) (_, _ *container.InspectResponse, _, _ *container.Config) {
			p.Old.NetworkSettings, p.Created.NetworkSettings = nil, nil
			return
		},
		"an endpoint without content": func(p *recordedPair) (_, _ *container.InspectResponse, _, _ *container.Config) {
			p.Old.NetworkSettings.Networks["front"], p.Created.NetworkSettings.Networks["front"] = nil, nil
			return
		},
		"nothing of the new": func(p *recordedPair) (_, _ *container.InspectResponse, _, _ *container.Config) {
			p.Created = container.InspectResponse{}
			return
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := clone(t, recorded(t, "29")["documented"])
			do(&p)
			if got := p.compare(); len(got) == 0 {
				t.Error("no difference")
			}
		})
	}
	p := recorded(t, "29")["documented"]
	for name, images := range map[string][2]*container.Config{"no old image": {nil, &p.NewImage}, "no new image": {&p.OldImage, nil}} {
		if got := Compare(p.Old, p.Created, images[0], images[1], p.DataDir); len(got) == 0 {
			t.Errorf("%s: no difference", name)
		}
	}
	if got := Compare(p.Old, p.Created, &p.OldImage, &p.NewImage, ""); len(got) == 0 {
		t.Error("no data directory: no difference")
	}
}

func TestCompareNamesNoValue(t *testing.T) {
	p := clone(t, recorded(t, "29")["documented"])
	p.Old.Config.Env = append(p.Old.Config.Env, "API_KEY=before-one", "GONE_KEY=before-two")
	p.Created.Config.Env = append(p.Created.Config.Env, "API_KEY=after-one")
	p.Old.Config.Labels["note"], p.Created.Config.Labels["note"] = "before-three", "after-two"
	p.Created.Config.Cmd = []string{"after-three"}
	got := p.compare()
	want := []string{"Config.Cmd", "Config.Env[API_KEY]", "Config.Env[GONE_KEY]", "Config.Labels[note]"}
	if !slices.Equal(got, want) {
		t.Errorf("differences %v, want %v", got, want)
	}
	for _, f := range got {
		if strings.Contains(f, "before") || strings.Contains(f, "after") {
			t.Errorf("a value in %q", f)
		}
	}
	if n := reflect.TypeFor[Difference]().NumField(); n != 1 {
		t.Errorf("Difference has %d fields: it holds a name and nothing else", n)
	}
}

// The one label the helper adds to a compose container is expected with exactly the value the old container gives it, and
// nothing else is (D-26).
func TestCompareFileImageLabel(t *testing.T) {
	const earlier = "registry.example/tierplan:0.4"
	labelled := "Config.Labels[" + selfupdate.FileImageLabel + "]"
	project := "Config.Labels[com.docker.compose.project]"
	// composePair is a recorded pair of a compose container: the new one as the helper makes it.
	composePair := func() recordedPair {
		p := clone(t, recorded(t, "29")["documented"])
		for k, v := range composeLabelsOf("tierplan") {
			p.Old.Config.Labels[k], p.Created.Config.Labels[k] = v, v
		}
		p.Old.Config.Image = fileRef
		p.Created.Config.Labels[selfupdate.FileImageLabel] = fileRef
		return p
	}
	for name, c := range map[string]struct {
		do   func(p *recordedPair)
		want []string
	}{
		"as the helper makes it": {func(*recordedPair) {}, []string{}},
		"another value":          {func(p *recordedPair) { p.Created.Config.Labels[selfupdate.FileImageLabel] = earlier }, []string{labelled}},
		"the label missing":      {func(p *recordedPair) { delete(p.Created.Config.Labels, selfupdate.FileImageLabel) }, []string{labelled}},
		"a label more":           {func(p *recordedPair) { p.Created.Config.Labels["com.example.more"] = "1" }, []string{"Config.Labels[com.example.more]"}},
		"the label carried over": {func(p *recordedPair) {
			p.Old.Config.Labels[selfupdate.FileImageLabel], p.Created.Config.Labels[selfupdate.FileImageLabel] = earlier, earlier
		}, []string{}},
		"the label written anew over one that was there": {func(p *recordedPair) { p.Old.Config.Labels[selfupdate.FileImageLabel] = earlier }, []string{labelled}},
		"not a compose container": {func(p *recordedPair) {
			for k := range composeLabelsOf("tierplan") {
				delete(p.Old.Config.Labels, k)
				delete(p.Created.Config.Labels, k)
			}
		}, []string{labelled}},
		"a label of compose that the old image has too": {func(p *recordedPair) { p.OldImage.Labels["com.docker.compose.project"] = "proj" }, []string{}},
		"that label gone": {func(p *recordedPair) {
			p.OldImage.Labels["com.docker.compose.project"] = "proj"
			delete(p.Created.Config.Labels, "com.docker.compose.project")
		}, []string{project}},
	} {
		t.Run(name, func(t *testing.T) {
			p := composePair()
			c.do(&p)
			if got := p.compare(); !slices.Equal(got, c.want) {
				t.Errorf("differences %v, want %v", got, c.want)
			}
		})
	}
}
