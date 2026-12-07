// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"maps"
	"reflect"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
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

// envSettings answers a scan setting per environment, which a test changes after the
// hub serves.
type envSettings struct {
	mu sync.Mutex
	m  map[string]tunnel.ScanSetting
}

func (e *envSettings) ScanSetting(envID string) tunnel.ScanSetting {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.m[envID]
}

func (e *envSettings) set(envID string, s tunnel.ScanSetting) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.m == nil {
		e.m = map[string]tunnel.ScanSetting{}
	}
	e.m[envID] = s
}

// A change of the setting reaches every live agent of the environment at once, and
// only of that environment (D-24, D-03a).
func TestReconcileScanEnv(t *testing.T) {
	t.Run("off sends a ScanOff to every agent of the environment, and returns first", func(t *testing.T) {
		settings := &envSettings{}
		var mu sync.Mutex
		decisions := map[string]bool{}
		srv := timed(t, func(h *tunnel.Hub) *tunnel.Hub {
			return h.WithScanSetting(settings).OnScanReconcile(func(agentID string, send bool) {
				mu.Lock()
				decisions[agentID] = send
				mu.Unlock()
			})
		})
		envA, envB := srv.NewEnvironment(t, "A"), srv.NewEnvironment(t, "B")
		settings.set(envA.ID, tunnel.ScanSettingOff)
		settings.set(envB.ID, tunnel.ScanSettingOff)

		// A ScanOff is held until the test has seen ReconcileScanEnv return.
		release := make(chan struct{})
		offs := make(chan string, 4)
		answer := func(c *tunneltest.Conn) {
			agentID := c.Identity.AgentID
			c.AnswerScan(t, nil, func(scanwire.ScanOff) scanwire.ScanOffResult {
				offs <- agentID
				<-release
				return scanwire.ScanOffResult{Removed: true}
			})
		}
		holds := func(container, volume bool) *wire.ScanFacts {
			f := scanFacts()
			f.Container, f.Volume = container, volume
			return f
		}
		a1 := enrolScanNode(t, srv, envA, "a1", holds(true, true))
		a2 := enrolScanNode(t, srv, envA, "a2", holds(false, true))
		a3 := enrolScanNode(t, srv, envA, "a3", holds(false, false))
		b1 := enrolScanNode(t, srv, envB, "b1", holds(true, true))
		for _, c := range []*tunneltest.Conn{a1, a2, a3, b1} {
			answer(c)
		}
		srv.Events.WaitLen(t, 4)

		srv.Hub.ReconcileScanEnv(envA.ID) // returns while both ScanOffs are held

		mu.Lock()
		got := maps.Clone(decisions)
		mu.Unlock()
		// a3's hello said it held neither, but the scanner is made by the first scan
		// after the hello, so the hello facts are no guide at runtime (WR-02).
		want := map[string]bool{a1.Identity.AgentID: true, a2.Identity.AgentID: true, a3.Identity.AgentID: true}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the reconcile decided %v, want %v (nothing for the agent of the other environment)", got, want)
		}
		seen := map[string]int{}
		ctx := testsupport.Context(t)
		for range 3 {
			select {
			case id := <-offs:
				seen[id]++
			case <-ctx.Done():
				t.Fatal("a ScanOff never arrived")
			}
		}
		close(release)
		if seen[a1.Identity.AgentID] != 1 || seen[a2.Identity.AgentID] != 1 || seen[a3.Identity.AgentID] != 1 {
			t.Errorf("ScanOffs seen = %v, want one each for a1, a2 and a3", seen)
		}
		select {
		case id := <-offs:
			t.Errorf("an extra ScanOff reached agent %s", id)
		default:
		}
		if n := b1.ScanStreams.Load(); n != 0 {
			t.Errorf("the agent of the other environment saw %d scan streams, want none", n)
		}
	})

	t.Run("on offers the DB to every live agent of the environment", func(t *testing.T) {
		blob := dbwiretest.FixtureBlob(t)
		src := newFakeDBSource()
		src.add(blob, blob.Schema)
		settings := &envSettings{}
		srv := timed(t, func(h *tunnel.Hub) *tunnel.Hub {
			return h.WithScanSetting(settings).WithDBSource(src).UnpacedDB()
		})
		envA, envB := srv.NewEnvironment(t, "A"), srv.NewEnvironment(t, "B")
		settings.set(envA.ID, tunnel.ScanSettingOn)
		settings.set(envB.ID, tunnel.ScanSettingOn)
		peer := tunneltest.DBPeer{Installed: func(o dbwire.Offer, _ []byte) dbwire.Installed {
			built := o.BuiltAt
			return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
		}}
		var conns []*tunneltest.Conn
		for _, n := range []struct {
			env  tunneltest.Environment
			name string
		}{{envA, "a1"}, {envA, "a2"}, {envB, "b1"}} {
			c := enrolScanNode(t, srv, n.env, n.name, dbFacts(blob.Schema))
			c.AnswerDB(t, peer)
			conns = append(conns, c)
		}
		srv.Events.WaitLen(t, 3)

		srv.Hub.ReconcileScanEnv(envA.ID)

		for _, c := range conns[:2] {
			s := srv.Hub.Session(c.Identity.AgentID)
			awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
			if n := c.DBStreams.Load(); n != 1 {
				t.Errorf("agent %s was opened %d DB streams, want 1", c.Identity.AgentID, n)
			}
		}
		if n := conns[2].DBStreams.Load(); n != 0 {
			t.Errorf("the agent of the other environment was opened %d DB streams, want none", n)
		}
	})

	t.Run("unset, or no source, does nothing", func(t *testing.T) {
		settings := &envSettings{}
		srv := timed(t, func(h *tunnel.Hub) *tunnel.Hub { return h.WithScanSetting(settings) })
		env := srv.NewEnvironment(t, "A")
		c := enrolScanNode(t, srv, env, "a1", scanFacts())
		c.AnswerScan(t, nil, func(scanwire.ScanOff) scanwire.ScanOffResult { return scanwire.ScanOffResult{Removed: true} })
		srv.Events.WaitLen(t, 1)
		srv.Hub.ReconcileScanEnv(env.ID)
		srv.Hub.ReconcileScanEnv("no-such-environment")

		bare := timed(t, nil)
		bareEnv := bare.NewEnvironment(t, "A")
		bare.Hub.ReconcileScanEnv(bareEnv.ID)
		if n := c.ScanStreams.Load(); n != 0 {
			t.Errorf("the agent saw %d scan streams, want none", n)
		}
	})
}
