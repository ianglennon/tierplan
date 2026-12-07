// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The server's half of the DB transfer (plan 31-09): the hello offer, the agent's
// answer, the chunks from its offset, and the record of the install.

// memBlob is an in-memory DBBlob.
type memBlob struct{ *bytes.Reader }

func (memBlob) Close() error { return nil }

// fakeDBSource is a DBSource that serves builds from memory and records how it was used.
type fakeDBSource struct {
	mu     sync.Mutex
	builds map[int]tunnel.DBBuild
	blobs  map[string][]byte

	noted   chan int
	latest  atomic.Int32
	opens   atomic.Int32
	openErr error

	refusals []dbRefusal
}

// dbRefusal is one call of Refused.
type dbRefusal struct {
	schema       int
	digest, code string
}

// Refused records what the hub reported.
func (f *fakeDBSource) Refused(schema int, digest, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refusals = append(f.refusals, dbRefusal{schema, digest, code})
}

// refused is every refusal reported so far, in order.
func (f *fakeDBSource) refused() []dbRefusal {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]dbRefusal(nil), f.refusals...)
}

func newFakeDBSource() *fakeDBSource {
	return &fakeDBSource{builds: map[int]tunnel.DBBuild{}, blobs: map[string][]byte{}, noted: make(chan int, 16)}
}

// add serves b, built from blob, for its schema.
func (f *fakeDBSource) add(b dbwiretest.Blob, schema int) tunnel.DBBuild {
	f.mu.Lock()
	defer f.mu.Unlock()
	build := tunnel.DBBuild{Schema: schema, Digest: b.Digest, Size: b.Size, BuiltAt: b.UpdatedAt}
	f.builds[schema] = build
	f.blobs[b.Digest] = b.Bytes
	return build
}

func (f *fakeDBSource) Latest(schema int) (tunnel.DBBuild, bool) {
	f.latest.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.builds[schema]
	return b, ok
}

func (f *fakeDBSource) Open(_ int, digest string) (tunnel.DBBlob, error) {
	f.opens.Add(1)
	if f.openErr != nil {
		return nil, f.openErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return memBlob{bytes.NewReader(f.blobs[digest])}, nil
}

// NoteSchema keeps the first notes and drops the rest, so a hub that notes a schema at
// every offer never blocks on a test that does not read them.
func (f *fakeDBSource) NoteSchema(schema int) {
	select {
	case f.noted <- schema:
	default:
	}
}

// dbFacts are scan facts of an agent that reads schema and holds no DB.
func dbFacts(schema int) *wire.ScanFacts {
	f := scanFacts()
	f.DB, f.DBSyncSchema = wire.ScanDBAbsent, schema
	return f
}

// dbHub configures a hub with the setting, the source and settings that let a test see
// every transfer.
func dbHub(setting tunnel.ScanSetting, src tunnel.DBSource) func(*tunnel.Hub) *tunnel.Hub {
	return func(h *tunnel.Hub) *tunnel.Hub {
		return h.WithScanSetting(&fixedSetting{setting: setting}).WithDBSource(src).UnpacedDB()
	}
}

// dbHubPaced is dbHub with the session's own pacer, which pings the agent and waits on
// the clock.
func dbHubPaced(setting tunnel.ScanSetting, src tunnel.DBSource) func(*tunnel.Hub) *tunnel.Hub {
	return func(h *tunnel.Hub) *tunnel.Hub {
		return h.WithScanSetting(&fixedSetting{setting: setting}).WithDBSource(src)
	}
}

// dbAgent enrols an agent with these scan facts whose DB streams peer answers. The
// hello is the agent opening its control stream, which the caller does when it is ready.
func dbAgent(t *testing.T, configure func(*tunnel.Hub) *tunnel.Hub, facts *wire.ScanFacts, peer tunneltest.DBPeer) (*tunneltest.Server, *tunneltest.Conn, *tunnel.Session) {
	t.Helper()
	srv := timed(t, configure)
	env := srv.NewEnvironment(t, "Production")
	c := srv.Dial(t, tunneltest.Agent{Token: env.Token, Scan: facts})
	if c.Welcome == nil {
		t.Fatalf("enrol was refused: %+v", c.Refuse)
	}
	c.AnswerDB(t, peer)
	s, err := srv.Hub.AwaitSession(testsupport.Context(t), c.Identity.AgentID, func(s *tunnel.Session) bool { return s != nil })
	if err != nil {
		t.Fatal(err)
	}
	return srv, c, s
}

// awaitDB waits for the session's DB view to satisfy cond.
func awaitDB(t *testing.T, s *tunnel.Session, cond func(tunnel.AgentDB) bool) tunnel.AgentDB {
	t.Helper()
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	a, err := s.AwaitDB(ctx, cond)
	if err != nil {
		t.Fatalf("the DB view never satisfied the condition (last: %+v): %v", a, err)
	}
	return a
}

func TestDBSyncOffersAtHelloAndRecordsTheInstall(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource()
	src.add(blob, blob.Schema)

	var got struct {
		offer dbwire.Offer
		bytes []byte
	}
	var mu sync.Mutex
	srv, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tunneltest.DBPeer{
		Have: func(o dbwire.Offer) any { mu.Lock(); got.offer = o; mu.Unlock(); return dbwire.Have{} },
		Installed: func(o dbwire.Offer, b []byte) dbwire.Installed {
			mu.Lock()
			got.bytes = append([]byte(nil), b...)
			mu.Unlock()
			built := o.BuiltAt
			return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
		},
	})
	_ = c.OpenControl(t)

	a := awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
	mu.Lock()
	defer mu.Unlock()
	if !bytes.Equal(got.bytes, blob.Bytes) {
		t.Fatalf("the agent received %d bytes that are not the %d of the blob", len(got.bytes), len(blob.Bytes))
	}
	if got.offer.Schema != blob.Schema || got.offer.Digest != blob.Digest || got.offer.Size != blob.Size || got.offer.V != dbwire.ProtoVersion {
		t.Errorf("the offer was %+v, want schema %d, digest %s, size %d", got.offer, blob.Schema, blob.Digest, blob.Size)
	}
	if !a.BuiltAt.Equal(blob.UpdatedAt) || a.DB != wire.ScanDBPresent || a.ErrorCode != "" {
		t.Errorf("the view is %+v, want the DB present, built at %v, no error", a, blob.UpdatedAt)
	}
	if n := c.DBStreams.Load(); n != 1 {
		t.Errorf("the agent was opened %d DB streams, want 1", n)
	}
	views := srv.Hub.DBViews(s.EnvID)
	if len(views) != 1 || views[0].AgentID != s.AgentID || views[0].State != tunnel.DBStateCurrent {
		t.Errorf("DBViews = %+v, want the one agent current", views)
	}
	if schema := <-src.noted; schema != blob.Schema {
		t.Errorf("the source was told schema %d, want %d", schema, blob.Schema)
	}
}

func TestDBSyncNeverOffersWhenTheSettingIsNotOn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		setting tunnel.ScanSetting
		schema  int
	}{
		{"unset", tunnel.ScanSettingUnset, 2},
		{"off", tunnel.ScanSettingOff, 2},
		{"on but the agent reported no DB schema", tunnel.ScanSettingOn, 0},
	} {
		// The cases run one after the other in this test, so the one test reports once.
		blob := dbwiretest.FixtureBlob(t)
		src := newFakeDBSource()
		src.add(blob, 2)
		_, c, s := dbAgent(t, dbHub(tc.setting, src), dbFacts(tc.schema), tunneltest.DBPeer{})
		ctl := c.OpenControl(t)

		// A heartbeat is read after the hello decision, so once the hub has
		// processed one, the decision to offer nothing has been made.
		const clockMs = 424242
		tunneltest.SendHeartbeat(t, ctl, true, clockMs)
		if _, err := s.AwaitStatus(testsupport.Context(t), func(st tunnel.SessionStatus) bool { return st.ClockMs == clockMs }); err != nil {
			t.Fatal(err)
		}
		if n := c.DBStreams.Load(); n != 0 {
			t.Errorf("%s: the agent was opened %d DB streams, want none", tc.name, n)
		}
		if n := src.opens.Load(); n != 0 {
			t.Errorf("%s: the mirror's blob was opened %d times, want never", tc.name, n)
		}
		if n := src.latest.Load(); n != 0 {
			t.Errorf("%s: the mirror was asked for its latest build %d times, want never", tc.name, n)
		}
	}
}

// The hub offers only the schema the agent reported, never another (D-16).
func TestDBSyncOffersOnlyTheReportedSchema(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	other := dbwiretest.BuildBlob(t, dbwiretest.Options{Version: blob.Schema + 1})
	src := newFakeDBSource()
	src.add(blob, blob.Schema)
	src.add(other, blob.Schema+1)

	offers := make(chan dbwire.Offer, 4)
	_, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tunneltest.DBPeer{
		Have: func(o dbwire.Offer) any { offers <- o; return dbwire.Have{} },
	})
	_ = c.OpenControl(t)
	awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })

	if o := <-offers; o.Schema != blob.Schema || o.Digest != blob.Digest {
		t.Errorf("the offer was schema %d digest %s, want schema %d digest %s", o.Schema, o.Digest, blob.Schema, blob.Digest)
	}
	if n := <-src.noted; n != blob.Schema {
		t.Errorf("the source was told schema %d, want %d", n, blob.Schema)
	}
	if len(offers) != 0 {
		t.Errorf("%d more offers were made, want exactly one", len(offers))
	}
}

// The session's own pacer takes the fixture DB to an agent over a real tunnel: it pings
// the agent for its base, then sends in pieces of at most PacePiece.
func TestDBSyncRunsThePacerOverARealSession(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource()
	src.add(blob, blob.Schema)
	received := make(chan []byte, 1)
	_, c, s := dbAgent(t, dbHubPaced(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tunneltest.DBPeer{
		Installed: func(o dbwire.Offer, b []byte) dbwire.Installed {
			received <- append([]byte(nil), b...)
			built := o.BuiltAt
			return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
		},
	})
	_ = c.OpenControl(t)
	awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
	if got := <-received; !bytes.Equal(got, blob.Bytes) {
		t.Fatalf("the agent received %d bytes that are not the %d of the blob", len(got), len(blob.Bytes))
	}
}

// A build the agent already holds sends no chunk at all (Edge VDB-02 idempotency, the
// server's half), whether the hello said so or the agent's have does.
func TestDBSyncSendsNothingToAnAgentThatHoldsTheBuild(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)

	t.Run("the hello already says so: no stream is opened", func(t *testing.T) {
		t.Parallel()
		src := newFakeDBSource()
		src.add(blob, blob.Schema)
		facts := dbFacts(blob.Schema)
		facts.DB, facts.DBSchema, facts.DBUpdatedAt = wire.ScanDBPresent, blob.Schema, blob.UpdatedAt.UTC().Format(time.RFC3339)
		_, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), facts, tunneltest.DBPeer{})
		ctl := c.OpenControl(t)
		const clockMs = 515151
		tunneltest.SendHeartbeat(t, ctl, true, clockMs)
		if _, err := s.AwaitStatus(testsupport.Context(t), func(st tunnel.SessionStatus) bool { return st.ClockMs == clockMs }); err != nil {
			t.Fatal(err)
		}
		// The mirror was asked, so the hub reached the comparison and found nothing newer:
		// the hello's build time is cut to whole seconds and the mirror's has a fraction.
		if n := src.latest.Load(); n != 1 {
			t.Errorf("the mirror was asked for its latest build %d times, want once", n)
		}
		if n := c.DBStreams.Load(); n != 0 {
			t.Errorf("the agent was opened %d DB streams, want none", n)
		}
	})

	t.Run("the agent's have names the offered build", func(t *testing.T) {
		t.Parallel()
		src := newFakeDBSource()
		src.add(blob, blob.Schema)
		// The hello does not say what the agent holds, so the hub opens the stream.
		_, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tunneltest.DBPeer{
			Have: func(o dbwire.Offer) any {
				built := o.BuiltAt
				return dbwire.Have{Schema: o.Schema, BuiltAt: &built}
			},
		})
		_ = c.OpenControl(t)
		a := awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
		if !a.BuiltAt.Equal(blob.UpdatedAt) {
			t.Errorf("the view holds build %v, want %v", a.BuiltAt, blob.UpdatedAt)
		}
		if n, b := c.DBChunks.Load(), c.DBBytes.Load(); n != 0 || b != 0 {
			t.Errorf("the agent received %d chunks and %d bytes, want none", n, b)
		}
		if n := src.opens.Load(); n != 0 {
			t.Errorf("the mirror's blob was opened %d times, want never", n)
		}
	})
}

// The send starts at the agent's partial offset when its have names the offered digest,
// and at 0 when it names another or lies about the offset (D-02, D-07, T-31-17).
func TestDBSyncStartsAtThePartialOffsetOnlyWhenItIsTrusted(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	if blob.Size < 100 {
		t.Fatalf("the fixture blob is %d bytes, too small to resume", blob.Size)
	}
	const other = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	for _, tc := range []struct {
		name    string
		partial func(o dbwire.Offer) *dbwire.Partial
		from    int64
	}{
		{"the offered digest", func(o dbwire.Offer) *dbwire.Partial { return &dbwire.Partial{Digest: o.Digest, Offset: 50} }, 50},
		{"the whole blob is held", func(o dbwire.Offer) *dbwire.Partial { return &dbwire.Partial{Digest: o.Digest, Offset: o.Size} }, blob.Size},
		{"another digest", func(o dbwire.Offer) *dbwire.Partial { return &dbwire.Partial{Digest: other, Offset: 50} }, 0},
		{"an offset past the end", func(o dbwire.Offer) *dbwire.Partial { return &dbwire.Partial{Digest: o.Digest, Offset: o.Size + 1} }, 0},
		{"a negative offset", func(o dbwire.Offer) *dbwire.Partial { return &dbwire.Partial{Digest: o.Digest, Offset: -1} }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := newFakeDBSource()
			src.add(blob, blob.Schema)
			received := make(chan []byte, 1)
			_, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tunneltest.DBPeer{
				Have: func(o dbwire.Offer) any {
					return dbwire.Have{Partial: tc.partial(o)}
				},
				Installed: func(o dbwire.Offer, b []byte) dbwire.Installed {
					received <- append([]byte(nil), b...)
					built := o.BuiltAt
					return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
				},
			})
			_ = c.OpenControl(t)
			awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
			if got := <-received; !bytes.Equal(got, blob.Bytes[tc.from:]) {
				t.Errorf("the agent received %d bytes, want the %d after offset %d", len(got), len(blob.Bytes[tc.from:]), tc.from)
			}
		})
	}
}

// What the agent says about a failed install is recorded as a code of the set, and
// nothing else: a code outside it is an install_failed, and a cut stream is truncated.
func TestDBSyncRecordsFailuresAsCodesOfTheSet(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	for _, tc := range []struct {
		name string
		peer tunneltest.DBPeer
		want string
	}{
		{"an install refused with a known code", tunneltest.DBPeer{
			Installed: func(dbwire.Offer, []byte) dbwire.Installed {
				return dbwire.Installed{Error: dbwire.ErrBadDBFile, Detail: "free text that is never kept"}
			},
		}, dbwire.ErrBadDBFile},
		{"an install refused with a code outside the set", tunneltest.DBPeer{
			Installed: func(dbwire.Offer, []byte) dbwire.Installed {
				return dbwire.Installed{Error: "<script>alert(1)</script>"}
			},
		}, dbwire.ErrInstallFailed},
		{"an offer refused with a known code", tunneltest.DBPeer{
			Have: func(dbwire.Offer) any { return dbwire.Err{Code: dbwire.ErrNoSpace} },
		}, dbwire.ErrNoSpace},
		{"an offer refused with a code outside the set", tunneltest.DBPeer{
			Have: func(dbwire.Offer) any { return dbwire.Err{Code: "out of cheese"} },
		}, dbwire.ErrInstallFailed},
		{"an offer refused with no code", tunneltest.DBPeer{
			Have: func(dbwire.Offer) any { return dbwire.Err{} },
		}, dbwire.ErrInstallFailed},
		{"a stream cut before the answer", tunneltest.DBPeer{
			Have: func(dbwire.Offer) any { return nil },
		}, dbwire.ErrTruncated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := newFakeDBSource()
			src.add(blob, blob.Schema)
			_, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tc.peer)
			_ = c.OpenControl(t)
			// A failed transfer is retried, so the view shows it waiting with the code.
			a := awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateRetrying })
			if a.ErrorCode != tc.want {
				t.Errorf("the view holds code %q, want %q", a.ErrorCode, tc.want)
			}
			if !dbwire.ValidCode(a.ErrorCode) {
				t.Errorf("the view holds %q, which is not a code of the set", a.ErrorCode)
			}
		})
	}
}

// An agent that cancels keeps its .part file and nothing failed: the view says nothing.
func TestDBSyncRecordsAnAgentCancelAsNoState(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource()
	src.add(blob, blob.Schema)
	_, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tunneltest.DBPeer{CancelAfter: 1})
	_ = c.OpenControl(t)
	a := awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.Total > 0 && a.State == "" })
	if a.ErrorCode != "" {
		t.Errorf("a cancel left code %q in the view, want none", a.ErrorCode)
	}
}

// A mirror that cannot open its blob fails the transfer with fetch_failed.
func TestDBSyncRecordsAnUnreadableMirrorAsFetchFailed(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource()
	src.add(blob, blob.Schema)
	src.openErr = context.DeadlineExceeded
	_, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tunneltest.DBPeer{})
	_ = c.OpenControl(t)
	a := awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateRetrying })
	if a.ErrorCode != dbwire.ErrFetchFailed {
		t.Errorf("the view holds code %q, want %q", a.ErrorCode, dbwire.ErrFetchFailed)
	}
}

func TestDBViewsOrderByNodeThenAgent(t *testing.T) {
	t.Parallel()
	srv := timed(t, dbHub(tunnel.ScanSettingUnset, newFakeDBSource()))
	env := srv.NewEnvironment(t, "Production")
	for _, node := range []string{"node-b", "node-a", "node-c"} {
		enrolScanNode(t, srv, env, node, dbFacts(2))
	}
	srv.Events.WaitLen(t, 3)
	views := srv.Hub.DBViews(env.ID)
	if len(views) != 3 {
		t.Fatalf("DBViews returned %d agents, want 3", len(views))
	}
	for i, want := range []string{"node-a", "node-b", "node-c"} {
		if views[i].NodeID != want || views[i].Schema != 2 || views[i].DB != wire.ScanDBAbsent {
			t.Errorf("view %d = %+v, want node %s reading schema 2 with no DB", i, views[i], want)
		}
	}
	if other := srv.Hub.DBViews("another-environment"); len(other) != 0 {
		t.Errorf("another environment has %d views, want none", len(other))
	}
}

// InteractiveOpen counts the shells and log follows that hold an interactive slot (D-06).
func TestInteractiveOpenCountsShellsAndLogs(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	_, _, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, newFakeDBSource()), dbFacts(blob.Schema), tunneltest.DBPeer{})
	if got := s.InteractiveOpen(); got != 0 {
		t.Fatalf("a new session has %d interactive streams open, want 0", got)
	}
	for i := range 2 {
		if !s.AcquireInteractive() {
			t.Fatalf("could not take interactive slot %d", i+1)
		}
	}
	if got := s.InteractiveOpen(); got != 2 {
		t.Fatalf("with two taken InteractiveOpen = %d, want 2", got)
	}
	s.ReleaseInteractive()
	if got := s.InteractiveOpen(); got != 1 {
		t.Fatalf("with one released InteractiveOpen = %d, want 1", got)
	}
	s.ReleaseInteractive()
	if got := s.InteractiveOpen(); got != 0 {
		t.Fatalf("with both released InteractiveOpen = %d, want 0", got)
	}
	if got := (&tunnel.Session{}).InteractiveOpen(); got != 0 {
		t.Fatalf("a session with no interactive budget reports %d, want 0", got)
	}
}

// A second offer to an agent whose transfer runs opens no second stream (D-05).
func TestDBSyncOpensOneStreamPerAgent(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource()
	src.add(blob, blob.Schema)
	hold := make(chan struct{})
	held := make(chan struct{}, 1)
	srv, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tunneltest.DBPeer{Hold: hold, Held: held})
	_ = c.OpenControl(t)
	testsupport.Await(t, "the peer to hold the first transfer", held)

	for range 3 {
		srv.Hub.OfferDB(s.AgentID)
	}
	close(hold)
	awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
	if n := c.DBStreams.Load(); n != 1 {
		t.Errorf("the agent was opened %d DB streams, want 1", n)
	}
}

// A code in the view always passes dbwire.ValidCode: a stream cut half way is truncated
// and a code the agent invented is an install_failed, as dbwire.ValidCode says (B-WR-01).
func TestDBSyncCodesStayInTheSet(t *testing.T) {
	t.Parallel()
	blob := bigBlob(t, 1<<20)
	for _, tc := range []struct {
		name string
		peer tunneltest.DBPeer
		want string
	}{
		{"the stream is cut half way, with no db_cancel", tunneltest.DBPeer{CutAfter: 1}, dbwire.ErrTruncated},
		{"the agent's db_err carries a code of its own", tunneltest.DBPeer{Have: func(dbwire.Offer) any { return dbwire.Err{Code: "weird"} }}, dbwire.ErrInstallFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := newFakeDBSource()
			src.add(blob, blob.Schema)
			_, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(blob.Schema), tc.peer)
			_ = c.OpenControl(t)
			a := awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateRetrying })
			if a.ErrorCode != tc.want || !dbwire.ValidCode(a.ErrorCode) {
				t.Errorf("the view holds code %q, want %q, a code of the set", a.ErrorCode, tc.want)
			}
		})
	}
}
