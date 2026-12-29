// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// garbled is what a record that is there and cannot be read holds.
const garbled = `{"updateId":`

func (s *serviceScene) writeRecord(raw []byte) {
	s.t.Helper()
	if err := s.folder.WriteOwn(tasksBeforeFile, raw); err != nil {
		s.t.Fatal(err)
	}
}

// garbleRecord leaves what the helper wrote down before its switch there and unreadable, and returns what mends it.
func (s *serviceScene) garbleRecord() (mend func()) {
	s.t.Helper()
	raw, there, err := s.folder.ReadOwn(tasksBeforeFile, maxTasksBefore)
	if err != nil || !there {
		s.t.Fatalf("there is no record of the tasks: %v\n%s", err, s.logs)
	}
	s.writeRecord([]byte(garbled))
	return func() { s.writeRecord(raw) }
}

// recordLeft asks that the record that cannot be read has not been written over.
func (s *serviceScene) recordLeft() {
	s.t.Helper()
	raw, _, err := s.folder.ReadOwn(tasksBeforeFile, maxTasksBefore)
	if err != nil || string(raw) != garbled {
		s.t.Errorf("the record was written over: %q, %v\n%s", raw, err, s.logs)
	}
}

// waits runs the helper and asks that it ends with nothing decided and nothing more written: no result it did not have,
// no write of the service, and it stays to be started again.
func (s *serviceScene) waits() {
	s.t.Helper()
	_, had := s.result()
	sent := s.helperWrites()
	if err := s.run(testsupport.Context(s.t)); err == nil {
		s.t.Fatalf("the update passed\n%s", s.logs)
	}
	if res, there := s.result(); there != had {
		s.t.Fatalf("a result while the record cannot be read: %+v\n%s", res, s.logs)
	}
	if got := s.helperWrites() - sent; got != 0 {
		s.t.Errorf("%d writes of the service while the record cannot be read\n%s", got, s.logs)
	}
	if s.state(helperID) == "" {
		s.t.Fatalf("the helper removed itself\n%s", s.logs)
	}
	s.recordLeft()
}

// A record that is there before the first write and cannot be read is not "nothing written down": nothing is switched
// over it (A2-IN-01).
func TestServiceRecordUnreadBeforeTheSwitch(t *testing.T) {
	for name, spoil := range map[string]func(s *serviceScene){
		"not the helper's words": func(s *serviceScene) { s.writeRecord([]byte(garbled)) },
		"too large":              func(s *serviceScene) { s.writeRecord(bytes.Repeat([]byte(" "), maxTasksBefore+1)) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newServiceScene(t, nil)
			spoil(s)

			res := s.fails(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonCreateFailed)

			if !res.NothingChanged || len(s.fake.ServiceUpdates()) != 0 {
				t.Errorf("%d writes, result %+v\n%s", len(s.fake.ServiceUpdates()), res, s.logs)
			}
		})
	}
}

// The switch was written and somebody rolled it back while the helper was away. Without the record that cannot be told
// from a switch that was never made: the helper waits, and does not write it a second time.
func TestServiceRecordUnreadAfterTheSwitch(t *testing.T) {
	s := newServiceScene(t, nil)
	original := s.spec()
	s.cut("", func(step string) bool { return step == "after started" })
	mend := s.garbleRecord()
	s.redeploy(original)

	s.waits()
	s.waits()

	mend()
	sent := s.helperWrites()
	s.fails(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStateChanged)
	if got := s.helperWrites() - sent; got != 0 {
		t.Errorf("the switch was written again: %d writes\n%s", got, s.logs)
	}
}

// In the watch nothing is judged without the record, among tasks that an earlier deploy left behind, and the time the
// helper waits for it is not taken for restarts of the new server.
func TestServiceRecordUnreadInTheWatch(t *testing.T) {
	s := leftoverScene(t)
	s.swarmActs()
	s.cut("", func(step string) bool { return step == "journal observing" })
	mend := s.garbleRecord()

	for range maxResumes + 2 {
		s.waits()
	}

	if got := s.journal().ResumeStarts; got != 0 {
		t.Errorf("the watch was counted %d times", got)
	}
	mend()
	s.updated()
}

// A record that can be read again within the tries does not end the run.
func TestServiceRecordUnreadForAMoment(t *testing.T) {
	s := leftoverScene(t)
	s.swarmActs()
	s.cut("", func(step string) bool { return step == "journal observing" })
	mend := s.garbleRecord()
	polls, before := 0, s.each
	s.each = func() {
		if polls++; polls == 2 {
			mend()
		}
		before()
	}

	s.updated()
}

// The run that wrote the record goes by what it wrote: a read that would fail later takes nothing from it.
func TestServiceRecordGoesUnreadableInTheSameRun(t *testing.T) {
	s := leftoverScene(t)
	s.swarmActs()
	s.at("journal observing", func() { s.garbleRecord() })

	s.updated()
}

// On the way back the failed server's log is taken from the watched container alone, and the old server runs on the
// data from before the update; only the judgement of the old server waits for the record.
func TestServiceRecordUnreadOnTheWayBack(t *testing.T) {
	for name, at := range map[string]string{
		"before the log is kept": "journal logs_saved",
		"before the scale to 0":  "journal new_removed",
		"before the old image":   "journal old_started",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := leftoverScene(t)
			s.images[newPinned] = dockertest.ServiceImage{Outcome: dockertest.TaskExits, ExitCode: 3}
			s.swarmActs()
			s.cut("", func(step string) bool { return step == at })
			mend := s.garbleRecord()

			if err := s.run(testsupport.Context(t)); err == nil {
				t.Fatalf("the update worked\n%s", s.logs)
			}

			res := s.ended(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
			if !res.DataRestored || s.replicas() != 1 || s.state(helperID) == "" {
				t.Fatalf("%d replicas, result %+v, helper %q\n%s", s.replicas(), res, s.state(helperID), s.logs)
			}
			if log, _, there := s.savedLog(); !there || !strings.Contains(log, "the new server is here") {
				t.Errorf("the failed server's log: %q\n%s", log, s.logs)
			}
			s.recordLeft()

			mend()
			s.rolledBackFrom(s.run(testsupport.Context(t)), 3)
		})
	}
}

// rolledBackFrom is rolledBack for a new server that ended with exit, with the helper gone.
func (s *serviceScene) rolledBackFrom(err error, exit int) {
	s.t.Helper()
	if res := s.rolledBack(err); res.ExitCode == nil || *res.ExitCode != exit {
		s.t.Errorf("exit code %v, want the new task's %d", res.ExitCode, exit)
	}
	if s.state(helperID) != "" {
		s.t.Errorf("the helper is still there\n%s", s.logs)
	}
}
