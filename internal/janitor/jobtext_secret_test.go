// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package janitor

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A job's items are stored for a week and shown to everyone who sees the environment (D-46). The janitor's items hold
// TierPlan's own sentences: here every engine and store answer carries a made-up secret, and no item may hold it.

const jobTextSecret = "made-up-janitor-secret-7d30b6c1"

func TestJobTextHoldsNoSecret(t *testing.T) {
	t.Parallel()

	t.Run("janitor run, the engine's refusals", func(t *testing.T) {
		t.Parallel()
		eng := newFakeEngine(5)
		eng.removeErr["c1"] = &CodedError{Code: CodeActionFailed, Err: errors.New("cannot remove: PASSWORD=" + jobTextSecret)}
		eng.removeErr["c2"] = errors.New("engine said PASSWORD=" + jobTextSecret)
		// c3 crashed, and its evidence cannot be saved: the store's words stay out too.
		eng.exitCodes["c3"] = 1
		run, _, hub := newRunner(t, eng)
		store, ok := run.Store.(*memStore)
		if !ok {
			t.Fatalf("store = %T, want the memory store", run.Store)
		}
		store.evidenceErr = errors.New("insert failed near " + jobTextSecret)
		ctx := testsupport.Context(t)

		started, err := run.Start(ctx, RunRequest{EnvID: "env-1", Trigger: TriggerManual, Actor: "ada", Owner: "user:u1", Ticked: ticked("c1", "c2", "c3")})
		if err != nil {
			t.Fatal(err)
		}
		job, err := hub.Wait(ctx, started.JobID)
		if err != nil {
			t.Fatal(err)
		}

		raw, err := json.Marshal(job.Items)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), jobTextSecret) {
			t.Errorf("an item holds the secret: %s", raw)
		}
		// The refusals were met: each item failed with its code and TierPlan's sentence, and carries no detail.
		want := map[string][2]string{
			"container/n1-id/c1": {CodeActionFailed, "It could not be removed."},
			"container/n1-id/c2": {CodeActionFailed, "It could not be removed."},
			"container/n1-id/c3": {CodeEvidenceUnsaved, "Its crash evidence could not be saved, so it was not removed."},
		}
		if len(job.Items) != len(want) {
			t.Fatalf("items = %+v, want %d", job.Items, len(want))
		}
		for _, it := range job.Items {
			w := want[it.ID]
			if it.State != jobs.ItemFailed || it.Code != w[0] || it.Message != w[1] || it.Detail != "" {
				t.Errorf("item %s = %+v, want failed with %s, %q and no detail", it.ID, it, w[0], w[1])
			}
		}
	})
}
