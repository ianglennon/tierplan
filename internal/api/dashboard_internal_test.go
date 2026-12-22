// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"math"
	"slices"
	"testing"
)

// A page of a capped list from any offset, for a client that reads every row (plan 48-09, D-12).
func TestPageRows(t *testing.T) {
	t.Parallel()
	rows := make([]int, 2*maxListRows+3)
	for i := range rows {
		rows[i] = i
	}
	same := func(i int) int { return i }
	for _, tc := range []struct {
		offset, first, count int
		truncated            bool
	}{
		{offset: 0, first: 0, count: maxListRows, truncated: true},
		{offset: maxListRows, first: maxListRows, count: maxListRows, truncated: true},
		{offset: 3, first: 3, count: maxListRows, truncated: true},
		{offset: maxListRows + 3, first: maxListRows + 3, count: maxListRows},
		{offset: 2 * maxListRows, first: 2 * maxListRows, count: 3},
		{offset: len(rows)},
		{offset: math.MaxInt},
		// The route refuses it; the helper reads it as the start.
		{offset: -1, first: 0, count: maxListRows, truncated: true},
	} {
		items, total, truncated := pageRows(rows, tc.offset, same)
		if items == nil || len(items) != tc.count || total != len(rows) || truncated != tc.truncated {
			t.Errorf("offset %d: %d items, total %d, truncated %v; want %d, %d, %v", tc.offset, len(items), total, truncated, tc.count, len(rows), tc.truncated)
			continue
		}
		if tc.count > 0 && !slices.Equal(items, rows[tc.first:tc.first+tc.count]) {
			t.Errorf("offset %d starts at %d, want %d", tc.offset, items[0], tc.first)
		}
	}
	if items, total, truncated := pageRows([]int(nil), 0, same); items == nil || len(items) != 0 || total != 0 || truncated {
		t.Errorf("no rows: %v, %d, %v; want an empty list", items, total, truncated)
	}
}
