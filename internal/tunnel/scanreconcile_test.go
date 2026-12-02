// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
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

// enrolScanNode enrols an agent in env that reports itself as the swarm node name and
// carries scan facts (nil for an agent too old to scan).
func enrolScanNode(t *testing.T, srv *tunneltest.Server, env tunneltest.Environment, name string, scan *wire.ScanFacts) *tunneltest.Conn {
	t.Helper()
	c := srv.Dial(t, tunneltest.Agent{Token: env.Token, Facts: &wire.Facts{
		EngineID: "ENG:" + name, Hostname: name, EngineReachable: true,
		Swarm: &wire.SwarmFacts{State: "active", NodeID: name},
		Scan:  scan,
	}})
	if c.Welcome == nil {
		t.Fatalf("enrol of %s was refused: %+v (err %v)", name, c.Refuse, c.Err)
	}
	return c
}

// An agent that sent no scan facts reads as needing an update, never as clean; a
// state the server does not know never passes through; and what is not connected
// has no scan state at all (D-19, SC5).
func TestScanFactsAbsentMeansAgentTooOld(t *testing.T) {
	srv := timed(t, nil)
	env := srv.NewEnvironment(t, "Production")

	old := enrolScanNode(t, srv, env, "old", nil)
	idle := scanFacts()
	idleConn := enrolScanNode(t, srv, env, "idle", idle)
	odd := scanFacts()
	odd.State, odd.Reason = "clean", "<script>"
	oddConn := enrolScanNode(t, srv, env, "odd", odd)
	off := scanFacts()
	off.State, off.Reason = wire.ScanStateDisabledByHost, wire.ScanReasonHostOff
	offConn := enrolScanNode(t, srv, env, "off", off)
	gone := enrolScanNode(t, srv, env, "gone", scanFacts())
	srv.Events.WaitLen(t, 5)
	_ = gone.WS.CloseNow()
	srv.Events.WaitLen(t, 6)

	for _, tc := range []struct {
		name       string
		conn       *tunneltest.Conn
		wantScan   string
		wantReason string
	}{
		{"no scan facts", old, tunnel.ScanAgentTooOld, ""},
		{"idle", idleConn, wire.ScanStateIdle, ""},
		{"a state the server does not know", oddConn, wire.ScanStateUnavailable, ""},
		{"off by the host owner", offConn, wire.ScanStateDisabledByHost, wire.ScanReasonHostOff},
		{"not connected", gone, "", ""},
	} {
		v := viewOf(t, srv, env.ID, tc.conn.Identity.AgentID)
		if v.Scan != tc.wantScan || v.ScanReason != tc.wantReason {
			t.Errorf("%s: view has Scan %q, ScanReason %q; want %q, %q", tc.name, v.Scan, v.ScanReason, tc.wantScan, tc.wantReason)
		}
	}
	if tunnel.ScanAgentTooOld != "agent_too_old" {
		t.Errorf("ScanAgentTooOld = %q, want agent_too_old", tunnel.ScanAgentTooOld)
	}
}
