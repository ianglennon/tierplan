// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/proto/wire"
)

func TestValidHostname(t *testing.T) {
	label63 := strings.Repeat("a", 63)
	label64 := strings.Repeat("a", 64)
	// Four labels of 63, 63, 63 and 61 characters and three dots make 253; one more makes 254.
	name253 := strings.Join([]string{strings.Repeat("a", 63), strings.Repeat("b", 63), strings.Repeat("c", 63), strings.Repeat("d", 61)}, ".")
	name254 := name253 + "d"

	if len(name253) != 253 || len(name254) != 254 {
		t.Fatalf("fixture lengths %d and %d, want 253 and 254", len(name253), len(name254))
	}
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"empty", "", false},
		{"a space only", " ", false},
		{"a dot only", ".", false},
		{"leading hyphen", "-a", false},
		{"trailing hyphen", "a-", false},
		{"underscore", "a_b", false},
		{"space inside", "a b", false},
		{"non-ASCII letter", "héte", false},
		{"empty label", "a..b", false},
		{"leading dot", ".a", false},
		{"all digits", "123", true},
		{"mixed case", "Host-1", true},
		{"a single letter", "a", true},
		{"fully qualified", "host.example.org", true},
		{"trailing dot", "host.example.org.", true},
		{"label of 63", label63, true},
		{"label of 64", label64, false},
		{"label of 63 in a name", "x." + label63, true},
		{"label of 64 in a name", "x." + label64, false},
		{"name of 253", name253, true},
		{"name of 254", name254, false},
		{"name of 253 with a trailing dot", name253 + ".", true},
		{"name of 254 with a trailing dot", name254 + ".", false},
		{"two trailing dots", "host..", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := agents.ValidHostname(tc.in); got != tc.want {
				t.Errorf("validHostname(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestEnrolRefusesAnInvalidHostname enrols an invalid host name on both kinds of environment and checks the
// refusal for each agent version (D-07, D-07a), and that nothing was written.
func TestEnrolRefusesAnInvalidHostname(t *testing.T) {
	versions := []struct {
		version  string
		wantCode string
		wantWait time.Duration
	}{
		{"0.3.0", wire.RefuseHostnameMismatch, 0},
		{"v0.3.1-rc.1", wire.RefuseHostnameMismatch, 0},
		{"1.0.0", wire.RefuseHostnameMismatch, 0},
		{"0.2.2", wire.RefuseRateLimited, 15 * time.Second},
		{"0.1.0", wire.RefuseRateLimited, 15 * time.Second},
		{"dev (abc1234)", wire.RefuseRateLimited, 15 * time.Second},
		{"", wire.RefuseRateLimited, 15 * time.Second},
	}
	bad := []string{
		"", "   ", "wrk_1", "wrk 1", "héte", "-wrk", strings.Repeat("a", 64),
		// The rule sees the name as reported, not as cleanName stores it (review WR-02): a bad
		// character past the 64th, which the cut would drop, a control character, which
		// cleaning would delete, and a name over 253 bytes whose first 64 make a valid name.
		strings.Repeat("a", 30) + "." + strings.Repeat("b", 40) + "_x",
		"wr\nk-1",
		strings.Repeat(strings.Repeat("a", 63)+".", 4),
	}

	for _, kind := range []string{"standalone", "swarm"} {
		for _, host := range bad {
			for _, v := range versions {
				t.Run(kind+"/"+host+"/"+v.version, func(t *testing.T) {
					r := newRig(t)
					var token string
					var envID string
					var facts wire.Facts
					if kind == "swarm" {
						s := newSwarmEnv(t, r, "prod")
						token, envID = s.c.JoinToken, s.c.EnvID
						facts = worker("ENG:W9-prod", "node-w9-prod", host)
					} else {
						c := r.create(t, "Edge")
						token, envID = c.JoinToken, c.EnvID
						facts = standalone("ENG:S1", host)
					}
					agentsBefore := count(t, r.st, `SELECT COUNT(*) FROM agents WHERE env_id = ?`, envID)
					enrolledBefore := len(auditRows(t, r.st, "agent.enrolled"))

					_, err := r.enrolVersion(t, token, v.version, facts)
					ref := refusal(t, err)
					if ref.Code != v.wantCode || ref.AuditReason != "hostname_invalid" {
						t.Fatalf("refusal = %+v, want code %s with the audit reason hostname_invalid", ref, v.wantCode)
					}
					if ref.RetryAfter != v.wantWait {
						t.Errorf("retry after = %v, want %v", ref.RetryAfter, v.wantWait)
					}
					if h := strings.TrimSpace(host); h != "" && strings.Contains(ref.Detail, h) {
						t.Errorf("the detail %q echoes the reported host name %q", ref.Detail, h)
					}
					if got := count(t, r.st, `SELECT COUNT(*) FROM agents WHERE env_id = ?`, envID); got != agentsBefore {
						t.Errorf("agent rows = %d, want %d: a refused enrolment writes no row", got, agentsBefore)
					}
					if got := len(auditRows(t, r.st, "agent.enrolled")); got != enrolledBefore {
						t.Errorf("agent.enrolled rows = %d, want %d", got, enrolledBefore)
					}
				})
			}
		}
	}
}

func TestEnrolAcceptsAValidHostname(t *testing.T) {
	// A valid name longer than the 64 characters stored is accepted and stored cut (review
	// WR-02), including one whose 64th character is a hyphen, which would not be valid cut.
	long := strings.Repeat("a", 40) + "." + strings.Repeat("b", 40) + ".example.org"
	cutAtHyphen := strings.Repeat("a", 30) + "." + strings.Repeat("b", 32) + "-c.example.org"
	for _, host := range []string{"node-1", "Host-1", "host.example.org", "host.example.org.", strings.Repeat("a", 63), long, cutAtHyphen} {
		t.Run(host, func(t *testing.T) {
			r := newRig(t)
			c := r.create(t, "Edge")
			res, err := r.enrolVersion(t, c.JoinToken, "0.3.0", standalone("ENG:S1", host))
			if err != nil {
				t.Fatalf("Enrol: %v", err)
			}
			if res.AgentID == "" {
				t.Fatal("no agent id")
			}
			var stored string
			if err := r.st.Read.QueryRow(`SELECT name FROM agents WHERE id = ?`, res.AgentID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if want := host[:min(len(host), 64)]; stored != want {
				t.Errorf("stored host name = %q, want %q", stored, want)
			}
		})
	}
}
