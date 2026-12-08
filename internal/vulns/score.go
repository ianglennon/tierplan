// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulns

import (
	"math"
	"sort"
	"strings"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// Kind says how a Score came to be.
type Kind string

const (
	// KindScored is a numeric score from one source's CVSS entry.
	KindScored Kind = "scored"
	// KindEstimated is the floor of the scanner's severity word, used when no source gave a score (D-01 step 7).
	KindEstimated Kind = "estimated"
	// KindUnscored is no score and no usable severity word. It is never 0 and never 10 and counts against no threshold.
	KindUnscored Kind = "unscored"
)

// The version names of Score.Version.
const (
	Version3  = "3.x"
	Version40 = "4.0"
	Version2  = "2.0"
)

// The sources the order names. Every other source is reached by its map key.
const (
	SourceNVD  = "nvd"
	SourceGHSA = "ghsa"
)

// Band is the coarse severity of a score in tenths.
type Band string

// The bands. BandNone is the empty band of a score of 0 (unscored).
const (
	BandCritical Band = "critical"
	BandHigh     Band = "high"
	BandMedium   Band = "medium"
	BandLow      Band = "low"
	BandNone     Band = ""
)

// The band floors in tenths: Critical 9.0, High 7.0, Medium 4.0, Low 0.1.
const (
	FloorCritical = 90
	FloorHigh     = 70
	FloorMedium   = 40
	FloorLow      = 1
)

// maxTenths is the top of the CVSS range, 10.0.
const maxTenths = 100

// Score is the effective score of one finding. Tenths is 0 for an unscored finding. Version and Source are set for a scored
// finding only: an estimated or unscored one has neither.
type Score struct {
	Tenths  int
	Version string
	Source  string
	Kind    Kind
}

// Value is the score as a CVSS number, one decimal.
func (s Score) Value() float64 { return float64(s.Tenths) / 10 }

// Tenths turns a CVSS number into integer tenths: math.Round(v*10), half away from zero, and anything above 10.0 is the
// clamped 100 (a malformed score, never an absent one). A value that is not a number is 0. Callers treat a result below 1
// as no score.
func Tenths(v float64) int {
	if math.IsNaN(v) {
		return 0
	}
	if v > 10 {
		return maxTenths
	}
	if v < -10 {
		return -maxTenths
	}
	t := int(math.Round(v * 10))
	if t > maxTenths {
		return maxTenths
	}
	return t
}

// BandOf is the band of a score in tenths.
func BandOf(tenths int) Band {
	switch {
	case tenths >= FloorCritical:
		return BandCritical
	case tenths >= FloorHigh:
		return BandHigh
	case tenths >= FloorMedium:
		return BandMedium
	case tenths >= FloorLow:
		return BandLow
	}
	return BandNone
}

// AtOrAbove reports whether a scored or estimated Score has at least threshold tenths. The compare is inclusive, and an
// unscored Score is never at or above any threshold.
func AtOrAbove(s Score, threshold int) bool {
	if s.Kind != KindScored && s.Kind != KindEstimated {
		return false
	}
	return s.Tenths >= threshold
}

// pick selects one of a source's three scores.
type pick func(scanwire.CVSS) float64

func v3(c scanwire.CVSS) float64  { return c.V3Score }
func v40(c scanwire.CVSS) float64 { return c.V40Score }
func v2(c scanwire.CVSS) float64  { return c.V2Score }

// EffectiveScore is the one score of a finding, by the order in the package documentation (D-01, D-02). It is pure and
// deterministic: the source choice never depends on map order.
func EffectiveScore(f scanwire.Finding) Score {
	// Steps 1 and 2: NVD.
	if s, ok := try(f, SourceNVD, v3, Version3); ok {
		return s
	}
	if s, ok := try(f, SourceNVD, v40, Version40); ok {
		return s
	}
	// Step 3: the severity source, the finding's own data_source (D-02).
	if sev := f.DataSource; sev != "" && sev != SourceNVD {
		if _, has := f.CVSS[sev]; has {
			if s, ok := try(f, sev, v3, Version3); ok {
				return s
			}
			if s, ok := try(f, sev, v40, Version40); ok {
				return s
			}
		}
	}
	// Steps 4 to 6 walk the other sources in one fixed order.
	others := otherSources(f.CVSS)
	for _, k := range others {
		if s, ok := try(f, k, v3, Version3); ok {
			return s
		}
	}
	for _, k := range others {
		if s, ok := try(f, k, v40, Version40); ok {
			return s
		}
	}
	if s, ok := try(f, SourceNVD, v2, Version2); ok {
		return s
	}
	for _, k := range others {
		if s, ok := try(f, k, v2, Version2); ok {
			return s
		}
	}
	// Step 7: the severity word's band floor.
	switch asciiUpper(strings.Trim(f.Severity, " \t\r\n\v\f")) {
	case "CRITICAL":
		return Score{Tenths: FloorCritical, Kind: KindEstimated}
	case "HIGH":
		return Score{Tenths: FloorHigh, Kind: KindEstimated}
	case "MEDIUM":
		return Score{Tenths: FloorMedium, Kind: KindEstimated}
	case "LOW":
		return Score{Tenths: FloorLow, Kind: KindEstimated}
	}
	// Step 8.
	return Score{Kind: KindUnscored}
}

// try reads one source's score of one version. A score that rounds below one tenth is absent.
func try(f scanwire.Finding, source string, p pick, version string) (Score, bool) {
	c, ok := f.CVSS[source]
	if !ok {
		return Score{}, false
	}
	t := Tenths(p(c))
	if t < FloorLow {
		return Score{}, false
	}
	return Score{Tenths: t, Version: version, Source: source, Kind: KindScored}, true
}

// otherSources is every source key but nvd in the fixed order: ghsa first, then the rest in byte order.
func otherSources(m map[string]scanwire.CVSS) []string {
	if len(m) == 0 {
		return nil
	}
	rest := make([]string, 0, len(m))
	hasGHSA := false
	for k := range m {
		switch k {
		case SourceNVD:
		case SourceGHSA:
			hasGHSA = true
		default:
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	if hasGHSA {
		return append([]string{SourceGHSA}, rest...)
	}
	return rest
}

// asciiUpper upper-cases ASCII letters only, so no other Unicode letter can fold into a severity word.
func asciiUpper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}
