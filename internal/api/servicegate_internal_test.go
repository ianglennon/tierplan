// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"errors"
	"fmt"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/swarmops"
)

// IN-03 of the gap review: only a lookup that could not resolve the image fails the image step. Every other refusal that
// comes before the gate is the write's own and fails the service step, with the image step done when it was pinned.
func TestServiceFailedItem(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		stage string
		err   error
		want  string
	}{
		{"the image could not be resolved", serviceStageStart, &swarmops.ImageUnresolvedError{Ref: "x"}, itemServiceImage},
		{"the same, wrapped", serviceStageStart, fmt.Errorf("lookup: %w", &swarmops.ImageUnresolvedError{Ref: "x"}), itemServiceImage},
		{"the service changed before the gate", serviceStageStart, errors.New("service_changed"), itemServiceWrite},
		{"objects are missing before the gate", serviceStageStart, &swarmops.MissingError{}, itemServiceWrite},
		{"the caller may not create the objects", serviceStageStart, &swarmops.ObjectPermissionError{}, itemServiceWrite},
		{"the gate refused", stackops.ItemScan, &serviceGateRefused{}, stackops.ItemScan},
		{"the scan was cancelled", stackops.ItemScan, errServiceScanCancelled, stackops.ItemScan},
		{"the recheck of the subnets", stackops.ItemScan, &huma.ErrorModel{Type: "network_overlap"}, stackops.ItemScan},
		{"the write failed", itemServiceWrite, errors.New("boom"), itemServiceWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := serviceFailedItem(tc.stage, tc.err); got != tc.want {
				t.Errorf("serviceFailedItem(%q, %v) = %q, want %q", tc.stage, tc.err, got, tc.want)
			}
		})
	}
}
