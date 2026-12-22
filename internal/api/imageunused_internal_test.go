// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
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
