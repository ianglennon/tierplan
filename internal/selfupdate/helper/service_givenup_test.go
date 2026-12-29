// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// givenUp are the log's lines of the runs that ended with nothing more decided.
func (s *serviceScene) givenUp() []string {
	var lines []string
	for line := range strings.SplitSeq(s.logs.String(), "\n") {
		if strings.Contains(line, "goes on when it is started again") {
			lines = append(lines, line)
		}
	}
	return lines
}

// A way that never gets through has to be finished by a person, so each time the helper gives up, its log says where
// things stand: the step, the data, the snapshot, the service, the command once the data is back, and the guide
// (A2-IN-02).
func TestServiceGivenUpSaysWhereThingsStand(t *testing.T) {
	const (
		kept    = `data="the data from before the update is not put back"`
		back    = `data="the data from before the update is put back and is the live database"`
		command = `command="docker service update --replicas 1 --image ` + oldPinned + " " + svcName + `"`
	)
	for name, c := range map[string]struct {
		write   int
		step    selfupdatewire.Step
		want    []string
		moved   bool
		command bool
	}{
		"the scale to 0 fails": {write: scaleWrite, step: selfupdatewire.StepNewRemoved,
			want: []string{kept, "1 replicas of " + newPinned}},
		"the old image cannot be written": {write: backWrite, step: selfupdatewire.StepOldStarted,
			want: []string{back, "0 replicas of " + newPinned}, moved: true, command: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := failingWrites(t, c.write, http.StatusInternalServerError, false)

			for range 2 {
				if err := s.run(testsupport.Context(t)); err == nil {
					t.Fatalf("the update worked\n%s", s.logs)
				}
			}

			lines := s.givenUp()
			if len(lines) != 2 {
				t.Fatalf("%d runs say that they gave up, want each of the 2\n%s", len(lines), s.logs)
			}
			snapshot := "backups/" + filepath.Base(s.plan.Snapshot)
			if c.moved {
				snapshot += " has been moved into the database's place"
			}
			for _, line := range lines {
				for _, want := range append(c.want, "step="+string(c.step), snapshot, "docs/upgrade.md") {
					if !strings.Contains(line, want) {
						t.Errorf("the line does not say %q: %s", want, line)
					}
				}
				if got := strings.Contains(line, command); got != c.command {
					t.Errorf("the command that starts the old server: %t, want %t: %s", got, c.command, line)
				}
			}
		})
	}
	t.Run("a record that cannot be read", func(t *testing.T) {
		t.Parallel()
		s := newServiceScene(t, nil)
		s.cut("", func(step string) bool { return step == "after started" })
		s.garbleRecord()

		s.waits()

		lines := s.givenUp()
		if len(lines) != 1 {
			t.Fatalf("%d lines\n%s", len(lines), s.logs)
		}
		for _, want := range []string{"step=" + string(selfupdatewire.StepObserving), kept,
			"backups/" + filepath.Base(s.plan.Snapshot), "1 replicas of " + newPinned, "docs/upgrade.md"} {
			if !strings.Contains(lines[0], want) {
				t.Errorf("the line does not say %q: %s", want, lines[0])
			}
		}
	})
}
