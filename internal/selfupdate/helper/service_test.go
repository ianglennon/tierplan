// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// stackSpec is the spec of the service of a stack deploy, as /services answers it, with a field that no release of the
// engine has, one inside the container spec and a number that a float cannot hold. UPDATE stands for the update
// settings.
const stackSpec = `{
  "Name": "tierplan_tierplan",
  "Labels": {"com.docker.stack.image": "ghcr.io/ianglennon/tierplan:0.5.0", "com.docker.stack.namespace": "tierplan"},
  "TaskTemplate": {
    "ContainerSpec": {
      "Image": "ghcr.io/ianglennon/tierplan:0.5.0@sha256:1111111111111111111111111111111111111111111111111111111111111111",
      "Labels": {"com.docker.stack.namespace": "tierplan"},
      "Env": ["TIERPLAN_PUBLIC_URL=https://tierplan.example", "TIERPLAN_NOTE=a<b&c>d"],
      "Privileges": {"CredentialSpec": null, "SELinuxContext": null},
      "Mounts": [{"Type": "volume", "Source": "tierplan_tierplan-data", "Target": "/data", "VolumeOptions": {"Labels": {"com.docker.stack.namespace": "tierplan"}}}],
      "StopGracePeriod": 30000000000,
      "Healthcheck": {"Test": ["CMD", "tierplan", "healthcheck"], "Interval": 10000000000},
      "DNSConfig": {},
      "Secrets": [{"File": {"Name": "key", "UID": "0", "GID": "0", "Mode": 292}, "SecretID": "s1", "SecretName": "tierplan_key"}],
      "Configs": [{"File": {"Name": "/ca.pem", "UID": "0", "GID": "0", "Mode": 292}, "ConfigID": "c1", "ConfigName": "tierplan_ca"}],
      "Isolation": "default",
      "SomethingNewInside": {"Keep": true}
    },
    "Resources": {"Limits": {"NanoCPUs": 2000000000, "MemoryBytes": 9007199254740993}},
    "RestartPolicy": {"Condition": "any", "Delay": 5000000000, "MaxAttempts": 0},
    "Placement": {"Constraints": ["node.hostname == n1"], "Platforms": [{"Architecture": "amd64", "OS": "linux"}]},
    "Networks": [{"Target": "n1", "Aliases": ["tierplan"]}],
    "ForceUpdate": 3,
    "Runtime": "container"
  },
  "Mode": {"Replicated": {"Replicas": 1}},
  UPDATE
  "RollbackConfig": {"Parallelism": 1, "FailureAction": "pause", "Order": "stop-first"},
  "EndpointSpec": {"Mode": "vip", "Ports": [{"Protocol": "tcp", "TargetPort": 7480, "PublishedPort": 7480, "PublishMode": "host"}]},
  "SomethingNew": {"b": 2, "a": [1, 2]}
}`

// specDoc reads a spec with its numbers as they are written.
func specDoc(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return m
}

// The switch writes the image and the three update settings, and nothing else of the spec (D-09, D-11): stop-first,
// because the old server has to be gone before the new one opens the database, one task at a time, and pause, so that
// swarm does not roll back on its own over a database that has been migrated.
func TestServiceForwardSpec(t *testing.T) {
	const image = "ghcr.io/ianglennon/tierplan:0.5.1@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	for name, update := range map[string]string{
		"settings of the guide": `"UpdateConfig": {"Parallelism": 1, "FailureAction": "pause", "Order": "stop-first", "MaxFailureRatio": 0},`,
		"start first":           `"UpdateConfig": {"Parallelism": 2, "Delay": 7000000000, "FailureAction": "rollback", "Monitor": 5000000000, "Order": "start-first"},`,
		"no update settings":    ``,
	} {
		t.Run(name, func(t *testing.T) {
			spec := []byte(strings.Replace(stackSpec, "UPDATE", update, 1))
			got, err := svcspec.Forward(spec, image)
			if err != nil {
				t.Fatalf("Forward: %v", err)
			}

			want := specDoc(t, spec)
			task, _ := want["TaskTemplate"].(map[string]any)
			cs, ok := task["ContainerSpec"].(map[string]any)
			if !ok {
				t.Fatal("the spec of the test has no container spec")
			}
			cs["Image"] = image
			settings, ok := want["UpdateConfig"].(map[string]any)
			if !ok {
				settings = map[string]any{}
				want["UpdateConfig"] = settings
			}
			settings["Order"] = "stop-first"
			settings["Parallelism"] = json.Number("1")
			settings["FailureAction"] = "pause"

			if have := specDoc(t, got); !reflect.DeepEqual(have, want) {
				t.Errorf("patched spec\n%s\nwant it to differ from the spec in the image and the update settings only", got)
			}
			if !bytes.Contains(got, []byte("a<b&c>d")) {
				t.Errorf("a value was written another way than it was read: %s", got)
			}
		})
	}

	for name, spec := range map[string]string{
		"no spec":           ``,
		"no task template":  `{"Name": "x"}`,
		"no container spec": `{"Name": "x", "TaskTemplate": {}}`,
		"not an object":     `[1]`,
	} {
		if _, err := svcspec.Forward([]byte(spec), image); err == nil {
			t.Errorf("%s: a spec was made of %q", name, spec)
		}
	}
}

// A page words the end of a swarm service's update as that of a service, which the result says.
func TestServiceResultNamesTheShape(t *testing.T) {
	for name, service := range map[string]*selfupdatewire.Service{"a container": nil, "a service": {ID: "s1"}} {
		r := &run{Options: Options{Clock: stackops.RealClock()}, plan: selfupdatewire.Plan{Server: selfupdatewire.Server{Service: service}}}
		if got := r.result(selfupdatewire.OutcomeUpdated, selfupdatewire.StepUpdated, "").Service; got != (service != nil) {
			t.Errorf("%s: service %v", name, got)
		}
	}
}

// Somebody else may deploy or update the service while the helper is at it. What they wrote is theirs: the helper stops
// there, writes and stops nothing more, and says where the data from before the update is (D-07).

// elsewise changes the service as another client of the swarm does.
func (s *serviceScene) elsewise(change func(spec map[string]any)) {
	s.t.Helper()
	_, raw, err := s.client.ServiceInspect(context.Background(), svcID)
	if err != nil {
		s.t.Fatal(err)
	}
	var doc struct {
		Version struct{ Index uint64 }
		Spec    map[string]any
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		s.t.Fatal(err)
	}
	change(doc.Spec)
	spec, err := json.Marshal(doc.Spec)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.client.ServiceSpecUpdate(context.Background(), svcID, doc.Version.Index, spec); err != nil {
		s.t.Fatal(err)
	}
}

func containerSpec(spec map[string]any) map[string]any {
	task, _ := spec["TaskTemplate"].(map[string]any)
	c, _ := task["ContainerSpec"].(map[string]any)
	return c
}

// The changes somebody else may make.
var (
	anotherImage = func(spec map[string]any) {
		containerSpec(spec)["Image"] = "registry.example/tierplan:latest@sha256:3333333333333333333333333333333333333333333333333333333333333333"
	}
	// anotherValue changes what the fingerprint leaves out.
	anotherValue = func(spec map[string]any) {
		containerSpec(spec)["Env"] = []any{"TIERPLAN_ENCRYPTION_KEY=" + svcSecret + "-next"}
	}
	// aLabel changes no task.
	aLabel = func(spec map[string]any) {
		spec["Labels"] = map[string]any{"com.docker.stack.namespace": "tp", "com.example.added": "yes"}
	}
	// asItWasBefore is what "docker service rollback" makes of a service that has been switched.
	asItWasBefore = func(spec map[string]any) {
		containerSpec(spec)["Image"] = oldPinned
		spec["UpdateConfig"] = map[string]any{"Parallelism": 2, "Order": "start-first", "FailureAction": "rollback"}
	}
)

const snapshotBytes = "the database before the update"

// snapshot writes the plan's snapshot and returns what it holds now.
func (s *serviceScene) snapshot() func() string {
	s.t.Helper()
	path := filepath.Join(filepath.Dir(filepath.Dir(s.folder.Path(selfupdatewire.PlanFile))), selfupdatewire.BackupsDir, s.plan.Snapshot)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(snapshotBytes), 0o600); err != nil {
		s.t.Fatal(err)
	}
	return func() string {
		raw, err := os.ReadFile(path) //nolint:gosec // a file of the test's folder
		if err != nil {
			return err.Error()
		}
		return string(raw)
	}
}

// leftAlone asks that the run ended at the foreign change: failed, state_changed, no write after it and nothing of the
// data or the server's containers touched. changed says whether the helper had written the service before.
func (s *serviceScene) leftAlone(err error, mark int, snapshot func() string, changed bool) selfupdatewire.Result {
	s.t.Helper()
	if err == nil {
		s.t.Fatalf("the update passed\n%s", s.logs)
	}
	res := s.ended(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStateChanged)
	for _, w := range s.writes()[mark:] {
		// The helper's own container goes, and nothing else is touched. A health check changes nothing.
		if !strings.Contains(w, helperID) && !isCheck(w) {
			s.t.Errorf("a write after the foreign change: %s", w)
		}
	}
	if got := snapshot(); got != snapshotBytes {
		s.t.Errorf("the snapshot: %s", got)
	}
	if res.DataRestored || res.NothingChanged == changed {
		s.t.Errorf("data restored %t, nothing changed %t", res.DataRestored, res.NothingChanged)
	}
	var named []string
	for _, line := range strings.Split(s.logs.String(), "\n") {
		if strings.Contains(line, s.plan.Snapshot) {
			named = append(named, line)
		}
	}
	if !changed {
		if res.Snapshot != "" || len(named) != 0 {
			s.t.Errorf("nothing was changed, and the snapshot %q is named, in %d log lines", res.Snapshot, len(named))
		}
		return res
	}
	if res.Snapshot != s.plan.Snapshot {
		s.t.Errorf("snapshot %q, want %q", res.Snapshot, s.plan.Snapshot)
	}
	if len(named) != 1 || !strings.Contains(named[0], "If a one-click update does not finish") {
		s.t.Errorf("want one log line with the snapshot and the guide, got %q", named)
	}
	return res
}

// helperWrites is how often the service was sent an update.
func (s *serviceScene) helperWrites() int {
	n := 0
	for _, w := range s.writes() {
		if strings.Contains(w, "/services/"+svcID+"/update") {
			n++
		}
	}
	return n
}

func TestServiceForeignChange(t *testing.T) {
	// Each moment calls act once when it has come.
	moments := map[string]func(s *serviceScene, act func()){
		"before the forward write": func(s *serviceScene, act func()) {
			s.beforeLook = func() {
				if s.journal().Step == selfupdatewire.StepStarted {
					act()
				}
			}
		},
		"between the write and the task": func(s *serviceScene, act func()) {
			s.each = func() {
				if s.journal().Step == selfupdatewire.StepObserving {
					act()
				}
			}
		},
		"in the soak": func(s *serviceScene, act func()) {
			s.each = func() {
				if s.journal().NewContainerID != "" && s.elapsed(sceneStart) >= 10*time.Second {
					act()
				}
			}
		},
	}
	removed := func(s *serviceScene) {
		if err := s.client.ServiceRemove(context.Background(), svcID); err != nil {
			s.t.Fatal(err)
		}
	}
	update := func(change func(map[string]any)) func(*serviceScene) {
		return func(s *serviceScene) { s.elsewise(change) }
	}
	for name, c := range map[string]struct {
		moment string
		change func(*serviceScene)
		// slow keeps the new task from starting.
		slow bool
	}{
		"a deploy before the forward write":           {moment: "before the forward write", change: update(anotherImage)},
		"a deploy between the write and the task":     {moment: "between the write and the task", change: update(anotherImage), slow: true},
		"a value between the write and the task":      {moment: "between the write and the task", change: update(anotherValue), slow: true},
		"a rollback between the write and the task":   {moment: "between the write and the task", change: update(asItWasBefore), slow: true},
		"the service removed before the task":         {moment: "between the write and the task", change: removed, slow: true},
		"a deploy in the soak":                        {moment: "in the soak", change: update(anotherImage)},
		"a value in the soak":                         {moment: "in the soak", change: update(anotherValue)},
		"a label in the soak, which restarts no task": {moment: "in the soak", change: update(aLabel)},
		"a rollback in the soak":                      {moment: "in the soak", change: update(asItWasBefore)},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServiceScene(t, func(set serviceSetup) {
				if c.slow {
					set.options.Images[newPinned] = dockertest.ServiceImage{Outcome: dockertest.TaskPending}
				}
			})
			snapshot := s.snapshot()
			mark := -1
			// theirs is the spec as the other change left it, nil for a service that is gone.
			var theirs json.RawMessage
			moments[c.moment](s, func() {
				if mark < 0 {
					mark = len(s.writes()) // so that act is not entered again while it writes
					c.change(s)
					mark = len(s.writes())
					if _, raw, err := s.client.ServiceInspect(context.Background(), svcID); err == nil && raw != nil {
						theirs = s.spec()
					}
				}
			})
			err := s.run(t.Context())
			if mark < 0 {
				t.Fatalf("the moment never came\n%s", s.logs)
			}
			before := c.moment == "before the forward write"
			if before {
				// The write the helper was about to send goes out against the old version, and is refused.
				if w := s.writes(); len(w) <= mark || !strings.Contains(w[mark], "/services/"+svcID+"/update") {
					t.Fatalf("no write on its way at the change: %q", w)
				}
				mark++
			}
			s.leftAlone(err, mark, snapshot, !before)
			if theirs != nil && !svcspec.Same(theirs, s.spec()) {
				t.Error("the other change was written over")
			}
		})
	}

	// A helper that is started again no longer has the spec it wrote, and still knows a deploy.
	t.Run("a deploy while the helper was away", func(t *testing.T) {
		s := newServiceScene(t, nil)
		snapshot := s.snapshot()
		s.cut("", func(step string) bool { return step == "after started" })
		s.elsewise(anotherImage)
		mark := len(s.writes())
		s.leftAlone(s.runOn(""), mark, snapshot, true)
	})
}

func TestServiceForeignChangeBeforeAnything(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"another image": anotherImage,
		"a label":       aLabel,
		"another count": func(spec map[string]any) {
			spec["Mode"] = map[string]any{"Replicated": map[string]any{"Replicas": 2}}
		},
		"other update settings": func(spec map[string]any) { delete(spec, "UpdateConfig") },
		"global":                func(spec map[string]any) { spec["Mode"] = map[string]any{"Global": map[string]any{}} },
	} {
		t.Run(name, func(t *testing.T) {
			s := newServiceScene(t, nil)
			snapshot := s.snapshot()
			s.elsewise(change)
			mark := len(s.writes())
			s.leftAlone(s.run(t.Context()), mark, snapshot, false)
		})
	}
}

// Swarm moves a service's version when the state of its update changes, which is no change of anybody's.
func TestServiceStaleVersion(t *testing.T) {
	// moves moves the version before each of the helper's first n writes.
	moves := func(s *serviceScene, n int) {
		s.beforeLook = func() {
			if s.journal().Step == selfupdatewire.StepStarted && n > 0 {
				n--
				s.fake.BumpService(svcName)
			}
		}
	}
	t.Run("once", func(t *testing.T) {
		s := newServiceScene(t, nil)
		moves(s, 1)
		s.updated()
		if n := s.helperWrites(); n != 3 {
			t.Errorf("%d writes, want the refused one, the one that went through and the settings", n)
		}
	})
	t.Run("without end", func(t *testing.T) {
		s := newServiceScene(t, nil)
		moves(s, 100)
		if err := s.run(t.Context()); err == nil {
			t.Fatal("the update passed")
		}
		res := s.ended(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStateChanged)
		if n := s.helperWrites(); n != changeTries || !res.NothingChanged || res.Snapshot != "" {
			t.Errorf("%d writes, nothing changed %t, snapshot %q", n, res.NothingChanged, res.Snapshot)
		}
	})
}

// The answer to the write is lost: the helper looks, and does not write what is there already.
func TestServiceWriteLost(t *testing.T) {
	for name, c := range map[string]struct {
		fault  dockertest.Fault
		writes int
	}{
		// One more than the switch needed: the owner's update settings, after the result.
		"the answer":  {dockertest.FaultAfter, 2},
		"the request": {dockertest.FaultBefore, 3},
	} {
		t.Run(name, func(t *testing.T) {
			var lost atomic.Bool
			s := newServiceScene(t, func(set serviceSetup) {
				set.cfg.WriteFault = func(_, path string) dockertest.Fault {
					if strings.HasSuffix(path, "/services/"+svcID+"/update") && lost.CompareAndSwap(false, true) {
						return c.fault
					}
					return dockertest.FaultNone
				}
			})
			s.updated()
			if n := s.helperWrites(); n != c.writes || !lost.Load() {
				t.Errorf("%d writes, want %d", n, c.writes)
			}
		})
	}
}

// A swarm without a leader decides nothing, and neither does the helper (D-50).
func TestServiceNoLeader(t *testing.T) {
	// outage takes the leader away when from says so, and gives it back after d, or never when d is 0.
	outage := func(s *serviceScene, from func() bool, d time.Duration) (began *time.Time) {
		var since time.Time
		back := false
		s.each = func() {
			switch {
			case since.IsZero():
				if from() {
					since = s.clock.Now()
					s.fake.LoseQuorum()
				}
			case !back && d != 0 && s.elapsed(since) >= d:
				back = true
				s.fake.RegainQuorum()
			}
		}
		return &since
	}
	observing := func(s *serviceScene) func() bool {
		return func() bool { return s.journal().Step == selfupdatewire.StepObserving }
	}
	inTheSoak := func(s *serviceScene) func() bool {
		return func() bool { return s.journal().NewContainerID != "" && s.elapsed(sceneStart) >= 10*time.Second }
	}
	undecided := func(t *testing.T, s *serviceScene, err error, since time.Time) {
		t.Helper()
		if !errors.Is(err, errEngineAway) {
			t.Fatalf("%v\n%s", err, s.logs)
		}
		if res, there := s.result(); there {
			t.Fatalf("result %+v", res)
		}
		if got := s.elapsed(since); got < answerLimit-10*time.Second || got > answerLimit+30*time.Second {
			t.Errorf("given up after %s", got)
		}
	}

	t.Run("before the write", func(t *testing.T) {
		s := newServiceScene(t, nil)
		s.fake.LoseQuorum()
		outage(s, func() bool { return true }, 4*time.Minute)
		s.updated()
		// The switch and, after the result, the owner's update settings.
		if n, got := s.helperWrites(), s.elapsed(sceneStart); n != 2 || got < 4*time.Minute {
			t.Errorf("%d writes, done after %s", n, got)
		}
	})
	t.Run("before the write and for good", func(t *testing.T) {
		s := newServiceScene(t, nil)
		s.fake.LoseQuorum()
		undecided(t, s, s.run(t.Context()), sceneStart)
		if n := s.helperWrites(); n != 0 {
			t.Errorf("%d writes", n)
		}
	})
	t.Run("after the write, and the time counts to the limit", func(t *testing.T) {
		s := newServiceScene(t, func(set serviceSetup) {
			set.options.Images[newPinned] = dockertest.ServiceImage{Outcome: dockertest.TaskPending}
		})
		outage(s, observing(s), 4*time.Minute)
		if err := s.run(t.Context()); err == nil {
			t.Fatal("the update passed")
		}
		res := s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonStartFailed)
		if got := res.FinishedAt.Sub(sceneStart); got < 7*time.Minute-10*time.Second || got > 7*time.Minute+10*time.Second {
			t.Errorf("given up after %s", got)
		}
	})
	t.Run("after the write and for good", func(t *testing.T) {
		s := newServiceScene(t, func(set serviceSetup) {
			set.options.Images[newPinned] = dockertest.ServiceImage{Outcome: dockertest.TaskPending}
		})
		since := outage(s, observing(s), 0)
		err := s.run(t.Context())
		undecided(t, s, err, *since)
	})
	t.Run("in the soak", func(t *testing.T) {
		s := newServiceScene(t, nil)
		since := outage(s, inTheSoak(s), 4*time.Minute)
		s.updated()
		if since.IsZero() || s.elapsed(*since) < 4*time.Minute {
			t.Errorf("done %s after the leader was lost", s.elapsed(*since))
		}
	})
	t.Run("in the soak and for good", func(t *testing.T) {
		s := newServiceScene(t, nil)
		since := outage(s, inTheSoak(s), 0)
		err := s.run(t.Context())
		undecided(t, s, err, *since)
	})
	// A manager without a leader answers some lists only once its own time has run out.
	t.Run("a list that ran out of time", func(t *testing.T) {
		var out atomic.Bool
		s := newServiceScene(t, func(set serviceSetup) {
			set.cfg.FailRead = func(path string) string {
				if out.Load() && strings.HasSuffix(path, "/tasks") {
					return "rpc error: code = DeadlineExceeded desc = context deadline exceeded"
				}
				return ""
			}
		})
		var since time.Time
		s.each = func() {
			switch {
			case since.IsZero():
				if s.journal().Step == selfupdatewire.StepObserving {
					since = s.clock.Now()
					out.Store(true)
				}
			case s.elapsed(since) >= 4*time.Minute:
				out.Store(false)
			}
		}
		s.updated()
		if since.IsZero() || s.elapsed(since) < 4*time.Minute {
			t.Error("the list was not away")
		}
	})
}

// The engine quotes parts of a spec in some of its refusals. What the helper logs of one holds none of its values, and
// still says what kind of refusal it was.
func TestServiceRefusalIsScrubbed(t *testing.T) {
	r := &run{serviceSpec: swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
		Env: []string{"TIERPLAN_UPSTREAM=" + svcPlain},
	}}}}
	err := r.unsaid(fmt.Errorf("invalid argument %q: %w", svcPlain, dockerx.ErrServiceChanged))
	if strings.Contains(err.Error(), svcPlain) || !errors.Is(err, dockerx.ErrServiceChanged) {
		t.Errorf("the refusal as logged: %v", err)
	}
}
