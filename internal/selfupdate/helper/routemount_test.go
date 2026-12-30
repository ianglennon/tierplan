// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A kernel with the fix for CVE-2026-99841 refuses a mount of /proc/1/net/route, which installs up to 0.4.0 have. An
// update leaves it out, and only it: the new server is compared with the old one without that mount.

const (
	routeFile  = "/proc/1/net/route"
	routeBind  = routeFile + ":/host/route:ro"
	netBind    = "/proc/1/net:/host/net:ro"
	routeSaid  = "the mount of /proc/1/net/route was left out"
	socketBind = "/var/run/docker.sock:/var/run/docker.sock"
)

// bindPoint is how the engine shows a read-only bind: only one asked for with -v has a mode.
func bindPoint(form, source, target string) container.MountPoint {
	m := container.MountPoint{Type: mount.TypeBind, Source: source, Destination: target, Propagation: mount.PropagationRPrivate}
	if form == "binds" {
		m.Mode = "ro"
	}
	return m
}

// withoutRouteBind takes the mount out of a recorded new container, as the helper now makes it. It is written here and
// not taken from the code under test.
func withoutRouteBind(d *container.InspectResponse) {
	d.HostConfig.Binds = slices.DeleteFunc(d.HostConfig.Binds, func(b string) bool { return strings.HasPrefix(b, routeFile+":") })
	d.HostConfig.Mounts = slices.DeleteFunc(d.HostConfig.Mounts, func(m mount.Mount) bool { return m.Source == routeFile })
	d.Mounts = slices.DeleteFunc(d.Mounts, func(m container.MountPoint) bool { return m.Source == routeFile })
}

// asForm writes the recorded pair's mount of source to target in one of the two forms of a bind, in place of the
// route mount it has.
func asForm(t *testing.T, p recordedPair, form, source, target string) recordedPair {
	t.Helper()
	p.Old, p.Created = clone(t, p.Old), clone(t, p.Created)
	withoutRouteBind(&p.Old)
	withoutRouteBind(&p.Created)
	for _, d := range []*container.InspectResponse{&p.Old, &p.Created} {
		if form == "binds" {
			d.HostConfig.Binds = append(d.HostConfig.Binds, source+":"+target+":ro")
		} else {
			d.HostConfig.Mounts = append(d.HostConfig.Mounts, mount.Mount{Type: mount.TypeBind, Source: source, Target: target, ReadOnly: true})
		}
		d.Mounts = append(d.Mounts, bindPoint(form, source, target))
	}
	return p
}

func TestCompareRouteMount(t *testing.T) {
	for _, engine := range recordedEngines {
		// The recording's new container carries the mount, which is now a difference.
		raw := recordedAsItWas(t, engine)["documented"]
		if got := raw.compare(); !slices.Contains(got, "HostConfig.Binds") || !slices.Contains(got, "Mounts[/host/route]") {
			t.Errorf("engine %s: a new container with the mount is not reported: %v", engine, got)
		}
		for form, field := range map[string]string{"binds": "HostConfig.Binds", "mounts": "HostConfig.Mounts[/host/route]"} {
			t.Run(engine+"/"+form, func(t *testing.T) {
				p := asForm(t, raw, form, routeFile, "/host/route")
				before := clone(t, p.Old)
				made := clone(t, p.Created)
				withoutRouteBind(&p.Created)
				if got := p.compare(); len(got) != 0 {
					t.Errorf("without the mount: %v", got)
				}
				same, err := json.Marshal(p.Old)
				if err != nil {
					t.Fatal(err)
				}
				want, err := json.Marshal(before)
				if err != nil {
					t.Fatal(err)
				}
				if string(same) != string(want) {
					t.Error("the old container's document was changed")
				}
				p.Created = made
				if got := p.compare(); !slices.Contains(got, field) || !slices.Contains(got, "Mounts[/host/route]") {
					t.Errorf("with the mount: %v", got)
				}

				// The same when the old container lists its mounts' targets in Config.Volumes.
				listing := asForm(t, raw, form, routeFile, "/host/route")
				listsTargets(&listing.Old)
				listsTargets(&listing.Created)
				withMount := clone(t, listing.Created)
				withoutRouteBind(&listing.Created)
				delete(listing.Created.Config.Volumes, "/host/route")
				if got := listing.compare(); len(got) != 0 {
					t.Errorf("targets listed, without the mount: %v", got)
				}
				without := clone(t, listing.Created)
				listing.Created = withMount
				if got := listing.compare(); !slices.Contains(got, "Config.Volumes[/host/route]") || !slices.Contains(got, "Mounts[/host/route]") {
					t.Errorf("targets listed, with the mount: %v", got)
				}
				// The empty volume that the engine would make at the target is a difference.
				listing.Created = clone(t, without)
				listing.Created.Config.Volumes["/host/route"] = struct{}{}
				listing.Created.Mounts = append(listing.Created.Mounts, container.MountPoint{
					Type: mount.TypeVolume, Name: strings.Repeat("9", 64), Destination: "/host/route", Driver: "local", RW: true,
				})
				if got := listing.compare(); !slices.Contains(got, "Config.Volumes[/host/route]") {
					t.Errorf("an empty volume at the target: %v", got)
				}
				// And so is any other volume that the old container does not list.
				listing.Created = clone(t, without)
				listing.Created.Config.Volumes["/more"] = struct{}{}
				if got := listing.compare(); !slices.Equal(got, []string{"Config.Volumes[/more]"}) {
					t.Errorf("a volume more: %v", got)
				}

				// Another mount that is missing is still one.
				p.Created = clone(t, made)
				withoutRouteBind(&p.Created)
				p.Created.HostConfig.Binds = slices.DeleteFunc(p.Created.HostConfig.Binds, func(b string) bool { return b == socketBind })
				p.Created.Mounts = slices.DeleteFunc(p.Created.Mounts, func(m container.MountPoint) bool { return m.Destination == "/var/run/docker.sock" })
				if got := p.compare(); !slices.Contains(got, "Mounts[/var/run/docker.sock]") || !slices.Contains(got, "HostConfig.Binds") ||
					slices.Contains(got, "Mounts[/host/route]") {
					t.Errorf("without the socket: %v", got)
				}

				// The directory is the supported way to turn the route check on: it is carried over.
				dir := asForm(t, raw, form, "/proc/1/net", "/host/net")
				if got := dir.compare(); len(got) != 0 {
					t.Errorf("the directory on both: %v", got)
				}
				withoutBind := func(d *container.InspectResponse) {
					d.HostConfig.Binds = slices.DeleteFunc(d.HostConfig.Binds, func(b string) bool { return b == netBind })
					d.HostConfig.Mounts = slices.DeleteFunc(d.HostConfig.Mounts, func(m mount.Mount) bool { return m.Source == "/proc/1/net" })
					d.Mounts = slices.DeleteFunc(d.Mounts, func(m container.MountPoint) bool { return m.Source == "/proc/1/net" })
				}
				withoutBind(&dir.Created)
				if got := dir.compare(); !slices.Contains(got, "Mounts[/host/net]") {
					t.Errorf("the directory is gone: %v", got)
				}
			})
		}
	}
}

// oldServerHas gives the scene's old server the mount of source in one of the two forms of a bind.
func oldServerHas(form, source, target string) func(*dockertest.FakeConfig, *selfupdatewire.Plan) {
	return func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		doc := cfg.Containers[0].Inspect.Document
		if form == "binds" {
			doc.HostConfig.Binds = append(doc.HostConfig.Binds, source+":"+target+":ro")
		} else {
			doc.HostConfig.Mounts = append(doc.HostConfig.Mounts, mount.Mount{Type: mount.TypeBind, Source: source, Target: target, ReadOnly: true})
		}
		doc.Mounts = append(doc.Mounts, bindPoint(form, source, target))
	}
}

// oldServerHasBoth gives the old server the route file and the directory.
func oldServerHasBoth(form string) func(*dockertest.FakeConfig, *selfupdatewire.Plan) {
	return func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		oldServerHas(form, routeFile, "/host/route")(cfg, plan)
		oldServerHas(form, "/proc/1/net", "/host/net")(cfg, plan)
	}
}

// listsTargets lists the target of every mount of doc in Config.Volumes too, as Portainer's create form and Docker
// Compose up to 2.13 do. Beside the mount the entry does nothing. Without it the engine makes an empty volume there.
func listsTargets(doc *container.InspectResponse) {
	if doc.Config.Volumes == nil {
		doc.Config.Volumes = map[string]struct{}{}
	}
	for _, m := range doc.Mounts {
		doc.Config.Volumes[m.Destination] = struct{}{}
	}
}

// listed makes the scene's old server one that lists its mounts' targets, after change.
func listed(change func(*dockertest.FakeConfig, *selfupdatewire.Plan)) func(*dockertest.FakeConfig, *selfupdatewire.Plan) {
	return func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		change(cfg, plan)
		listsTargets(cfg.Containers[0].Inspect.Document)
	}
}

// madeWithoutRoute asks that the one create of the run has the directory and every other mount, and not the file.
func (s *scene) madeWithoutRoute(form string) {
	s.t.Helper()
	h := s.newContainer().HostConfig
	wantBinds := []string{"tierplan-data:/data", socketBind}
	var wantMounts []string
	if form == "binds" {
		wantBinds = append(wantBinds, netBind)
	} else {
		wantMounts = []string{"/proc/1/net"}
	}
	var mounts []string
	for _, m := range h.Mounts {
		mounts = append(mounts, m.Source)
	}
	if !slices.Equal(h.Binds, wantBinds) || !slices.Equal(mounts, wantMounts) {
		s.t.Errorf("binds %q, mounts %q, want %q and %q", h.Binds, mounts, wantBinds, wantMounts)
	}
	if _, ok := s.newContainer().Config.Volumes["/host/route"]; ok {
		s.t.Errorf("a volume is asked for at the mount's target: %v", s.newContainer().Config.Volumes)
	}
}

// saidOnce asks for one warning about the mount.
func (s *scene) saidOnce() {
	s.t.Helper()
	var lines []string
	for _, line := range strings.Split(s.logs.String(), "\n") {
		if strings.Contains(line, routeSaid) {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "level=WARN") && !strings.Contains(lines[0], `"level":"WARN"`) {
		s.t.Errorf("want one warning of the mount, got %q\n%s", lines, s.logs)
	}
}

func TestReplaceLeavesRouteMountOut(t *testing.T) {
	for _, form := range []string{"binds", "mounts"} {
		for name, change := range map[string]func(*dockertest.FakeConfig, *selfupdatewire.Plan){
			form: oldServerHasBoth(form), form + ", targets listed as volumes": listed(oldServerHasBoth(form)),
		} {
			t.Run(name, func(t *testing.T) {
				s := newScene(t, change)
				before := s.inspect(oldID)
				var during container.InspectResponse
				s.onWrite = func(write string) {
					if isNewStart(write) {
						during = s.inspect(oldID)
					}
				}
				s.updated()
				s.madeWithoutRoute(form)
				s.saidOnce()
				// Every other entry of the old container's volumes is asked for again.
				for dir := range before.Config.Volumes {
					if _, ok := s.newContainer().Config.Volumes[dir]; !ok && dir != "/host/route" && dir != "/data" {
						t.Errorf("the volume %s is not asked for: %v", dir, s.newContainer().Config.Volumes)
					}
				}
				if during.HostConfig == nil || !slices.Equal(during.HostConfig.Binds, before.HostConfig.Binds) ||
					len(during.HostConfig.Mounts) != len(before.HostConfig.Mounts) || len(during.Mounts) != len(before.Mounts) ||
					len(during.Config.Volumes) != len(before.Config.Volumes) {
					t.Errorf("the old container was changed: %+v", during.HostConfig)
				}
			})
		}
	}
	// A VOLUME of the new image at that path is like any other of its volumes: the engine makes it.
	for _, form := range []string{"binds", "mounts"} {
		t.Run(form+", the new image has a volume there", func(t *testing.T) {
			s := newScene(t, listed(func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
				oldServerHas(form, routeFile, "/host/route")(cfg, plan)
				cfg.Images[1].Volumes = []string{"/data", "/host/route"}
			}))
			s.updated()
		})
	}
	t.Run("no route mount, no warning", func(t *testing.T) {
		s := newScene(t, oldServerHas("binds", "/proc/1/net", "/host/net"))
		s.updated()
		if strings.Contains(s.logs.String(), routeSaid) {
			t.Errorf("a warning of a mount that was not there\n%s", s.logs)
		}
	})
}

// A helper that is cut off and started again takes the mount out again: the new container it makes or finds is the one
// without it.
func TestResumeLeavesRouteMountOut(t *testing.T) {
	for _, point := range []string{"before created", "after created", "journal compared", "before started"} {
		for _, form := range []string{"binds", "mounts"} {
			t.Run(point+"/"+form, func(t *testing.T) {
				s := newScene(t, listed(oldServerHasBoth(form)))
				s.dieAt(point, 1)
				s.updated()
				s.madeWithoutRoute(form)
			})
		}
	}
}

// Going back starts the old server as it was, mount and all: only a new container is made without it.
func TestRollbackKeepsOldRouteMount(t *testing.T) {
	b := newBroken(t, selfupdatewire.ReasonExited, oldServerHas("binds", routeFile, "/host/route"))
	b.rolledBack(selfupdatewire.ReasonExited)
	if binds := b.inspect(oldID).HostConfig.Binds; !slices.Contains(binds, routeBind) {
		t.Errorf("the old container's binds: %q", binds)
	}
}

// A new container that has the mount all the same is not started.
func TestReplaceRefusesRouteMountOnNew(t *testing.T) {
	b := newBroken(t, selfupdatewire.ReasonConfigDiffers, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		oldServerHas("binds", routeFile, "/host/route")(cfg, plan)
		onNew(cfg, func(d *container.InspectResponse) {
			d.HostConfig.Privileged = false
			d.HostConfig.Binds = append(d.HostConfig.Binds, routeBind)
			d.Mounts = append(d.Mounts, bindPoint("binds", routeFile, "/host/route"))
		})
	})
	b.rolledBack(selfupdatewire.ReasonConfigDiffers)
}

// ---- a swarm service ----

func serviceHasRoute(set serviceSetup) {
	c := set.spec.TaskTemplate.ContainerSpec
	c.Mounts = append(c.Mounts,
		mount.Mount{Type: mount.TypeBind, Source: routeFile, Target: "/host/route", ReadOnly: true},
		mount.Mount{Type: mount.TypeBind, Source: "/proc/1/net", Target: "/host/net", ReadOnly: true})
}

// mountSources are the sources of the mounts of the service's spec.
func (s *serviceScene) mountSources() []string {
	s.t.Helper()
	var doc struct {
		TaskTemplate struct {
			ContainerSpec struct{ Mounts []mount.Mount }
		}
	}
	if err := json.Unmarshal(s.spec(), &doc); err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, m := range doc.TaskTemplate.ContainerSpec.Mounts {
		out = append(out, m.Source)
	}
	return out
}

var sourcesWithout = []string{"tp_data", "/var/run/docker.sock", "/proc/1/net"}

func TestServiceLeavesRouteMountOut(t *testing.T) {
	t.Run("updated", func(t *testing.T) {
		s := newServiceScene(t, serviceHasRoute)
		s.updated()
		if got := s.mountSources(); !slices.Equal(got, sourcesWithout) {
			t.Errorf("mounts %q", got)
		}
		if !ownersAgain(s) {
			t.Errorf("the update settings: %+v", s.settings())
		}
		s.saidOnce()
	})
	// The old version runs without the mount too: going back does not put it back.
	t.Run("rolled back", func(t *testing.T) {
		s := newServiceScene(t, func(set serviceSetup) { serviceHasRoute(set); exits(set) })
		s.fails(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		if got := s.mountSources(); !slices.Equal(got, sourcesWithout) {
			t.Errorf("mounts %q", got)
		}
		if image, replicas, err := svcspec.Read(s.spec()); err != nil || image != oldPinned || replicas != 1 || !ownersAgain(s) {
			t.Errorf("image %s, replicas %d, %v, settings %+v", image, replicas, err, s.settings())
		}
		s.saidOnce()
	})
	t.Run("no route mount, no warning", func(t *testing.T) {
		s := newServiceScene(t, nil)
		s.updated()
		if strings.Contains(s.logs.String(), routeSaid) {
			t.Errorf("a warning of a mount that was not there\n%s", s.logs)
		}
	})
}

// A helper that is started again knows the service only by the plan's fingerprint, which was made of the spec with the
// mount.
func TestServiceResumeLeavesRouteMountOut(t *testing.T) {
	for _, c := range []struct {
		point string
		back  bool
	}{
		{point: "before started"},
		{point: "after started"},
		{point: "journal observing"},
		{point: "journal updated"},
		{point: "before updated"},
		{point: "journal logs_saved", back: true},
		{point: "after new_removed", back: true},
		{point: "after db_restored", back: true},
		{point: "after old_started", back: true},
		{point: "journal old_watched", back: true},
	} {
		t.Run(c.point, func(t *testing.T) {
			t.Parallel()
			alter := serviceHasRoute
			if c.back {
				alter = func(set serviceSetup) { serviceHasRoute(set); exits(set) }
			}
			s := newServiceScene(t, alter)
			s.cut("boot-1", atPoint(c.point)(s))
			err := s.runOn("boot-1")
			if (err != nil) != c.back {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			if c.back {
				s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
			} else {
				s.ended(selfupdatewire.OutcomeUpdated, "")
			}
			if got := s.mountSources(); !slices.Equal(got, sourcesWithout) {
				t.Errorf("mounts %q", got)
			}
		})
	}
}

// The update has no place with the mount after the switch: who puts it back has changed the service, also for a helper
// that was started again and knows only the fingerprint.
func TestServiceRouteMountPutBack(t *testing.T) {
	s := newServiceScene(t, serviceHasRoute)
	s.cut("boot-1", atPoint("after started")(s))
	s.elsewise(func(spec map[string]any) {
		c := containerSpec(spec)
		mounts, _ := c["Mounts"].([]any)
		c["Mounts"] = append(mounts, map[string]any{"Type": "bind", "Source": routeFile, "Target": "/host/route", "ReadOnly": true})
	})
	sent := s.helperWrites()
	if err := s.run(testsupport.Context(t)); err == nil {
		t.Fatalf("the update passed\n%s", s.logs)
	}
	s.ended(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStateChanged)
	if got := s.helperWrites(); got != sent {
		t.Errorf("%d writes after the change", got-sent)
	}
}
