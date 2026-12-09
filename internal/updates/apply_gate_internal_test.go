// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates

import (
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/stackops"
)

// A pull that fails on a later node still reports the nodes before it that took the image, so the cleanup removes exactly those
// (GATE-06, D-18). The rig of this package reaches one node, so the loop over nodes is tested with scripted pulls.
func TestGateCleanupServicePartialPullFailure(t *testing.T) {
	t.Parallel()
	nodes := []taskNode{{id: "a", name: "a"}, {id: "b", name: "b"}, {id: "c", name: "c"}}
	const ref = "registry.test/team/web:1@sha256:x"
	var pulled []string
	added, code, reason := pullEach(nodes, ref, func(n taskNode) (string, string, bool) {
		pulled = append(pulled, n.id)
		if n.id == "b" {
			return "pull_failed", ReasonPullFailed, false
		}
		return "", "", true
	})
	if code != "pull_failed" || reason != ReasonPullFailed {
		t.Errorf("code, reason = %q, %q, want the failure of the second node", code, reason)
	}
	if !slices.Equal(pulled, []string{"a", "b"}) {
		t.Errorf("pulled on %v, want the loop to stop at the first failure", pulled)
	}
	if want := []stackops.PulledImage{{NodeID: "a", Ref: ref}}; !slices.Equal(added, want) {
		t.Errorf("added = %+v, want only the node before the failure", added)
	}

	// A node that had the image before is not in the ledger.
	added, code, _ = pullEach(nodes[:2], ref, func(n taskNode) (string, string, bool) { return "", "", n.id == "b" })
	if code != "" || !slices.Equal(added, []stackops.PulledImage{{NodeID: "b", Ref: ref}}) {
		t.Errorf("added = %+v (%q), want only the node that lacked the image", added, code)
	}
}
