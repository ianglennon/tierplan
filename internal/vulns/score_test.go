// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulns

import (
	"fmt"
	"testing"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

type cv = map[string]scanwire.CVSS

func TestEffectiveScoreOrder(t *testing.T) {
	cases := []struct {
		name string
		f    scanwire.Finding
		want Score
	}{
		{"1 nvd v3 beats ghsa v3", scanwire.Finding{CVSS: cv{"nvd": {V3Score: 7.5}, "ghsa": {V3Score: 9.8}}},
			Score{75, Version3, "nvd", KindScored}},
		{"2 nvd v4.0 only", scanwire.Finding{CVSS: cv{"nvd": {V40Score: 8.7}, "ghsa": {V3Score: 9.8}}},
			Score{87, Version40, "nvd", KindScored}},
		{"3 severity source", scanwire.Finding{DataSource: "bitnami", CVSS: cv{"bitnami": {V3Score: 6.1}, "redhat": {V3Score: 7.0}}},
			Score{61, Version3, "bitnami", KindScored}},
		{"4 ghsa first among others", scanwire.Finding{CVSS: cv{"redhat": {V3Score: 7.0}, "ghsa": {V3Score: 5.3}}},
			Score{53, Version3, "ghsa", KindScored}},
		{"5 other v4.0 in byte order", scanwire.Finding{CVSS: cv{"julia": {V40Score: 6.0}, "aqua": {V40Score: 5.0}}},
			Score{50, Version40, "aqua", KindScored}},
		{"6 nvd v2 first", scanwire.Finding{CVSS: cv{"redhat": {V2Score: 6.8}, "nvd": {V2Score: 5.0}}},
			Score{50, Version2, "nvd", KindScored}},
		{"6 v2 of another source", scanwire.Finding{CVSS: cv{"redhat": {V2Score: 6.8}}},
			Score{68, Version2, "redhat", KindScored}},
		{"7 severity word", scanwire.Finding{Severity: "HIGH"}, Score{70, "", "", KindEstimated}},
		{"8 unknown", scanwire.Finding{Severity: "UNKNOWN"}, Score{0, "", "", KindUnscored}},
		{"v3 of another source beats v2 of nvd", scanwire.Finding{CVSS: cv{"nvd": {V2Score: 9.0}, "redhat": {V3Score: 3.0}}},
			Score{30, Version3, "redhat", KindScored}},
		{"data_source not a key is no severity source", scanwire.Finding{DataSource: "debian", CVSS: cv{"redhat": {V3Score: 4.0}}},
			Score{40, Version3, "redhat", KindScored}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EffectiveScore(c.f); got != c.want {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestEffectiveScoreZeroIsAbsent(t *testing.T) {
	cases := []struct {
		name string
		f    scanwire.Finding
		want Score
	}{
		{"nvd zero falls to ghsa", scanwire.Finding{CVSS: cv{"nvd": {V3Score: 0}, "ghsa": {V3Score: 5.3}}},
			Score{53, Version3, "ghsa", KindScored}},
		{"vector only falls to the severity word", scanwire.Finding{Severity: "MEDIUM", CVSS: cv{"ghsa": {V3Vector: "CVSS:3.1/AV:N", V3Score: 0}}},
			Score{40, "", "", KindEstimated}},
		{"negative is absent", scanwire.Finding{CVSS: cv{"nvd": {V3Score: -3}, "ghsa": {V3Score: 2.0}}},
			Score{20, Version3, "ghsa", KindScored}},
		{"0.04 is absent", scanwire.Finding{Severity: "LOW", CVSS: cv{"nvd": {V3Score: 0.04}}},
			Score{1, "", "", KindEstimated}},
		{"0.1 is one tenth", scanwire.Finding{CVSS: cv{"nvd": {V3Score: 0.1}}},
			Score{1, Version3, "nvd", KindScored}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EffectiveScore(c.f); got != c.want {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestEffectiveScoreAboveTenIsClamped(t *testing.T) {
	for _, v := range []float64{10.0, 10.05, 10.4, 12.0, 1e300} {
		if got := Tenths(v); got != 100 {
			t.Errorf("Tenths(%v) = %d, want 100", v, got)
		}
	}
	f := scanwire.Finding{CVSS: cv{"nvd": {V3Score: 10.4}, "ghsa": {V3Score: 5.3}}}
	if got, want := EffectiveScore(f), (Score{100, Version3, "nvd", KindScored}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	f = scanwire.Finding{CVSS: cv{"ghsa": {V40Score: 12.0}}}
	got := EffectiveScore(f)
	if want := (Score{100, Version40, "ghsa", KindScored}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if BandOf(got.Tenths) != BandCritical {
		t.Fatalf("band %q, want critical", BandOf(got.Tenths))
	}
}

func TestTenthsRounding(t *testing.T) {
	cases := map[float64]int{7.0: 70, 6.95: 70, 6.94: 69, 0.04: 0, 0.05: 1, 0: 0, -0.05: -1, -4: -40}
	for v, want := range cases {
		if got := Tenths(v); got != want {
			t.Errorf("Tenths(%v) = %d, want %d", v, got, want)
		}
	}
}

func TestEffectiveScoreDeterministic(t *testing.T) {
	m := cv{}
	for i := 0; i < 8; i++ {
		m[fmt.Sprintf("src%d", i)] = scanwire.CVSS{V3Score: float64(i+1) / 2}
	}
	f := scanwire.Finding{CVSS: m}
	first := EffectiveScore(f)
	if first.Source != "src0" {
		t.Fatalf("source %q, want src0 (byte order)", first.Source)
	}
	for i := 0; i < 200; i++ {
		if got := EffectiveScore(f); got != first {
			t.Fatalf("run %d: got %+v, want %+v", i, got, first)
		}
	}
}

func TestEffectiveScoreSeverityWord(t *testing.T) {
	for _, w := range []string{" high ", "High", "HIGH"} {
		got := EffectiveScore(scanwire.Finding{Severity: w})
		if want := (Score{70, "", "", KindEstimated}); got != want {
			t.Errorf("%q: got %+v, want %+v", w, got, want)
		}
	}
	for _, w := range []string{"NEGLIGIBLE", "", "HıGH"} {
		if got := EffectiveScore(scanwire.Finding{Severity: w}); got.Kind != KindUnscored || got.Tenths != 0 {
			t.Errorf("%q: got %+v, want unscored", w, got)
		}
	}
	// An empty data_source never acts as a severity source, even beside an empty-keyed entry.
	f := scanwire.Finding{DataSource: "", CVSS: cv{"": {V3Score: 9.0}}}
	if got := EffectiveScore(f); got.Source != "" || got.Tenths != 90 {
		// the empty key is still an ordinary "other" source at step 4; it is only never the severity source
		t.Errorf("got %+v", got)
	}
	g := scanwire.Finding{DataSource: "", CVSS: cv{"redhat": {V3Score: 5.0}}}
	if got := EffectiveScore(g); got.Source != "redhat" {
		t.Errorf("got %+v, want redhat", got)
	}
}

func TestEffectiveScoreUnscoredNeverCounts(t *testing.T) {
	u := EffectiveScore(scanwire.Finding{Severity: "UNKNOWN"})
	if u.Kind != KindUnscored || u.Tenths != 0 {
		t.Fatalf("got %+v", u)
	}
	if AtOrAbove(u, 1) || AtOrAbove(u, 100) {
		t.Fatal("an unscored score must never be at or above a threshold")
	}
	low := EffectiveScore(scanwire.Finding{Severity: "LOW"})
	if !AtOrAbove(low, 1) {
		t.Fatal("an estimated LOW (1 tenth) is at or above 1")
	}
	if AtOrAbove(low, 2) {
		t.Fatal("an estimated LOW is not at or above 2")
	}
	if !AtOrAbove(Score{Tenths: 70, Kind: KindScored}, 70) || AtOrAbove(Score{Tenths: 69, Kind: KindScored}, 70) {
		t.Fatal("the compare is inclusive")
	}
}

func TestBandOf(t *testing.T) {
	cases := map[int]Band{100: BandCritical, 90: BandCritical, 89: BandHigh, 70: BandHigh, 69: BandMedium, 40: BandMedium,
		39: BandLow, 1: BandLow, 0: BandNone, -5: BandNone}
	for tenths, want := range cases {
		if got := BandOf(tenths); got != want {
			t.Errorf("BandOf(%d) = %q, want %q", tenths, got, want)
		}
	}
}
