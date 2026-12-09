// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulns

import "github.com/ianglennon/tierplan/proto/scanwire"

// Verdict is what the policy says about one finding.
type Verdict struct {
	// Score is the effective score of the finding.
	Score Score
	// Band is the band of the score, BandNone for an unscored finding.
	Band Band
	// Fixable is true when the finding has a fixed version.
	Fixable bool
	// Ignore is the ignore that applies to the finding, or nil.
	Ignore *Ignore
	// Notify is true when the finding counts for the bell and badges: not ignored and at or above NotifyMin.
	Notify bool
	// Block is true when the finding counts for the deploy gate: not ignored and at or above BlockMin, fixed version or not.
	Block bool
}

// Summary counts the verdicts of one set of findings. Ignored findings are in Ignored only (D-12); an unscored finding is in
// Unscored and in no band, and, like every finding that is not ignored, in Fixable or NoFix (D-04, plan 33-07); an
// estimated finding is in its band and also in Estimated.
type Summary struct {
	Critical, High, Medium, Low int
	Unscored                    int
	Estimated                   int
	Ignored                     int
	Fixable, NoFix              int
	Notify, Block               int
	// NotifyCritical, NotifyHigh, NotifyMedium and NotifyLow split Notify by the band of the effective score of each finding
	// that counts for notify, so their sum is always Notify. A finding that is ignored or unscored is in none of them.
	NotifyCritical, NotifyHigh, NotifyMedium, NotifyLow int
	// WorstTenths is the highest score in tenths among the findings that count, 0 when none does.
	WorstTenths int
}

// Add sums the counts of o into s and keeps the larger WorstTenths.
func (s *Summary) Add(o Summary) {
	s.Critical += o.Critical
	s.High += o.High
	s.Medium += o.Medium
	s.Low += o.Low
	s.Unscored += o.Unscored
	s.Estimated += o.Estimated
	s.Ignored += o.Ignored
	s.Fixable += o.Fixable
	s.NoFix += o.NoFix
	s.Notify += o.Notify
	s.NotifyCritical += o.NotifyCritical
	s.NotifyHigh += o.NotifyHigh
	s.NotifyMedium += o.NotifyMedium
	s.NotifyLow += o.NotifyLow
	s.Block += o.Block
	if o.WorstTenths > s.WorstTenths {
		s.WorstTenths = o.WorstTenths
	}
}

// Input is everything Evaluate needs besides the findings. It is D-19's policy, ignores and now: the environment and the
// moment are folded into the IgnoreSet.
type Input struct {
	Thresholds   Thresholds
	Ignores      IgnoreSet
	Repositories []string
}

// Evaluation is the result of Evaluate: one Verdict per finding, in the order of the findings passed in, and their Summary.
type Evaluation struct {
	Verdicts []Verdict
	Summary  Summary
}

// Evaluate is D-19's Evaluate(findings, policy, ignores, now). It gives each finding its score, band, fixability, ignore
// and notify and block flags, and the counts of them. The same call answers notify and block, each with its own threshold.
// It never sorts, reads no clock and touches no store.
func Evaluate(findings []scanwire.Finding, in Input) Evaluation {
	ev := Evaluation{Verdicts: make([]Verdict, len(findings))}
	for i, f := range findings {
		score := EffectiveScore(f)
		v := Verdict{Score: score, Band: BandOf(score.Tenths), Fixable: f.Fixed != ""}
		v.Ignore = in.Ignores.Match(f.ID, f.Pkg, in.Repositories)
		if v.Ignore != nil {
			ev.Summary.Ignored++
			ev.Verdicts[i] = v
			continue
		}
		v.Notify = AtOrAbove(score, in.Thresholds.NotifyMin)
		v.Block = AtOrAbove(score, in.Thresholds.BlockMin)
		ev.Verdicts[i] = v
		ev.Summary.count(v)
	}
	return ev
}

// count adds one verdict that is not ignored.
func (s *Summary) count(v Verdict) {
	switch v.Score.Kind {
	case KindUnscored:
		s.Unscored++
	case KindEstimated:
		s.Estimated++
		s.band(v.Band)
	default:
		s.band(v.Band)
	}
	if v.Fixable {
		s.Fixable++
	} else {
		s.NoFix++
	}
	if v.Notify {
		s.Notify++
		switch v.Band {
		case BandCritical:
			s.NotifyCritical++
		case BandHigh:
			s.NotifyHigh++
		case BandMedium:
			s.NotifyMedium++
		case BandLow:
			s.NotifyLow++
		}
	}
	if v.Block {
		s.Block++
	}
	if v.Score.Kind != KindUnscored && v.Score.Tenths > s.WorstTenths {
		s.WorstTenths = v.Score.Tenths
	}
}

func (s *Summary) band(b Band) {
	switch b {
	case BandCritical:
		s.Critical++
	case BandHigh:
		s.High++
	case BandMedium:
		s.Medium++
	case BandLow:
		s.Low++
	}
}
