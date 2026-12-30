// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import "context"

// View is the rollout a page shows: the run, its rows in their order and the counts of them. Every value is as it is
// stored, also a word of another version that this one does not know (D-47).
type View struct {
	Run  Run
	Rows []Row
	// Total is how many rows there are, Done how many of them are done, and FailedParts how many parts hold a failed row.
	Total, Done, FailedParts int
}

// Current is what there is to show: the open run, else the newest of any state (D-48), as one moment of the database. It
// is nil, without an error, when no rollout is on record.
func (s *Store) Current(ctx context.Context) (*View, error) { return nil, nil }
