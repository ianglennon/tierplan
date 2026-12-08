// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"sort"
	"time"
)

// The raise-once ledger planner (Phase 33, D-16, D-16a). A finding is raised on the bell once per crossing: when it first
// counts, or counts again after it had gone. The planner is pure: the reconciler gathers what counts, what the ledger
// holds and what is known of the images that hold them, and applies the plan this returns.

// Identity is one finding of the ledger (D-16, D-20): the image repository, the advisory ID exactly as the finding carries
// it and the package. One CVE in two packages is two identities. The repository is "" for an image with no name.
type Identity struct {
	Repository, VulnID, Pkg string
}

// Counting is an identity that counts against the notify threshold now, with its effective score in tenths and whether a
// fix is known.
type Counting struct {
	Identity
	Tenths  int
	Fixable bool
}

// LedgerRow is one stored row of the ledger.
type LedgerRow struct {
	Identity
	FirstCrossedAt, LastCrossedAt time.Time
	// Baseline is true for a row written during the quiet baseline, which raises no entry of its own.
	Baseline bool
	// Active is true while the identity still counts.
	Active  bool
	Tenths  int
	Fixable bool
}

// Evidence is what the caller knows about the images that hold findings, keyed by repository ("" for images with no name).
type Evidence struct {
	// Complete is true when every node that may hold an image has answered.
	Complete bool
	// Held has a repository when some held image names it.
	Held map[string]bool
	// Evidenced has a repository when every held image naming it has a usable result.
	Evidenced map[string]bool
}

// LedgerPlan is what applying one pass does to the ledger.
type LedgerPlan struct {
	// Insert are identities the ledger has never held.
	Insert []LedgerRow
	// Reactivate are inactive identities that count again: a new crossing.
	Reactivate []LedgerRow
	// Refresh are active identities whose score or fixability changed. Their crossing times are untouched.
	Refresh []LedgerRow
	// Deactivate are active identities that no longer count.
	Deactivate []Identity
}

// Empty reports whether the plan changes nothing.
func (p LedgerPlan) Empty() bool {
	return len(p.Insert)+len(p.Reactivate)+len(p.Refresh)+len(p.Deactivate) == 0
}

func lessIdentity(a, b Identity) bool {
	if a.Repository != b.Repository {
		return a.Repository < b.Repository
	}
	if a.VulnID != b.VulnID {
		return a.VulnID < b.VulnID
	}
	return a.Pkg < b.Pkg
}

// PlanLedger turns what counts now, what the ledger holds and the holder evidence into a plan.
//
// A crossing is an identity that counts and is either not in the ledger or is there inactive: it is inserted or
// reactivated with last_crossed_at = now. An identity that stays active is never a crossing, so a rescan, a new
// database build or a second node holding the same image changes nothing but its score and fixability. While baselining
// the environment's crossings are written with baseline true and raise no entry (D-16a); once the baseline has closed a
// reactivated identity is written with baseline false and so raises.
//
// An active identity that no longer counts is deactivated only when the holder set is complete and either every held
// image naming its repository has a usable result or no held image names it. A degraded snapshot looks like a removed
// image, and with the holder set incomplete even a repository whose visible images are all fixed may still be held in
// its vulnerable version on a node that did not answer (research Pitfall 2): deactivating then would make the identity
// cross, and be raised, a second time when the node came back. Nothing deactivated does not hide anything: plan 33-23
// applies the current ignores and thresholds to the bell when it is read.
func PlanLedger(counting []Counting, ledger []LedgerRow, ev Evidence, baselining bool, now time.Time) LedgerPlan {
	merged := map[Identity]Counting{}
	for _, c := range counting {
		if cur, ok := merged[c.Identity]; ok {
			c.Tenths = max(c.Tenths, cur.Tenths)
			c.Fixable = c.Fixable || cur.Fixable
		}
		merged[c.Identity] = c
	}
	held := make(map[Identity]LedgerRow, len(ledger))
	for _, r := range ledger {
		held[r.Identity] = r
	}

	var p LedgerPlan
	for id, c := range merged {
		row, ok := held[id]
		switch {
		case !ok:
			p.Insert = append(p.Insert, LedgerRow{
				Identity: id, FirstCrossedAt: now, LastCrossedAt: now, Baseline: baselining, Active: true,
				Tenths: c.Tenths, Fixable: c.Fixable,
			})
		case !row.Active:
			row.LastCrossedAt, row.Baseline, row.Active = now, baselining, true
			row.Tenths, row.Fixable = c.Tenths, c.Fixable
			p.Reactivate = append(p.Reactivate, row)
		case row.Tenths != c.Tenths || row.Fixable != c.Fixable:
			row.Tenths, row.Fixable = c.Tenths, c.Fixable
			p.Refresh = append(p.Refresh, row)
		}
	}
	for id, row := range held {
		if !row.Active {
			continue
		}
		if _, counts := merged[id]; counts {
			continue
		}
		if ev.Complete && (ev.Evidenced[id.Repository] || !ev.Held[id.Repository]) {
			p.Deactivate = append(p.Deactivate, id)
		}
	}
	sortRows := func(rows []LedgerRow) {
		sort.Slice(rows, func(i, j int) bool { return lessIdentity(rows[i].Identity, rows[j].Identity) })
	}
	sortRows(p.Insert)
	sortRows(p.Reactivate)
	sortRows(p.Refresh)
	sort.Slice(p.Deactivate, func(i, j int) bool { return lessIdentity(p.Deactivate[i], p.Deactivate[j]) })
	return p
}
