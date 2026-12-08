// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package vulns holds the pure rules of the findings policy (Phase 33): the effective score of one finding, the bands and
// integer-tenths compares built on it, and the value types of thresholds and ignores. It has no store, no clock and no
// import of the rest of the server, so the findings list, the badges, the bell and Phase 35's gate all ask the same
// function and can never disagree about a finding.
//
// # The effective score (FIND-03, D-01)
//
// EffectiveScore reads a stored finding's per-source CVSS scores, its data_source and its severity word, and answers with
// one Score by this order. The first step that has a usable score answers:
//
//  1. NVD CVSS v3.x.
//  2. NVD CVSS v4.0.
//  3. The severity source's own score, v3.x then v4.0 (see below).
//  4. Any other source's v3.x, in a fixed source order: ghsa first, then the rest in byte order.
//  5. Any other source's v4.0, in the same order.
//  6. Any source's v2.0, nvd first, then the same order.
//  7. No numeric score but a severity word of CRITICAL, HIGH, MEDIUM or LOW: the band floor (9.0, 7.0, 4.0, 0.1) with Kind
//     estimated, shown as "est.".
//  8. Otherwise Kind unscored, with Tenths 0, Version "" and Source "". An unscored finding never counts as 0 and never as
//     10: it is at or above no threshold.
//
// A source's score is usable when it rounds to at least one tenth. A score of 0 (the wire's "this source gave none"), a
// negative score and a score such as 0.04 are absent, and the next step is tried. A vector alone never yields a score: a
// vector-only entry contributes nothing, because a score is never derived from a vector. A score above 10.0 is malformed
// (CVSS has no such value) and is clamped to 10.0 at its own step, never skipped: it answers with Kind scored, so a
// malformed high score counts as Critical instead of letting a later, lower source decide.
//
// Scores compare as integer tenths (Tenths is math.Round(v*10), half away from zero), so a JSON 7.0 is exactly 70 and no
// threshold compare touches a float. Where several sources could answer at the same step the fixed source order above
// decides, never Go map order, so the same finding always gives the same Score. Source keys and data_source compare by
// exact byte equality as the wire carries them; severity words compare after trimming space and upper-casing ASCII.
//
// # The severity source (D-02)
//
// Trivy's SeveritySource is not on the frozen wire, so the "severity source" is the finding's data_source. It counts only
// when it is non-empty, is not nvd and is a key of the finding's cvss map; an empty data_source means no severity source.
//
// On the Phase 29 corpus and the 2026-11-30 DB, only the ghsa, bitnami, julia, k8s and aqua data_source IDs ever
// match a cvss key. Every distro ID (alpine, debian, ubuntu, redhat-oval and the rest) never does, so step 3 changes an
// outcome only for bitnami, julia, k8s and aqua; for ghsa it agrees with step 4. The lookup is by key, so a source added to a
// later DB build only changes which step fires.
//
// Nothing here is stored: the effective score is a read-time value, so changing the order changes verdicts at the next read
// and needs no rescan and no migration.
package vulns
