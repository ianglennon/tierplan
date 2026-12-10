// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"testing"

	"github.com/ianglennon/tierplan/internal/stackops"
)

// cachedHolders is a holder source whose plain read answers from a snapshot older than the caller's own pull (nothing
// held), and whose fresh read asks the nodes and so sees the image.
type cachedHolders struct{ inner *fakeHolders }

func (c cachedHolders) Holders(context.Context, string) ([]Holder, error) { return []Holder{}, nil }

func (c cachedHolders) HoldersFresh(ctx context.Context, envID string) ([]Holder, error) {
	return c.inner.Holders(ctx, envID)
}

// An update puts its image on its nodes itself and hands the gate those nodes: the gate reads the holders from the nodes, not
// from a snapshot that may be older than that pull, or a good image ends with no holder and, with blocking on, is refused.
func TestGateReadsHoldersFreshForImageOnNodes(t *testing.T) {
	f := newPlaceFix(t)
	f.node("n1", "manager", "x86_64", false)
	f.holds("n1", gateRef, f.keys["linux/amd64"])
	f.ready()
	f.gate.Holders = cachedHolders{inner: f.holders}

	req := f.request(stackops.GateImage{Service: "web", Ref: gateRef, Nodes: []string{"agent-n1"}})
	req.Pull = nil
	job, v := f.finish(f.startJudgeReq(req))

	if v.Outcome != stackops.GatePassed {
		t.Fatalf("verdict = %+v, want passed: the image is on n1", v)
	}
	if row := oneRow(t, job).Result; row[rkReasonCode] != "" || row[rkNode] != "n1" {
		t.Errorf("row = %v, want a scan on n1 and no reason code", row)
	}
}

// After the gate's own pull the holders are read from the nodes again, not from the cached snapshot that did not list the image.
func TestGateReadsHoldersFreshAfterPull(t *testing.T) {
	f := newPlaceFix(t)
	f.node("n1", "manager", "x86_64", false)
	f.ready()
	f.gate.Holders = cachedHolders{inner: f.holders}

	// The node does not list the image; the pull puts it there.
	_, v := f.finish(f.startJudgeReq(f.request(stackops.GateImage{Service: "web", Ref: gateRef, Nodes: []string{"agent-n1"}})))

	if got := f.pullsMade(); len(got) != 1 {
		t.Fatalf("pulls = %v, want one pull on n1", got)
	}
	if v.Outcome != stackops.GatePassed || len(v.Pulled) != 1 {
		t.Fatalf("verdict = %+v, want passed with the pull in the ledger", v)
	}
}
