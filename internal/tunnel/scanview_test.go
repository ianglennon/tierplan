// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"reflect"
	"testing"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// What the scan service reads from the hub about one agent (D-12), and the DB offer
// it can start on demand (D-10a).

func TestScanView(t *testing.T) {
	srv := timed(t, nil)
	env := srv.NewEnvironment(t, "Production")

	facts := scanFacts()
	facts.DBSyncSchema, facts.DBSchema, facts.DBUpdatedAt = 2, 2, "2026-12-01T10:00:00Z"
	live := enrolScanNode(t, srv, env, "live", facts)
	old := enrolScanNode(t, srv, env, "old", nil)
	gone := enrolScanNode(t, srv, env, "gone", scanFacts())
	srv.Events.WaitLen(t, 3)
	goneSession, err := srv.Hub.AwaitSession(testsupport.Context(t), gone.Identity.AgentID, func(s *tunnel.Session) bool { return s != nil })
	if err != nil {
		t.Fatal(err)
	}
	_ = gone.WS.CloseNow()
	<-goneSession.Done()

	v, ok := srv.Hub.ScanView(live.Identity.AgentID)
	if !ok {
		t.Fatal("ScanView of a live agent with scan facts = false")
	}
	if !reflect.DeepEqual(v.Facts, *facts) {
		t.Errorf("Facts = %+v, want the cleaned facts %+v", v.Facts, *facts)
	}
	if v.DB.AgentID != live.Identity.AgentID || v.DB.EnvID != env.ID || v.DB.DB != wire.ScanDBPresent || v.DB.Schema != 2 || v.DB.BuiltAt.IsZero() {
		t.Errorf("DB = %+v, want the DB view of the agent: present, schema 2, with its build time", v.DB)
	}
	// The copy is the caller's: changing it leaves the hub's facts alone.
	v.Facts.Scanner = "changed"
	if again, _ := srv.Hub.ScanView(live.Identity.AgentID); again.Facts.Scanner != facts.Scanner {
		t.Errorf("a change to the returned facts reached the hub: %q", again.Facts.Scanner)
	}

	if _, ok := srv.Hub.ScanView(old.Identity.AgentID); ok {
		t.Error("ScanView of an agent with no scan facts = true, want false")
	}
	if _, ok := srv.Hub.ScanView(gone.Identity.AgentID); ok {
		t.Error("ScanView of an agent that disconnected = true, want false")
	}
	if _, ok := srv.Hub.ScanView("no-such-agent"); ok {
		t.Error("ScanView of an unknown agent = true, want false")
	}
}

func TestOfferDB(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource()
	src.add(blob, blob.Schema)
	// The hello is not run: the agent never opens its control stream, so any offer
	// it gets here comes from OfferDB.
	srv, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tunneltest.DBPeer{
		Installed: func(o dbwire.Offer, _ []byte) dbwire.Installed {
			built := o.BuiltAt
			return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
		},
	})
	if n := c.DBStreams.Load(); n != 0 {
		t.Fatalf("the agent was opened %d DB streams before OfferDB, want none", n)
	}

	if srv.Hub.OfferDB("no-such-agent") {
		t.Error("OfferDB of an unknown agent = true, want false")
	}
	if !srv.Hub.OfferDB(s.AgentID) {
		t.Fatal("OfferDB of a live agent = false, want true")
	}
	a := awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
	if !a.BuiltAt.Equal(blob.UpdatedAt) {
		t.Errorf("the agent's DB was built at %v, want %v", a.BuiltAt, blob.UpdatedAt)
	}
	if n := c.DBStreams.Load(); n != 1 {
		t.Errorf("the agent was opened %d DB streams, want 1", n)
	}
}
