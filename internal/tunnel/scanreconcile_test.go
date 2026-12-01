// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The hello half of "scanning off" (plan 30-14, D-03 channel 2, D-03a): an agent that
// missed an explicit off is told when its control stream opens, and only then.

// fixedSetting answers one setting for every environment.
type fixedSetting struct{ setting tunnel.ScanSetting }

func (f *fixedSetting) ScanSetting(string) tunnel.ScanSetting { return f.setting }

// reconcileDecision is what the hub's hello reconcile decided for one agent.
type reconcileDecision struct {
	agentID string
	send    bool
}

func TestHelloScanReconcile(t *testing.T) {
	t.Parallel()
	facts := func(container, volume bool) *wire.ScanFacts {
		f := scanFacts()
		f.Container, f.Volume = container, volume
		return f
	}
	for _, tc := range []struct {
		name string
		// src is nil for the default hub, which has no setting source.
		src      *fixedSetting
		facts    *wire.ScanFacts
		wantSend bool
	}{
		{"source nil, scanner container", nil, facts(true, true), false},
		{"unset, scanner container", &fixedSetting{setting: tunnel.ScanSettingUnset}, facts(true, true), false},
		{"on, scanner container", &fixedSetting{setting: tunnel.ScanSettingOn}, facts(true, true), false},
		{"off, scanner container", &fixedSetting{setting: tunnel.ScanSettingOff}, facts(true, true), true},
		{"off, volume only", &fixedSetting{setting: tunnel.ScanSettingOff}, facts(false, true), true},
		{"off, neither", &fixedSetting{setting: tunnel.ScanSettingOff}, facts(false, false), false},
		{"off, agent without scan facts", &fixedSetting{setting: tunnel.ScanSettingOff}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			decided := make(chan reconcileDecision, 4)
			offs := make(chan scanwire.ScanOff, 4)
			configure := func(h *tunnel.Hub) *tunnel.Hub {
				if tc.src != nil {
					h = h.WithScanSetting(tc.src)
				}
				return h.OnScanReconcile(func(agentID string, send bool) {
					decided <- reconcileDecision{agentID, send}
				})
			}
			_, c, _ := scanAgentWith(t, configure, tc.facts, nil, func(off scanwire.ScanOff) scanwire.ScanOffResult {
				offs <- off
				return scanwire.ScanOffResult{ID: off.ID, Removed: true}
			})

			// The hello is the agent opening its control stream.
			c.OpenControl(t)

			ctx := testsupport.Context(t)
			select {
			case d := <-decided:
				if d.agentID != c.Identity.AgentID || d.send != tc.wantSend {
					t.Fatalf("reconcile decided %+v, want send=%v for agent %s", d, tc.wantSend, c.Identity.AgentID)
				}
			case <-ctx.Done():
				t.Fatal("the hub never ran the hello reconcile")
			}
			if tc.wantSend {
				select {
				case off := <-offs:
					if off.T != scanwire.TypeScanOff || off.ID == "" {
						t.Fatalf("the agent got %+v, want a scan_off with an ID", off)
					}
				case <-ctx.Done():
					t.Fatal("the agent was never sent a ScanOff")
				}
				return
			}
			if got := c.ScanStreams.Load(); got != 0 {
				t.Errorf("the agent was opened %d scan streams, want none", got)
			}
			select {
			case off := <-offs:
				t.Errorf("the agent got an unexpected ScanOff %+v", off)
			default:
			}
		})
	}
}
