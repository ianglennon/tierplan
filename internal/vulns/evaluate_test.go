// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulns

import (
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
	want := Summary{Critical: 1, Fixable: 1, Notify: 1, Block: 1, WorstTenths: 98}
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
