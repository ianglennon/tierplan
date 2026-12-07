// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package tunneltest is the server end of the agent tunnel, in process, for
// tests: a real tunnel.Hub behind a TLS test server, a real migrated store, the
// real agents.Service and a recording Observer, plus a scriptable agent that
// performs enrolment and hello with a knob for everything a handshake can get
// wrong. Tests of the tunnel, of revocation and of identity checks all use it, so
// they exercise the same code that production runs.
package tunneltest

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/authn"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// Clock is a clock a test can move. It is the server's clock: certificates are
// issued and verified against it, and the hub's timers read it.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock returns a clock set to t.
func NewClock(t time.Time) *Clock { return &Clock{t: t} }

// Now is the current time of the clock.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// Options configure Start. The zero value is a working server.
type Options struct {
	// Clock is the server's clock. Nil means a clock that starts at the real time
	// and is moved only by the test.
	Clock *Clock
	// Wrap lets a test put middleware around the hub's handler.
	Wrap func(http.Handler) http.Handler
	// Configure runs on the hub before it serves, after the defaults a test
	// server gets (the agents service records last-seen), so it may override them.
	Configure func(*tunnel.Hub) *tunnel.Hub
	// Server replaces the http.Server the hub is served by, for a test of how the
	// real server settings treat a tunnel. It is given the hub's handler.
	Server func(http.Handler) *http.Server
	// AuditRefusals records every refused handshake as agent.enrol_refused with the
	// real audit writer, unthrottled, so a test can read the reason from the
	// database. Off by default, so tests that count audit rows are unaffected.
	AuditRefusals bool
	// Store is an already migrated store to use instead of a new one, for a test
	// that runs other services over the same database (the environment registry
	// reads the agent rows the agents service writes). Its data directory is the
	// one the master key is kept in.
	Store *store.Store
	// Observer is told about every session after the hub's own recorder has been
	// told, in the same order. Events still records them, so a test can wait on
	// Events.WaitLen to know the Observer has run.
	Observer tunnel.Observer
	// Notifier is told what the hub's Notifier is told: connections, disconnections
	// and refused handshakes.
	Notifier tunnel.Notifier
	// Verifier wraps the real agents service as the hub's Verifier, so a test can
	// hold a handshake between its verification and the registration of the session.
	// The wrapper must pass StillActive through.
	Verifier func(real tunnel.Verifier) tunnel.Verifier
	// Log is where the hub logs, so a test can read what it wrote. Nil discards it.
	Log *slog.Logger
}

// Server is a running in-process TierPlan tunnel endpoint.
type Server struct {
	// Hub is the real hub. HTTP is the TLS test server in front of it.
	Hub  *tunnel.Hub
	HTTP *httptest.Server
	// Store is the real, migrated store the agents service uses.
	Store *store.Store
	// Svc is the real agents service, the hub's Verifier.
	Svc *agents.Service
	// Events records the session lifecycle the hub reports.
	Events *Recorder
	// Clock is the server's clock.
	Clock *Clock
	// Vault is the master key holder the service seals CA keys with. Its key file
	// is in DataDir.
	Vault *vault.Vault
	// DataDir is the directory that holds the database, its WAL and the key file.
	DataDir string
}

// Recorder is an Observer that records every lifecycle call in order.
type Recorder struct {
	mu       sync.Mutex
	events   []string
	sessions []*tunnel.Session
	// changed is closed, and replaced, on every recorded event, so every waiter
	// wakes on every event. It is guarded by mu.
	changed chan struct{}
	// next is the Observer the recorder forwards to, or nil.
	next tunnel.Observer
}

func newRecorder(next tunnel.Observer) *Recorder {
	return &Recorder{changed: make(chan struct{}), next: next}
}

// note wakes every waiter. The caller holds mu.
func (r *Recorder) note() {
	close(r.changed)
	r.changed = make(chan struct{})
}

// Connected implements tunnel.Observer.
func (r *Recorder) Connected(s *tunnel.Session) {
	// The Observer runs first: a test that waits for the log entry then knows the
	// Observer has finished.
	if r.next != nil {
		r.next.Connected(s)
	}
	r.mu.Lock()
	r.events = append(r.events, "connected:"+s.AgentID)
	r.sessions = append(r.sessions, s)
	r.note()
	r.mu.Unlock()
}

// Disconnected implements tunnel.Observer.
func (r *Recorder) Disconnected(s *tunnel.Session, code string) {
	if r.next != nil {
		r.next.Disconnected(s, code)
	}
	r.mu.Lock()
	r.events = append(r.events, "disconnected:"+s.AgentID+":"+code)
	r.note()
	r.mu.Unlock()
}

// Log is the lifecycle so far, as "connected:<agent>" and
// "disconnected:<agent>:<code>".
func (r *Recorder) Log() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// Sessions are the sessions reported connected, oldest first.
func (r *Recorder) Sessions() []*tunnel.Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*tunnel.Session(nil), r.sessions...)
}

// WaitLen waits until the log has at least n entries and returns it. It wakes on
// every lifecycle event; there is no polling.
func (r *Recorder) WaitLen(t testing.TB, n int) []string {
	t.Helper()
	ctx := testsupport.Context(t)
	for {
		// The channel is read together with the log, so an event recorded after
		// the check closes the channel this loop then waits on.
		r.mu.Lock()
		changed := r.changed
		l := append([]string(nil), r.events...)
		r.mu.Unlock()
		if len(l) >= n {
			return l
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("tunneltest: timed out after %v waiting for %d lifecycle events, have %v", testsupport.Deadline, n, l)
		}
	}
}

// Await waits until cond is true of the lifecycle log and of the sessions
// reported connected, and returns the log it was true of. It evaluates cond now
// and after every lifecycle event, and never polls; what names the condition in
// the failure text.
func (r *Recorder) Await(t testing.TB, what string, cond func(log []string, sessions []*tunnel.Session) bool) []string {
	t.Helper()
	ctx := testsupport.Context(t)
	for {
		r.mu.Lock()
		changed := r.changed
		l := append([]string(nil), r.events...)
		ss := append([]*tunnel.Session(nil), r.sessions...)
		r.mu.Unlock()
		if cond(l, ss) {
			return l
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("tunneltest: timed out after %v waiting for %s, have %v", testsupport.Deadline, what, l)
		}
	}
}

// Start serves a hub over TLS with a real store and agents service. Everything is
// shut down when the test ends.
func Start(t *testing.T, opts Options) *Server {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	clock := opts.Clock
	if clock == nil {
		clock = NewClock(time.Now())
	}
	st := opts.Store
	if st == nil {
		st = storetest.New(t)
	}
	// The master key sits in the data directory next to the database, as it does in
	// production, so a test can search the whole directory for secrets and exempt
	// only the key file.
	dataDir := filepath.Dir(st.Path)
	vlt, err := vault.LoadOrCreate("", dataDir, log)
	if err != nil {
		t.Fatalf("tunneltest: vault: %v", err)
	}
	aud := audit.NewWriter(st, vlt, log, clock.Now)
	svc := agents.NewService(st, vlt, aud, clock.Now)
	rec := newRecorder(opts.Observer)

	ts := httptest.NewUnstartedServer(nil)
	addr := ts.Listener.Addr().String()
	var verifier tunnel.Verifier = svc
	if opts.Verifier != nil {
		verifier = opts.Verifier(svc)
	}
	hubLog := log
	if opts.Log != nil {
		hubLog = opts.Log
	}
	hub := tunnel.NewHub(verifier, rec, hubLog, clock.Now).WithPublicURL(func() string { return "https://" + addr }).WithLastSeen(svc)
	// A stall of the whole test process on a loaded CI runner must not read as a
	// dead agent; the tests of the offline window use the fake clock, not these.
	hub = hub.WithMuxTimeouts(time.Minute, time.Minute)
	if opts.Notifier != nil {
		hub = hub.WithNotifier(opts.Notifier)
	}
	if opts.AuditRefusals {
		hub = hub.WithRefusalAudit(aud)
	}
	if opts.Configure != nil {
		hub = opts.Configure(hub)
	}
	// A revoke closes the agent's live session through the hub, as in production.
	svc.WithKicker(hub)
	// An enrolment never retires a host's earlier agent while it is connected, as in
	// production.
	svc.WithLive(hub)
	h := hub.Handler()
	if opts.Wrap != nil {
		h = opts.Wrap(h)
	}
	if opts.Server != nil {
		ts.Config = opts.Server(h)
	} else {
		ts.Config.Handler = h
	}
	ts.StartTLS()
	t.Cleanup(func() {
		hub.Close()
		ts.CloseClientConnections()
		ts.Close()
	})
	return &Server{Hub: hub, HTTP: ts, Store: st, Svc: svc, Events: rec, Clock: clock, Vault: vlt, DataDir: dataDir}
}

// URL is the address an agent dials.
func (s *Server) URL() string {
	return "ws" + strings.TrimPrefix(s.HTTP.URL, "http") + "/agent/connect"
}

// Audience is the host:port the agent must address its handshake to.
func (s *Server) Audience() string { return s.HTTP.Listener.Addr().String() }

// Environment is an agent environment with its join token.
type Environment struct {
	ID, Token string
}

// NewEnvironment creates an agent environment and its first join token.
func (s *Server) NewEnvironment(t testing.TB, name string) Environment {
	t.Helper()
	c, err := s.Svc.CreateEnvironment(context.Background(), audit.SystemCLI, name, "203.0.113.9", "tunneltest")
	if err != nil {
		t.Fatalf("tunneltest: create environment: %v", err)
	}
	return Environment{ID: c.EnvID, Token: c.JoinToken}
}

// Exec runs a statement on the store's writer, to put a test in a state the
// service would not reach on its own (a revoked agent, a changed key).
func (s *Server) Exec(t testing.TB, query string, args ...any) {
	t.Helper()
	if _, err := s.Store.Write.Exec(query, args...); err != nil {
		t.Fatalf("tunneltest: %s: %v", query, err)
	}
}

// Identity is what an enrolled agent holds: the IDs, the key and the certificate,
// and the facts it was last welcomed with.
type Identity struct {
	AgentID, EnvID string
	Key            ed25519.PrivateKey
	Cert           []byte
	// Facts are the facts the agent reported in its last welcomed handshake. A hello
	// that sets no Facts of its own reports these again, as a real agent on the same
	// host does: a swarm agent's hello names the node it enrolled from, so the hello
	// node check (D-08a) does not read a plain reconnect as the node leaving the swarm.
	Facts *wire.Facts
}

// Public is the public key of the identity's private key.
func (i Identity) Public() ed25519.PublicKey { return ed25519.PublicKey(i.Key[ed25519.SeedSize:]) }

// Agent describes one handshake the test agent makes. The zero value enrols with
// Token. Every field is a way to make the handshake wrong.
type Agent struct {
	// Mode is wire.ModeEnrol or wire.ModeHello. Empty means enrol, or hello when
	// Identity is set.
	Mode string
	// Token is the join token to enrol with.
	Token string
	// Identity is the identity to say hello with.
	Identity *Identity
	// Aud is the audience sent and signed. Empty means the server's address.
	Aud string
	// SignedAud, when set, is signed instead of Aud, so the signature is for
	// another audience than the one sent.
	SignedAud string
	// SigningKey signs the transcript instead of the identity's key.
	SigningKey ed25519.PrivateKey
	// Cert is presented instead of the identity's certificate.
	Cert []byte
	// Proto is the protocol version sent. Zero means wire.ProtoVersion.
	Proto int
	// Facts are the facts reported. Nil means the Identity's facts on a hello, and
	// otherwise a reachable standalone engine whose ID is the environment's: see
	// defaultHost.
	Facts *wire.Facts
	// NoMux leaves the WebSocket unwrapped after the welcome, so a test can read
	// the server's close frame itself.
	NoMux bool
	// Version is the agent version sent. Empty means "0.2.0".
	Version string
	// ClockSkew is how far the agent's clock is ahead of the server's, in the ts
	// it sends. Negative is behind.
	ClockSkew time.Duration
	// EKM replaces the TLS exporter value sent and signed. NoEKM sends none.
	EKM   []byte
	NoEKM bool
	// HostNet is the hostNet fact reported in the handshake ("", wire.HostNetOK or
	// wire.HostNetUnmounted). It overrides Facts.HostNet when set.
	HostNet string
	// HostRoutes are the routes AnswerHostNet writes on a host-net stream.
	HostRoutes []wire.HostRoute
	// Scan is the scan fact reported in the handshake. It overrides Facts.Scan when
	// set; nil leaves an agent that reports no scan capability, as one older than
	// Phase 30 does.
	Scan *wire.ScanFacts
	// LongLived keeps the connection open until the test ends. By default the connection lives for the minute a
	// handshake is given, which is all a test of the tunnel itself needs; a test that holds an agent for a whole
	// swarm operation sets it.
	LongLived bool
	// MuxConfig, when set, changes the agent's yamux configuration after this package
	// has set its own defaults (a one-minute write timeout, no logging), so it has the
	// last word. Nil keeps today's behaviour. The SC6 throttled-link harness sets the
	// agent's production keepalive and write timeout through it.
	MuxConfig func(*yamux.Config)
}

// Conn is a connection after the handshake.
type Conn struct {
	WS      *websocket.Conn
	Welcome *wire.Welcome
	Refuse  *wire.Refuse
	// Mux is the agent's end of the tunnel: the agent is the yamux server, and the
	// hub opens a stream for every Docker call.
	Mux *yamux.Session
	// Identity is what this connection enrolled with or said hello with.
	Identity Identity
	// Err is the error that ended the exchange when the server closed the
	// connection instead of answering.
	Err error

	// Streams counts every stream the server has opened to this agent and an
	// acceptor of this connection has accepted, whatever its kind.
	Streams atomic.Int32
	// HostNetStreams counts the streams among them that began with
	// wire.StreamKindHostNet.
	HostNetStreams atomic.Int32
	// ScanStreams counts the streams among them that began with
	// wire.StreamKindScan.
	ScanStreams atomic.Int32
	// ScanInventoryChunks counts the inventory chunks AnswerScanWith has received
	// from the hub on rematch requests.
	ScanInventoryChunks atomic.Int32
	// DBStreams counts the streams among them that began with wire.StreamKindDB, and
	// DBChunks and DBBytes the chunks and payload bytes AnswerDB received on them.
	DBStreams atomic.Int32
	DBChunks  atomic.Int32
	DBBytes   atomic.Int64
	// DBActive is how many DB streams AnswerDB has open on this connection, from the
	// offer to the end of the blob, and DBActiveMax the most it has had at once.
	DBActive    atomic.Int32
	DBActiveMax atomic.Int32
	// DBCancels receives the reason of each db_cancel the hub sent on a DB stream (a
	// buffer of 8 that drops what does not fit).
	DBCancels chan string

	ctx        context.Context
	hostRoutes []wire.HostRoute
	// hostNetOK is true when the agent said it can read its host's routes.
	hostNetOK bool
}

// Dial runs the agent side of the handshake. It returns after the welcome or the
// refusal. A connection that welcomed has a Mux, and Identity carries the
// certificate the welcome issued when the agent enrolled.
func (s *Server) Dial(t testing.TB, a Agent) *Conn {
	t.Helper()
	return s.Begin(t, a).Finish()
}

// Pending is a connection the server has accepted and challenged, whose agent has
// not answered yet. A test uses it to hold one handshake while another runs.
type Pending struct {
	s    *Server
	t    testing.TB
	a    Agent
	ws   *websocket.Conn
	resp *http.Response
	ch   wire.Challenge
	ctx  context.Context
}

// Begin dials, and returns once the server has accepted the connection and sent
// its challenge. The server numbers the connections in the order it accepts them,
// so a test that begins two handshakes one after the other has said which is the
// older. Finish answers the challenge.
func (s *Server) Begin(t testing.TB, a Agent) *Pending {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	if a.LongLived {
		cancel()
		ctx, cancel = context.WithCancel(context.Background())
	}
	t.Cleanup(cancel)

	ws, resp, err := websocket.Dial(ctx, s.URL(), &websocket.DialOptions{ //nolint:bodyclose // a WebSocket upgrade response has no body to close
		HTTPClient: s.HTTP.Client(), Subprotocols: []string{wire.Subprotocol},
	})
	if err != nil {
		t.Fatalf("tunneltest: dial: %v", err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })

	_, data, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("tunneltest: read the challenge: %v", err)
	}
	var ch wire.Challenge
	if err := json.Unmarshal(data, &ch); err != nil || ch.T != wire.TypeChallenge {
		t.Fatalf("tunneltest: challenge = %s, %v", data, err)
	}
	return &Pending{s: s, t: t, a: a, ws: ws, resp: resp, ch: ch, ctx: ctx}
}

// AwaitServerClose blocks until the server has closed the connection, as it does
// when the challenge is not answered in time, and returns the error the close
// reads as. It fails the test if the server has not closed by the shared
// deadline. The agent has said nothing, so the only thing the server can send is
// its close. The close is consumed: Finish cannot follow, because the connection
// is gone.
func (p *Pending) AwaitServerClose() error {
	p.t.Helper()
	ctx := testsupport.Context(p.t)
	for {
		if _, _, err := p.ws.Read(ctx); err != nil {
			if ctx.Err() != nil {
				p.t.Fatalf("tunneltest: the server did not close the connection within %v", testsupport.Deadline)
			}
			return err
		}
	}
}

// Finish sends the agent's side of the handshake and returns after the welcome or
// the refusal, as Dial does.
func (p *Pending) Finish() *Conn {
	s, t, a, ws, resp, ch, ctx := p.s, p.t, p.a, p.ws, p.resp, p.ch, p.ctx
	t.Helper()
	c := &Conn{WS: ws, ctx: ctx, DBCancels: make(chan string, 8), hostRoutes: a.HostRoutes, hostNetOK: a.HostNet == wire.HostNetOK || (a.Facts != nil && a.Facts.HostNet == wire.HostNetOK)}
	var data []byte
	var err error

	mode := a.Mode
	if mode == "" {
		mode = wire.ModeEnrol
		if a.Identity != nil {
			mode = wire.ModeHello
		}
	}
	aud := a.Aud
	if aud == "" {
		aud = s.Audience()
	}
	signedAud := a.SignedAud
	if signedAud == "" {
		signedAud = aud
	}
	proto := a.Proto
	if proto == 0 {
		proto = wire.ProtoVersion
	}
	// A host that says nothing about itself is one standalone host per environment:
	// every default agent that enrols with the same token is that host again, which
	// is how a test enrols several agents into one environment, and two
	// environments never share one (an engine ID belongs to one environment).
	facts := wire.Facts{EngineID: "ENG:" + defaultHost(a), Hostname: "test-host", EngineReachable: true}
	switch {
	case a.Facts != nil:
		facts = cloneFacts(*a.Facts)
	case a.Identity != nil && a.Identity.Facts != nil:
		facts = cloneFacts(*a.Identity.Facts)
	}
	if a.HostNet != "" {
		facts.HostNet = a.HostNet
	}
	if a.Scan != nil {
		sc := *a.Scan
		facts.Scan = &sc
	}

	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	ekm := authn.EKM(resp.TLS)
	switch {
	case a.NoEKM:
		ekm = nil
	case a.EKM != nil:
		ekm = a.EKM
	}
	version := a.Version
	if version == "" {
		version = "0.2.0"
	}
	auth := wire.Auth{
		T: wire.TypeAuth, Mode: mode, Proto: proto, AgentVersion: version, Aud: aud, Nonce: nonce,
		TS: s.Clock.Now().Add(a.ClockSkew).UnixMilli(), EKM: ekm, Facts: facts,
	}
	var signer ed25519.PrivateKey
	var signed []byte
	if mode == wire.ModeHello {
		id := a.Identity
		if id == nil {
			t.Fatal("tunneltest: hello needs an Identity")
		}
		c.Identity = *id
		cert := id.Cert
		if a.Cert != nil {
			cert = a.Cert
		}
		auth.AgentID, auth.Cert = id.AgentID, cert
		signer, signed = id.Key, cert
	} else {
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		auth.Pub, auth.Token = pub, a.Token
		signer, signed = priv, pub
		c.Identity.Key = priv
	}
	if a.SigningKey != nil {
		signer = a.SigningKey
	}
	auth.Sig = authn.Sign(signer, authn.Transcript(mode, proto, ch.Nonce, nonce, signedAud, signed, ekm))
	b, _ := json.Marshal(auth)
	if err := ws.Write(ctx, websocket.MessageText, b); err != nil {
		// An agent that answers after the server has given up on it finds the
		// connection gone; that is an outcome (Err set, no welcome), not a fault of
		// the test.
		c.Err = err
		return c
	}

	_, data, err = ws.Read(ctx)
	if err != nil {
		c.Err = err
		return c
	}
	var head struct{ T string }
	_ = json.Unmarshal(data, &head)
	switch head.T {
	case wire.TypeWelcome:
		var w wire.Welcome
		_ = json.Unmarshal(data, &w)
		c.Welcome = &w
		c.Identity.AgentID, c.Identity.EnvID = w.AgentID, w.EnvID
		welcomed := cloneFacts(facts)
		c.Identity.Facts = &welcomed
		if mode == wire.ModeEnrol {
			c.Identity.Cert = w.Cert
		}
		if a.NoMux {
			break
		}
		cfg := yamux.DefaultConfig()
		cfg.LogOutput = io.Discard
		cfg.ConnectionWriteTimeout = time.Minute // see WithMuxTimeouts in Start
		if a.MuxConfig != nil {
			a.MuxConfig(cfg)
		}
		mux, err := yamux.Server(websocket.NetConn(ctx, ws, websocket.MessageBinary), cfg)
		if err != nil {
			t.Fatalf("tunneltest: start the multiplexer: %v", err)
		}
		t.Cleanup(func() { _ = mux.Close() })
		c.Mux = mux
	case wire.TypeRefuse:
		var r wire.Refuse
		_ = json.Unmarshal(data, &r)
		c.Refuse = &r
	default:
		t.Fatalf("tunneltest: unexpected answer %s", data)
	}
	return c
}

// cloneFacts copies f deeply enough that the copy shares nothing a test may
// change: the swarm facts and their manager list.
func cloneFacts(f wire.Facts) wire.Facts {
	if f.Swarm != nil {
		sw := *f.Swarm
		sw.ManagerIDs = slices.Clone(sw.ManagerIDs)
		f.Swarm = &sw
	}
	if f.Scan != nil {
		sc := *f.Scan
		f.Scan = &sc
	}
	return f
}

// Enrol enrols a new agent in env and returns its connection.
func (s *Server) Enrol(t testing.TB, env Environment) *Conn {
	t.Helper()
	c := s.Dial(t, Agent{Token: env.Token})
	if c.Welcome == nil {
		t.Fatalf("tunneltest: enrol was refused: %+v (err %v)", c.Refuse, c.Err)
	}
	return c
}

// Hello says hello with an identity, reporting the facts it was last welcomed with.
func (s *Server) Hello(t testing.TB, id Identity) *Conn {
	t.Helper()
	return s.Dial(t, Agent{Identity: &id})
}

// OpenControl opens the control stream: a stream from the agent whose first byte
// is wire.StreamKindControl. Lines written to it are the agent's messages.
func (c *Conn) OpenControl(t testing.TB) io.ReadWriteCloser {
	t.Helper()
	if c.Mux == nil {
		t.Fatal("tunneltest: no multiplexer on this connection")
	}
	st, err := c.Mux.OpenStream()
	if err != nil {
		t.Fatalf("tunneltest: open the control stream: %v", err)
	}
	if _, err := st.Write([]byte{wire.StreamKindControl}); err != nil {
		t.Fatalf("tunneltest: write the control stream kind: %v", err)
	}
	return st
}

// SendHeartbeat writes one heartbeat line to the control stream.
func SendHeartbeat(t testing.TB, control io.Writer, engineReachable bool, clockMs int64) {
	t.Helper()
	b, _ := json.Marshal(wire.Heartbeat{T: wire.TypeHeartbeat, EngineReachable: engineReachable, ClockMs: clockMs})
	if _, err := control.Write(append(b, '\n')); err != nil {
		t.Fatalf("tunneltest: send a heartbeat: %v", err)
	}
}

// AnswerDocker serves the Docker streams the hub opens on this connection: for
// each it reads the kind byte and one HTTP request and answers it with status
// and body. It runs until the connection ends. A stream of another kind is closed.
func (c *Conn) AnswerDocker(t testing.TB, status int, body string) {
	t.Helper()
	if c.Mux == nil {
		t.Fatal("tunneltest: no multiplexer on this connection")
	}
	go func() {
		for {
			st, err := c.Mux.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = st.Close() }()
				br := bufio.NewReader(st)
				kind, err := br.ReadByte()
				if err != nil || kind != wire.StreamKindDockerHTTP {
					return
				}
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				_ = req.Body.Close()
				_, _ = fmt.Fprintf(st, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s",
					status, http.StatusText(status), len(body), body)
			}()
		}
	}()
}

// AnswerHostNet serves the streams the hub opens on this connection like an agent
// that can read its host's routes: a stream that begins with wire.StreamKindHostNet
// is answered with one wire.HostNetDoc holding the Agent's HostRoutes and closed;
// a stream of any other kind is closed with nothing written, as a real agent does.
// Streams and HostNetStreams count what arrived. It runs until the connection ends.
func (c *Conn) AnswerHostNet(t testing.TB) {
	t.Helper()
	if c.Mux == nil {
		t.Fatal("tunneltest: no multiplexer on this connection")
	}
	go func() {
		for {
			st, err := c.Mux.Accept()
			if err != nil {
				return
			}
			c.Streams.Add(1)
			go func() {
				defer func() { _ = st.Close() }()
				var kind [1]byte
				if _, err := io.ReadFull(st, kind[:]); err != nil || kind[0] != wire.StreamKindHostNet {
					return
				}
				c.HostNetStreams.Add(1)
				doc := wire.HostNetDoc{V: 1, Routes: c.hostRoutes}
				if doc.Routes == nil {
					doc.Routes = []wire.HostRoute{}
				}
				_ = json.NewEncoder(st).Encode(doc)
			}()
		}
	}()
}

// RawFrame is a value AnswerScan writes to the stream as it is, with no length
// header added, so a test can send the agent's side of a hostile frame.
type RawFrame []byte

// Wait is a value AnswerScan blocks on, in the position it is returned, until the
// channel is closed or the connection ends. It keeps a stream open and silent so a
// test can end a wait by deadline or by cancel.
type Wait <-chan struct{}

// ScanPeer is how a fake agent answers the scan streams of one connection.
type ScanPeer struct {
	// OnRequest is handed each scan_request, with the inventory bytes a rematch
	// request carried (nil for any other request), and the values it returns are
	// written in order: a RawFrame as it is, a Wait by blocking, anything else with
	// scanwire.WriteFrame, so a scanwire.ScanInventoryChunk and a
	// scanwire.ScanInventoryEnd go out as frames like any other value. Nil answers
	// nothing and closes the stream.
	OnRequest func(req scanwire.ScanRequest, inventory []byte) []any
	// OnOff is handed each scan_off, and its result is written with the type and ID
	// filled in when empty. Nil answers nothing and closes the stream.
	OnOff func(scanwire.ScanOff) scanwire.ScanOffResult
}

// scanPeerOf adapts the two handlers of AnswerScan to a ScanPeer.
func scanPeerOf(onRequest func(scanwire.ScanRequest) []any, onOff func(scanwire.ScanOff) scanwire.ScanOffResult) ScanPeer {
	p := ScanPeer{OnOff: onOff}
	if onRequest != nil {
		p.OnRequest = func(req scanwire.ScanRequest, _ []byte) []any { return onRequest(req) }
	}
	return p
}

// AnswerScan serves the streams the hub opens on this connection like an agent that
// scans. A stream that begins with wire.StreamKindScan is read for one frame. A
// scan_request is handed to onRequest, and each value it returns is written in
// order: a RawFrame as it is, a Wait by blocking, anything else with
// scanwire.WriteFrame; then the stream is closed. A scan_off is handed to onOff and
// its result written (its type and ID filled in when empty). A stream of any other
// kind is closed with nothing written, as a real agent does. Streams and ScanStreams
// count what arrived. A nil handler answers nothing and closes the stream. It runs
// until the connection ends.
func (c *Conn) AnswerScan(t testing.TB, onRequest func(scanwire.ScanRequest) []any, onOff func(scanwire.ScanOff) scanwire.ScanOffResult) {
	t.Helper()
	c.AnswerScanWith(t, scanPeerOf(onRequest, onOff))
}

// AnswerScanWith is AnswerScan for a fake agent that also receives a rematch
// inventory: after a scan_request with mode rematch and an inventory size above
// zero it reads the chunks and the end frame the hub sends, checks their order,
// sizes and SHA-256 with t.Errorf, and hands the bytes to p.OnRequest.
func (c *Conn) AnswerScanWith(t testing.TB, p ScanPeer) {
	t.Helper()
	if c.Mux == nil {
		t.Fatal("tunneltest: no multiplexer on this connection")
	}
	go func() {
		for {
			st, err := c.Mux.Accept()
			if err != nil {
				return
			}
			c.Streams.Add(1)
			go c.serveScan(t, st, p)
		}
	}()
}

// serveScan answers one stream of AnswerScanWith.
func (c *Conn) serveScan(t testing.TB, st net.Conn, p ScanPeer) {
	defer func() { _ = st.Close() }()
	var kind [1]byte
	if _, err := io.ReadFull(st, kind[:]); err != nil || kind[0] != wire.StreamKindScan {
		return
	}
	c.serveScanBody(t, st, p)
}

// serveScanBody answers a scan stream whose kind byte has been read.
func (c *Conn) serveScanBody(t testing.TB, st net.Conn, p ScanPeer) {
	c.ScanStreams.Add(1)
	body, err := scanwire.ReadFrame(st, scanwire.MaxRequestFrameBytes)
	if err != nil {
		return
	}
	typ, err := scanwire.Peek(body)
	if err != nil {
		return
	}
	switch typ {
	case scanwire.TypeScanRequest:
		var req scanwire.ScanRequest
		if p.OnRequest == nil || json.Unmarshal(body, &req) != nil {
			return
		}
		var inv []byte
		if req.Mode == scanwire.ModeRematch && req.InventorySize > 0 {
			var ok bool
			if inv, ok = c.readRematchInventory(t, st, req); !ok {
				return
			}
		}
		for _, f := range p.OnRequest(req, inv) {
			switch v := f.(type) {
			case RawFrame:
				if _, err := st.Write(v); err != nil {
					return
				}
			case Wait:
				select {
				case <-v:
				case <-c.ctx.Done():
					return
				}
			default:
				if err := scanwire.WriteFrame(st, v); err != nil {
					return
				}
			}
		}
	case scanwire.TypeScanOff:
		var off scanwire.ScanOff
		if p.OnOff == nil || json.Unmarshal(body, &off) != nil {
			return
		}
		res := p.OnOff(off)
		if res.T == "" {
			res.T = scanwire.TypeScanOffResult
		}
		if res.ID == "" {
			res.ID = off.ID
		}
		_ = scanwire.WriteFrame(st, res)
	}
}

// readRematchInventory reads the chunks and the end frame that follow a rematch
// request, each frame under scanwire.MaxRequestFrameBytes as a real agent reads
// them, and reports a break of the order, a size or the SHA-256 with t.Errorf. ok is
// false when the inventory did not arrive whole.
func (c *Conn) readRematchInventory(t testing.TB, st net.Conn, req scanwire.ScanRequest) (inv []byte, ok bool) {
	for next := 0; ; {
		body, err := scanwire.ReadFrame(st, scanwire.MaxRequestFrameBytes)
		if err != nil {
			t.Errorf("tunneltest: a rematch inventory frame is over %d bytes or cut short: %v", scanwire.MaxRequestFrameBytes, err)
			return nil, false
		}
		typ, err := scanwire.Peek(body)
		if err != nil {
			t.Errorf("tunneltest: a rematch inventory frame has no type: %v", err)
			return nil, false
		}
		switch typ {
		case scanwire.TypeScanInventoryChunk:
			var ck scanwire.ScanInventoryChunk
			if err := json.Unmarshal(body, &ck); err != nil {
				t.Errorf("tunneltest: a rematch inventory chunk is not valid: %v", err)
				return nil, false
			}
			if ck.JobID != req.JobID {
				t.Errorf("tunneltest: an inventory chunk names job %q, want %q", ck.JobID, req.JobID)
				return nil, false
			}
			if ck.Seq != next {
				t.Errorf("tunneltest: inventory chunk seq = %d, want %d", ck.Seq, next)
				return nil, false
			}
			next++
			if len(ck.Data) == 0 || len(ck.Data) > scanwire.MaxInventoryChunkToAgent {
				t.Errorf("tunneltest: an inventory chunk carries %d bytes, want 1 to %d", len(ck.Data), scanwire.MaxInventoryChunkToAgent)
				return nil, false
			}
			inv = append(inv, ck.Data...)
			c.ScanInventoryChunks.Add(1)
		case scanwire.TypeScanInventoryEnd:
			var end scanwire.ScanInventoryEnd
			if err := json.Unmarshal(body, &end); err != nil {
				t.Errorf("tunneltest: the rematch inventory end frame is not valid: %v", err)
				return nil, false
			}
			sum := sha256.Sum256(inv)
			if end.JobID != req.JobID || end.Size != int64(len(inv)) || end.Size != req.InventorySize || end.SHA256 != hex.EncodeToString(sum[:]) {
				t.Errorf("tunneltest: the rematch inventory end frame %+v does not match the %d bytes read (announced %d)", end, len(inv), req.InventorySize)
				return nil, false
			}
			return inv, true
		default:
			t.Errorf("tunneltest: unexpected frame type %q in a rematch inventory", typ)
			return nil, false
		}
	}
}

// ProxyDocker serves the Docker streams the hub opens on this connection by
// piping each to the unix socket at socketPath, a fake daemon's for instance, so
// the real client, probe and snapshot run through the real tunnel. It runs until
// the connection ends. A stream of another kind is closed.
func (c *Conn) ProxyDocker(t testing.TB, socketPath string) {
	t.Helper()
	if c.Mux == nil {
		t.Fatal("tunneltest: no multiplexer on this connection")
	}
	go func() {
		for {
			st, err := c.Mux.Accept()
			if err != nil {
				return
			}
			go c.serveProxied(st, socketPath)
		}
	}()
}

// serveProxied answers one stream of ProxyDocker: a Docker stream is piped to the daemon, and
// when the agent was dialed with HostNet ok a host-net stream is answered with its HostRoutes
// as AnswerHostNet does. Anything else is closed with nothing written.
func (c *Conn) serveProxied(st net.Conn, socketPath string) {
	var kind [1]byte
	if _, err := io.ReadFull(st, kind[:]); err != nil {
		_ = st.Close()
		return
	}
	if kind[0] == wire.StreamKindHostNet && c.hostNetOK {
		defer func() { _ = st.Close() }()
		c.HostNetStreams.Add(1)
		doc := wire.HostNetDoc{V: 1, Routes: c.hostRoutes}
		if doc.Routes == nil {
			doc.Routes = []wire.HostRoute{}
		}
		_ = json.NewEncoder(st).Encode(doc)
		return
	}
	pipeDocker(st, kind[0], socketPath)
}

// pipeDocker copies one Docker stream, whose kind byte has been read, to and from the daemon
// until either side ends.
func pipeDocker(st net.Conn, kind byte, socketPath string) {
	defer func() { _ = st.Close() }()
	if kind != wire.StreamKindDockerHTTP {
		return
	}
	up, err := net.Dial("unix", socketPath)
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, st); done <- struct{}{} }()
	go func() { _, _ = io.Copy(st, up); done <- struct{}{} }()
	<-done // whichever side ends first ends the exchange; the deferred closes release the other copy
}

// ForeignCert issues a client certificate shaped like TierPlan's (CN the agent ID,
// OU the environment ID, client authentication) from a CA the server has never
// heard of. With envID of a real environment it is a certificate "signed by
// another environment's CA"; with an unknown one it names an environment that
// does not exist.
func ForeignCert(t testing.TB, envID, agentID string, pub ed25519.PublicKey, now time.Time) []byte {
	t.Helper()
	caPub, caPriv, _ := ed25519.GenerateKey(rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "foreign CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caPub, caPriv)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: agentID, OrganizationalUnit: []string{envID}},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(30 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, pub, caPriv)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// NewKey returns a fresh Ed25519 key pair.
func NewKey(t testing.TB) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 0, 2*n)
	for _, c := range b {
		out = append(out, hexdigits[c>>4], hexdigits[c&0xf])
	}
	return string(out)
}

// defaultHost is the part of the default engine ID that makes it the environment's
// own: the environment ID inside the join token or, for a hello, in the identity.
// A token that does not parse gets a random one.
func defaultHost(a Agent) string {
	if a.Identity != nil && a.Identity.EnvID != "" {
		return a.Identity.EnvID
	}
	if envID, _, ok := agents.ParseToken(a.Token); ok {
		return envID
	}
	return randomHex(4)
}

// DBPeer is how a fake agent answers the DB stream (AnswerDB). A zero DBPeer holds no
// DB, takes every byte and installs it.
type DBPeer struct {
	// Have answers the offer: a dbwire.Have or a dbwire.Err (its T is filled in when
	// empty). Nil answers a Have that holds nothing. A Have with a build at or after
	// the offer's ends the stream with nothing more read, as a real agent does; one
	// with a Partial makes the peer expect the first chunk at the Partial's offset.
	Have func(dbwire.Offer) any
	// Installed answers the end of the blob, given the offer and the bytes received
	// (those after the Partial's offset on a resume). Nil installs: a Have for the
	// offered build, with no error.
	Installed func(offer dbwire.Offer, blob []byte) dbwire.Installed
	// CancelAfter, when above 0, makes the peer send db_cancel and close once it has
	// received that many payload bytes.
	CancelAfter int64
	// DropAfter, when above 0, makes the peer drop the whole connection (the agent's
	// end of the tunnel) once it has received that many payload bytes, as an agent
	// that loses its network does.
	DropAfter int64
	// CutAfter, when above 0, makes the peer close the stream, with no db_cancel, once
	// it has received that many payload bytes.
	CutAfter int64
	// Hold, when set, makes the peer block after it has read the offer, before it
	// answers, until the test closes the channel or sends on it. A frame the hub sends
	// meanwhile (a db_cancel) is read at once and recorded in Conn.DBCancels.
	Hold chan struct{}
	// Held, when set, is sent a value (without blocking) each time the peer starts to
	// hold, so a test can wait for it.
	Held chan<- struct{}
	// Shared, when set, counts the open DB streams across every connection that shares
	// it, as Conn.DBActive does for one.
	Shared *DBActivity
}

// DBActivity counts the DB streams open across the connections that share it (see
// DBPeer.Shared): Active is how many are open now and Max the most there have been
// at once.
type DBActivity struct {
	Active, Max atomic.Int32
}

func (a *DBActivity) enter() {
	if a != nil {
		bump(&a.Active, &a.Max)
	}
}

func (a *DBActivity) leave() {
	if a != nil {
		a.Active.Add(-1)
	}
}

// bump adds one to active and raises max to it when it is a new high.
func bump(active, max *atomic.Int32) {
	n := active.Add(1)
	for {
		m := max.Load()
		if n <= m || max.CompareAndSwap(m, n) {
			return
		}
	}
}

// AnswerDB serves the streams the hub opens on this connection like an agent that
// receives a vulnerability DB. A stream that begins with wire.StreamKindDB is read for
// an offer, answered by p.Have, and read for chunks until db_end, each of which must
// start where the last ended (a chunk at another offset is refused with a protocol
// error); then p.Installed answers. A stream of any other kind is closed with nothing
// written, as a real agent closes a kind it does not know. Streams, DBStreams, DBChunks
// and DBBytes count what arrived. It runs until the connection ends.
func (c *Conn) AnswerDB(t testing.TB, p DBPeer) {
	t.Helper()
	if c.Mux == nil {
		t.Fatal("tunneltest: no multiplexer on this connection")
	}
	go func() {
		for {
			st, err := c.Mux.Accept()
			if err != nil {
				return
			}
			c.Streams.Add(1)
			go c.serveDB(st, p)
		}
	}()
}

// dbRead is a frame read, or the error that ended the reading.
type dbRead struct {
	body []byte
	err  error
}

// recordCancel remembers the reason of a db_cancel the hub sent.
func (c *Conn) recordCancel(reason string) {
	select {
	case c.DBCancels <- reason:
	default:
	}
}

// AnswerScanAndDB serves both the scan streams of AnswerScan and the DB streams of
// AnswerDB on this connection, for a test that needs an agent that does both: the
// streams of one connection cannot be accepted by two loops.
func (c *Conn) AnswerScanAndDB(t testing.TB, onRequest func(scanwire.ScanRequest) []any, onOff func(scanwire.ScanOff) scanwire.ScanOffResult, p DBPeer) {
	t.Helper()
	if c.Mux == nil {
		t.Fatal("tunneltest: no multiplexer on this connection")
	}
	go func() {
		for {
			st, err := c.Mux.Accept()
			if err != nil {
				return
			}
			c.Streams.Add(1)
			go func() {
				defer func() { _ = st.Close() }()
				var kind [1]byte
				if _, err := io.ReadFull(st, kind[:]); err != nil {
					return
				}
				switch kind[0] {
				case wire.StreamKindScan:
					c.serveScanBody(t, st, scanPeerOf(onRequest, onOff))
				case wire.StreamKindDB:
					c.serveDBBody(st, p)
				}
			}()
		}
	}()
}

// serveDB answers one stream of AnswerDB.
func (c *Conn) serveDB(st net.Conn, p DBPeer) {
	defer func() { _ = st.Close() }()
	var kind [1]byte
	if _, err := io.ReadFull(st, kind[:]); err != nil || kind[0] != wire.StreamKindDB {
		return
	}
	c.serveDBBody(st, p)
}

// serveDBBody answers a DB stream whose kind byte has been read.
func (c *Conn) serveDBBody(st net.Conn, p DBPeer) {
	c.DBStreams.Add(1)
	bump(&c.DBActive, &c.DBActiveMax)
	p.Shared.enter()
	// The stream counts as open until the end of the blob is read, and no longer: a
	// test that compares this with the hub's count must not see the hub's next
	// transfer begin before this one has stopped counting.
	var left sync.Once
	leave := func() {
		left.Do(func() {
			c.DBActive.Add(-1)
			p.Shared.leave()
		})
	}
	defer leave()
	// pending is a frame read while holding, handed to the first read after it.
	var pending chan dbRead
	readFrame := func(limit int) ([]byte, error) {
		if pending != nil {
			r := <-pending
			pending = nil
			return r.body, r.err
		}
		return dbwire.ReadFrame(st, limit)
	}
	body, err := readFrame(dbwire.MaxControlFrameBytes)
	if err != nil {
		return
	}
	if typ, err := dbwire.Peek(body); err != nil || typ != dbwire.TypeOffer {
		return
	}
	var offer dbwire.Offer
	if json.Unmarshal(body, &offer) != nil {
		return
	}
	if p.Hold != nil {
		next := make(chan dbRead, 1)
		go func() {
			b, err := dbwire.ReadFrame(st, dbwire.MaxChunkFrameBytes)
			next <- dbRead{b, err}
		}()
		if p.Held != nil {
			select {
			case p.Held <- struct{}{}:
			default:
			}
		}
		select {
		case <-p.Hold:
			pending = next
		case r := <-next:
			if r.err == nil {
				if typ, err := dbwire.Peek(r.body); err == nil && typ == dbwire.TypeCancel {
					var cancel dbwire.Cancel
					if json.Unmarshal(r.body, &cancel) == nil {
						c.recordCancel(cancel.Reason)
					}
				}
			}
			return
		case <-c.ctx.Done():
			return
		}
	}
	var answer any = dbwire.Have{}
	if p.Have != nil {
		answer = p.Have(offer)
	}
	var expect int64
	switch a := answer.(type) {
	case dbwire.Have:
		a.T, a.V = dbwire.TypeHave, dbwire.ProtoVersion
		// An agent asks for the rest of a part file only when it is the offered
		// blob's and lies inside it; any other it starts over, so the peer then
		// expects the first chunk at 0.
		if p := a.Partial; p != nil && p.Digest == offer.Digest && p.Offset >= 0 && p.Offset <= offer.Size {
			expect = p.Offset
		}
		if dbwire.WriteFrame(st, a) != nil || (a.BuiltAt != nil && !a.BuiltAt.Before(offer.BuiltAt)) {
			return
		}
	case dbwire.Err:
		a.T = dbwire.TypeErr
		_ = dbwire.WriteFrame(st, a)
		return
	default:
		return
	}
	var blob []byte
	for {
		body, err := readFrame(dbwire.MaxChunkFrameBytes)
		if err != nil {
			return
		}
		typ, err := dbwire.Peek(body)
		if err != nil {
			return
		}
		switch typ {
		case dbwire.TypeChunk:
			off, data, err := dbwire.DecodeChunk(body)
			if err != nil || off != expect {
				_ = dbwire.WriteFrame(st, dbwire.Err{T: dbwire.TypeErr, Code: dbwire.ErrProtocol})
				return
			}
			blob = append(blob, data...)
			expect += int64(len(data))
			c.DBChunks.Add(1)
			c.DBBytes.Add(int64(len(data)))
			if p.DropAfter > 0 && int64(len(blob)) >= p.DropAfter {
				_ = c.Mux.Close()
				return
			}
			if p.CutAfter > 0 && int64(len(blob)) >= p.CutAfter {
				return
			}
			if p.CancelAfter > 0 && int64(len(blob)) >= p.CancelAfter {
				_ = dbwire.WriteFrame(st, dbwire.Cancel{T: dbwire.TypeCancel, Reason: dbwire.CancelStopped})
				return
			}
		case dbwire.TypeCancel:
			var cancel dbwire.Cancel
			if json.Unmarshal(body, &cancel) == nil {
				c.recordCancel(cancel.Reason)
			}
			return
		case dbwire.TypeEnd:
			leave()
			built := offer.BuiltAt
			res := dbwire.Installed{Schema: offer.Schema, BuiltAt: &built}
			if p.Installed != nil {
				res = p.Installed(offer, blob)
			}
			res.T = dbwire.TypeInstalled
			_ = dbwire.WriteFrame(st, res)
			return
		default:
			return
		}
	}
}
