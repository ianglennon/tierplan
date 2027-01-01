// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package servertest runs the real TierPlan server inside a test process, on an
// address containers can reach, with an admin signed in. It exists for the
// agent tests that run real agents in dind nodes: the node dials the address in
// the install command, so the server cannot be on loopback.
//
// Nothing in the product imports it.
package servertest

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/pflag"

	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const adminPassword = "correct horse battery"

// AdminPassword is the password of the admin Start signs in, for a test that calls a route that asks for it again. It is
// a throwaway for a server that lives as long as its test.
const AdminPassword = adminPassword

// Options configure Start.
type Options struct {
	// Host is the address the dind nodes reach this machine on: the gateway of
	// the network they share (dockertest.Swarm.Gateway or Node.Gateway). It
	// becomes the host of the public URL, which agents are told to dial and
	// which the self-signed certificate covers. Required.
	Host string
	// Env is extra TIERPLAN_* settings, applied over the defaults; an empty value unsets one. The
	// defaults have the check for new TierPlan releases off and locked
	// (TIERPLAN_RELEASE_CHECK=off), unless Release is given.
	Env map[string]string
	// Version is the version the server reports, as a release build would: it sets
	// buildinfo.Version for this test process before the server is built, and puts
	// the previous value back when the test ends. Empty keeps whatever is set, which
	// in a test binary is a development build. Servers in one process must not run
	// at the same time with different versions, so a test that sets it is not parallel.
	Version string
	// AddressSpaceClock moves the clock of the address-space reader only, for a test that
	// needs networks to be past the orphan grace period at once (server.WithAddressSpaceClock).
	// Nil keeps real time. It is kept across Restart.
	AddressSpaceClock func() time.Time
	// JanitorClock moves the clock a janitor run judges ages by, for a test that needs containers to
	// be past the grace period at once (server.WithJanitorClock). Nil keeps real time. It is kept
	// across Restart.
	JanitorClock stackops.Clock
	// JanitorSchedule lets the janitor's scheduler run, on JanitorClock when that is set. By default it
	// does not, so that no test depends on the time of day it runs at (server.WithoutJanitorScheduler).
	JanitorSchedule bool
	// PublicHost, when set, is the name in the public URL in place of Host: https://<PublicHost>:<port>.
	// The test client resolves that name to Host itself, so it connects to Host and checks the
	// certificate against the public name, as a browser at that name would. The server's own
	// certificate then covers the name. For a test that needs a certificate authority to reach the
	// server by name (Let's Encrypt, Pebble).
	PublicHost string
	// ACMEClock moves the clock the Let's Encrypt manager, its scheduler and its client judge time by
	// (server.WithACMEClock). Nil keeps real time. It is kept across Restart.
	ACMEClock stackops.Clock
	// ACMEDNS replaces the DNS-01 dependencies of the Let's Encrypt manager: the DNS provider factories
	// and the lookups of the propagation check (server.WithACMEDNS). Nil keeps the production ones. It
	// is kept across Restart.
	ACMEDNS *acme.DNSDeps
	// TrustRoots are the roots the served certificate is judged against when the status says whether it
	// is trusted for the public host and whether agents installed now use the public CAs
	// (server.WithTrustRoots). Nil keeps the system roots, so a certificate from a test CA reads as
	// unverified. It is kept across Restart, like ACMEClock.
	TrustRoots *x509.CertPool
	// ScanSetting answers what each environment's scan setting is, so a test can turn scanning on and have the
	// hub offer the vulnerability DB (server.WithScanSetting). Nil keeps the production default, "unset", so the
	// hub never pushes a DB. It is kept across Restart.
	ScanSetting tunnel.ScanSettingSource
	// VulnDB adjusts the vulnerability DB mirror: its clock, the scanning-in-use predicate, the size limits the
	// 64 KiB fixture DB needs, and the hub's promotion timer (server.WithVulnDB). Nil keeps the production
	// defaults. It is kept across Restart.
	VulnDB *server.VulnDBOptions
	// Release adjusts the check for new TierPlan releases (server.WithReleaseCheck). Giving it is how
	// a test asks for the check: without it the server is started with TIERPLAN_RELEASE_CHECK=off,
	// which Env may replace or unset. A test that checks gives it a transport, a trusted root and an
	// Ended of its own. With no transport here, and always when Release is nil, the server gets one
	// that refuses every request, so that no server of this package reaches a public host, whatever
	// version it reports and whatever Env says (D-04). When Release is nil, ReleaseRounds says what
	// each round came to. It is kept across Restart.
	Release *server.ReleaseCheckOptions
	// UpdateFiles are files of the update folder of the data directory (selfupdate/). They are put there once the admin
	// has signed in, and the server is then started again, so that it starts beside them; the session stays. A plan that
	// a helper has claimed makes it a server that holds every change.
	UpdateFiles map[string][]byte
	// ReleaseSchedule lets the scheduler of the release check run, on Release.Clock when that is
	// set. By default it does not, so that a round is made only when a test asks for one
	// (server.WithoutReleaseScheduler).
	ReleaseSchedule bool
	// Self is what the server knows of itself (server.WithSelfProcess), so a test can start it in any container it
	// describes. Nil is a server that knows of no container of its own. It is kept across Restart.
	Self *envs.SelfProcess
	// FreeBytes says how much is free on the volume of a folder when the readiness of an update is asked
	// (server.WithFreeBytes), for a test that needs a full volume. Nil asks the volume. It is kept across Restart.
	FreeBytes func(string) (uint64, error)
	// RolloutLimits replaces how long a rollout waits (server.WithRolloutLimits), for a test that tries a proxy that never
	// gets ready. A zero field keeps the product's constant. It is kept across Restart.
	RolloutLimits rollout.Limits
}

// Server is a running TierPlan with an admin signed in.
type Server struct {
	// URL is the public URL, https://<host>:<port>.
	URL string
	// DataDir is the server's data directory.
	DataDir string

	t      testing.TB
	srv    *server.Server
	http   *http.Client
	cookie *http.Cookie
	csrf   string

	// roots is the pool the client verifies the server with; dial maps the public name to the
	// address the server listens on. Both are read by every new connection, so TrustCertificates
	// can add to them while the client is in use.
	rootsMu sync.Mutex
	roots   *x509.CertPool
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)

	// releaseRounds is told what each round of the default release check came to.
	releaseRounds chan release.Outcome

	// env is the TIERPLAN_* settings the server was built from, kept so Restart builds
	// the same one on the same address. cancel and done stop the running server.
	env    map[string]string
	opts   []server.Option
	cancel context.CancelFunc
	done   chan error
}

// Start builds the real server on 0.0.0.0:<free port> with a generated
// self-signed certificate and a public URL of https://<Host>:<port>, serves it
// until the test ends, and signs in a throwaway admin. It listens on every
// interface only for the test's lifetime, on a random port, behind a random
// password that is never printed (T-02-77).
func Start(t testing.TB, o Options) *Server {
	t.Helper()
	if net.ParseIP(o.Host) == nil {
		t.Fatalf("servertest.Start: Host %q is not an IP address", o.Host)
	}
	if o.Version != "" {
		// Registered before the server's own cleanup, so it runs after the server
		// has stopped: the server reads the version while it runs.
		prev := buildinfo.Version
		buildinfo.Version = o.Version
		t.Cleanup(func() { buildinfo.Version = prev })
	}

	dataDir := filepath.Join(t.TempDir(), "data")
	s := &Server{DataDir: dataDir, t: t}
	if o.AddressSpaceClock != nil {
		s.opts = append(s.opts, server.WithAddressSpaceClock(o.AddressSpaceClock))
	}
	if o.JanitorClock != nil {
		s.opts = append(s.opts, server.WithJanitorClock(o.JanitorClock))
	}
	if o.ACMEClock != nil {
		s.opts = append(s.opts, server.WithACMEClock(o.ACMEClock))
	}
	if o.ACMEDNS != nil {
		s.opts = append(s.opts, server.WithACMEDNS(*o.ACMEDNS))
	}
	if o.TrustRoots != nil {
		s.opts = append(s.opts, server.WithTrustRoots(o.TrustRoots))
	}
	if o.ScanSetting != nil {
		s.opts = append(s.opts, server.WithScanSetting(o.ScanSetting))
	}
	if o.VulnDB != nil {
		s.opts = append(s.opts, server.WithVulnDB(*o.VulnDB))
	}
	if o.Self != nil {
		s.opts = append(s.opts, server.WithSelfProcess(*o.Self))
	}
	if o.FreeBytes != nil {
		s.opts = append(s.opts, server.WithFreeBytes(o.FreeBytes))
	}
	if o.RolloutLimits != (rollout.Limits{}) {
		s.opts = append(s.opts, server.WithRolloutLimits(o.RolloutLimits))
	}
	s.opts = append(s.opts, server.WithReleaseCheck(s.releaseOptions(o.Release)))
	if !o.JanitorSchedule {
		s.opts = append(s.opts, server.WithoutJanitorScheduler())
	}
	if !o.ReleaseSchedule {
		s.opts = append(s.opts, server.WithoutReleaseScheduler())
	}
	// Nor does the scheduler of the image update checks run: it would ask a registry at 06:00.
	s.opts = append(s.opts, server.WithoutUpdateScheduler())
	// The port has to be known before Build (it is in the public URL), so one is
	// picked by binding and releasing it. The window is small; a taken port makes
	// Run fail and the next try picks another.
	for attempt := 0; ; attempt++ {
		ln, err := net.Listen("tcp", "0.0.0.0:0") //nolint:gosec // reachable from the dind nodes on purpose, for this test only (T-02-77)
		if err != nil {
			t.Fatalf("pick a port: %v", err)
		}
		addr, ok := ln.Addr().(*net.TCPAddr)
		_ = ln.Close()
		if !ok {
			t.Fatalf("pick a port: %v is not a TCP address", ln.Addr())
		}
		port := addr.Port
		urlHost := o.Host
		if o.PublicHost != "" {
			urlHost = o.PublicHost
		}
		s.URL = "https://" + net.JoinHostPort(urlHost, strconv.Itoa(port))
		s.dial = dialerFor(o.PublicHost, net.JoinHostPort(o.Host, strconv.Itoa(port)))

		s.env = map[string]string{
			"TIERPLAN_DATA_DIR":   dataDir,
			"TIERPLAN_LISTEN":     "0.0.0.0:" + strconv.Itoa(port),
			"TIERPLAN_PUBLIC_URL": s.URL,
		}
		if o.Release == nil {
			s.env[config.EnvReleaseCheck] = "off"
		}
		for k, v := range o.Env {
			s.env[k] = v
		}
		if s.boot() {
			break
		}
		if attempt >= 4 {
			t.Fatal("servertest: the server could not listen on any port it tried")
		}
		_ = os.RemoveAll(dataDir) // Run has closed the server
	}
	t.Cleanup(s.stop)

	s.roots = s.trustServerCertificate()
	s.http = &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{DialTLSContext: s.dialTLS}}
	t.Cleanup(s.http.CloseIdleConnections)
	s.waitReady()
	s.signIn()
	if len(o.UpdateFiles) > 0 {
		s.stop()
		s.writeUpdateFiles(o.UpdateFiles)
		// No login: a server that holds changes would refuse it. The session is in the database.
		s.serveAgain()
		s.waitReady()
	}
	return s
}

// writeUpdateFiles puts files into the update folder of the data directory.
func (s *Server) writeUpdateFiles(files map[string][]byte) {
	s.t.Helper()
	dir := filepath.Join(s.DataDir, selfupdatewire.Dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			s.t.Fatal(err)
		}
	}
}

// serveAgain starts the server on the address it had.
func (s *Server) serveAgain() {
	s.t.Helper()
	// The listening port is released as the old server stops; a kernel that has not
	// finished with it makes Run fail to listen, so boot is retried until it can.
	testsupport.Poll(s.t, testsupport.Deadline, "the restarted server to listen on its old address", func() (bool, string) { // testsupport: external, the kernel releasing the old listening port
		if s.boot() {
			return true, ""
		}
		return false, "the address was still taken"
	})
}

// releaseOptions is what Start gives the release check: given, with the refusing transport where it
// has none.
func (s *Server) releaseOptions(given *server.ReleaseCheckOptions) server.ReleaseCheckOptions {
	var o server.ReleaseCheckOptions
	if given != nil {
		o = *given
	} else {
		rounds := make(chan release.Outcome, 8)
		s.releaseRounds = rounds
		o.Ended = func(out release.Outcome) {
			select {
			case rounds <- out:
			default: // nothing reads them
			}
		}
	}
	if o.Transport == nil {
		o.Transport = noReleaseHost{}
	}
	return o
}

// ReleaseRounds is what each round of the release check came to, for a server that was started with
// no Options.Release.
func (s *Server) ReleaseRounds() <-chan release.Outcome { return s.releaseRounds }

// noReleaseHost is a transport that refuses every request and names the host it was for.
type noReleaseHost struct{}

func (noReleaseHost) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, fmt.Errorf("servertest: a test reaches no release host, refused a request to %s", req.URL.Host)
}

// dialerFor is the dialer of the test client: a connection to the public name goes to listen, the
// address the server is on, and any other address is dialled as it is. With no public name it is the
// plain dialer.
func dialerFor(publicHost, listen string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if host, port, err := net.SplitHostPort(addr); err == nil && publicHost != "" && host == publicHost {
			_, listenPort, _ := net.SplitHostPort(listen)
			if port == listenPort {
				addr = listen
			}
		}
		return d.DialContext(ctx, network, addr)
	}
}

// dialTLS opens a connection and verifies the server's certificate against the roots as they are now,
// for the name in addr, which is the public name when there is one. It negotiates HTTP/1.1 only, as
// the client always has: WebSocket upgrades need it.
func (s *Server) dialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	raw, err := s.dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	s.rootsMu.Lock()
	roots := s.roots
	s.rootsMu.Unlock()
	conn := tls.Client(raw, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: host})
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

// TrustCertificates makes the test client trust certs as well as the server's own certificate, and
// drops its idle connections, so the client keeps working after the server swaps to a certificate a
// CA issued. Existing roots stay trusted: a server that falls back to its own certificate is still
// reachable.
func (s *Server) TrustCertificates(certs ...*x509.Certificate) {
	s.t.Helper()
	s.rootsMu.Lock()
	next := s.roots.Clone()
	for _, c := range certs {
		next.AddCert(c)
	}
	s.roots = next
	s.rootsMu.Unlock()
	s.http.CloseIdleConnections()
}

// boot builds the server from s.env and starts serving. It reports false when Run
// returned before the server bound its address, which is what a port that was taken
// in the meantime looks like; any other failure ends the test. The server says that
// it is serving by closing Listening, so no timer decides.
func (s *Server) boot() bool {
	s.t.Helper()
	fl := pflag.NewFlagSet("servertest", pflag.ContinueOnError)
	config.BindFlags(fl)
	cfg, err := config.Load(fl, func(k string) string { return s.env[k] }, os.ReadFile)
	if err != nil {
		s.t.Fatalf("servertest config: %v", err)
	}
	srv, err := server.Build(context.Background(), cfg, serverLog(), s.opts...)
	if err != nil {
		s.t.Fatalf("build the server: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	// Run returns with its error when it cannot listen; otherwise it closes Listening.
	select {
	case <-done:
		cancel()
		return false
	case <-srv.Listening():
	case <-testsupport.Context(s.t).Done():
		cancel()
		s.t.Fatal("servertest: the server neither listened nor failed to listen")
	}
	s.srv, s.cancel, s.done = srv, cancel, done
	return true
}

// stop shuts the running server down and waits for it. It is safe to call twice.
func (s *Server) stop() {
	if s.cancel == nil {
		return
	}
	s.cancel()
	select {
	case <-s.done:
	case <-time.After(testsupport.Deadline):
		s.t.Errorf("servertest: the server did not shut down within %v", testsupport.Deadline)
	}
	s.cancel = nil
}

// Setenv sets a TIERPLAN_* setting for the servers Restart builds from now on, as an operator who
// changes the container's environment does; an empty value unsets it.
func (s *Server) Setenv(name, value string) { s.env[name] = value }

// Restart stops the server and starts another on the same address, with the same
// data directory, certificate and settings, so everything that dials it (the agents)
// finds it again, as after an upgrade. A non-empty version is set as buildinfo.Version
// first, which is how a test upgrades the server from one release to the next; empty
// keeps the version. It signs the admin in again, since the cookie of the old run is
// not what the new one hands out.
func (s *Server) Restart(version string) {
	s.t.Helper()
	s.stop()
	if version != "" {
		buildinfo.Version = version
	}
	s.serveAgain()
	s.waitReady()
	s.login()
}

// serverLog is where the server under test writes its log: nowhere, unless
// TIERPLAN_TEST_SERVER_LOG is set, which sends it to stderr at debug level for
// someone working out why a real-engine run did what it did.
func serverLog() *slog.Logger {
	if os.Getenv("TIERPLAN_TEST_SERVER_LOG") == "" {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// Row is the environment's database row: the swarm cluster ID it is bound to,
// the engine ID, and the pending cluster after a re-initialisation.
func (s *Server) Row(id string) sqlc.Environment {
	s.t.Helper()
	row, err := s.srv.Store().RQ.GetEnvironment(context.Background(), id)
	if err != nil {
		s.t.Fatalf("read environment %s: %v", id, err)
	}
	return row
}

// AgentRow is the agent's database row, for what the API leaves out, such as who
// revoked it.
func (s *Server) AgentRow(id string) sqlc.Agent {
	s.t.Helper()
	row, err := s.srv.Store().RQ.GetAgent(context.Background(), id)
	if err != nil {
		s.t.Fatalf("read agent %s: %v", id, err)
	}
	return row
}

// RefreshCluster reads the environment's cluster now, the way the server does every
// 15 seconds, so that a test knows which manager the server is using before it stops
// one. It fails the test when the read fails.
func (s *Server) RefreshCluster(id string) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.srv.Clusters().Refresh(ctx, id); err != nil {
		s.t.Fatalf("read the cluster of %s: %v", id, err)
	}
}

// Core is the server, for a test that needs something the HTTP API does not say.
func (s *Server) Core() *server.Server { return s.srv }

// trustServerCertificate is a root pool holding the server's own generated
// certificate, which names the host, so the client verifies the connection
// normally.
func (s *Server) trustServerCertificate() *x509.CertPool {
	raw, err := os.ReadFile(filepath.Join(s.DataDir, "tls", "server.crt"))
	if err != nil {
		s.t.Fatalf("read the server's self-signed certificate: %v", err)
	}
	pool := x509.NewCertPool()
	for {
		var block *pem.Block
		block, raw = pem.Decode(raw)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			s.t.Fatalf("parse the server's certificate: %v", err)
		}
		pool.AddCert(cert)
	}
	return pool
}

// waitReady reads /readyz once. boot has returned only after the server closed
// Listening, and Build had already made the data directory writable and brought the
// store to this binary's schema, so the answer is 200 straight away.
func (s *Server) waitReady() {
	s.t.Helper()
	resp, err := s.http.Get(s.URL + "/readyz")
	if err != nil {
		s.t.Fatalf("the server is not ready at %s: %v", s.URL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("the server is not ready at %s: status %d %s", s.URL, resp.StatusCode, body)
	}
}

// signIn creates the admin straight in the store and logs in over HTTPS.
func (s *Server) signIn() {
	s.t.Helper()
	ctx := context.Background()
	hash, err := auth.HashPassword(adminPassword)
	if err != nil {
		s.t.Fatal(err)
	}
	st := s.srv.Store()
	tx, err := st.Write.BeginTx(ctx, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixNano()
	if err := st.Q.WithTx(tx).InsertUser(ctx, sqlc.InsertUserParams{
		ID: "u1", Username: "admin", PasswordHash: hash, CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}); err != nil {
		s.t.Fatal(err)
	}
	if err := rbac.GrantInstanceAdminTx(ctx, tx, st.Q, "u1"); err != nil {
		s.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		s.t.Fatal(err)
	}
	s.login()
}

// login signs the admin in over HTTPS and keeps the session cookie and CSRF token.
func (s *Server) login() {
	s.t.Helper()
	s.cookie, s.csrf = nil, ""
	resp, err := s.http.Post(s.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"admin","password":"`+adminPassword+`"}`))
	if err != nil {
		s.t.Fatalf("log in: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 1 {
		s.t.Fatalf("log in: status %d", resp.StatusCode)
	}
	s.cookie = resp.Cookies()[0]
	code, body := s.Do(http.MethodGet, "/api/me", nil)
	var me struct {
		CSRFToken string `json:"csrfToken"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &me) != nil || me.CSRFToken == "" {
		s.t.Fatalf("GET /api/me: %d %s", code, body)
	}
	s.csrf = me.CSRFToken
}

// Client is the HTTP client that trusts the server's certificate, for a test that
// has to open something Do cannot, such as a WebSocket or an event stream. It has a
// timeout of its own: copy it and clear Timeout for a connection meant to stay open.
func (s *Server) Client() *http.Client { return s.http }

// Cookie is the session cookie of the signed-in admin, for the same tests.
func (s *Server) Cookie() *http.Cookie { return s.cookie }

// Do calls the API as the admin. A non-nil body is sent as JSON.
func (s *Server) Do(method, path string, body any) (int, []byte) {
	s.t.Helper()
	code, b, err := s.do(method, path, body)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	return code, b
}

func (s *Server) do(method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.URL+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.cookie != nil {
		req.AddCookie(s.cookie)
	}
	if s.csrf != "" {
		req.Header.Set("X-CSRF-Token", s.csrf)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

// Install is the install object POST /api/environments answers for an agent
// environment, trimmed to what the tests run.
type Install struct {
	JoinToken  string `json:"joinToken"`
	AgentURL   string `json:"agentUrl"`
	Image      string `json:"image"`
	Pin        string `json:"pin"`
	SecretName string `json:"secretName"`
	Generation int    `json:"generation"`
	Swarm      struct {
		Command       string `json:"command"`
		StackFile     string `json:"stackFile"`
		RotateCommand string `json:"rotateCommand"`
	} `json:"swarm"`
	Standalone struct {
		Command     string `json:"command"`
		ComposeFile string `json:"composeFile"`
	} `json:"standalone"`
	ManualCleanup struct {
		Swarm      string `json:"swarm"`
		Standalone string `json:"standalone"`
	} `json:"manualCleanup"`
}

// Rotated is the answer to POST /api/environments/{id}/token.
type Rotated struct {
	Install   Install `json:"install"`
	EnvType   string  `json:"envType"`
	HasAgents bool    `json:"hasAgents"`
}

// RotateToken makes a new join token and retires the current one.
func (s *Server) RotateToken(id string) Rotated {
	s.t.Helper()
	code, body := s.Do(http.MethodPost, "/api/environments/"+id+"/token", nil)
	var r Rotated
	if code != http.StatusOK || json.Unmarshal(body, &r) != nil {
		s.t.Fatalf("POST token: %d %s", code, body)
	}
	return r
}

// Created is an environment POST /api/environments created.
type Created struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Install Install `json:"install"`
}

// CreateAgentEnvironment adds an agent environment. An empty name leaves the
// naming to the first agent that connects (D-23).
func (s *Server) CreateAgentEnvironment(name string) Created {
	s.t.Helper()
	in := map[string]any{"kind": "agent"}
	if name != "" {
		in["name"] = name
	}
	code, body := s.Do(http.MethodPost, "/api/environments", in)
	if code != http.StatusCreated {
		s.t.Fatalf("POST /api/environments kind agent: %d %s", code, body)
	}
	var c Created
	if err := json.Unmarshal(body, &c); err != nil || c.ID == "" {
		s.t.Fatalf("created environment: %v: %s", err, body)
	}
	return c
}

// Issue is one entry of an environment's status issues.
type Issue struct {
	Code string `json:"code"`
	Node string `json:"node"`
}

// Environment is one item of GET /api/environments.
type Environment struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	EnvType string `json:"envType"`
	Type    string `json:"type"`
	Status  struct {
		State  string  `json:"state"`
		Reason string  `json:"reason"`
		Issues []Issue `json:"issues"`
	} `json:"status"`
	Engine struct {
		Version    string `json:"version"`
		APIVersion string `json:"apiVersion"`
	} `json:"engine"`
	Nodes *struct {
		Ready int `json:"ready"`
		Total int `json:"total"`
	} `json:"nodes"`
	Agents *struct {
		Connected int `json:"connected"`
		Expected  int `json:"expected"`
	} `json:"agents"`
	Failing *struct {
		Failing int `json:"failing"`
		Total   int `json:"total"`
	} `json:"failingServices"`
	AgentVersion     *string `json:"agentVersion"`
	PendingClusterID string  `json:"pendingClusterId"`
}

// HasIssue reports whether the status lists an issue with this code.
func (e Environment) HasIssue(code string) bool {
	for _, i := range e.Status.Issues {
		if i.Code == code {
			return true
		}
	}
	return false
}

// Environment reads one environment from the list.
func (s *Server) Environment(id string) (Environment, bool) {
	s.t.Helper()
	code, body, err := s.do(http.MethodGet, "/api/environments", nil)
	if err != nil || code != http.StatusOK {
		return Environment{}, false
	}
	var list struct {
		Items []Environment `json:"items"`
	}
	if json.Unmarshal(body, &list) != nil {
		return Environment{}, false
	}
	for _, e := range list.Items {
		if e.ID == id {
			return e, true
		}
	}
	return Environment{}, false
}

// Summary is GET /api/env/{id}/summary.
type Summary struct {
	Counts struct {
		Containers        int  `json:"containers"`
		ContainersRunning int  `json:"containersRunning"`
		Nodes             *int `json:"nodes"`
		Services          *int `json:"services"`
		Images            int  `json:"images"`
		Networks          int  `json:"networks"`
		Volumes           int  `json:"volumes"`
	} `json:"counts"`
	Engine struct {
		Version string `json:"version"`
	} `json:"engine"`
	IsWorker     bool     `json:"isWorker"`
	NotReporting []string `json:"notReporting"`
	ByNode       []struct {
		Node       string `json:"node"`
		Containers int    `json:"containers"`
		Images     int    `json:"images"`
		Volumes    int    `json:"volumes"`
		Networks   int    `json:"networks"`
	} `json:"byNode"`
}

// Summary reads the dashboard summary through the tunnel. The status code is
// returned with it, so a test can assert a refusal.
func (s *Server) Summary(id string) (Summary, int, []byte) {
	s.t.Helper()
	code, body, err := s.do(http.MethodGet, "/api/env/"+id+"/summary", nil)
	if err != nil {
		return Summary{}, 0, nil
	}
	var sum Summary
	_ = json.Unmarshal(body, &sum)
	return sum, code, body
}

// Container is one row of GET /api/env/{id}/containers.
type Container struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Image string `json:"image"`
	State string `json:"state"`
	Node  string `json:"node"`
}

// ContainerList is GET /api/env/{id}/containers.
type ContainerList struct {
	Items        []Container `json:"items"`
	Total        int         `json:"total"`
	Truncated    bool        `json:"truncated"`
	Nodes        []string    `json:"nodes"`
	NotReporting []string    `json:"notReporting"`
}

// Containers lists the containers of an environment. query is a raw query
// string without the question mark, such as "node=tp-w1".
func (s *Server) Containers(id, query string) (ContainerList, int, []byte) {
	s.t.Helper()
	path := "/api/env/" + id + "/containers"
	if query != "" {
		path += "?" + query
	}
	code, body, err := s.do(http.MethodGet, path, nil)
	if err != nil {
		return ContainerList{}, 0, nil
	}
	var l ContainerList
	_ = json.Unmarshal(body, &l)
	return l, code, body
}

// Agent is one row of GET /api/env/{id}/agents.
type Agent struct {
	ID                 string `json:"id"`
	Node               string `json:"node"`
	Role               string `json:"role"`
	Status             string `json:"status"`
	Connected          bool   `json:"connected"`
	Blocked            bool   `json:"blocked"`
	AgentVersion       string `json:"agentVersion"`
	EngineVersion      string `json:"engineVersion"`
	CertFingerprint    string `json:"certFingerprint"`
	CertNotAfter       string `json:"certNotAfter"`
	ClockOffsetSeconds int    `json:"clockOffsetSeconds"`
	RevokedAt          string `json:"revokedAt"`
	RevokeReason       string `json:"revokeReason"`
	UpdateState        struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	} `json:"updateState"`
}

// Agents lists the agents of an environment.
func (s *Server) Agents(id string) []Agent {
	s.t.Helper()
	code, body, err := s.do(http.MethodGet, "/api/env/"+id+"/agents", nil)
	if err != nil || code != http.StatusOK {
		return nil
	}
	var l struct {
		Items []Agent `json:"items"`
	}
	_ = json.Unmarshal(body, &l)
	return l.Items
}

// WaitFor polls cond until it is true and fails the test with the last observation
// when timeout passes first. what names what is awaited. It is for conditions the
// test does not control, such as a real agent in a dind node.
func (s *Server) WaitFor(what string, timeout time.Duration, cond func() (bool, string)) {
	s.t.Helper()
	testsupport.Poll(s.t, timeout, what, cond)
}

// WaitOnline waits for the environment to be online with the engine version
// read through the tunnel, and returns it as the list then showed it.
func (s *Server) WaitOnline(id string, timeout time.Duration) Environment {
	s.t.Helper()
	var got Environment
	s.WaitFor("environment "+id+" to be online with an engine version", timeout, func() (bool, string) {
		e, ok := s.Environment(id)
		got = e
		return ok && e.Status.State == "online" && e.Engine.Version != "", fmt.Sprintf("%+v", e.Status)
	})
	return got
}

// AuditRow is one row of the audit log, as far as a test needs.
type AuditRow struct {
	ActorID  string
	TargetID string
	Result   string
	Reason   string
	Details  map[string]string
}

// AuditRows lists the audit rows of an action, oldest first.
func (s *Server) AuditRows(action string) []AuditRow {
	s.t.Helper()
	rows, err := s.srv.Store().Read.Query(
		`SELECT actor_id, target_id, result, reason, details FROM audit_log WHERE action = ? ORDER BY seq`, action)
	if err != nil {
		s.t.Fatalf("read the audit log: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		var details string
		if err := rows.Scan(&r.ActorID, &r.TargetID, &r.Result, &r.Reason, &details); err != nil {
			s.t.Fatalf("read the audit log: %v", err)
		}
		_ = json.Unmarshal([]byte(details), &r.Details)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		s.t.Fatalf("read the audit log: %v", err)
	}
	return out
}
