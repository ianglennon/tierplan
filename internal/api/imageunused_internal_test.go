// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// An engine that never said what it is may be a swarm's manager, whose services nobody read.
func TestUnusedDeleteTakesAnEngineThatSaidNothingForASwarm(t *testing.T) {
	t.Parallel()
	for kind, want := range map[string]bool{
		"": true, dockerx.TypeStandalone: false, dockerx.TypeSwarmManager: false, dockerx.TypeSwarmWorker: false,
	} {
		var agg envs.Aggregate
		agg.Target.Probe.Type = kind
		if got := servicesUnknown(context.Background(), ImagesDeps{}, "env-1", agg); got != want {
			t.Errorf("an engine of type %q: services unknown = %v, want %v", kind, got, want)
		}
	}
}

// The image is gone whether or not the client that asked is still there.
func TestForgetOutlivesTheRequest(t *testing.T) {
	t.Parallel()
	ctx := testsupport.Context(t)
	st := storetest.New(t)
	if _, err := st.Write.ExecContext(ctx,
		`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-1', 'agent', 'env-1', '', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	seen := janitor.FirstSeenStore{St: st}
	if _, err := seen.Stamp(ctx, "env-1", []janitor.SeenImage{{NodeID: "node-1", ImageID: "sha256:a"}}, nil, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	forgetImage(gone, ImagesDeps{Store: st, Log: slog.New(slog.DiscardHandler)}, "env-1", "node-1", "sha256:a")
	if left, err := seen.List(ctx, "env-1"); err != nil || len(left) != 0 {
		t.Fatalf("first seen = %v (%v), want it forgotten", left, err)
	}
}
