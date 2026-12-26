// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A helper that finds the plan's container gone changes nothing. Before its claim it writes nothing, so that the server
// takes the update back; once it has claimed, only its result can end the update.
func TestRefusesAContainerThatIsNotThePlans(t *testing.T) {
	const id = "0199b7c2-2222-7000-8000-000000000002"
	for _, claimed := range []bool{false, true} {
		t.Run(map[bool]string{false: "before the claim", true: "after the claim"}[claimed], func(t *testing.T) {
			folder := exchange.Open(t.TempDir())
			plan := selfupdatewire.Plan{
				UpdateID: id, CreatedAt: time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC),
				Server: selfupdatewire.Server{ContainerID: strings.Repeat("ab", 32), Name: "tierplan"},
			}
			if err := folder.WritePlan(plan); err != nil {
				t.Fatal(err)
			}
			if claimed {
				if _, err := folder.Claim(selfupdatewire.Claim{UpdateID: id, By: selfupdatewire.PartyHelper}); err != nil {
					t.Fatal(err)
				}
			}
			client, err := dockerx.New(dockertest.FakeDaemon(t, dockertest.FakeConfig{}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })

			err = Run(testsupport.Context(t), Options{Engine: client, Folder: folder, Log: slog.New(slog.DiscardHandler)})
			if err == nil {
				t.Fatal("Run took the update on")
			}

			_, claimedNow, cerr := folder.ReadClaim()
			res, ended, rerr := folder.ReadResult()
			if err := errors.Join(cerr, rerr); err != nil {
				t.Fatal(err)
			}
			if claimedNow != claimed || ended != claimed {
				t.Fatalf("claimed %v, a result %v", claimedNow, ended)
			}
			if claimed && (res.Outcome != selfupdatewire.OutcomeFailed || res.Step != selfupdatewire.StepClaim ||
				res.Reason != selfupdatewire.ReasonStateChanged || res.NothingChanged) {
				t.Fatalf("result %+v", res)
			}
		})
	}
}
