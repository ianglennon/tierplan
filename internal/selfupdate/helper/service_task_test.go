// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The new server of a service is a task that swarm makes: these tests hold that whatever swarm makes of it, the helper
// comes to the right verdict or waits for its limit (D-16 to D-18, D-20, D-48).

func TestServiceTaskGood(t *testing.T) {
	s := newServiceScene(t, nil)
	s.updated()

	made := s.started()
	if len(made) != 1 {
		t.Fatalf("%d containers of the new image", len(made))
	}
	if got := s.journal().NewContainerID; got != made[0] {
		t.Errorf("the journal names the container %q, want the new task's %q", got, made[0])
	}
	// The switch and, after the result, the owner's update settings.
	if n := len(s.fake.ServiceUpdates()); n != 2 {
		t.Errorf("%d updates of the service", n)
	}
	if got := s.elapsed(sceneStart); got < Soak || got > Soak+10*time.Second {
		t.Errorf("done after %s", got)
	}
	// Swarm's own word on its update is written down and decides nothing.
	if !strings.Contains(s.logs.String(), "swarm_update=updating") {
		t.Errorf("the log does not say what swarm thinks of the update:\n%s", s.logs)
	}
}

// long is an error of swarm's as long as none should be kept, with values of the service's spec in it.
var long = "cannot mount: key " + svcSecret + " refused by " + svcPlain + " at " + svcOption + " " + strings.Repeat("très ", 600)

func TestServiceTaskFails(t *testing.T) {
	image := func(outcome dockertest.ServiceImage) func(serviceSetup) {
		return func(set serviceSetup) { set.options.Images[newPinned] = outcome }
	}
	other := dockertest.FakeServiceTask{ID: "other", Node: "node-a", ContainerID: strings.Repeat("9", 64), State: "running"}
	for name, c := range map[string]struct {
		alter func(serviceSetup)
		// begin is called once the scene stands, and poll at every poll.
		begin func(s *serviceScene)
		poll  func(s *serviceScene)

		reason   selfupdatewire.Reason
		from, to time.Duration
		exit     int
		// kept is what of swarm's error the result keeps, empty when swarm has none.
		kept string
	}{
		"rejected": {
			alter:  image(dockertest.ServiceImage{Outcome: dockertest.TaskRejected, Err: long}),
			reason: selfupdatewire.ReasonStartFailed, to: 0, kept: "cannot mount: key <hidden> refused by <hidden> at <hidden>",
		},
		"pending": {
			alter:  image(dockertest.ServiceImage{Outcome: dockertest.TaskPending, Err: "no suitable node (insufficient resources on 1 node)"}),
			reason: selfupdatewire.ReasonStartFailed, from: 3 * time.Minute, to: 3*time.Minute + 2*time.Second,
			kept: "no suitable node (insufficient resources on 1 node)",
		},
		"a second task": {
			poll: func(s *serviceScene) {
				if id := s.journal().NewContainerID; id != "" {
					first := dockertest.FakeServiceTask{ID: "first", Node: "node-a", ContainerID: id, State: "running"}
					s.fake.SetServiceTasks(svcName, other, first)
				}
			},
			reason: selfupdatewire.ReasonRestarted, to: 10 * time.Second,
		},
		"a task on another node": {
			begin: func(s *serviceScene) {
				s.fake.SetServiceTasksWhileImage(svcName, ":0.5.1", dockertest.FakeServiceTask{Node: "node-b", State: "preparing"})
			},
			reason: selfupdatewire.ReasonConfigDiffers, to: 2 * time.Second,
		},
		"moved to another node in the soak": {
			poll: func(s *serviceScene) {
				if s.journal().NewContainerID != "" {
					s.fake.SetServiceTasks(svcName, dockertest.FakeServiceTask{Node: "node-b", State: "running"})
				}
			},
			reason: selfupdatewire.ReasonConfigDiffers, to: 10 * time.Second,
		},
		"another data source": {
			alter:  func(set serviceSetup) { set.plan.Server.Service.DataSource = "other_data" },
			reason: selfupdatewire.ReasonConfigDiffers, to: 2 * time.Second,
		},
		"exits": {
			alter:  image(dockertest.ServiceImage{Outcome: dockertest.TaskExits, ExitCode: 3}),
			reason: selfupdatewire.ReasonExited, to: 2 * time.Second, exit: 3, kept: "non-zero exit (3)",
		},
		"unhealthy": {
			begin:  func(s *serviceScene) { s.newHealth = 1 },
			reason: selfupdatewire.ReasonUnhealthy, to: 10 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServiceScene(t, c.alter)
			if c.begin != nil {
				c.begin(s)
			}
			if c.poll != nil {
				s.each = func() {
					// What is scripted is of the new server's time: the way back reads swarm's own tasks.
					if slices.Contains(wayBackSteps, s.journal().Step) {
						s.fake.SetServiceTasks(svcName)
						return
					}
					c.poll(s)
				}
			}
			if err := s.run(t.Context()); err == nil {
				t.Fatalf("the update passed\n%s", s.logs)
			}
			res := s.ended(selfupdatewire.OutcomeRolledBack, c.reason)
			if res.NothingChanged || !res.DataRestored {
				t.Errorf("nothing changed %t, data restored %t", res.NothingChanged, res.DataRestored)
			}
			if got := res.FinishedAt.Sub(sceneStart); got < c.from || got > c.to {
				t.Errorf("%s after %s, want between %s and %s", c.reason, got, c.from, c.to)
			}
			if c.exit != 0 && (res.ExitCode == nil || *res.ExitCode != c.exit) {
				t.Errorf("exit code %v, want %d", res.ExitCode, c.exit)
			}
			if c.kept == "" && res.TaskError != "" || c.kept != "" && !strings.Contains(res.TaskError, c.kept) {
				t.Errorf("task error %q, want %q in it", res.TaskError, c.kept)
			}
			if len(res.TaskError) > 1024 || !utf8.ValidString(res.TaskError) {
				t.Errorf("task error of %d bytes", len(res.TaskError))
			}
		})
	}
}

// Swarm's word on a mount that failed can hold the options of the volume's driver, among them the password of a CIFS
// share: that is not kept, and the rest says what failed.
func TestServiceTaskErrorOfAFailedMount(t *testing.T) {
	const options = "addr=10.0.0.1,username=cifs-user-41,password=cifs-pass-9d1"
	s := newServiceScene(t, func(set serviceSetup) {
		set.spec.TaskTemplate.ContainerSpec.Mounts = append(set.spec.TaskTemplate.ContainerSpec.Mounts, mount.Mount{
			Type: mount.TypeVolume, Source: "tp_share", Target: "/share",
			VolumeOptions: &mount.VolumeOptions{DriverConfig: &mount.Driver{Name: "local", Options: map[string]string{"o": options}}},
		})
		set.options.Images[newPinned] = dockertest.ServiceImage{Outcome: dockertest.TaskRejected,
			Err: "failed to mount local volume, data: " + options + ": permission denied; the password was cifs-pass-9d1"}
	})

	if err := s.run(t.Context()); err == nil {
		t.Fatalf("the update passed\n%s", s.logs)
	}

	res := s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonStartFailed)
	if !strings.Contains(res.TaskError, "permission denied") {
		t.Errorf("task error %q, want swarm's words kept", res.TaskError)
	}
	if strings.Contains(res.TaskError, "cifs-pass-9d1") || strings.Contains(s.logs.String(), "cifs-pass-9d1") {
		t.Errorf("the password of the mount's driver options is kept: %q\n%s", res.TaskError, s.logs)
	}
	if !strings.Contains(res.TaskError, "addr=10.0.0.1,username=cifs-user-41,password=<hidden>") {
		t.Errorf("task error %q, want the address and the user kept", res.TaskError)
	}
}

// After a reboot of the host swarm makes a new task where the restart condition allows one, and none else (D-48). The
// watch begins again with it.
func TestServiceTaskAfterReboot(t *testing.T) {
	recorded := func(s *serviceScene) func(string) bool {
		return func(step string) bool { return step == "journal observing" && s.journal().NewContainerID != "" }
	}
	// delayed lets swarm's restart delay pass ten seconds from now.
	delayed := func(s *serviceScene) {
		from, done := s.clock.Now(), false
		s.each = func() {
			if !done && s.elapsed(from) >= 10*time.Second {
				done = true
				s.fake.StepService(svcName)
			}
		}
	}
	watchesTheNew := func(s *serviceScene) {
		s.t.Helper()
		s.ended(selfupdatewire.OutcomeUpdated, "")
		made := s.started()
		if len(made) != 2 || s.journal().NewContainerID != made[1] {
			s.t.Errorf("started %d containers; the journal names %q\n%s", len(made), s.journal().NewContainerID, s.logs)
		}
	}
	for name, graceful := range map[string]bool{"the engine was killed": false, "the engine shut down": true} {
		t.Run(name, func(t *testing.T) {
			s := newServiceScene(t, func(set serviceSetup) { set.options.GracefulRestart = graceful })
			s.cut("boot-1", recorded(s))
			s.fake.RestartEngine()
			delayed(s)
			if err := s.runOn("boot-2"); err != nil {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			watchesTheNew(s)
		})
	}
	t.Run("the helper is cut off again before the new task", func(t *testing.T) {
		s := newServiceScene(t, nil)
		s.cut("boot-1", recorded(s))
		s.fake.RestartEngine()
		writes := 0
		s.cut("boot-2", func(step string) bool {
			if step == "journal observing" {
				writes++
			}
			return writes == 2
		})
		delayed(s)
		if err := s.runOn("boot-2"); err != nil {
			t.Fatalf("%v\n%s", err, s.logs)
		}
		watchesTheNew(s)
	})
	t.Run("the helper is cut off again after the new task", func(t *testing.T) {
		s := newServiceScene(t, nil)
		s.cut("boot-1", recorded(s))
		s.fake.RestartEngine()
		delayed(s)
		s.cut("boot-2", func(step string) bool {
			made := s.started()
			return step == "journal observing" && len(made) == 2 && s.journal().NewContainerID == made[1]
		})
		if err := s.runOn("boot-2"); err != nil {
			t.Fatalf("%v\n%s", err, s.logs)
		}
		watchesTheNew(s)
	})
	for name, graceful := range map[string]bool{"no new task, killed": false, "no new task, shut down": true} {
		t.Run(name, func(t *testing.T) {
			s := newServiceScene(t, func(set serviceSetup) {
				set.options.GracefulRestart = graceful
				set.spec.TaskTemplate.RestartPolicy = &swarm.RestartPolicy{Condition: swarm.RestartPolicyConditionNone}
			})
			s.cut("boot-1", recorded(s))
			s.fake.RestartEngine()
			from := s.clock.Now()
			if err := s.runOn("boot-2"); err == nil {
				t.Fatalf("the update passed\n%s", s.logs)
			}
			res := s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonStartFailed)
			if got := res.FinishedAt.Sub(from); got < 3*time.Minute || got > 3*time.Minute+2*time.Second {
				t.Errorf("given up after %s", got)
			}
		})
	}
}

// Swarm calls an update completed a few seconds after the task runs, and paused after a task that ended early. Neither
// is the helper's verdict (D-20).
func TestServiceIgnoresSwarmsOpinion(t *testing.T) {
	t.Run("completed, and the task fails", func(t *testing.T) {
		s := newServiceScene(t, nil)
		done := false
		s.each = func() {
			id := s.journal().NewContainerID
			if !done && id != "" && s.elapsed(sceneStart) >= 10*time.Second {
				done = true
				s.fake.StepService(svcName)
				s.fake.Exit(id, 1)
			}
		}
		if err := s.run(t.Context()); err == nil || !done {
			t.Fatalf("%v, the task was ended: %t\n%s", err, done, s.logs)
		}
		s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
	})
	t.Run("paused, and the task gets ready", func(t *testing.T) {
		s := newServiceScene(t, nil)
		s.each = func() {
			if s.journal().NewContainerID != "" {
				s.fake.SetUpdateState(svcName, "paused", "update paused due to failure or early termination of task x")
			}
		}
		s.updated()
	})
}

// Swarm may replace the old server's task before the helper writes the service, after trouble of the node. The service is
// as it was, so the update goes on.
func TestServiceOldTaskReplaced(t *testing.T) {
	s := newServiceScene(t, nil)
	was := s.spec()
	old := s.running()
	s.fake.Exit(old, 1)
	s.fake.StepService(svcName)
	if s.running() == old {
		t.Fatal("swarm made no other task of the old image")
	}
	if !svcspec.Same(was, s.spec()) {
		t.Fatal("the spec moved")
	}
	s.updated()
}
