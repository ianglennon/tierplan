// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulns

import (
	"reflect"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

var evalNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func nvd(score float64) map[string]scanwire.CVSS {
	return map[string]scanwire.CVSS{"nvd": {V3Score: score}}
}

func evalInput(ignores ...Ignore) Input {
	return Input{
		Thresholds:   Thresholds{NotifyMin: 70, BlockMin: 90},
		Ignores:      NewIgnoreSet(ignores, "e1", evalNow),
		Repositories: []string{"docker.io/library/nginx"},
	}
}

func TestEvaluateOneFinding(t *testing.T) {
	f := scanwire.Finding{ID: "CVE-2026-0001", Pkg: "openssl", Fixed: "3.0.2", CVSS: nvd(9.8)}

	ev := Evaluate([]scanwire.Finding{f}, evalInput())
	if len(ev.Verdicts) != 1 {
		t.Fatalf("verdicts = %d, want 1", len(ev.Verdicts))
	}
	v := ev.Verdicts[0]
	if v.Score.Tenths != 98 || v.Score.Kind != KindScored || v.Band != BandCritical || !v.Fixable || !v.Notify || !v.Block || v.Ignore != nil {
		t.Errorf("verdict = %+v", v)
	}
	want := Summary{Critical: 1, Fixable: 1, Notify: 1, NotifyCritical: 1, Block: 1, WorstTenths: 98}
	if ev.Summary != want {
		t.Errorf("summary = %+v, want %+v", ev.Summary, want)
	}

	ig := Ignore{ID: "i1", VulnID: "CVE-2026-0001", EnvID: "e1", Category: CategoryAcceptedRisk}
	ev = Evaluate([]scanwire.Finding{f}, evalInput(ig))
	v = ev.Verdicts[0]
	if v.Ignore == nil || v.Ignore.ID != "i1" || v.Notify || v.Block {
		t.Errorf("ignored verdict = %+v", v)
	}
	if ev.Summary != (Summary{Ignored: 1}) {
		t.Errorf("ignored summary = %+v", ev.Summary)
	}
}

func TestEvaluateThresholdBoundary(t *testing.T) {
	cases := []struct {
		score         float64
		notify, block bool
	}{
		{6.9, false, false},
		{7.0, true, false},
		{8.9, true, false},
		{9.0, true, true},
	}
	for _, c := range cases {
		ev := Evaluate([]scanwire.Finding{{ID: "CVE-1", CVSS: nvd(c.score)}}, evalInput())
		v := ev.Verdicts[0]
		if v.Notify != c.notify || v.Block != c.block {
			t.Errorf("score %.1f: notify=%v block=%v, want %v %v", c.score, v.Notify, v.Block, c.notify, c.block)
		}
	}
}

func TestEvaluateDecision8BlocksUnfixed(t *testing.T) {
	ev := Evaluate([]scanwire.Finding{
		{ID: "CVE-1", CVSS: nvd(9.8)},
		{ID: "CVE-2", CVSS: nvd(9.8), Fixed: "1.2"},
	}, evalInput())
	if !ev.Verdicts[0].Block || ev.Verdicts[0].Fixable || !ev.Verdicts[1].Block || !ev.Verdicts[1].Fixable {
		t.Errorf("verdicts = %+v", ev.Verdicts)
	}
	if ev.Summary.Block != 2 || ev.Summary.NoFix != 1 || ev.Summary.Fixable != 1 {
		t.Errorf("summary = %+v", ev.Summary)
	}
}

func TestEvaluateUnscoredNeverCounts(t *testing.T) {
	in := evalInput()
	in.Thresholds = Thresholds{NotifyMin: 1, BlockMin: 1}
	ev := Evaluate([]scanwire.Finding{{ID: "CVE-1", Severity: "UNKNOWN"}}, in)
	v := ev.Verdicts[0]
	if v.Score.Kind != KindUnscored || v.Band != BandNone || v.Notify || v.Block {
		t.Errorf("unscored verdict = %+v", v)
	}
	s := ev.Summary
	if s.Unscored != 1 || s.Critical+s.High+s.Medium+s.Low != 0 || s.Notify != 0 || s.Block != 0 || s.WorstTenths != 0 {
		t.Errorf("unscored summary = %+v", s)
	}

	ev = Evaluate([]scanwire.Finding{{ID: "CVE-2", Severity: "HIGH"}}, evalInput())
	v = ev.Verdicts[0]
	if v.Score.Kind != KindEstimated || !v.Notify || v.Block {
		t.Errorf("estimated verdict = %+v", v)
	}
	if ev.Summary.High != 1 || ev.Summary.Estimated != 1 || ev.Summary.Notify != 1 || ev.Summary.Unscored != 0 {
		t.Errorf("estimated summary = %+v", ev.Summary)
	}
}

func TestEvaluateSummary(t *testing.T) {
	findings := []scanwire.Finding{
		{ID: "CVE-1", CVSS: nvd(9.8), Fixed: "1"},
		{ID: "CVE-2", CVSS: nvd(9.0)},
		{ID: "CVE-3", CVSS: nvd(7.5)},
		{ID: "CVE-4", CVSS: nvd(5.0)},
		{ID: "CVE-5", CVSS: nvd(2.0)},
		{ID: "CVE-6", Severity: "UNKNOWN"},
		{ID: "CVE-7", CVSS: nvd(10.0)},
	}
	ev := Evaluate(findings, evalInput(Ignore{ID: "i1", VulnID: "CVE-7"}))
	want := Summary{Critical: 2, High: 1, Medium: 1, Low: 1, Unscored: 1, Ignored: 1, Fixable: 1, NoFix: 5, Notify: 3, NotifyCritical: 2, NotifyHigh: 1, Block: 2, WorstTenths: 98}
	if ev.Summary != want {
		t.Errorf("summary = %+v, want %+v", ev.Summary, want)
	}

	sum := Summary{Critical: 1, Notify: 2, WorstTenths: 50}
	sum.Add(Summary{Critical: 2, High: 1, Ignored: 3, WorstTenths: 90})
	if sum != (Summary{Critical: 3, High: 1, Ignored: 3, Notify: 2, WorstTenths: 90}) {
		t.Errorf("Add = %+v", sum)
	}
	sum.Add(Summary{WorstTenths: 10})
	if sum.WorstTenths != 90 {
		t.Errorf("Add lowered the worst: %+v", sum)
	}
}

func TestEvaluateKeepsInputOrder(t *testing.T) {
	findings := []scanwire.Finding{
		{ID: "CVE-B", CVSS: nvd(3.0)},
		{ID: "CVE-A", CVSS: nvd(9.9)},
		{ID: "CVE-C", CVSS: nvd(6.0)},
	}
	ev := Evaluate(findings, evalInput())
	var got []int
	for _, v := range ev.Verdicts {
		got = append(got, v.Score.Tenths)
	}
	if !reflect.DeepEqual(got, []int{30, 99, 60}) {
		t.Errorf("scores in order = %v", got)
	}
}

func TestEvaluateEmpty(t *testing.T) {
	ev := Evaluate(nil, evalInput())
	if ev.Verdicts == nil || len(ev.Verdicts) != 0 {
		t.Errorf("verdicts = %#v, want empty non-nil", ev.Verdicts)
	}
	if ev.Summary != (Summary{}) {
		t.Errorf("summary = %+v", ev.Summary)
	}
}

func TestEvaluateNotifyBandsMidBand(t *testing.T) {
	in := evalInput(Ignore{ID: "i1", VulnID: "CVE-9"})
	in.Thresholds = Thresholds{NotifyMin: 55, BlockMin: 90}
	findings := []scanwire.Finding{
		{ID: "CVE-1", CVSS: nvd(9.8)},
		{ID: "CVE-2", CVSS: nvd(7.0)},
		{ID: "CVE-3", CVSS: nvd(5.5)},
		{ID: "CVE-4", CVSS: nvd(5.4)},
		{ID: "CVE-5", Severity: "UNKNOWN"},
		{ID: "CVE-9", CVSS: nvd(9.9)},
	}
	ev := Evaluate(findings, in)
	s := ev.Summary
	if s.NotifyCritical != 1 || s.NotifyHigh != 1 || s.NotifyMedium != 1 || s.NotifyLow != 0 || s.Notify != 3 {
		t.Errorf("notify bands = %d %d %d %d, notify %d, want 1 1 1 0, 3", s.NotifyCritical, s.NotifyHigh, s.NotifyMedium, s.NotifyLow, s.Notify)
	}
	// The 5.4 finding is in the Medium band count and in no notify band.
	if s.Medium != 2 {
		t.Errorf("medium = %d, want 2 (5.5 and 5.4)", s.Medium)
	}
	if ev.Verdicts[3].Notify || ev.Verdicts[3].Band != BandMedium {
		t.Errorf("5.4 verdict = %+v", ev.Verdicts[3])
	}
	if sum := s.NotifyCritical + s.NotifyHigh + s.NotifyMedium + s.NotifyLow; sum != s.Notify {
		t.Errorf("notify bands sum to %d, notify is %d", sum, s.Notify)
	}

	// A low notify_min brings the low band in.
	in.Thresholds = Thresholds{NotifyMin: 1, BlockMin: 90}
	low := Evaluate([]scanwire.Finding{{ID: "CVE-6", CVSS: nvd(2.0)}}, in).Summary
	if low.NotifyLow != 1 || low.Notify != 1 {
		t.Errorf("low summary = %+v", low)
	}
}

func TestSummaryAddSumsNotifyBands(t *testing.T) {
	a := Summary{Notify: 4, NotifyCritical: 1, NotifyHigh: 1, NotifyMedium: 1, NotifyLow: 1}
	a.Add(Summary{Notify: 10, NotifyCritical: 1, NotifyHigh: 2, NotifyMedium: 3, NotifyLow: 4})
	if a.NotifyCritical != 2 || a.NotifyHigh != 3 || a.NotifyMedium != 4 || a.NotifyLow != 5 || a.Notify != 14 {
		t.Errorf("Add = %+v", a)
	}
}
