// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// threeNetworks puts the server on two networks more.
func threeNetworks(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
	nets := cfg.Containers[0].Inspect.Document.NetworkSettings.Networks
	nets["back"] = &network.EndpointSettings{Aliases: []string{"db-side"}}
	nets["extra"] = &network.EndpointSettings{}
	plan.Server.Networks = []selfupdatewire.Network{{Name: "back"}, {Name: "extra"}, {Name: "front", MacAddress: "02:aa:00:00:00:01"}}
}

func engine29(cfg *dockertest.FakeConfig) { cfg.APIVersion, cfg.Version = "1.52", "29.0.0" }

// updated runs the scene and asks that the update worked.
func (s *scene) updated() {
	s.t.Helper()
	if err := s.run(testsupport.Context(s.t)); err != nil {
		s.t.Fatalf("%v\n%s", err, s.logs)
	}
	if res, there := s.result(); !there || res.Outcome != selfupdatewire.OutcomeUpdated {
		s.t.Fatalf("result %+v\n%s", res, s.logs)
	}
}

// failed runs the scene and asks that the update failed for that reason, with a result of the helper's.
func (s *scene) failed(reason selfupdatewire.Reason) selfupdatewire.Result {
	s.t.Helper()
	err := s.run(testsupport.Context(s.t))
	res, there := s.result()
	if err == nil || !there || res.Outcome != selfupdatewire.OutcomeFailed || res.By != selfupdatewire.PartyHelper || res.Reason != reason {
		s.t.Fatalf("want failed, %s: %v, result %+v\n%s", reason, err, res, s.logs)
	}
	return res
}

// outcome runs the scene and asks that the update ended that way for that reason, with a result of the helper's.
func (s *scene) outcome(outcome selfupdatewire.Outcome, reason selfupdatewire.Reason) selfupdatewire.Result {
	s.t.Helper()
	err := s.run(testsupport.Context(s.t))
	res, there := s.result()
	if err == nil || !there || res.Outcome != outcome || res.By != selfupdatewire.PartyHelper || res.Reason != reason {
		s.t.Fatalf("want %s, %s: %v, result %+v\n%s", outcome, reason, err, res, s.logs)
	}
	return res
}

// startedNew says whether a container other than the old one was asked to start.
func (s *scene) startedNew() bool { return slices.ContainsFunc(s.writes(), isNewStart) }

// verbs are the changes as their method and the last part of their path. Health checks change nothing and are left out.
func (s *scene) verbs() []string {
	out := []string{}
	for _, w := range s.writes() {
		if isCheck(w) {
			continue
		}
		method, path, _ := strings.Cut(w, " ")
		path, _, _ = strings.Cut(path, "?")
		if method == "DELETE" {
			out = append(out, "remove "+map[bool]string{true: "helper", false: "container"}[strings.HasSuffix(path, helperID)])
			continue
		}
		out = append(out, path[strings.LastIndex(path, "/")+1:])
	}
	return out
}

// newContainer is the one create of the run.
func (s *scene) newContainer() dockertest.FakeContainerCreate {
	s.t.Helper()
	creates := s.fake.ContainerCreates()
	if len(creates) != 1 {
		s.t.Fatalf("%d creates\n%s", len(creates), s.logs)
	}
	return creates[0]
}

func (s *scene) inspect(id string) container.InspectResponse {
	s.t.Helper()
	in, err := s.client.ContainerInspectFull(testsupport.Context(s.t), id)
	if err != nil {
		s.t.Fatal(err)
	}
	return in
}

func TestReplaceFull(t *testing.T) {
	for engine, c := range map[string]struct {
		allInCreate bool
		writes      []string
		steps       []selfupdatewire.Step
	}{
		"24": {
			writes: []string{"update", "stop", "rename", "create", "connect", "connect", "start", "remove container", "remove helper"},
			steps: []selfupdatewire.Step{
				selfupdatewire.StepRestartOff, selfupdatewire.StepStopped, selfupdatewire.StepRenamed, selfupdatewire.StepCreated,
				selfupdatewire.StepConnected, selfupdatewire.StepConnected, selfupdatewire.StepStarted, selfupdatewire.StepUpdated,
				selfupdatewire.StepUpdated,
			},
		},
		"29": {
			allInCreate: true,
			writes:      []string{"update", "stop", "rename", "create", "start", "remove container", "remove helper"},
			steps: []selfupdatewire.Step{
				selfupdatewire.StepRestartOff, selfupdatewire.StepStopped, selfupdatewire.StepRenamed, selfupdatewire.StepCreated,
				selfupdatewire.StepStarted, selfupdatewire.StepUpdated, selfupdatewire.StepUpdated,
			},
		},
	} {
		t.Run(engine, func(t *testing.T) {
			s := newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
				threeNetworks(cfg, plan)
				if c.allInCreate {
					engine29(cfg)
				}
			})
			// Each step is in the journal before its write is sent.
			var steps []selfupdatewire.Step
			s.onWrite = func(string) { steps = append(steps, s.journal().Step) }
			s.updated()
			if got := s.verbs(); !slices.Equal(got, c.writes) {
				t.Errorf("writes %q, want %q", got, c.writes)
			}
			if !slices.Equal(steps, c.steps) {
				t.Errorf("steps %q, want %q", steps, c.steps)
			}

			made := s.newContainer()
			if made.Name != "tierplan" || made.Config.Image != newRef {
				t.Errorf("name %q, image %q", made.Name, made.Config.Image)
			}
			if want := []string{"TIERPLAN_PUBLIC_URL=https://tierplan.example"}; !slices.Equal(made.Config.Env, want) {
				t.Errorf("env %q", made.Config.Env)
			}
			if want := map[string]string{"com.example.mine": "yes"}; !maps.Equal(made.Config.Labels, want) {
				t.Errorf("labels %v", made.Config.Labels)
			}
			h := made.HostConfig
			if h.RestartPolicy.Name != container.RestartPolicyUnlessStopped || !slices.Equal(h.GroupAdd, []string{"999"}) ||
				!slices.Equal(h.Binds, []string{"tierplan-data:/data", "/var/run/docker.sock:/var/run/docker.sock"}) ||
				h.NetworkMode != "front" || len(h.PortBindings[network.MustParsePort("7480/tcp")]) != 1 {
				t.Errorf("host config %+v", h)
			}
			wantInCreate := []string{"front"}
			if c.allInCreate {
				wantInCreate = []string{"back", "extra", "front"}
			}
			if got := slices.Sorted(maps.Keys(made.NetworkingConfig.EndpointsConfig)); !slices.Equal(got, wantInCreate) {
				t.Errorf("networks of the create %q, want %q", got, wantInCreate)
			}
			front := made.NetworkingConfig.EndpointsConfig["front"]
			if front.IPAMConfig == nil || front.IPAMConfig.IPv4Address != netip.MustParseAddr("10.20.0.5") ||
				!slices.Equal(front.Aliases, []string{"web"}) || front.MacAddress.String() != "02:aa:00:00:00:01" {
				t.Errorf("front %+v", front)
			}
			after := s.inspect(made.ID)
			if after.State.Status != "running" || !slices.Equal(after.NetworkSettings.Networks["back"].Aliases, []string{"db-side"}) ||
				after.NetworkSettings.Networks["extra"] == nil {
				t.Errorf("the new container: %s, %+v", after.State.Status, after.NetworkSettings.Networks)
			}
			if s.state(oldID) != "" {
				t.Errorf("the old container is %s", s.state(oldID))
			}
		})
	}
}

func TestReplaceSmallest(t *testing.T) {
	s := newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		doc := cfg.Containers[0].Inspect.Document
		doc.Config.Env = []string{"PATH=/usr/bin", "TIERPLAN_DATA_DIR=/data"}
		doc.Config.Labels = map[string]string{"org.opencontainers.image.version": "0.5.0"}
		cfg.Containers[0].Labels = doc.Config.Labels
		doc.HostConfig = &container.HostConfig{NetworkMode: "bridge"}
		doc.Mounts = []container.MountPoint{{Type: mount.TypeVolume, Name: "0123abcd", Source: "/var/lib/docker/volumes/0123abcd/_data", Destination: "/data", Driver: "local", RW: true}}
		doc.NetworkSettings.Networks = map[string]*network.EndpointSettings{"bridge": {}}
		cfg.Networks = append(cfg.Networks, dockertest.FakeNetwork{ID: strings.Repeat("c", 64), Name: "bridge", Driver: "bridge"})
		cfg.RestartPolicies = nil
		plan.Server.Networks = []selfupdatewire.Network{{Name: "bridge"}}
	})
	s.updated()
	// The old server had no restart policy, so there is none to take.
	if got, want := s.verbs(), []string{"stop", "rename", "create", "start", "remove container", "remove helper"}; !slices.Equal(got, want) {
		t.Errorf("writes %q, want %q", got, want)
	}
	made := s.newContainer()
	// The anonymous volume with the data is attached by its name.
	want := []mount.Mount{{Type: mount.TypeVolume, Source: "0123abcd", Target: "/data"}}
	if !slices.EqualFunc(made.HostConfig.Mounts, want, func(a, b mount.Mount) bool { return a.Type == b.Type && a.Source == b.Source && a.Target == b.Target }) {
		t.Errorf("mounts %+v", made.HostConfig.Mounts)
	}
	if len(made.Config.Env) != 0 || len(made.Config.Labels) != 0 || len(made.Config.Volumes) != 0 {
		t.Errorf("config %+v", made.Config)
	}
}

func TestReplaceEncoding(t *testing.T) {
	env := []string{`GREETING=hello "world" ünïcode <>&`, "MULTI=a\nb\tc", `BACKSLASH=C:\new\u0041`, "SPACES=  two  ", "EMPTY="}
	labels := map[string]string{"com.example.note": "a b \"c\"\nd é 日本 <>&", `com.example.path`: `C:\x`}
	s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		doc := cfg.Containers[0].Inspect.Document
		doc.Config.Env = append([]string{"PATH=/usr/bin", "TIERPLAN_DATA_DIR=/data"}, env...)
		doc.Config.Labels = maps.Clone(labels)
		cfg.Containers[0].Labels = maps.Clone(labels)
	})
	s.updated()
	made := s.newContainer()
	if !slices.Equal(made.Config.Env, env) {
		t.Errorf("env %q", made.Config.Env)
	}
	if !maps.Equal(made.Config.Labels, labels) {
		t.Errorf("labels %q", made.Config.Labels)
	}
}

func TestReplaceStop(t *testing.T) {
	for name, c := range map[string]struct{ asked, sent int }{
		"no time of its own": {0, 60}, "a short one": {10, 60}, "a long one": {120, 120},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, func(_ *dockertest.FakeConfig, plan *selfupdatewire.Plan) { plan.Server.StopTimeoutSeconds = c.asked })
			s.updated()
			want := "POST /containers/" + oldID + "/stop?t=" + strconv.Itoa(c.sent)
			if !slices.Contains(s.writes(), want) {
				t.Errorf("no %q in %q", want, s.writes())
			}
		})
	}
	t.Run("it still runs", func(t *testing.T) {
		s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
			cfg.WriteFault = func(_, path string) dockertest.Fault {
				if strings.HasSuffix(path, "/stop") {
					return dockertest.FaultStatus(204)
				}
				return dockertest.FaultNone
			}
		})
		if res := s.failed(selfupdatewire.ReasonStopFailed); !res.NothingChanged {
			t.Errorf("result %+v", res)
		}
		// The restart policy that was taken for the stop is given back.
		if got, want := s.verbs(), []string{"update", "stop", "stop", "stop", "stop", "stop", "update", "remove helper"}; !slices.Equal(got, want) {
			t.Errorf("writes %q, want %q", got, want)
		}
		if s.state(oldID) != "running" {
			t.Errorf("the old server is %s", s.state(oldID))
		}
	})
}

// onNew alters the inspect of the container that the helper makes, and of no other.
func onNew(cfg *dockertest.FakeConfig, do func(*container.InspectResponse)) {
	cfg.AlterInspect = func(doc *container.InspectResponse) {
		if doc.ID != oldID && doc.ID != helperID {
			do(doc)
		}
	}
}

func TestReplaceStopsOnADifference(t *testing.T) {
	for name, c := range map[string]struct {
		setting string
		do      func(*container.InspectResponse)
	}{
		"a limit":      {"HostConfig.Memory", func(d *container.InspectResponse) { d.HostConfig.Memory = 1 << 20 }},
		"a variable":   {"Config.Env[TIERPLAN_PUBLIC_URL]", func(d *container.InspectResponse) { d.Config.Env[0] = "TIERPLAN_PUBLIC_URL=https://elsewhere.example" }},
		"the data":     {"data mount", func(d *container.InspectResponse) { d.Mounts[0].Name = "another" }},
		"a network":    {"Networks[front]", func(d *container.InspectResponse) { delete(d.NetworkSettings.Networks, "front") }},
		"a new option": {"HostConfig.Privileged", func(d *container.InspectResponse) { d.HostConfig.Privileged = true }},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) { onNew(cfg, c.do) })
			s.withData()
			s.outcome(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonConfigDiffers)
			// The way back: the new container goes, and the old one has its name and policy back and is started.
			want := []string{"update", "stop", "rename", "create", "update", "stop", "remove container", "rename", "update", "start", "remove helper"}
			if got := s.verbs(); !slices.Equal(got, want) {
				t.Errorf("writes %q, want %q: nothing is started", got, want)
			}
			logs := s.logs.String()
			if !strings.Contains(logs, c.setting) {
				t.Errorf("the log does not name %s:\n%s", c.setting, logs)
			}
			if strings.Contains(logs, "elsewhere.example") || strings.Contains(logs, "tierplan.example") {
				t.Errorf("the log holds a value of a variable:\n%s", logs)
			}
		})
	}
	t.Run("a network that was not connected", func(t *testing.T) {
		s := newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			threeNetworks(cfg, plan)
			cfg.WriteFault = func(_, path string) dockertest.Fault {
				if strings.HasSuffix(path, "/connect") {
					return dockertest.FaultStatus(200)
				}
				return dockertest.FaultNone
			}
		})
		s.withData()
		s.outcome(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonConfigDiffers)
		if !strings.Contains(s.logs.String(), "Networks[back]") || s.startedNew() {
			t.Errorf("writes %q\n%s", s.verbs(), s.logs)
		}
	})
}

func TestReplaceKeepsTheImageName(t *testing.T) {
	const otherRef = "registry.example/tierplan:other"
	for name, c := range map[string]struct{ to, want string }{
		"the name stands for the image": {newRef, newRef},
		"no name":                       {"", newImageID},
		"a name the engine has not":     {"registry.example/tierplan:9.9.9", newImageID},
		"a name of another image":       {otherRef, newImageID},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
				cfg.Images[0].RepoTags = append(cfg.Images[0].RepoTags, otherRef)
				plan.To.Image = c.to
			})
			s.updated()
			if got := s.newContainer().Config.Image; got != c.want {
				t.Errorf("the container names its image %q, want %q", got, c.want)
			}
		})
	}
	t.Run("the container was made from another image", func(t *testing.T) {
		s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
			onNew(cfg, func(d *container.InspectResponse) { d.Image = oldImageID })
		})
		s.withData()
		s.outcome(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonConfigDiffers)
		if s.startedNew() {
			t.Errorf("writes %q", s.verbs())
		}
	})
}

func TestReplaceRefuses(t *testing.T) {
	others := map[string]func(*dockertest.FakeConfig, *selfupdatewire.Plan){
		"the old container is gone": func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) { cfg.Containers = cfg.Containers[1:] },
		"it has another name": func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
			cfg.Containers[0].Names = []string{"/renamed"}
		},
		"it runs another image": func(_ *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			plan.From.ImageID = "sha256:" + strings.Repeat("9", 64)
		},
	}
	for name, change := range others {
		for _, claimed := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "", true: ", after the claim"}[claimed], func(t *testing.T) {
				s := newScene(t, change)
				if claimed {
					s.put(selfupdatewire.ClaimFile, selfupdatewire.Claim{V: 1, UpdateID: updateID, By: selfupdatewire.PartyHelper})
					s.failed(selfupdatewire.ReasonStateChanged)
				} else {
					// Nothing is claimed, so the server takes the update back and says so (D-23).
					if err := s.run(testsupport.Context(t)); err == nil {
						t.Fatal("the helper took the update on")
					}
					if res, there := s.result(); there {
						t.Errorf("result %+v", res)
					}
				}
				if got := s.writes(); !slices.Equal(got, []string{removeOwn}) {
					t.Errorf("writes %q", got)
				}
			})
		}
	}
	t.Run("the new image is not there", func(t *testing.T) {
		s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) { cfg.Images = cfg.Images[:1] })
		if res := s.failed(selfupdatewire.ReasonStateChanged); !res.NothingChanged || res.Step != selfupdatewire.StepClaim {
			t.Errorf("result %+v", res)
		}
		if got := s.writes(); !slices.Equal(got, []string{removeOwn}) {
			t.Errorf("writes %q", got)
		}
	})
}

func TestReplaceOldImageUnreadable(t *testing.T) {
	refused := func(t *testing.T, change func(*dockertest.FakeConfig, *selfupdatewire.Plan)) *scene {
		t.Helper()
		s := newScene(t, change)
		res := s.failed(selfupdatewire.ReasonStateChanged)
		if !res.NothingChanged || res.DataRestored {
			t.Errorf("result %+v", res)
		}
		if got := s.writes(); !slices.Equal(got, []string{removeOwn}) {
			t.Errorf("writes %q", got)
		}
		if s.state(oldID) != "running" {
			t.Errorf("the old server is %s", s.state(oldID))
		}
		return s
	}
	t.Run("the engine does not have it", func(t *testing.T) {
		refused(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) { cfg.Images = cfg.Images[1:] })
	})
	t.Run("the engine never answers for it", func(t *testing.T) {
		reads := 0
		s := refused(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
			cfg.FailRead = func(path string) string {
				if strings.HasPrefix(path, "/images/") {
					reads++
					return "the engine is busy"
				}
				return ""
			}
		})
		// Once a poll for the whole limit.
		if want := int(answerLimit / testPoll); reads < want || reads > want+1 {
			t.Errorf("%d reads, want about %d", reads, want)
		}
		if s.clock.Now().Before(sceneStart.Add(answerLimit)) {
			t.Errorf("given up after %s", s.clock.Now().Sub(sceneStart))
		}
	})
	t.Run("the engine answers on the fourth try", func(t *testing.T) {
		reads := 0
		s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
			cfg.FailRead = func(path string) string {
				if strings.HasPrefix(path, "/images/") {
					if reads++; reads <= 3 {
						return "the engine is busy"
					}
				}
				return ""
			}
		})
		s.updated()
	})
}

func TestReplaceLeavesOthersAlone(t *testing.T) {
	others := map[string]string{"tierplan2": strings.Repeat("31", 32), "tierplan-db": strings.Repeat("32", 32), "backup": strings.Repeat("33", 32)}
	s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		for name, id := range others {
			c := dockertest.FakeContainer{ID: id, Names: []string{"/" + name}, Image: oldRef, ImageID: oldImageID, State: "running"}
			if name == "backup" {
				c.Inspect.Document = &container.InspectResponse{
					Mounts:          []container.MountPoint{{Type: mount.TypeVolume, Name: "tierplan-data", Destination: "/backup", RW: true}},
					NetworkSettings: &container.NetworkSettings{},
				}
			}
			cfg.Containers = append(cfg.Containers, c)
		}
	})
	s.updated()
	for _, line := range s.fake.RequestLines() {
		for name, id := range others {
			if strings.Contains(line, id) || strings.Contains(line, id[:12]) || strings.Contains(line, "/"+name+"/") {
				t.Errorf("a request for %s: %s", name, line)
			}
		}
		if strings.Contains(line, "/containers/json") || strings.Contains(line, "prune") {
			t.Errorf("the helper looks or cleans where it has no business: %s", line)
		}
	}
	for _, id := range others {
		if s.state(id) != "running" {
			t.Errorf("container %s is %s", id[:12], s.state(id))
		}
	}
}

func TestReplaceRemovesNoVolume(t *testing.T) {
	anonymous := func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		doc := cfg.Containers[0].Inspect.Document
		doc.HostConfig.Binds = doc.HostConfig.Binds[1:]
		doc.Mounts[0].Name, doc.Mounts[0].Source = "0123abcd", "/var/lib/docker/volumes/0123abcd/_data"
	}
	for name, c := range map[string]struct {
		change func(*dockertest.FakeConfig, *selfupdatewire.Plan)
		// removals are of one container of the server, the old or the new, and of the helper's own.
		removals int
	}{
		"after an update": {anonymous, 2},
		"after an update that failed": {func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			anonymous(cfg, plan)
			onNew(cfg, func(d *container.InspectResponse) { d.HostConfig.Privileged = true })
		}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, c.change)
			s.withData()
			_ = s.run(testsupport.Context(t))
			// The writes have their query, which is where a removal asks for the volumes (v=1).
			removals := 0
			for _, write := range s.writes() {
				if !strings.HasPrefix(write, "DELETE ") {
					continue
				}
				removals++
				if strings.Contains(write, "v=1") || strings.Contains(write, "/volumes/") {
					t.Errorf("a volume is removed: %s", write)
				}
			}
			if removals != c.removals {
				t.Errorf("%d removals, want %d: %q\n%s", removals, c.removals, s.writes(), s.logs)
			}
		})
	}
}

// madeLabels are the labels a container of a compose project is made with: what compose and the person put on the old
// one, and what the image in the file was.
func madeLabels(file string) map[string]string {
	want := composeLabelsOf("tierplan")
	want["com.example.mine"] = "yes"
	want[selfupdate.FileImageLabel] = file
	return want
}

// A compose project updates by the same path as docker run: every label compose wrote stays, the name stays, one label
// comes, and the project's other services are not so much as looked at (D-21 to D-23, D-26).
func TestReplaceCompose(t *testing.T) {
	for name, change := range map[string]func(*dockertest.FakeConfig, *selfupdatewire.Plan){
		"an image with labels": composed,
		// Nothing of the old image's is taken off the labels then, and the new container's could be the old one's own.
		"an image without labels": func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			composed(cfg, plan)
			cfg.Images[0].Labels, cfg.Images[1].Labels = nil, nil
			delete(cfg.Containers[0].Inspect.Document.Config.Labels, "org.opencontainers.image.version")
			delete(cfg.Containers[0].Labels, "org.opencontainers.image.version")
		},
		// An image that compose built carries compose's labels itself, and the release's image does not.
		"an image that compose built": func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			composed(cfg, plan)
			for _, k := range []string{"com.docker.compose.project", "com.docker.compose.service", "com.docker.compose.version"} {
				cfg.Images[0].Labels[k] = composeLabelsOf("tierplan")[k]
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, change)
			var before map[string]string
			var during map[string]string
			s.onWrite = func(write string) {
				if isNewStart(write) {
					during = s.inspect(oldID).Config.Labels
				}
			}
			before = s.inspect(oldID).Config.Labels
			s.updated()
			made := s.newContainer()
			if made.Name != composeName {
				t.Errorf("the name is %q", made.Name)
			}
			if want := madeLabels(fileRef); !maps.Equal(made.Config.Labels, want) {
				t.Errorf("labels %v, want %v", made.Config.Labels, want)
			}
			if !maps.Equal(during, before) {
				t.Errorf("the old container's labels became %v", during)
			}
			for _, line := range s.fake.RequestLines() {
				if strings.Contains(line, dbID[:12]) || strings.Contains(line, composeDB) || strings.Contains(line, "/containers/json") {
					t.Errorf("a request beyond the server's container: %s", line)
				}
			}
			if s.state(dbID) != "running" {
				t.Errorf("the other service is %s", s.state(dbID))
			}
		})
	}
	t.Run("the old container in memory", func(t *testing.T) {
		old := container.InspectResponse{Config: &container.Config{Image: fileRef, Labels: composeLabelsOf("tierplan")}}
		cfg := &container.Config{Labels: old.Config.Labels}
		keepForCompose(cfg, old)
		if _, there := old.Config.Labels[selfupdate.FileImageLabel]; there || len(cfg.Labels) != len(old.Config.Labels)+1 {
			t.Errorf("old %v, new %v", old.Config.Labels, cfg.Labels)
		}
	})
}

// The label holds what the file said, not what the last update wrote: at a second update it is carried over.
func TestReplaceComposeTwice(t *testing.T) {
	first := newScene(t, composed)
	first.updated()
	made := first.newContainer()
	if made.Config.Image != newRef {
		t.Fatalf("image %q", made.Config.Image)
	}
	second := newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		composed(cfg, plan)
		doc := cfg.Containers[0].Inspect.Document
		doc.Config.Image, cfg.Containers[0].Image = made.Config.Image, made.Config.Image
		doc.Config.Labels = maps.Clone(made.Config.Labels)
		cfg.Containers[0].Labels = maps.Clone(made.Config.Labels)
	})
	second.updated()
	if got := second.newContainer().Config.Labels[selfupdate.FileImageLabel]; got != fileRef {
		t.Errorf("%s is %q, want %q", selfupdate.FileImageLabel, got, fileRef)
	}
}

func TestReplaceRunHasNoLabel(t *testing.T) {
	for name, change := range map[string]func(*dockertest.FakeConfig, *selfupdatewire.Plan){
		"docker run": nil,
		// An image that compose built gives every container made from it the project's and the service's name.
		"docker run of an image that compose built": func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
			for _, labels := range []map[string]string{cfg.Images[0].Labels, cfg.Containers[0].Inspect.Document.Config.Labels} {
				labels["com.docker.compose.project"], labels["com.docker.compose.service"] = "proj", "tierplan"
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, change)
			s.updated()
			if got, there := s.newContainer().Config.Labels[selfupdate.FileImageLabel]; there {
				t.Errorf("%s is %q", selfupdate.FileImageLabel, got)
			}
		})
	}
}
