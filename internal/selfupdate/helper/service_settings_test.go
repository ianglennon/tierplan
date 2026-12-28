// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The update settings are the owner's again after an update, good or not (D-08, D-51).

// ownsThem makes the service one whose owner has the update settings s, none when nil.
func ownsThem(s *selfupdatewire.UpdateSettings) func(serviceSetup) {
	return func(set serviceSetup) {
		set.spec.UpdateConfig, set.plan.Server.Service.UpdateSettings = nil, s
		if s != nil {
			set.spec.UpdateConfig = &swarm.UpdateConfig{
				Parallelism: s.Parallelism, Order: swarm.UpdateOrder(s.Order), FailureAction: swarm.FailureAction(s.FailureAction),
			}
		}
	}
}

// askedOld says that the old server's health command has been run: since the last write of the service a command was
// started.
func (s *serviceScene) askedOld() bool {
	asked := false
	for _, w := range s.writes() {
		switch {
		case strings.Contains(w, "/services/"+svcID+"/update"):
			asked = false
		case strings.Contains(w, "/exec"):
			asked = true
		}
	}
	return asked
}

// previousImage is the image a docker service rollback would start.
func (s *serviceScene) previousImage() string {
	s.t.Helper()
	_, raw, err := s.client.ServiceInspect(context.Background(), svcID)
	if err != nil {
		s.t.Fatal(err)
	}
	var doc struct {
		PreviousSpec struct {
			TaskTemplate struct{ ContainerSpec struct{ Image string } }
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		s.t.Fatal(err)
	}
	return doc.PreviousSpec.TaskTemplate.ContainerSpec.Image
}

// settings are the update settings the service has now.
func (s *serviceScene) settings() *selfupdatewire.UpdateSettings {
	s.t.Helper()
	settings, err := svcspec.Settings(s.spec())
	if err != nil {
		s.t.Fatal(err)
	}
	return settings
}

// ends runs the update to its end: updated, or rolled back when the new server exits.
func (s *serviceScene) ends(back bool) selfupdatewire.Result {
	s.t.Helper()
	if back {
		return s.fails(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
	}
	s.updated()
	res, _ := s.result()
	return res
}

func TestServiceSettingsBack(t *testing.T) {
	owners := map[string]*selfupdatewire.UpdateSettings{
		"the owner's":         &ownersSettings,
		"none":                nil,
		"those of the switch": &switchSettings,
	}
	for name, owner := range owners {
		for _, back := range []bool{false, true} {
			how, image, writes, servers := "updated", newPinned, 2, 1
			if back {
				how, image, writes, servers = "rolled back", oldPinned, 4, 2
			}
			t.Run(how+", "+name, func(t *testing.T) {
				s := newServiceScene(t, func(set serviceSetup) {
					ownsThem(owner)(set)
					if back {
						exits(set)
					}
				})
				res := s.ends(back)
				if res.SettingsNotRestored {
					t.Error("the result says that the settings were left behind")
				}
				if got := s.settings(); !reflect.DeepEqual(got, owner) {
					t.Errorf("update settings %+v, want %+v", got, owner)
				}
				if now, replicas, err := svcspec.Read(s.spec()); err != nil || now != image || replicas != 1 {
					t.Errorf("the service has %s with %d replicas: %v", now, replicas, err)
				}
				// The write is sent also when nothing differs, so that a manual docker service rollback takes back no more
				// than the write itself.
				if got := s.helperWrites(); got != writes {
					t.Errorf("%d writes, want %d: %+v", got, writes, s.sent())
				}
				if got := s.previousImage(); got != image {
					t.Errorf("a rollback would start %s, want %s", got, image)
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				if got := s.starts; got != servers {
					t.Errorf("%d servers were started, want %d: the write of the settings starts none", got, servers)
				}
				if w := s.writes(); w[len(w)-1] != removeOwn {
					t.Errorf("the helper is still there: %q", last(w))
				}
			})
		}
	}

	// A helper that is cut off right after the write finds it done and does not send it again.
	for _, back := range []bool{false, true} {
		how, image := "updated", newPinned
		if back {
			how, image = "rolled back", oldPinned
		}
		t.Run(how+", done before the helper was stopped", func(t *testing.T) {
			s := newServiceScene(t, func(set serviceSetup) {
				if back {
					exits(set)
				}
			})
			s.cut("", func(step string) bool {
				now, _, err := svcspec.Read(s.spec())
				return err == nil && strings.HasPrefix(step, "after ") && now == image && reflect.DeepEqual(s.settings(), &ownersSettings)
			})
			sent := s.helperWrites()
			if err := s.runOn(""); (err != nil) != back {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			if got := s.helperWrites(); got != sent {
				t.Errorf("%d more writes of the service", got-sent)
			}
			if res, _ := s.result(); res.SettingsNotRestored {
				t.Error("the result says that the settings were left behind")
			}
		})
	}
}

// commandBack is what the log gives to set the settings by hand.
const commandBack = "docker service update --update-parallelism 2 --update-failure-action rollback --update-order start-first " + svcName

func TestServiceSettingsFail(t *testing.T) {
	for name, c := range map[string]struct {
		back    bool
		outcome selfupdatewire.Outcome
		// at is where swarm begins to refuse, and writes how many writes went through before.
		at     string
		writes int
	}{
		"updated":     {outcome: selfupdatewire.OutcomeUpdated, at: "journal observing", writes: 1},
		"rolled back": {back: true, outcome: selfupdatewire.OutcomeRolledBack, at: "before old_watched", writes: 3},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServiceScene(t, func(set serviceSetup) {
				if c.back {
					exits(set)
				}
			})
			s.at(c.at, func() { s.fake.RefuseServiceUpdates(svcName, "invalid update config") })
			res := s.ends(c.back)
			if res.Outcome != c.outcome || !res.SettingsNotRestored {
				t.Errorf("result %+v", res)
			}
			if got := s.helperWrites(); got != c.writes+tidyTries {
				t.Errorf("%d writes, want %d refused after %d", got, tidyTries, c.writes)
			}
			if !strings.Contains(s.logs.String(), commandBack) {
				t.Errorf("the log does not have %q:\n%s", commandBack, s.logs)
			}
			if w := s.writes(); w[len(w)-1] != removeOwn {
				t.Errorf("the helper is still there: %q", last(w))
			}
		})
	}
	// What the owner had not named is Docker's own default in the command.
	t.Run("without settings of the owner", func(t *testing.T) {
		s := newServiceScene(t, ownsThem(nil))
		s.at("journal observing", func() { s.fake.RefuseServiceUpdates(svcName, "invalid update config") })
		s.ends(false)
		want := "docker service update --update-parallelism 1 --update-failure-action pause --update-order stop-first " + svcName
		if !strings.Contains(s.logs.String(), want) {
			t.Errorf("the log does not have %q:\n%s", want, s.logs)
		}
	})
}

// A server writes into the result when it has told the outcome, while the helper writes the flag into it.
func TestServiceSettingsFlagRace(t *testing.T) {
	told := sceneStart.Add(time.Hour)
	// refused runs an update whose settings cannot be written, with a server that writes the result as begin says.
	refused := func(t *testing.T, begin func(s *serviceScene)) {
		t.Helper()
		s := newServiceScene(t, nil)
		s.at("journal observing", func() { s.fake.RefuseServiceUpdates(svcName, "invalid update config") })
		begin(s)
		s.updated()
		res, _ := s.result()
		if !res.SettingsNotRestored || !res.DeliveredAt.Equal(told) {
			t.Errorf("settings left behind %t, told at %s\n%s", res.SettingsNotRestored, res.DeliveredAt, s.logs)
		}
	}
	write := func(s *serviceScene, res selfupdatewire.Result) {
		if err := s.folder.WriteResult(res); err != nil {
			s.t.Fatal(err)
		}
	}
	t.Run("between the helper's read and its write", func(t *testing.T) {
		refused(t, func(s *serviceScene) {
			done := false
			s.beforeLook = func() {
				if res, there := s.result(); there && !done && s.helperWrites() == 1+tidyTries {
					done = true
					res.DeliveredAt = told
					write(s, res)
				}
			}
		})
	})
	// The server read the result before the flag was in it, and writes it back afterwards.
	t.Run("over the helper's write", func(t *testing.T) {
		refused(t, func(s *serviceScene) {
			done := false
			s.each = func() {
				if res, there := s.result(); there && !done && res.SettingsNotRestored {
					done = true
					res.SettingsNotRestored, res.DeliveredAt = false, told
					write(s, res)
				}
			}
		})
	})
}

// What somebody else deployed after the result is theirs, settings and all.
func TestServiceSettingsForeign(t *testing.T) {
	for name, c := range map[string]struct {
		back    bool
		outcome selfupdatewire.Outcome
		reason  selfupdatewire.Reason
		// now says that the moment has come.
		now    func(s *serviceScene) bool
		change func(map[string]any)
	}{
		"after a good update, a deploy": {
			outcome: selfupdatewire.OutcomeUpdated, change: anotherImage,
			now: func(s *serviceScene) bool { _, there := s.result(); return there },
		},
		"after a good update, a label": {
			outcome: selfupdatewire.OutcomeUpdated, change: aLabel,
			now: func(s *serviceScene) bool { _, there := s.result(); return there },
		},
		// The last look at the old server's service has passed, and the write of the settings has not gone out.
		"after a rollback": {
			back: true, outcome: selfupdatewire.OutcomeRolledBack, reason: selfupdatewire.ReasonExited, change: aLabel,
			now: func(s *serviceScene) bool {
				return s.journal().Step == selfupdatewire.StepOldWatched && s.askedOld()
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServiceScene(t, func(set serviceSetup) {
				if c.back {
					exits(set)
				}
			})
			var theirs []byte
			s.beforeLook = func() {
				if theirs == nil && c.now(s) {
					theirs = []byte{}
					s.elsewise(c.change)
					theirs = s.spec()
				}
			}
			err := s.run(testsupport.Context(t))
			if (err != nil) != c.back || len(theirs) == 0 {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			res := s.ended(c.outcome, c.reason)
			if !res.SettingsNotRestored {
				t.Errorf("result %+v", res)
			}
			if !svcspec.Same(theirs, s.spec()) {
				t.Error("the other change was written over")
			}
			if w := s.writes(); w[len(w)-1] != removeOwn {
				t.Errorf("the helper is still there: %q", last(w))
			}
		})
	}
	// Seen before the settings are due, while the old server is watched.
	t.Run("while the old server is watched", func(t *testing.T) {
		s := newServiceScene(t, exits)
		done := false
		s.beforeLook = func() {
			if !done && s.journal().Step == selfupdatewire.StepOldWatched && !s.askedOld() {
				done = true
				s.elsewise(anotherImage)
			}
		}
		res := s.fails(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStateChanged)
		if !done || !res.SettingsNotRestored || !res.DataRestored {
			t.Errorf("result %+v", res)
		}
	})
}
