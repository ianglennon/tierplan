// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulns

// The corpus golden (FIND-03). testdata/sc1-findings.json is a normalised extract of the Phase 29 SC1 scanner-spike corpus:
// the Trivy cold-scan outputs x86_64-dev.<image>.trivy.cold.c.json for alpine, debian-slim, distroless-static, gcc-large,
// go-scratch, homepage, java-fatjar, nginx-multiarch, node, python, tierplan-agent, tierplan-ingress, tierplan-server, ubuntu
// and uptime-kuma (15 files, 5,630 findings). Each vulnerability is mapped as agent/internal/scan/normalise does (id, pkg,
// pkgType from the result's Type, installed, fixed, status, severity, dataSource from DataSource.ID, cvss per source with an
// all-zero entry dropped), then 217 are kept so every branch of the order that the corpus reaches is present. The corpus holds
// no vector-only entry (a source with a vector and no score), so that case is covered by TestEffectiveScoreZeroIsAbsent.
//
// testdata/sc1-expected.json is computed by the independent jq program below, never by the Go code. Rebuild it with
//   jq -f oracle.jq testdata/sc1-findings.json > testdata/sc1-expected.json
// There is no update flag: a change to the order must be made in the jq program and in score.go by hand.
//
// oracle.jq:
//   # Independent implementation of 33-CONTEXT D-01 / D-02 (never the Go code). Input: an array of findings.
//   def tenths: if . == null then 0 elif . > 10 then 100 else ([(. * 10 | round), 100] | min) end;
//   def trim: gsub("^[ \t\r\n\u000b\u000c]+|[ \t\r\n\u000b\u000c]+$"; "");
//   def tryv($src; $key; $ver): (.cvss // {}) as $c
//     | if $c | has($src) then (($c[$src][$key] // 0) | tenths) as $t
//         | if $t >= 1 then {kind: "scored", source: $src, version: $ver, tenths: $t} else empty end
//       else empty end;
//   def others: ((.cvss // {}) | keys) as $k
//     | (if $k | index("ghsa") then ["ghsa"] else [] end) + ($k | map(select(. != "nvd" and . != "ghsa")));
//   def sevsrc: . as $f | ($f.dataSource // "") as $d | if $d != "" and $d != "nvd" and (($f.cvss // {}) | has($d)) then $d else empty end;
//   def band: ({"CRITICAL": 90, "HIGH": 70, "MEDIUM": 40, "LOW": 1})[(.severity // "") | trim | ascii_upcase];
//   def effective:
//     . as $f
//     | first(
//         tryv("nvd"; "v3Score"; "3.x"),
//         tryv("nvd"; "v40Score"; "4.0"),
//         (sevsrc as $s | tryv($s; "v3Score"; "3.x")),
//         (sevsrc as $s | tryv($s; "v40Score"; "4.0")),
//         (others[] as $s | tryv($s; "v3Score"; "3.x")),
//         (others[] as $s | tryv($s; "v40Score"; "4.0")),
//         tryv("nvd"; "v2Score"; "2.0"),
//         (others[] as $s | tryv($s; "v2Score"; "2.0")),
//         (band // empty | {kind: "estimated", source: "", version: "", tenths: .}),
//         {kind: "unscored", source: "", version: "", tenths: 0}
//       );
//   map(effective)

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

type expectedScore struct {
	Kind    Kind   `json:"kind"`
	Source  string `json:"source"`
	Version string `json:"version"`
	Tenths  int    `json:"tenths"`
}

func loadCorpus(t *testing.T) ([]scanwire.Finding, []expectedScore) {
	t.Helper()
	var findings []scanwire.Finding
	var want []expectedScore
	for path, into := range map[string]any{"testdata/sc1-findings.json": &findings, "testdata/sc1-expected.json": &want} {
		raw, err := os.ReadFile(path) //nolint:gosec // G304: a fixed testdata path of this package
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	if len(findings) != len(want) || len(findings) < 50 || len(findings) > 300 {
		t.Fatalf("%d findings, %d expected rows", len(findings), len(want))
	}
	return findings, want
}

func TestCorpusEffectiveScore(t *testing.T) {
	findings, want := loadCorpus(t)
	for i, f := range findings {
		got := EffectiveScore(f)
		w := want[i]
		if got.Kind != w.Kind || got.Source != w.Source || got.Version != w.Version || got.Tenths != w.Tenths {
			t.Errorf("finding %d (%s %s): got %+v, want %+v", i, f.ID, f.Pkg, got, w)
		}
	}
}

func TestCorpusCoversEveryBranch(t *testing.T) {
	_, want := loadCorpus(t)
	type branch struct {
		kind            Kind
		source, version string
	}
	seen := map[branch]int{}
	for _, w := range want {
		seen[branch{w.Kind, w.Source, w.Version}]++
	}
	need := []branch{
		{KindScored, "nvd", Version3},
		{KindScored, "nvd", Version2},
		{KindScored, "redhat", Version3},
		{KindScored, "ghsa", Version3},
		{KindScored, "ghsa", Version40},
		{KindScored, "bitnami", Version3},
		{KindScored, "julia", Version3},
		{KindEstimated, "", ""},
		{KindUnscored, "", ""},
	}
	for _, b := range need {
		if seen[b] == 0 {
			t.Errorf("the extract has no finding decided by %+v", b)
		}
	}
}
