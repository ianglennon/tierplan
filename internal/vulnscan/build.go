// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import "time"

// BuildTime is a vulnerability DB build time as the scan service compares it: in whole seconds. Trivy's report
// and an agent's hello carry the build time in RFC 3339 seconds, while the server's mirror keeps the nanoseconds of
// the DB manifest. Compared raw, every stored result and every agent that announced its DB at hello would read as a
// fraction of a second behind the very build the mirror holds: each result looks due for a re-match, and a re-match
// waits for a DB push the agent, which already holds that DB, never takes. The tunnel compares builds the same way.
func BuildTime(t time.Time) time.Time { return t.Truncate(time.Second) }

// secondsMirror is a mirror lookup that answers in whole seconds (BuildTime). A nil lookup stays nil.
func secondsMirror(m func(int) (time.Time, bool)) func(int) (time.Time, bool) {
	if m == nil {
		return nil
	}
	return func(schema int) (time.Time, bool) {
		b, ok := m(schema)
		return BuildTime(b), ok
	}
}
