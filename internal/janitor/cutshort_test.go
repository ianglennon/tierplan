// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package janitor

import (
	"context"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// blockedNetworks is a network report that answers only when the run's context ends, as a read of every node does when
// the run is stopped during it.
type blockedNetworks struct {
	*fakeNetworks
	reading chan struct{}
}

func (n *blockedNetworks) Report(ctx context.Context, _ string) (NetworkReport, error) {
	close(n.reading)
	<-ctx.Done()
	return NetworkReport{}, ctx.Err()
}

// A run cut off between its stages has finished every item it has, and has still not judged the networks: a stop of the
// server leaves its job interrupted, as its run record says partial. A person's cancel reads as before.
func TestRunnerCutOffBeforeTheNetworksWereJudged(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		cut  func(t *testing.T, hub *jobs.Hub, jobID string)
		want string
	}{
		{"a server stop", func(_ *testing.T, hub *jobs.Hub, _ string) { hub.Close() }, jobs.JobInterrupted},
		{"a person's cancel", func(t *testing.T, hub *jobs.Hub, jobID string) {
			if err := hub.Cancel(jobID); err != nil {
				t.Error(err)
			}
		}, jobs.JobDone},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng := newFakeEngine(4) // c1 and c2 are beyond the two newest
			run, _, hub := newRunner(t, eng)
			reading := make(chan struct{})
			run.Networks = &blockedNetworks{fakeNetworks: withNetworks(run, eng, oldNetwork("a")), reading: reading}
			by := &rbac.Principal{Type: rbac.PrincipalUser, ID: "u1", Name: "Ada"}
			started, err := run.Start(testsupport.Context(t), RunRequest{
				EnvID: "env-1", Trigger: TriggerManual, Actor: "Ada", ActorID: "u1", Owner: "user:u1", Principal: by,
				Ticked: append(ticked("c1", "c2"), tickedNetworks("a")...),
			})
			if err != nil {
				t.Fatal(err)
			}
			testsupport.Await(t, "the networks to be read", reading)

			c.cut(t, hub, started.JobID)

			ended, err := hub.Wait(testsupport.Context(t), started.JobID)
			if err != nil {
				t.Fatal(err)
			}
			if ended.State != c.want {
				t.Errorf("job = %s, want %s", ended.State, c.want)
			}
			for _, it := range ended.Items {
				if it.State != jobs.ItemDone {
					t.Errorf("item %s = %s, want its removal to keep reading done", it.ID, it.State)
				}
			}
			if len(ended.Items) != 2 {
				t.Errorf("items = %+v, want the two containers", ended.Items)
			}
			got, _, err := recordOf(run).GetRun(testsupport.Context(t), "env-1", started.RunID)
			if err != nil || got.State != StatePartial {
				t.Errorf("run = %+v (%v), want partial", got, err)
			}
		})
	}
}
