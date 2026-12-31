// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package server assembles TierPlan from its configuration. Later plans add
// their dependencies (database, sessions, Docker transport) in Build.
package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/gitconn"
	"github.com/ianglennon/tierplan/internal/gitsync"
	"github.com/ianglennon/tierplan/internal/gitx"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingress/ingressstore"
	"github.com/ianglennon/tierplan/internal/ingresscert"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/ingresshub"
	"github.com/ianglennon/tierplan/internal/ingressrecon"
	"github.com/ianglennon/tierplan/internal/instance"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/selfid"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/internal/shells"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/internal/webui"
	"github.com/ianglennon/tierplan/web"
)

const (
	// readHeaderTimeout, defaultReadTimeout and idleTimeout bound slow clients
	// (T-01-17, Pitfall 8). There is deliberately no global WriteTimeout: the
	// SSE events stream (plan 21) lives for hours and clears its own write
	// deadline.
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	shutdownTimeout   = 10 * time.Second
)

// defaultReadTimeout bounds reading a whole request, headers and body, so a
// client that sends the headers and then withholds the body is cut off (WR-14,
// T-01-17). Go clears the read deadline once a request with no body is being
// served, so a long-lived response such as the events stream is unaffected.
// newHTTPServer takes it as a parameter, so a test that needs a short one
// builds its own server instead of writing shared state.
const defaultReadTimeout = 30 * time.Second

// maxHeaderBytes caps the request line and headers. The net/http default is
// 1 MiB, which let a caller put megabytes into a path segment (an environment ID
// in a refusal, for one). 64 KiB is far above any real cookie or URL.
const maxHeaderBytes = 64 << 10

// newHTTPServer returns the http.Server TierPlan serves with. huma already caps
// JSON bodies (MaxBodyBytes), so no MaxBytesReader is added here. Production
// passes defaultReadTimeout.
//
// It serves HTTP/1.1 and, over TLS, HTTP/2. HTTP/2 over a plain connection (h2c)
// is never enabled (D-17). The server has no TLSConfig of its own: the sniffing
// listener hands it connections that are already *tls.Conn, configured by the
// runtime, and a TLSConfig here that lacked "h2" would let a client negotiate h2
// with a server that cannot speak it. The TLS parameter is kept so the callers
// that pass nil keep compiling, and it is ignored.
func newHTTPServer(h http.Handler, _ *tls.Config, readTimeout time.Duration) *http.Server {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		Protocols:         &protocols,
	}
}

// Server is the assembled application.
type Server struct {
	// resolver chooses the stored credential a pull or a service write is sent with.
	resolver *registry.Resolver
	// vulnDB is the mirror of the vulnerability DB and its scheduler (phase 31).
	vulnDB *vulnDB
	// refusals folds a signed-in user's repeated refusals into one audit entry.
	refusals *auth.RefusalCoalescer
	cfg      config.Config
	log      *slog.Logger
	dataDir  datadir.Info
	store    *store.Store
	vault    *vault.Vault
	audit    *audit.Writer
	setup    *auth.SetupGate
	inst     *instance.Instance
	session  *auth.Sessions
	envs     *envs.Service
	monitor  *envs.Monitor
	// drift checks the stacks of the monitored environments for drift in the background.
	drift *stackops.DriftMonitor
	// tokenUsage holds personal tokens' last uses until the next flush (D-13).
	tokenUsage *auth.TokenUsage
	// gitSync checks the git stacks; its checks and automatic deploys run apart from the poller and are ended and
	// waited for by Close before the jobs and the database close.
	gitSync *gitsync.Service
	// snapshots caches the resource lists per environment for a few seconds.
	// The events hub invalidates it on every Docker event.
	snapshots *envs.Snapshots
	// hub holds one Docker events stream per online environment and fans it
	// out to the browsers watching (plan 21).
	hub *envs.Hub
	// clusters reads each swarm's managers on a timer and decides which one a
	// cluster read goes to.
	clusters *envs.Clusters
	// aggregator is the one read path to an environment's Docker data; it holds
	// the merged event feeds (plan 02-21).
	aggregator *envs.Aggregator
	// broker turns agent connections and health changes into the global
	// environments stream (plan 02-12).
	broker *envs.Broker
	// shells holds the browser shells that are open (plan 04-22). It is memory only,
	// and the shutdown closes every one of them.
	shells *shells.Registry
	// jobs holds the image pulls in progress and the ones that finished a few minutes ago.
	jobs *jobs.Hub
	// releases is the check for new TierPlan releases.
	releases *release.Service
	// jobWaits holds the open waits of GET /api/jobs/{jobId}?wait=true. serve releases them when the server stops.
	jobWaits *api.JobWaits
	// stats samples the containers that browsers watch; closed with the server.
	stats *api.StatsHub
	// tunnel holds the live agent connections; agents creates agent
	// environments and enrols agents.
	tunnel *tunnel.Hub
	// scanSrc is where the tunnel hub, the mirror's scheduler and the bell read an environment's scan setting.
	scanSrc tunnel.ScanSettingSource
	// scans is the scan service with its loops; the images routes are told what it is exporting.
	scans *vulnScan
	// opLocks is each environment's operation lock, which stack operations, updates and the janitor take and a bulk
	// remove of containers reads.
	opLocks *stackops.Locks
	agents  *agents.Service
	updater *agents.Updater
	router  *httpx.Router
	// https is the live TLS state: every handshake and pin decision reads
	// it. Only Build and the ACME installer call Install (D-12).
	https *httpsRuntime
	// hsts decides Strict-Transport-Security for every certificate kind (D-10). The router reads its
	// Header; tests ask it directly.
	hsts *hstsPolicy
	// challenge answers a plain request for /.well-known/acme-challenge/: the ACME manager's
	// token store. Nil means 404. It is the only thing a plain connection reaches.
	challenge http.Handler
	// acme is the Let's Encrypt manager: issue, renew, stop and the status.
	acme *acme.Manager
	// ingressCerts is the per-hostname certificate manager and ingressCertStore the rows it keeps (Phase 20).
	ingressCerts     *ingresscert.Manager
	ingressCertStore *ingresscert.Store
	// ingressRecon keeps every environment's ingress bundle current in memory (Phase 21). It is run in the
	// background and read in process only: Phase 22 reads Current and Changes, and Failures is read by the bell.
	ingressRecon *ingressrecon.Reconciler
	// ingressHub holds the live ingress node sessions and serves /ingress/connect (Phase 22).
	ingressHub *ingresshub.Hub
	// ingressGate is the rollout's gate as the ingress deployer was given it (Phase 54).
	ingressGate ingressdeploy.Hold
	// rolloutPlanner makes the list of what an update covers beside the server (Phase 54).
	rolloutPlanner *rollout.Planner
	// rollout is what carries an update of the server on to the proxies and agents, and startWork starts the workers of
	// assemble, nil on a server that starts none itself.
	rollout   rolloutParts
	startWork func()

	// probation is the report this server makes when an update started it, nil otherwise. serve runs it.
	probation *probation
	// hold refuses every change while an update is under way, and update is what ends it.
	hold   *httpx.Hold
	update *updateWatch

	// unlock releases the data-directory lock; Close calls it last.
	unlock func() error
	// keepLock makes Close leave the lock held. A restore sets it before it closes
	// the server: nothing may take the data directory between the database swap and
	// the re-exec, which drops the lock by closing its close-on-exec descriptor.
	keepLock atomic.Bool
	// restart carries the request of a restore, or of an update of TierPlan, to restart the process.
	restart *restarter
	// updateDriver starts a one-click update of TierPlan and carries it on once the server has closed.
	updateDriver *driver.Driver
	// fileFacts is what the bell knows of the compose or stack file of TierPlan's own install.
	fileFacts *selfupdate.FileFacts

	// listening is closed by Run once its address is bound, and never when the
	// bind fails. listeningOnce keeps a second Run from closing it twice.
	listening     chan struct{}
	listeningOnce sync.Once

	// stopBackground ends the nightly audit prune and waits for it, so Close
	// never closes the database under a running prune.
	stopBackground context.CancelFunc
	background     sync.WaitGroup
}

// RouterDeps are the dependencies of every route group. One struct, because a
// positional list of this length is where a swapped pair of arguments of the same
// type goes unnoticed (RESEARCH Pitfall 10). The zero value builds the same
// routes with no database or socket, which is what the `openapi` subcommand and
// the router-walk tests use.
type RouterDeps struct {
	// Hold refuses every change while an update is under way. It is always there on a built server.
	Hold          *httpx.Hold
	Options       httpx.Options
	System        api.SystemDeps
	Setup         api.SetupDeps
	Auth          api.AuthDeps
	Account       api.AccountDeps
	Access        api.AccessDeps
	LocalHost     api.LocalHostDeps
	Environments  api.EnvironmentsDeps
	Agents        api.AgentsDeps
	UnknownAgents api.UnknownAgentsDeps
	Dashboard     api.DashboardDeps
	Fleet         api.FleetDeps
	Containers    api.ContainersDeps
	Networks      api.NetworksDeps
	AddressSpace  api.AddressSpaceDeps
	Janitor       api.JanitorDeps
	Services      api.ServicesDeps
	Updates       api.UpdatesDeps
	RestartLoop   api.RestartLoopDeps
	Secrets       api.SecretsDeps
	Configs       api.ConfigsDeps
	Nodes         api.NodesDeps
	Volumes       api.VolumesDeps
	Images        api.ImagesDeps
	Pulls         api.PullsDeps
	Jobs          api.JobsDeps // the unified job status route, Phase 43
	Stacks        api.StacksDeps
	Registries    api.RegistriesDeps
	Git           api.GitDeps
	Tags          api.TagsDeps
	Events        api.EventsDeps
	Logs          api.LogsDeps
	ServiceLogs   api.ServiceLogsDeps
	Stats         api.StatsDeps
	Shells        api.ShellsDeps
	EnvStream     api.EnvStreamDeps
	Recent        api.RecentDeps
	Audit         api.AuditDeps
	Settings      api.SettingsDeps
	HTTPS         api.HTTPSDeps
	Backup        api.BackupDeps
	Restore       api.RestoreDeps
	// VulnDB serves the vulnerability DB mirror's status, settings and refresh, and each environment's agents' DB
	// state (phase 31). The zero value registers the routes answering 503 vulndb_unavailable.
	VulnDB api.VulnDBDeps
	// VulnScan serves the scan service's policy (phase 32). The zero value registers the routes answering 503
	// vulnscan_unavailable; Build leaves it zero until the scan service is wired.
	VulnScan api.VulnScanDeps
	// VulnDBBell reads the vulnerability DB facts of the environment bell's vuln_db_behind item (D-20). Nil lists none.
	VulnDBBell *api.VulnDBBellDeps
	// VulnFindingsBell reads the findings ledger for the bell's vuln_findings_new and vuln_findings_baseline items (D-16d).
	// Nil lists none.
	VulnFindingsBell *api.VulnFindingsBellDeps
	// Ingress serves the domain and reservation routes under /api/env/{envId}/ingress/. The zero value registers every
	// route answering 503 ingress_unavailable.
	Ingress api.IngressDeps
	// IngressCerts serves the per-hostname certificate routes under /api/env/{envId}/ingress/certificates: the list, the
	// request ahead, the retry now and the budget. The zero value registers every route answering 503
	// ingress_unavailable.
	IngressCerts api.IngressCertDeps
	// IngressNodes serves the ingress join token, the node list and the revoke of one node under
	// /api/env/{envId}/ingress/ (Phase 22). The zero value registers every route answering 503 ingress_unavailable.
	IngressNodes api.IngressNodesDeps
	// IngressDeploy serves the preview and the enable of an environment's ingress and the job they start, under
	// /api/env/{envId}/ingress/ (Phase 24). The zero value registers every route answering 503 ingress_unavailable.
	IngressDeploy api.IngressDeployDeps
	// GitHooks serves POST /hooks/git/{token}, the address a git host calls on a push. Zero answers 404 to everything.
	GitHooks api.GitHookDeps
	// AgentConnect serves the agent WebSocket at /agent/connect. It is the one
	// route outside the policy besides the probes and the setup page, because the
	// handshake inside it is its own authentication. Nil mounts a handler that
	// answers 404: the route exists in every router, so its exemption is always
	// checked.
	AgentConnect http.Handler
	// IngressConnect serves the ingress proxy WebSocket at /ingress/connect (Phase 22). Like AgentConnect it is outside
	// the policy, because the handshake inside it is its own authentication. Nil mounts a handler that answers 404, so
	// nothing is served before Phase 22 and the exemption is always checked.
	IngressConnect http.Handler
}

// NewRouter wires every operation.
func NewRouter(d RouterDeps) *httpx.Router {
	d.Options.Hold = d.Hold
	r := httpx.New(d.Options)
	agentConnect := d.AgentConnect
	if agentConnect == nil {
		agentConnect = http.NotFoundHandler()
	}
	r.AgentConnect(agentConnect)
	ingressConnect := d.IngressConnect
	if ingressConnect == nil {
		ingressConnect = http.NotFoundHandler()
	}
	r.IngressConnect(ingressConnect)
	// The waits of the job route and of the start routes are one limiter and one stop signal, so both get the same JobWaits
	// (D-13). A server sets it; a router built without one gets its own here. The routes that start a job share the one
	// JobStarts, so it is made before any of them is registered.
	if d.Jobs.Waits == nil {
		d.Jobs.Waits = api.NewJobWaits(0)
	}
	starts := api.NewJobStarts(d.Jobs)
	d.Pulls.Starts, d.Stacks.Starts, d.Updates.Starts = starts, starts, starts
	d.VulnScan.Starts, d.Janitor.Starts, d.Services.Starts = starts, starts, starts
	d.IngressDeploy.Starts, d.HTTPS.Starts = starts, starts
	api.RegisterSystem(r, d.System)
	api.RegisterSetup(r, d.Setup)
	api.RegisterAuth(r, d.Auth)
	api.RegisterAccount(r, d.Account)
	api.RegisterAccess(r, d.Access)
	// The start of an update asks for the password again with what the access routes ask with: one budget for both.
	d.Settings.Access, d.Settings.Starts = d.Access, starts
	api.RegisterSettings(r, d.Settings)
	api.RegisterVulnDB(r, d.VulnDB)
	api.RegisterVulnScan(r, d.VulnScan)
	api.RegisterHTTPS(r, d.HTTPS)
	api.RegisterLocalHost(r, d.LocalHost)
	api.RegisterEnvironments(r, d.Environments)
	api.RegisterAgents(r, d.Agents)
	api.RegisterUnknownAgents(r, d.UnknownAgents)
	// The virtual IP's bell items come from the ingress deployer; a nil one (a server built without it) lists none, and a nil
	// pointer is never put inside the interface.
	var vipFacts api.VIPFactsReader
	if d.IngressDeploy.Service != nil {
		vipFacts = d.IngressDeploy.Service
	}
	api.RegisterEnvWarnings(r, api.EnvWarningsDeps{Envs: d.Environments.Envs, Checker: d.Environments.Checker, Clusters: d.Services.Clusters, Repo: &stackops.Repo{Store: d.Stacks.Store, Vault: d.Stacks.Vault}, Agents: d.Agents, Updates: d.Updates.Updates, VIP: vipFacts, VulnDB: d.VulnDBBell, VulnFindings: d.VulnFindingsBell, Log: d.Environments.Log})
	api.RegisterDashboard(r, d.Dashboard)
	api.RegisterFleet(r, d.Fleet)
	api.RegisterContainers(r, d.Containers)
	api.RegisterNetworks(r, d.Networks)
	api.RegisterAddressSpace(r, d.AddressSpace)
	api.RegisterJanitor(r, d.Janitor)
	api.RegisterJanitorTaskHistory(r, d.Janitor)
	api.RegisterServices(r, d.Services)
	api.RegisterUpdates(r, d.Updates)
	api.RegisterRestartLoop(r, d.RestartLoop)
	api.RegisterSecrets(r, d.Secrets)
	api.RegisterConfigs(r, d.Configs)
	api.RegisterNodes(r, d.Nodes)
	api.RegisterVolumes(r, d.Volumes)
	api.RegisterImages(r, d.Images)
	api.RegisterPulls(r, d.Pulls)
	api.RegisterJobs(r, d.Jobs)
	api.RegisterStacks(r, d.Stacks)
	api.RegisterRegistries(r, d.Registries)
	api.RegisterIngress(r, d.Ingress)
	api.RegisterIngressCerts(r, d.IngressCerts)
	api.RegisterIngressNodes(r, d.IngressNodes)
	api.RegisterIngressDeploy(r, d.IngressDeploy)
	api.RegisterIngressVIP(r, d.IngressDeploy)
	api.RegisterIngressSelfRoute(r, d.IngressDeploy)
	api.RegisterGit(r, d.Git)
	api.RegisterGitStacks(r, d.Stacks, d.Git)
	api.RegisterGitHooks(r, d.GitHooks)
	api.RegisterTags(r, d.Tags)
	api.RegisterEvents(r, d.Events)
	api.RegisterLogs(r, d.Logs)
	api.RegisterServiceLogs(r, d.ServiceLogs)
	api.RegisterStats(r, d.Stats)
	api.RegisterShells(r, d.Shells)
	api.RegisterEnvStream(r, d.EnvStream)
	api.RegisterRecent(r, d.Recent)
	api.RegisterAudit(r, d.Audit)
	api.RegisterBackup(r, d.Backup)
	api.RegisterRestore(r, d.Restore)
	return r
}

// Option adjusts Build.
type Option func(*buildOptions)

type buildOptions struct {
	self            envs.SelfProcess
	refusalClock    func() time.Time
	tokenClock      func() time.Time
	addressClock    func() time.Time
	janitorClock    stackops.Clock
	tlsRefreshClock stackops.Clock
	acmeClock       stackops.Clock
	acmeDNS         *acme.DNSDeps
	trustRoots      *x509.CertPool
	hstsClock       stackops.Clock
	settingsClock   instance.Clock
	noJanitorSched  bool
	noUpdateSched   bool
	// vulnDB and scanSetting are the Go-only seams of the vulnerability DB mirror (WithVulnDB, WithScanSetting).
	vulnDB      VulnDBOptions
	scanSetting tunnel.ScanSettingSource
	// releaseCheck is the Go-only seam of the release check (WithReleaseCheck), and noReleaseSched
	// keeps its scheduler from running (WithoutReleaseScheduler).
	releaseCheck   ReleaseCheckOptions
	noReleaseSched bool
	// observersOnly keeps the workers from starting. Only a test of this package sets it.
	observersOnly bool
	// freeBytes replaces the free-space reader of the update readiness (WithFreeBytes); nil asks the volume.
	freeBytes func(string) (uint64, error)
	// updateClock replaces the clock a held server waits and counts by. Only a test of this package sets it.
	updateClock stackops.Clock
	// passwordClock replaces the clock the password budget is counted by. Only a test of this package sets it.
	passwordClock func() time.Time
	// heldStep is called at each step of the end of a hold. Only a test of this package sets it.
	heldStep func(string)
	// rolloutClock replaces the clock the rollout is dated and paced by, settleStep is called before and after a start
	// settles the rollout, and updateHub stands between the agent updater and the tunnel hub. Only a test of this package
	// sets them.
	rolloutClock rollout.Clock
	settleStep   func(string)
	updateHub    func(agents.UpdateHub) agents.UpdateHub
	// rolloutLimits replaces limits of the rollout (WithRolloutLimits); a zero field keeps the constant.
	rolloutLimits rollout.Limits
	// updateStart is what Build found in the update folder.
	updateStart updateStart
	// wrapAuth is the test-only seam around the session authenticator (WithAuthenticatorWrap).
	wrapAuth func(httpx.Authenticator) httpx.Authenticator
}

// WithAuthenticatorWrap wraps the session authenticator the router uses in wrap. It exists for
// tests, which put a token scope on a session's principal without a token credential, which no
// phase before Phase 40 has. It is a Go option only, like WithAddressSpaceClock: no setting, flag
// or environment variable reaches it, so a production build, which calls Build without it, always
// authenticates with the session authenticator alone. A nil wrap changes nothing.
func WithAuthenticatorWrap(wrap func(httpx.Authenticator) httpx.Authenticator) Option {
	return func(o *buildOptions) { o.wrapAuth = wrap }
}

// WithRefusalClock replaces the clock of the refusal coalescer, which decides
// when a minute of repeated refusals has closed. It exists for tests.
func WithRefusalClock(now func() time.Time) Option {
	return func(o *buildOptions) { o.refusalClock = now }
}

// WithTokenClock replaces the clock API tokens expire by, so a test decides when a token has expired
// without waiting. It exists for tests: it is a Go option only, like WithRefusalClock, and no flag,
// setting or environment variable reaches it, so a production build always uses time.Now.
func WithTokenClock(now func() time.Time) Option {
	return func(o *buildOptions) { o.tokenClock = now }
}

// WithAddressSpaceClock replaces the clock of the address-space reader, which decides
// when a network has been idle long enough to be listed as orphaned or unused. It exists
// for tests, which move it past the grace period instead of waiting for it. It is a Go
// option only: no setting, flag or environment variable reaches it, so a production build,
// which calls Build without it, always reads the real time. Only the reader's clock moves;
// sessions, tokens and every other clock keep real time. A nil clock keeps time.Now.
func WithAddressSpaceClock(now func() time.Time) Option {
	return func(o *buildOptions) { o.addressClock = now }
}

// WithJanitorClock replaces the clock a janitor run judges the age of what it removes by. It exists
// for tests that need containers to be past the grace period at once instead of waiting for it. It
// is a Go option only, like WithAddressSpaceClock: a production build calls Build without it and
// always reads the real time. A nil clock keeps the wall clock.
func WithJanitorClock(c stackops.Clock) Option {
	return func(o *buildOptions) { o.janitorClock = c }
}

// WithTLSRefreshClock replaces the clock the certificate refresh loop waits on, which decides when
// a renewed certificate or a replaced cert-file pair is looked at again. It exists for tests, which
// move it by a recheck interval instead of waiting for one. It is a Go option only, like
// WithJanitorClock: no setting, flag or environment variable reaches it, so a production build,
// which calls Build without it, always waits on the wall clock. A nil clock keeps the wall clock.
func WithTLSRefreshClock(c stackops.Clock) Option {
	return func(o *buildOptions) { o.tlsRefreshClock = c }
}

// WithACMEClock replaces the clock the Let's Encrypt manager, its scheduler and its client judge time
// by: when a certificate is due for renewal, how long a failure backs off, when an order expires. It
// exists for tests, which move it past a renewal instead of waiting for one. It is a Go option only,
// like WithTLSRefreshClock: no setting, flag or environment variable reaches it, so a production
// build, which calls Build without it, always reads the real time. A nil clock keeps the wall clock.
func WithACMEClock(c stackops.Clock) Option {
	return func(o *buildOptions) { o.acmeClock = c }
}

// WithHSTSClock replaces the clock the HSTS policy's periodic loop waits on. It is separate from the
// ACME clock, which the policy reads the time from: an extra timer on that clock would break the
// armed-timer counting of the ACME rigs. It exists for tests. It is a Go option only, like
// WithACMEClock: no setting, flag or environment variable reaches it, so a production build always
// waits on the wall clock. A nil clock keeps the wall clock.
func WithHSTSClock(c stackops.Clock) Option {
	return func(o *buildOptions) { o.hstsClock = c }
}

// WithACMEDNS replaces the DNS-01 dependencies of the Let's Encrypt manager: the DNS providers, the
// querier of the propagation check and the lookups behind it. It exists for tests, which point the
// provider at a fake and the nameservers at a local responder. It is a Go option only, like
// WithACMEClock: no setting, flag or environment variable reaches it, so the bearer token of a DNS
// provider cannot be redirected to another host. A production build calls Build without it and gets the
// Cloudflare factory on its real base URL. A DNSDeps with nil Providers still gets that factory.
func WithACMEDNS(d acme.DNSDeps) Option {
	return func(o *buildOptions) { o.acmeDNS = &d }
}

// WithTrustRoots replaces the roots the served certificate is judged against when the status says
// whether it is trusted for the public host and whether agents installed now can use the public CAs
// (D-10, D-18). It exists for tests, whose certificates come from a CA that no system trusts. It is a
// Go option only, like WithACMEClock: no setting, flag or environment variable reaches it, so a
// production build, which calls Build without it, judges against the system roots. A nil pool keeps
// the system roots.
func WithTrustRoots(pool *x509.CertPool) Option {
	return func(o *buildOptions) { o.trustRoots = pool }
}

// WithSettingsClock replaces the clock the settings watcher waits on, which decides when the stored
// settings are read again to see a change another store handle made, such as a restore. It exists
// for tests, which move it by a poll interval instead of waiting for one. It is a Go option only,
// like WithJanitorClock: no setting, flag or environment variable reaches it, so a production build,
// which calls Build without it, always waits on the wall clock. A nil clock keeps the wall clock.
func WithSettingsClock(c instance.Clock) Option {
	return func(o *buildOptions) { o.settingsClock = c }
}

// WithoutJanitorScheduler keeps the janitor's scheduler from running, so that no environment is cleaned
// by itself at 03:00. It exists for tests, which must not depend on the time of day they run at. It is
// a Go option only: a production build calls Build without it and every environment's janitor runs on
// its schedule.
func WithoutJanitorScheduler() Option {
	return func(o *buildOptions) { o.noJanitorSched = true }
}

// WithoutUpdateScheduler keeps the scheduler of the image update checks from running, so that no environment is
// checked against a registry by itself at 06:00. It exists for tests, which must not depend on the time of day they
// run at nor reach a real registry. It is a Go option only: a production build calls Build without it.
func WithoutUpdateScheduler() Option {
	return func(o *buildOptions) { o.noUpdateSched = true }
}

// WithSelfContainerID supplies the ID of the container TierPlan runs in, and
// nothing else of the process (D-27). The command line passes the ID with the
// rest, by WithSelfProcess. Without either nothing is badged "this instance".
func WithSelfContainerID(id string) Option {
	return func(o *buildOptions) { o.self.ContainerID = id }
}

// checkActiveKey refuses to start on a master key other than the one the
// database was last rotated to (app_meta active_key_id). A database that was
// never rotated names none and is not checked. When the key comes from
// TIERPLAN_ENCRYPTION_KEY the usual cause is a variable that still holds the old
// key, and tierplan.key.new holds the one to use.
func checkActiveKey(ctx context.Context, st *store.Store, vlt *vault.Vault, dataDir string) error {
	active, err := backup.ActiveKeyID(ctx, st)
	if err != nil {
		return fmt.Errorf("read the active key: %w", err)
	}
	if active == "" || active == vlt.KeyID() {
		return nil
	}
	if vlt.KeySource() == "env" {
		newFile := filepath.Join(dataDir, vault.NewKeyFile)
		if key, rerr := vault.ReadKeyFile(dataDir, vault.NewKeyFile); rerr == nil && vault.KeyIDOf(key) == active {
			return fmt.Errorf("the master key was rotated and TIERPLAN_ENCRYPTION_KEY still holds the old one (%s). "+
				"Set TIERPLAN_ENCRYPTION_KEY to the contents of %s, restart TierPlan, then delete the file", vlt.KeyID(), newFile)
		}
		return fmt.Errorf("the master key was rotated to %s but TIERPLAN_ENCRYPTION_KEY holds %s: set it to the key that "+
			"`tierplan key rotate` wrote to %s", active, vlt.KeyID(), newFile)
	}
	return fmt.Errorf("the database was rotated to the master key %s but %s holds %s: restore the key file that "+
		"matches the database (the previous one is kept as %s after a rotation)",
		active, filepath.Join(dataDir, vault.KeyFile), vlt.KeyID(), vault.OldKeyFile)
}

// Build prepares the data directory, loads (or on first start generates) the
// master key, opens and migrates the database and assembles the server. It logs the effective configuration with secrets
// redacted. A migration failure (or a database newer than this binary) is
// returned as an error so `serve` exits non-zero before it listens (D-82, D-84).
func Build(ctx context.Context, cfg config.Config, log *slog.Logger, opts ...Option) (srv *Server, err error) {
	var bo buildOptions
	for _, opt := range opts {
		opt(&bo)
	}
	if log == nil {
		log = slog.Default()
	}
	log.Info("starting tierplan",
		"version", buildinfo.Get().Display,
		"config", cfg.Redacted(),
	)
	if cfg.TLSSelfSignedSet {
		log.Warn("TIERPLAN_TLS_SELF_SIGNED is deprecated and has no effect: TierPlan always serves HTTPS with a self-signed certificate unless you supply one. Remove it from your configuration.")
	}

	// DOCKER_HOST is honoured for unix:// only (D-21). Checking it before
	// anything is written means a bad value stops startup with a clear message.
	socketPath, err := engine.ParseDockerHost(cfg.DockerHost)
	if err != nil {
		return nil, err
	}
	// Before anything of the data directory is written, its lock and its database too: a database that an update has
	// only half put back is never opened.
	if err := exchange.RefuseHalfRestored(cfg.DataDir, buildinfo.Get().Version); err != nil {
		return nil, err
	}

	info, err := datadir.Prepare(cfg.DataDir, datadir.Options{})
	if err != nil {
		return nil, fmt.Errorf("prepare data directory: %w", err)
	}
	if !info.Persisted {
		log.Warn("the data directory is not persisted: data written to it is lost when the container is removed; mount a named volume or bind mount at "+info.Path,
			"path", info.Path, "reason", info.Reason)
	}

	// One server per data directory, and no offline `tierplan restore` beside it:
	// the lock is held until Close, and by every error path below it. It comes
	// before the key and the database, so a refused start writes nothing.
	unlock, err := datadir.Lock(info.Path)
	if err != nil {
		return nil, fmt.Errorf("another TierPlan is using the data directory %s: %w", info.Path, err)
	}
	defer func() {
		if err != nil {
			_ = unlock()
		}
	}()

	// A rotation that a crash cut short is finished or discarded before the key
	// is loaded: LoadOrCreate would otherwise mint a fresh key beside a
	// half-swapped pair of key files (D-33).
	recovered, err := vault.RecoverRotation(ctx, info.Path, cfg.EncryptionKey != "", func(ctx context.Context) (string, error) {
		return backup.StoredActiveKeyID(ctx, info.Path)
	})
	if err != nil {
		return nil, fmt.Errorf("recover an interrupted key rotation: %w", err)
	}
	if recovered {
		log.Warn("finished or discarded a master-key rotation that was interrupted")
	}

	// A restore from the web UI leaves its marker when it swaps the database. The
	// restored database gets one start: if it cannot start, the snapshot taken
	// before the swap goes back and the old state starts instead (T-03-105).
	marker, pending, merr := backup.ReadMarker(info.Path)
	if merr != nil {
		log.Error("a restore was pending but its marker cannot be read; starting without the safety net", "error", merr)
		_ = backup.RemoveMarker(info.Path)
		pending = false
	}
	// A rollback that an earlier process began is not a pending restore any more: it is finished, if it was cut short, and
	// its outcome recorded. A marker that says the files are back moves and deletes nothing, since the database may have
	// been in use since.
	rolledBack := false
	if pending && marker.State != "" {
		if marker.State == backup.MarkerRollingBack {
			log.Warn("finishing the rollback of a restore that was interrupted")
			if rbErr := backup.RollbackRestore(info.Path, marker); rbErr != nil {
				return nil, fmt.Errorf("finish rolling back a restore: %w", rbErr)
			}
		}
		rolledBack, pending = true, false
	}
	// cause is why the rolled back restore could not start, when this process saw it.
	var cause error
	// Nothing staged or uploaded before this start is of any use to it.
	if err := backup.ClearStaging(info.Path); err != nil {
		log.Warn("could not clear the restore staging directory", "error", err)
	}

	// What the update folder says is read after the restore marker is settled and before anything is built, so that a
	// server in the middle of an update holds changes before it serves anything (D-25, D-34).
	bo.updateStart = startRole(exchange.Open(info.Path), buildinfo.Get().Version)
	switch st := bo.updateStart; {
	case st.part == partHeld:
		log.Warn("an update is under way: TierPlan holds every change until it has ended", "update", st.plan.UpdateID, "error", st.why)
	case st.why != nil:
		log.Error("the outcome of an update cannot be read", "error", st.why)
	}

	srv, err = assemble(ctx, cfg, log, bo, info, unlock, socketPath)
	// Only a failure caused by the restored data goes back to the snapshot. A bad
	// TLS pair, a mistyped key variable or a cancelled start says nothing about
	// the restored database, so the restore keeps its one try for the next start.
	if err != nil && pending && !errors.Is(err, errRestoredState) {
		log.Error("the start failed for a reason unrelated to the restored data; the restore is kept and tried again at the next start", "error", err)
	} else if err != nil && pending {
		log.Error("the restored database could not start; going back to the pre-restore snapshot", "error", err)
		if rbErr := backup.RollbackRestore(info.Path, marker); rbErr != nil {
			return nil, fmt.Errorf("%w (and going back to the snapshot failed: %w)", err, rbErr)
		}
		rolledBack, pending, cause = true, false, err
		srv, err = assemble(ctx, cfg, log, bo, info, unlock, socketPath)
	}
	if err != nil {
		return nil, err
	}
	if rolledBack {
		recordRollback(ctx, srv, log, info.Path, marker, cause)
	}
	if pending {
		// The start was good on the database that is live, so the restore's job is told how it ended (D-30). It comes before
		// the marker goes: a process that dies in between writes it again at the next start, which changes nothing. A failed
		// write is logged and the marker still goes, since keeping it would let a later failure undo a restore that worked.
		if marker.JobID != "" {
			if err := jobstore.New(srv.store, nil, log).RestoreDone(context.WithoutCancel(ctx), marker.JobID, api.RestoreJobKind, api.RestoreJobLabel, marker.Started); err != nil {
				log.Error("could not record how the restore ended", "job", marker.JobID, "error", err)
			}
		}
		if err := backup.RemoveMarker(info.Path); err != nil {
			log.Warn("restore completed but its marker could not be removed", "error", err)
		} else {
			log.Info("restore completed", "snapshot", marker.Snapshot)
		}
	}
	// The restore is settled, so an outcome is told into the database that is live and the rollout is settled on it, both
	// before the first worker runs. A held server does both later, in its own loop.
	if bo.updateStart.part != partHeld {
		srv.update.conclude(ctx, bo.updateStart)
	}
	if srv.startWork != nil {
		srv.startWork()
	}
	close(srv.update.settled)
	return srv, nil
}

// upgradeHTTPStep is where the operator reads the manual step for a stored http
// URL. The heading is named here only, so the wording is changed in one place.
const upgradeHTTPStep = `docs/upgrade.md, "Upgrading from a plain-HTTP install"`

// refuseHTTPURLs stops startup when the public URL or the agent URL in effect is
// http: TierPlan serves HTTPS only (D-07). An upgraded plain-HTTP install and a
// restored backup can hold one in the settings. The refusal is a
// restoredStateError, so a pending restore rolls back instead of leaving an
// instance that cannot start. When TIERPLAN_PUBLIC_URL or TIERPLAN_AGENT_URL is
// set it wins over the stored value; a stored http value is then read once, only
// to say it is being ignored.
func refuseHTTPURLs(ctx context.Context, st *store.Store, inst *instance.Instance, cfg config.Config, log *slog.Logger) error {
	for _, u := range []struct {
		what, variable, key, effective string
		fixed                          bool
	}{
		{"public URL", "TIERPLAN_PUBLIC_URL", instance.SettingPublicURL, inst.PublicURL(), cfg.PublicURL != ""},
		{"agent URL", "TIERPLAN_AGENT_URL", instance.SettingAgentURL, inst.AgentURL(), cfg.AgentURL != ""},
	} {
		if !u.fixed {
			if isHTTPURL(u.effective) {
				// A sentence for the operator, not a wrapped error, so it keeps its capital and full stop.
				msg := fmt.Sprintf("The stored %s is %s. TierPlan serves HTTPS only and will not start. Set %s to the https address and keep it set, or see %s.",
					u.what, u.effective, u.variable, upgradeHTTPStep)
				return errors.New(msg)
			}
			continue
		}
		stored, err := st.RQ.GetSetting(ctx, u.key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read the stored %s: %w", u.what, err)
		}
		if err == nil && isHTTPURL(stored) {
			log.Warn("the stored "+u.what+" is http and is ignored while "+u.variable+" is set; TierPlan serves HTTPS only, so keep the variable set",
				"stored", stored, "variable", u.variable)
		}
	}
	return nil
}

func isHTTPURL(v string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), "http://")
}

// errRestoredState marks a start failure that comes from the data a restore put
// in place: the database cannot be opened, is on a key this instance does not
// hold, cannot be migrated or does not load.
var errRestoredState = errors.New("the restored data cannot start")

// restoredStateError wraps err so that errors.Is(err, errRestoredState) holds
// while the message stays exactly err's own.
type restoredStateError struct{ err error }

func (e restoredStateError) Error() string      { return e.err.Error() }
func (e restoredStateError) Unwrap() error      { return e.err }
func (restoredStateError) Is(target error) bool { return target == errRestoredState }

// causeNotRecorded stands for the cause of a rolled back restore when the process that saw it did not record it.
const causeNotRecorded = "The restored database could not start, and the reason was not recorded at the time; see the log of that start."

// recordRollback ends the job of a restore that was rolled back as failed and records backup.failed (stage restore_boot) in
// the audit chain of the database that is live again. The marker goes only when both are written; otherwise the next start
// writes what is missing, so the audit row can repeat after a crash but is not lost. The start goes on either way. cause is
// nil when an earlier process saw it.
func recordRollback(ctx context.Context, srv *Server, log *slog.Logger, dir string, m backup.Marker, cause error) {
	ctx = context.WithoutCancel(ctx)
	// The row of the job reads running or interrupted; this writes over it (D-30). A restore from the setup wizard has none.
	recorded := true
	if m.JobID != "" {
		if err := jobstore.New(srv.store, nil, log).RestoreRolledBack(ctx, m.JobID, api.RestoreJobKind, api.RestoreJobLabel, m.Started); err != nil {
			log.Error("could not record how the restore ended; the next start tries again", "job", m.JobID, "error", err)
			recorded = false
		}
	}
	if !m.Audited {
		why := causeNotRecorded
		if cause != nil {
			why = cause.Error()
		}
		if err := srv.audit.Record(ctx, audit.Entry{
			Actor:      audit.SystemRestore,
			Action:     audit.ActionBackupFailed,
			TargetType: "backup",
			Result:     audit.ResultFailure,
			Reason:     "restore_boot",
			Details:    map[string]string{"stage": "restore_boot", "error": why},
		}); err != nil {
			log.Error("could not record the failed restore; the next start tries again", "error", err)
			return
		}
	}
	if !recorded {
		if err := backup.MarkAudited(dir, m); err != nil {
			log.Warn("could not note that the failed restore is in the audit log", "error", err)
		}
		return
	}
	if err := backup.RemoveMarker(dir); err != nil {
		log.Warn("the restore was rolled back but its marker could not be removed", "error", err)
	}
}

// The budget of failed bearer-token attempts, per client address (D-12, AM-07). An address may fail
// bearerFailBurst times at once and then once per bearerFailEvery; an address not seen for bearerFailIdle is
// forgotten. The budget has a limiter of its own so a broken script cannot lock browser sign-in. The API
// reference and the access guide quote these numbers, and a test compares them with the pages.
const (
	bearerFailBurst = 10
	bearerFailEvery = 6 * time.Second
	bearerFailIdle  = 10 * time.Minute
)

// assemble loads the master key, opens and migrates the database and builds the
// server on the prepared, locked data directory. It closes what it opened when it
// fails, and leaves the lock to its caller.
func assemble(ctx context.Context, cfg config.Config, log *slog.Logger, bo buildOptions, info datadir.Info, unlock func() error, socketPath string) (srv *Server, err error) {
	// The master key comes before the database: a bad TIERPLAN_ENCRYPTION_KEY
	// should stop startup before anything is written (D-13).
	vlt, err := vault.LoadOrCreate(cfg.EncryptionKey, info.Path, log)
	if err != nil {
		return nil, fmt.Errorf("load encryption key: %w", err)
	}
	log.Info("encryption key loaded", "key_id", vlt.KeyID(), "source", vlt.KeySource())
	log.Info("docker socket", "path", socketPath, "present", engine.SocketExists(socketPath))

	st, err := store.Open(ctx, info.Path)
	if err != nil {
		return nil, restoredStateError{fmt.Errorf("open database: %w", err)}
	}
	// A database rotated to another key cannot be opened with this one, so say
	// so before anything is migrated or written (D-33).
	if err := checkActiveKey(ctx, st, vlt, info.Path); err != nil {
		_ = st.Close()
		return nil, restoredStateError{err}
	}
	res, err := store.Migrate(ctx, st, store.MigrateOptions{
		AppVersion: buildinfo.Get().Version,
		DataDir:    info.Path,
		SkipBackup: cfg.SkipPreMigrateBackup,
		SourceURL:  buildinfo.Get().SourceURL,
	})
	if err != nil {
		_ = st.Close()
		return nil, restoredStateError{fmt.Errorf("migration failed: %w", err)}
	}
	attrs := []any{"from", res.From, "to", res.To}
	if res.SnapshotPath != "" {
		attrs = append(attrs, "snapshot", res.SnapshotPath)
	}
	log.Info("database ready", attrs...)

	// A running job and the operation lock do not outlive their process, so a deploy that was running when the
	// last one stopped is not running now. It ends interrupted, its revision failed, and its stack reads Deploy
	// failed and offers a roll back (Open Q5).
	// The stacks it lists are the ones whose hostname claims may be the failed revision's; they are put back below, once
	// the ingress store exists (D-45).
	interrupted, err := stackops.Repo{Store: st, Vault: vlt}.MarkInterrupted(ctx)
	if err != nil {
		_ = st.Close()
		return nil, restoredStateError{fmt.Errorf("mark interrupted stack deploys: %w", err)}
	}
	if len(interrupted) > 0 {
		log.Warn("stack operations that were running when the server stopped were marked interrupted", "count", len(interrupted))
	}

	// A job still recorded as running belonged to a process that is gone as well. Before anything is served each is ended
	// as interrupted, so none reads "running" for ever (D-06). The hub built below starts empty, so no slot is held for them.
	jobStore := jobstore.New(st, nil, log)
	cut, err := jobStore.MarkInterrupted(ctx)
	if err != nil {
		_ = st.Close()
		return nil, restoredStateError{fmt.Errorf("mark interrupted jobs: %w", err)}
	}
	if cut > 0 {
		log.Warn("jobs that were running when the server stopped were marked interrupted", "count", cut)
	}
	// What the record no longer keeps goes before it can be read. A table too large for a moment is not a reason to stay down,
	// and the hourly run tries again.
	if _, err := jobStore.Purge(ctx); err != nil {
		log.Warn("could not remove old jobs", "error", err)
	}

	// The Compose SDK that deploys a standalone stack keeps process-wide state (its Docker CLI
	// configuration directory and its logging), set once here and never per deploy. The directory is
	// private to the SDK and always empty, under the data directory.
	if err = dockerx.InitCompose(info.Path, log); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("prepare the Compose SDK: %w", err)
	}

	// /readyz needs a usable data directory and a database at this binary's
	// schema version (D-86).
	ready := func(ctx context.Context) error {
		if err := datadir.CheckWritable(info.Path); err != nil {
			return err
		}
		return st.Ready(ctx)
	}

	aud := audit.NewWriter(st, vlt, log, nil)

	// The janitor's runs are in memory as well as on record: one still waiting or running belongs to a
	// process that is gone. Before anything can start a run, each is ended as failed with the reason
	// server_restarted and audited, so none reads "running" for ever, and then the run history is pruned to
	// the retention, before the scheduler starts (D-16, RESEARCH F12).
	janitorRuns := &janitor.SQLStore{St: st}
	sweepAt := time.Now()
	if bo.janitorClock != nil {
		sweepAt = bo.janitorClock.Now()
	}
	swept, err := janitorRuns.MarkInterruptedRuns(ctx, sweepAt)
	if err != nil {
		_ = st.Close()
		return nil, restoredStateError{fmt.Errorf("mark interrupted janitor runs: %w", err)}
	}
	if len(swept) > 0 {
		log.Warn("janitor runs that were working when the server stopped were marked failed", "count", len(swept))
		janitor.AuditInterrupted(ctx, aud, log, swept)
	}
	// The retention is the one the instance defaults store (D-16), so a limit saved on the settings page
	// holds across a restart. One that cannot be read prunes nothing rather than guessing.
	if keep, rerr := (janitor.PolicyStore{St: st}).Retention(ctx); rerr != nil {
		log.Warn("could not read the janitor run history retention, so the history was not pruned", "error", rerr)
	} else if pruned, perr := janitorRuns.PruneAll(ctx, keep, sweepAt); perr != nil {
		log.Warn("could not prune the janitor run history beyond the retention", "error", perr)
	} else if pruned > 0 {
		log.Info("pruned janitor runs beyond the retention", "count", pruned, "days", keep.Days, "runs", keep.Runs)
	}

	// While no user exists every start mints a fresh setup token, writes it to
	// the data directory and logs it (D-01). There is no setting that skips or
	// prefills it (D-79).
	gate := auth.NewSetupGate(st, info.Path, log)
	if err := gate.Init(ctx); err != nil {
		_ = st.Close()
		return nil, restoredStateError{fmt.Errorf("initialise the setup gate: %w", err)}
	}

	// The instance name and public URL come from the settings table, with
	// TIERPLAN_PUBLIC_URL winning (D-04). The Origin guard reads the cached
	// origin on every mutation, so a change made at setup applies at once.
	inst, err := instance.Load(ctx, st, cfg)
	if err != nil {
		_ = st.Close()
		return nil, restoredStateError{fmt.Errorf("load instance settings: %w", err)}
	}
	if err := refuseHTTPURLs(ctx, st, inst, cfg, log); err != nil {
		_ = st.Close()
		return nil, restoredStateError{err}
	}

	// Revisions beyond the retention limit go once at startup, after the deploys that were running are ended
	// (their revisions are failed now, none is pending): a lowered limit, a restored database and a stack
	// that last pruned before this version all reach the limit here (D-01). A failure is logged: a stack
	// with too many revisions still works.
	if pruned, perr := (stackops.Repo{Store: st, Vault: vlt}).PruneAll(ctx, inst.StackRevisionsKept()); perr != nil {
		log.Warn("could not prune the stack revisions beyond the retention limit", "error", perr)
	} else if pruned > 0 {
		log.Info("pruned stack revisions beyond the retention limit", "count", pruned, "kept", inst.StackRevisionsKept())
	}

	// HTTPS comes from a supplied pair or a generated self-signed certificate
	// (D-12). It is prepared here so a bad pair stops startup before listening.
	tlsClock := bo.tlsRefreshClock
	if tlsClock == nil {
		tlsClock = stackops.RealClock()
	}
	tlsSrc, tlsSrcKind, err := newCertSource(ctx, cfg, sealedCertStore{st: st, v: vlt}, inst.PublicURL, inst.AgentURL, tlsClock.Now)
	if err != nil {
		_ = st.Close()
		// The self-signed certificate lives in the database, so a row that cannot be opened or
		// decoded, or a re-sign for the restored URLs that fails, comes from restored state and a
		// pending restore goes back to its snapshot. A supplied pair comes from files the restore
		// did not touch: that error stays plain and the restore keeps its try.
		if cfg.TLSCertFile == "" && cfg.TLSKeyFile == "" {
			return nil, restoredStateError{err}
		}
		return nil, err
	}
	rt := newHTTPSRuntime()
	rt.Install(tlsSrcKind, tlsSrc.GetCertificate)
	// The pin welcomes list is settled once, from the self-signed identity and never from the
	// served certificate (D-19): a Let's Encrypt leaf's pin is not published and a renewal does
	// not change what a welcome lists. In cert-files mode the identity is kept without being
	// served (D-21).
	if tlsSrcKind == tlsKindSelfSigned {
		rt.SetSelfSignedPin(spkiPin(&tls.Config{GetCertificate: tlsSrc.GetCertificate}))
	} else {
		var identityPin string
		identityPin, err = selfSignedIdentityPin(ctx, sealedCertStore{st: st, v: vlt}, cfg, inst.PublicURL, inst.AgentURL, tlsClock.Now)
		if err != nil {
			_ = st.Close()
			// A key that cannot be read comes from restored state, as in the self-signed branch above.
			return nil, restoredStateError{fmt.Errorf("prepare the self-signed identity: %w", err)}
		}
		rt.SetSelfSignedPin(identityPin)
	}
	switch rt.Kind() {
	case tlsKindSelfSigned:
		log.Info("TierPlan serves HTTPS with its own self-signed certificate. Your browser will warn about it: check that the warning shows this SHA-256 fingerprint before you continue",
			"sha256", fingerprint(rt.Config()), "tls_pin", spkiPin(rt.Config()),
			"certificate", filepath.Join(info.Path, selfSignedDir, mirrorCertFile))
	default:
		log.Info("serving HTTPS", "certificate_file", cfg.TLSCertFile, "sha256", fingerprint(rt.Config()))
	}

	sessions := auth.NewSessions(st, vlt, cfg.SessionIdleTimeout, cfg.SessionRememberLifetime, nil)
	checker := rbac.NewChecker(st, rbac.WithTokenWrites(inst.APITokenWritesEnabled))
	accessSvc := access.New(st, aud, checker, cfg.InviteTTL)
	// One clock for the access service and the bearer: a rotation's prev_expires_at and the bearer's
	// comparison against it must read the same time, or a test could not end an overlap (research Pitfall 4).
	if bo.tokenClock != nil {
		accessSvc.Now = bo.tokenClock
	}

	// Five password attempts per user at once, then one every 12 seconds (T-01-60): ample for a
	// person, slow for a guesser. POST /api/me/password and the token routes that re-ask for the
	// password (a write create, a rotate) hold this same instance, so a guess spends one budget
	// whichever route it goes through (phase 41 D-02).
	pwLimiter := auth.NewIPLimiter(12*time.Second, 5, 10*time.Minute, bo.passwordClock)

	// Sign-in: 10 attempts at once, then one every 2 seconds, per client address.
	// This is protection against stuffing across usernames; the per-account lock
	// is in auth.Login (D-29).
	login := auth.NewLogin(st, sessions, aud, cfg.LoginMaxFailures, cfg.LoginLockout,
		auth.NewIPLimiter(2*time.Second, 10, 10*time.Minute, nil), log, nil)

	// Refusals an anonymous client can repeat for free (a denied route, a setup
	// attempt after setup, a rate-limited sign-in) would each take the single
	// write connection and could starve signed-in users (WR-04). Each address
	// gets 20 audit rows at once, then 10 a minute; the rest are counted and
	// written as one summary row per key a minute, so every refusal is still
	// recorded (D-49, T-01-35). Signed-in actors pass straight through.
	anonAudit := auth.NewAuditThrottle(aud, auth.NewIPLimiter(6*time.Second, 20, 10*time.Minute, nil), log, nil)
	login.SetAnonymousAuditor(anonAudit)

	// A signed-in user's refusals are different: the first of each kind is written
	// in full before the answer goes out, and identical repeats inside a minute
	// become one "refused xN" entry, so a refreshing tab cannot flood the single
	// write connection or the log (D-20). Everything else, anonymous refusals
	// included, passes through to the anonymous throttle.
	refusals := auth.NewRefusalCoalescer(anonAudit, log, bo.refusalClock)

	// The environment registry and its health monitors. Nothing is added here:
	// the local host becomes an environment only when an admin asks (D-19).
	// TierPlan's own container was identified before the privilege drop and is
	// handed in with WithSelfProcess (RESEARCH A9). The ID is checked here, once
	// and before anything relies on it: from here on everything takes it from bo.self.
	monitor := envs.NewMonitor(log, nil, nil)
	bo.self = checkedSelfID(ctx, socketPath, bo.self, info.Path, 0, log)
	selfID := bo.self.ContainerID
	// What the server is part of, for the stack lists and for what it refuses to do to itself (D-55).
	selfIdentity := selfid.NewSource(ctx, selfIdentityReader(socketPath, selfID, log), time.Now)
	selfNamespace := selfIdentity.Identity().StackNamespace
	envSvc := envs.NewService(st, aud, monitor, cfg.DockerHost, selfID, nil)
	// The dashboard counts and the four lists read one snapshot of Docker, cached
	// for 5 seconds per environment (Pitfall 22, D-57).
	snapshots := envs.NewSnapshots(monitor, envs.DefaultSnapshotTTL, time.Now)
	// One Docker events stream per online environment, in memory only (D-57).
	// The hub watches the monitor, so it starts and stops with each environment
	// and needs no wiring in the environment service.
	hub := envs.NewHub(monitor, snapshots, log, time.Now)

	// Agents dial in over /agent/connect. Enrolment checks the join token and
	// issues a certificate from the environment's own CA (D-01, D-07); the hub
	// holds the live sessions and tells the environment registry about each, so
	// a connected agent becomes a monitor target (RESEARCH Pattern 5).
	agentSvc := agents.NewService(st, vlt, aud, nil)
	// Agents heartbeat at cfg.AgentHeartbeatInterval, which the welcome tells
	// them, and a session silent for cfg.AgentOfflineAfter is closed (D-41).
	// Heartbeats stay in memory; last_seen_at is written at most once a minute.
	// Refused handshakes are anonymous and cost an audit row each, so they go
	// through a throttle of their own: 20 rows at once per address, then one every
	// 6 seconds, with the rest counted into one summary row a minute (RESEARCH
	// Pitfall 8, D-13). It is separate from anonAudit so that agents behind one
	// address and people signing in do not spend each other's budget.
	agentAudit := auth.NewAuditThrottle(aud, auth.NewIPLimiter(6*time.Second, 20, 10*time.Minute, nil), log, nil)
	// The ingress channel's refused handshakes cost an audit row each as well, and go through a throttle of their
	// own, with the same budget, so that nodes and agents behind one address do not spend each other's (T-22-46). The
	// clocks are passed explicitly (D-36).
	ingressAudit := auth.NewAuditThrottle(aud, auth.NewIPLimiter(6*time.Second, 20, 10*time.Minute, time.Now), log, time.Now)
	// The pin an install command carries, and the hint a refused agent gets, are
	// both read when asked: the pin changes only if the self-signed key is
	// replaced, and the endpoint follows Settings.
	tlsPin := rt.Pin
	// Whether the served certificate is trusted for the public host is judged at the ACME clock's time,
	// the clock the tests move, and read when asked: the public URL changes with Settings.
	trustNow := time.Now
	if bo.acmeClock != nil {
		trustNow = bo.acmeClock.Now
	}
	trust := newTrustChecker(bo.trustRoots, trustNow, func() string { return hostOf(inst.PublicURL()) })
	agentTrust := func() string { return rt.agentTrust(trust) }
	// Strict-Transport-Security is the policy's decision, made off the request path and read from an
	// atomic snapshot (D-10). It reads time from the same clock as the certificates and the trust
	// verdict, and waits on a clock of its own.
	hsts := newHSTSPolicy(trustNow, trust, rt, cfg.ACME.HSTS, bo.hstsClock, hstsDB{r: st.RQ, w: st.Q}, log)
	hsts.publicURL = inst.PublicURL
	hsts.SetAudit(aud.Record)
	rt.SetOnInstall(hsts.Wake)
	// One ingress store and one notifier for the whole server: the stack routes judge and (from the deploy gates on) write
	// the stacks' hostnames through the store, and the notifier wakes the reconciler of the environment that changed.
	ingressNotifier := ingress.NewNotifier()
	// The hostname policy refuses the host agents and proxies dial, the agent URL's else the public URL's. It is read from the
	// instance on every World read, so a settings change applies at once (D-10, SELF-05).
	ingressStore := ingressstore.New(ingressstore.Deps{St: st, Vault: vlt, Notifier: ingressNotifier, AgentHosts: func() []string {
		if h := hostOf(inst.AgentBase()); h != "" {
			return []string{h}
		}
		return nil
	}})
	// TierPlan's own route: the live trusted-proxy set and the route's origin, from the stored system claim and the ingress
	// ensure loop's observations of TierPlan's own network, never from a request (D-06, D-07). The claim is read once now
	// (Pitfall 6); the observations arrive once the ingress deployer below is built.
	selfNow := time.Now
	if bo.janitorClock != nil {
		selfNow = bo.janitorClock.Now
	}
	selfRt := newSelfRoute(ingressStore.SystemClaim, selfNow, log)
	ingressStore.OnSystemClaimChanged(selfRt.claimChanged)
	if err := selfRt.Reload(ctx); err != nil {
		log.Warn("the system claim could not be read at start; TierPlan's own route is not trusted until the next ensure pass", "error", err)
	}
	// The health broker is told what the tunnel hub sees, and recomputes every
	// environment's health on a tick, so one stream per tab can say what changed.
	broker := envs.NewBroker(envSvc, nil)
	// The proxy observer notices a reverse proxy that is misconfigured from the
	// requests it carries and from agent endpoint requests that are not upgrades,
	// remembers it for an hour and tells the open bells when a kind appears (D-53).
	// It looks at no request until the live trusted set is known, so a proxy on TierPlan's own network is not reported
	// as untrusted in the first minutes after a restart (A-08).
	// Requests for TierPlan's own route host, while the route is on, are no URL mismatch (28-UAT 9f).
	proxyObs := httpx.NewProxyObserver(inst.PublicURL, nil).OnNew(broker.PublishProxyWarning).HoldUntil(selfRt.Ready).AlsoMatch(selfRt.RouteOrigins)
	tunnelHub := tunnel.NewHub(agentSvc, envSvc, log, nil).
		WithNotifier(broker).
		OnUpgradeFailure(proxyObs.RecordUpgradeFailure).
		// The hub checks each handshake against the address agents are told to dial:
		// the agent URL when one is set, else the public URL (D-18).
		WithPublicURL(inst.AgentBase).
		// Every welcome, and every push when an address changes, carries the
		// endpoint agents are told to dial (D-19).
		WithEndpoint(inst.AgentEndpoint).
		WithPins(rt.WelcomePins).
		WithTiming(cfg.AgentHeartbeatInterval, cfg.AgentOfflineAfter).
		WithLastSeen(agentSvc).
		WithServerVersion(buildinfo.Get().Version).
		// An agent outside the version window is told the manual command that
		// updates it, for its kind of environment (D-25).
		WithUpdateHint(func(tooOld bool, envType string) string {
			return agents.UpdateHint(tooOld, envType, agents.InstallParams{
				Endpoint: inst.AgentEndpoint(), Pin: tlsPin(), ServerVersion: buildinfo.Get().Version,
			})
		}).
		WithConnectLimit(cfg.AgentConnectBurst).
		WithRefusalAudit(agentAudit)
	// A revoke commits first and then closes the agent's live session through the hub.
	agentSvc.WithKicker(tunnelHub)
	// An enrolment never retires a host's earlier agent while the hub has it connected.
	agentSvc.WithLive(tunnelHub)
	// A re-initialised swarm that is recorded, or adopted, reaches every open
	// overview at once instead of at the next tick.
	agentSvc.WithNotifier(broker)

	// The registry rolls an environment's health up from its agents, so it reads
	// the live ones from the hub and uses the configured windows (D-41); every
	// Docker read of an environment goes through the aggregator over the registry,
	// the snapshot cache and the events hub (D-47).
	envSvc.WithAgents(tunnelHub).WithHealth(envs.HealthConfig{
		OfflineAfter: cfg.AgentOfflineAfter, Grace: cfg.AgentReconnectGrace,
		// An agent older than this server shows an update badge in the overview.
		ServerVersion: buildinfo.Get().Version,
	})
	// The cluster reader keeps what a swarm's managers say about it: which manager
	// leads, the nodes, the failing services. It retries a read once on another
	// manager and says so, and it feeds the rollup and the overview (D-43).
	// Each node list it reads is shown to the reaper, which revokes the agent of a
	// node that has left the swarm (D-10).
	clusters := envs.NewClusters(envSvc, snapshots, envs.ClusterOptions{
		Publisher: broker, Events: hub, Reaper: agents.NewReaper(agentSvc),
		Grace: cfg.FailingServiceGrace, Log: log,
	})
	envSvc.WithClusters(clusters)
	// An enrolling swarm agent's node is checked against the node list a manager last gave. This
	// is set here, before the agent endpoint is mounted and so before any enrolment can run.
	agentSvc.WithNodeLists(clusters)
	// After a server upgrade the updater brings agents of an older release up to date
	// through the tunnel, one message per swarm through its leading manager, one per
	// standalone host, unless the environment or the host switched it off (D-24, D-28).
	// It hears of each agent's control stream and each update_result from the hub.
	updateHub := agents.HubSource(tunnelHub)
	if bo.updateHub != nil {
		updateHub = bo.updateHub(updateHub)
	}
	// One gate for every writer of an image (D-05).
	imageGate := newRolloutGate(st, log, bo.rolloutClock)
	updater := agents.NewUpdater(agentSvc, updateHub, func(envID string) (string, bool) {
		id := clusters.LeaderAgent(envID)
		return id, id != ""
	}, buildinfo.Get().Version, nil).WithLogger(log).
		// While a rollout runs it says which agents may be updated, by the updater itself or by hand (D-07).
		WithHold(imageGate)
	tunnelHub.WithUpdateObserver(updater)
	// Removing an environment can first have its online agents uninstall themselves,
	// through the same control streams, and hears their answers the same way (D-30).
	envSvc.WithUninstaller(updater)
	aggregator := envs.NewAggregator(envSvc, snapshots, hub, time.Now)
	// A rollout reads what the agents run through the same engines as the ingress does.
	updater.WithEngine(ingressEngine{agg: aggregator, clusters: clusters})
	// The address reader tells how full the address pools of an environment are. The networks,
	// stacks and dashboard routes read it as well as its own route, so it is built once.
	addressSpaces := envs.NewAddressSpaces(envSvc, aggregator, clusters, envs.AddressSpaceOptions{Now: bo.addressClock, Log: log})
	// The cluster views carry each environment's address space summary, so a swarm that is out of
	// address space is degraded wherever health is shown (D-06).
	clusters.WithAddressSpaces(addressSpaces)
	// The subnet check reads the routes of each node's host: through the agents' tunnels, and for
	// TierPlan's own host from the route file mounted into its container (TIERPLAN_HOST_ROUTE_FILE).
	hostRoutes := envs.NewHostRoutes(envSvc, tunnelHub, envs.HostRoutesOptions{LocalRouteFile: cfg.HostRouteFile, Log: log})
	// A standalone host's pools count the blocks its routes overlap, which its daemon skips.
	addressSpaces.WithHostRoutes(hostRoutes)

	spa := webui.Handler(web.FS(), inst.BasePath)
	// The wizard restore routes share the setup routes' gate, limiter and audit.
	setupDeps := api.SetupDeps{
		Gate: gate,
		// 5 attempts at once, then one every 12 seconds, per client address (D-05).
		Limiter:   auth.NewIPLimiter(12*time.Second, 5, 10*time.Minute, nil),
		Audit:     aud,
		AnonAudit: anonAudit,
		Store:     st,
		Config:    cfg,
		Instance:  inst,
		Sessions:  sessions,
		SPA:       spa,
		Log:       log,
	}
	restart := newRestarter()

	// Scheduled backups go to TIERPLAN_BACKUP_DIR, or the backups folder of the data
	// directory, which the pre-migration and pre-restore snapshots share (D-32).
	backupDir := cfg.BackupDir
	if backupDir == "" {
		backupDir = filepath.Join(info.Path, "backups")
	}
	// A process killed in the middle of a backup leaves the unencrypted copy of the
	// database it was working on; the start removes the old ones.
	backup.SweepWorkFiles(info.Path, backupDir, time.Now(), log)
	backups := &backup.Scheduler{
		Store: st, Vault: vlt, Audit: aud, Dir: backupDir, DataDir: info.Path, Log: log,
		AppVersion:   func() string { return buildinfo.Get().Version },
		InstanceName: inst.Name, PublicURL: inst.PublicURL,
	}

	shellRegistry := shells.NewRegistry(nil)
	// The job hub holds the long-running work in memory. The job store keeps the start and the end of each job, so how it
	// went can be read after a restart (JOB-01); the audit log is still the durable record of who did what. Close ends every
	// running job and records its end before the database closes (D-26). A job cut off by the server stopping ends interrupted:
	// the signal context and a requested restart say that it is, before anything closes the hub (D-43).
	jobHub := jobs.New(jobs.Options{Store: jobStore, Stopping: func() bool { return ctx.Err() != nil || restart.pending() }})
	// Held before anything can ask for a job or for a change: both stay held until the update has ended.
	held := bo.updateStart.part == partHeld
	hold := httpx.NewHold()
	if held {
		hold.Begin()
		jobHub.HoldStarts()
	}
	updateClock := bo.updateClock
	if updateClock == nil {
		updateClock = stackops.RealClock()
	}
	// The waits of GET /api/jobs/{jobId}?wait=true; serve releases them when the server stops.
	jobWaits := api.NewJobWaits(0)
	// Let's Encrypt: the manager swaps the live certificate through the installer and answers the
	// HTTP-01 check from its token store on the existing listener (D-01, D-02). A bad directory
	// setting stops start-up.
	// listening is closed once the server accepts connections; the start-time issue of TIERPLAN_ACME=on
	// waits for it.
	listening := make(chan struct{})
	// One DNS provider map for the whole server: the manager issues certificates through it and the ingress domain routes
	// test a domain's token through it, so the one WithACMEDNS option redirects the token of both (and only a Go option can).
	var acmeDNS acme.DNSDeps
	if bo.acmeDNS != nil {
		acmeDNS = *bo.acmeDNS
	}
	if acmeDNS.Providers == nil {
		acmeDNS.Providers = defaultDNSProviders()
	}
	// wireACME runs before the ingress hub exists, and the certificate preflight asks it which hosts nodes dial, so the
	// hub is reached through a reference that is filled in once it is built (D-29, T-22-48).
	var ingressHubRef atomic.Pointer[ingresshub.Hub]
	ingressDialHosts := func() []string {
		if h := ingressHubRef.Load(); h != nil {
			return h.DialHosts()
		}
		return nil
	}
	acmeWire, err := wireACME(cfg, log, st, vlt, inst, jobHub, tunnelHub, rt, tlsSrc, bo.acmeClock, &acmeDNS, hsts, listening, ingressDialHosts)
	if err != nil {
		jobHub.Close()
		tunnelHub.Close()
		_ = st.Close()
		return nil, err
	}
	// TierPlan's own route (D-12, D-14): the trust set a proxy verifies TierPlan against is the self-signed anchor and the
	// chain served now, and the holder builds the reconciler's self input from it, the instance's URLs, TIERPLAN_LISTEN's port
	// and whether TierPlan's own certificate renews over HTTP-01. The same URL reader feeds the deployer.
	selfURLs := instanceSelfURLs(inst, cfg.Listen)
	ownTr := newOwnTrust(rt.servedChain, tlsSrc.Leaf, tlsClock.Now).useClock(tlsClock)
	selfRt.wire(selfInputs{trust: ownTr, urls: selfURLs, http01: ownHTTP01InUse(acmeWire.mgr), notify: ingressNotifier.Notify})
	// A certificate install (Let's Encrypt, or the fallback to self-signed) moves the trust set and wakes TierPlan's own
	// environment's reconciler in the same step (D-14).
	registerSelfInstallHook(rt, selfRt)
	// One sampler hub serves every viewer of any container's stats (D-29 to D-31).
	statsHub := api.NewStatsHub(aggregator, api.StatsHubOptions{Log: log})
	registryStore := registry.NewStore(st, vlt, nil)
	resolver := registry.NewResolver(registryStore)
	// The stack operation lock and the drift results are shared by the stack routes and the background drift check,
	// which looks at each stack of a monitored environment on a timer, on the Docker events that name it and when an
	// operation on it ends, and never while an operation holds the lock (D-22).
	stackLocks, driftStore := stackops.NewLocks(), stackops.NewDriftStore()
	// The changes of several steps that take no lock and run as no job, counted for the readiness of an update (D-19).
	inflight := &stackops.Inflight{}
	// Set by the restore routes while a restore is being applied, before it has a job or has asked for the restart.
	var restoreApplying atomic.Bool
	// The orphan check asks the stacks which networks they declare external and whether one holds an operation, so a
	// network a stack uses or is deploying is never listed (NET-04). It opens the stacks with the vault, as every
	// other reader of a stack does.
	netFacts := stackops.NetFacts{Repo: stackops.Repo{Store: st, Vault: vlt}, Locks: stackLocks}
	addressSpaces.WithStackFacts(netFacts)
	// The janitor reads what each stack's own file says (x-tierplan: {keep: true}) with the same loader and deadline.
	janitorFacts := stackops.JanitorFacts{Repo: stackops.Repo{Store: st, Vault: vlt}}
	driftMonitor := stackops.NewDriftMonitor(stackops.DriftMonitorDeps{
		Ops:  stackops.Deps{Aggregator: aggregator, Clusters: clusters, Resolver: resolver, Checker: checker, Log: log},
		Repo: stackops.Repo{Store: st, Vault: vlt}, Store: driftStore, Audit: st, Locks: stackLocks,
		Subscribe: aggregator.EventRows, Log: log,
	})
	// The worker follows an environment by its ID: the local host is announced by the monitor, an agent environment (a
	// swarm, or a host with an agent) by the service when its first agent connects, and its events are the environment's
	// merged feed. The monitor's own keys for an agent's target are not environment IDs (STK-14).
	monitor.Watch(driftMonitor.EnvStarted, driftMonitor.EnvStopped)
	envSvc.WatchAgentEnvironments(driftMonitor.EnvStarted, driftMonitor.EnvStopped)
	// Every call the server makes to a registry dials through one egress policy (T-05-38).
	registryEgress := registry.NewEgressPolicy(cfg.RegistryBlockCIDRs)
	registryClients := registry.NewClientCache(registryEgress, buildinfo.Get().Version, log)
	// The vulnerability DB mirror (phase 31) reads the registries through the same egress policy and stored
	// credentials, and hands what it mirrors to the agents through the hub. The hub does not serve yet.
	// The scan policy is loaded before the hub reconciles any agent, so the hub never asks an empty cache and never
	// sees an unset setting (D-24). The WithScanSetting and WithVulnDB test options still override what production uses.
	vsPolicy, scanCache, err := buildVulnScanPolicy(ctx, st, log)
	if err != nil {
		jobHub.Close()
		tunnelHub.Close()
		_ = st.Close()
		return nil, err
	}
	var scanSrc tunnel.ScanSettingSource = scanCache
	if bo.scanSetting != nil {
		scanSrc = bo.scanSetting
	}
	tunnelHub.WithScanSetting(scanSrc)
	vdbOpts := bo.vulnDB
	if vdbOpts.ScanningInUse == nil {
		vdbOpts.ScanningInUse = scanCache.InUse
	}
	vdb := buildVulnDB(ctx, st, info.Path, registryEgress, resolver, tunnelHub, vdbOpts, log)
	// The scan service (phase 32): its loops and the hooks that join it to the mirror, the agents, the janitor and the
	// policy are set below, once those exist, and started with the other background work.
	vulnScanSvc := buildVulnScan(vulnScanInputs{
		Store: st, Hub: tunnelHub, Jobs: jobHub, Audit: aud, Policy: scanCache, Mirror: vdb.built, MirrorPending: vdb.firstFetchPending, Clock: vdbOpts.Clock, Log: log,
		Holders: &vulnscan.HolderSource{Snaps: aggregator, Inputs: envSvc, Identity: vulnscan.NewIdentityReader(aggregator), Log: log},
		Events:  aggregator.EventRows,
	})
	// The holder watch follows each monitored environment's merged event feed and kicks the findings reconciler when what
	// the environment holds changes, so an image that left and came back is raised again (D-16). It is announced the
	// environments here, as the drift check is above and before envSvc.StartAll: an environment that is already
	// monitored is not announced.
	monitor.Watch(vulnScanSvc.holderWatch.EnvStarted, vulnScanSvc.holderWatch.EnvStopped)
	envSvc.WatchAgentEnvironments(vulnScanSvc.holderWatch.EnvStarted, vulnScanSvc.holderWatch.EnvStopped)
	// Every agent session start kicks the reconciler, not only an environment's first: after a restart the agents
	// reconnect after the opening pass, and the bell catches up within one coalesce (IN-05, D-15).
	envSvc.WatchAgentSessions(vulnScanSvc.agentSessionStarted)
	// Git over HTTPS dials through the same policy. go-git keeps its protocols in a package variable, so the
	// transport is installed once, here, before any route can run a git call (Phase 9, T-09-01).
	gitx.InstallTransport(registryEgress)
	gitClient := gitx.NewGoGit(gitx.Options{Policy: registryEgress, Log: log, Root: filepath.Join(info.Path, "git")})
	gitConns := gitconn.NewStore(st, vlt, nil)
	// The per-hostname certificate manager shares the DNS provider map and the clock of the Let's Encrypt manager, so
	// WithACMEDNS and WithACMEClock move both. It is started before the server listens and run in the background below.
	certMgr, certStore, err := wireIngressCerts(cfg, log, st, vlt, jobHub, ingressStore, ingressNotifier, bo.acmeClock, acmeDNS)
	if err != nil {
		jobHub.Close()
		tunnelHub.Close()
		_ = st.Close()
		return nil, err
	}
	// The ingress reconciler renders every environment's bundle over the same stores, notifier and clock. It is run in
	// the background below; it starts nothing else and adds no route, table or file (D-11, D-20).
	ingressRecon := wireIngressRecon(log, ingressStore, certStore, ingressNotifier, bo.acmeClock, selfRt)
	// The ingress channel: the instance ID is minted before the hub serves, and the hub delivers the reconciler's bundles to
	// the nodes that dial in. A removed environment closes its nodes' sessions through the one kicker the registry holds
	// (D-23, D-29).
	ingressSvc, ingressHub, err := wireIngressHub(ctx, ingressHubDeps{
		Log: log, Store: st, Audit: aud, Instance: inst, Pins: rt.WelcomePins, Recon: ingressRecon, Ingress: ingressStore, Changes: ingressNotifier, Nodes: clusters, Refusals: ingressAudit,
		UpgradeFailure: proxyObs.RecordUpgradeFailure,
	})
	if err != nil {
		jobHub.Close()
		tunnelHub.Close()
		_ = st.Close()
		return nil, err
	}
	// TierPlan's own certificate changes are staged (A-03): before an install, a fallback, a re-sign or a replaced
	// supplied pair is served, the incoming certificate joins the trust set and the change waits, bounded by
	// ownTrustStageWait, until the proxies of TierPlan's own environment applied it: the reconciler rendered that own
	// version and every connected proxy node reports the current bundle. With no route and no carve-out nothing waits.
	ownTrustEnv := func() string {
		in := selfRt.in.Load()
		if in == nil {
			return ""
		}
		return selfRt.wakeEnv(in)
	}
	ownStage := &ownStaging{
		trust: ownTr, env: ownTrustEnv, wake: ingressNotifier.Notify, log: log.With("component", "tls"),
		applied: func(version int64) bool {
			env := ownTrustEnv()
			if env == "" {
				return true
			}
			if ingressRecon.RenderedOwn(env) != version {
				return false
			}
			b, ok := ingressRecon.Current(env)
			if !ok {
				return false
			}
			rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			nodes, err := ingressSvc.ListNodes(rctx, env)
			if err != nil {
				return false
			}
			return proxiesApplied(nodes, b.ID, ingressHub.Live)
		},
	}
	acmeWire.installer.ownStaging = *ownStage
	tlsSrc.beforeSet = func(ctx context.Context, cert tls.Certificate) { ownStage.stage(ctx, certChain(cert), true) }
	ingressHubRef.Store(ingressHub)
	envSvc.WithIngressSessions(ingressHub)
	// Image update checks: the registries are asked through the same clients and egress policy as every other
	// registry call, and the checker and the service share one memory of the indexes workloads run so each is
	// read once (D-02). The service reads the nodes through the aggregator for the platforms a service runs on.
	runIndex := updates.NewRunIndex()
	updateService := &updates.Service{
		Store: updates.SQLStore{Q: st.Q, W: st.Write}, Resolver: resolver, Clusters: clusters, Aggregator: aggregator, Runs: runIndex,
		Checker: &updates.Checker{Heads: updates.NewHeads(resolver, registryClients), Store: updates.SQLStore{Q: st.Q, W: st.Write}, Runs: runIndex, Creds: resolver, Log: log},
		// A container whose list row shows an image ID is named by an inspect, at most 50 new ones a read (RESEARCH Pitfall 7).
		ImageTexts: &updates.ImageTextCache{Inspect: updates.InspectImageTexts(aggregator)},
		// Skips and ignores people set, read with the checks (D-15, D-16).
		Ignores: &updates.IgnoreStore{Q: st.Q, W: st.Write},
		// TierPlan's own service and stack, which no image update touches (D-55).
		Self: selfIdentity,
	}
	gitDeps := api.GitDeps{
		Git: gitClient, Conns: gitConns, Envs: envSvc, Audit: aud, Checker: checker, Log: log, Access: accessSvc, Instance: inst,
		Sync: gitsync.New(gitsync.Deps{Git: gitClient, Conns: gitConns, Repo: stackops.Repo{Store: st, Vault: vlt}, Audit: aud, Log: log, Access: accessSvc}),
	}
	// A git stack's webhook and auto-deploy act on their owner's authority while the owner is away (P3 D-14): the
	// kinds are registered before any route can create or run one.
	gitsync.RegisterOwnedKinds()
	// The deploys a git stack makes by itself (auto-deploy) go through the very code the Deploy button does, on the same
	// operation lock and environment lookup as the stack routes. The service that starts them is made before the
	// routes' dependencies (which hold its hooks), so it is given the deployer once both exist.
	// The janitor's Clean now: a run takes the lock the stack operations share and is a job in the same hub.
	// The policy is the stored one: the instance defaults with each environment's overrides over them.
	// Networks are judged by the orphan check the Address space page lists with and removed by the code its delete route
	// calls, so the janitor has one way to judge a network and one way to remove it.
	// A preview judges ages by the same clock a run does, so a test that moves the janitor's clock
	// sees the preview and the run agree. Production builds have none and read the real time.
	janitorNow := time.Now
	if bo.janitorClock != nil {
		janitorNow = bo.janitorClock.Now
	}
	addressSpaceDeps := api.AddressSpaceDeps{AddressSpaces: addressSpaces, Aggregator: aggregator, Clusters: clusters, Store: st, Audit: aud, Checker: checker, HostRoutes: hostRoutes, Now: time.Now, Log: log}
	janitorDeps := api.JanitorDeps{
		Aggregator: aggregator, Clusters: clusters, Store: st, Audit: aud, Checker: checker, Locks: stackLocks, Jobs: jobHub,
		AddressSpaces: addressSpaces, StackFacts: netFacts, JanitorFacts: janitorFacts, Clock: bo.janitorClock, Now: janitorNow, Log: log,
	}
	// One store keeps the record of the runs: the Runner writes it and the run route reads it.
	janitorDeps.Runs = janitorRuns
	janitorPolicies := janitor.PolicyStore{St: st}
	janitorDeps.Policies = janitorPolicies
	// One grace per environment, for everything (D-20): the Address space orphan list judges by the grace the
	// janitor's policy gives the environment, the instance default of 24 hours until someone sets it. It is set
	// before the reader serves its first request.
	addressSpaces.WithGrace(func(ctx context.Context, envID string) (time.Duration, error) {
		p, err := janitorPolicies.Effective(ctx, envID)
		return p.Grace, err
	})
	janitorDeps.Runner = &janitor.Runner{
		Engine: api.NewJanitorEngine(aggregator, clusters, netFacts, janitor.KeepStore{St: st}, log, api.WithStackDeclarations(janitorFacts), api.WithEngineClock(janitorNow)), Locks: stackLocks, Jobs: jobHub, Clock: bo.janitorClock,
		Policy: janitorPolicies.Effective, Nodes: janitorPolicies.Nodes, Retention: janitorPolicies.Retention, Store: janitorRuns, Audit: aud, Log: log,
		Networks: api.NewJanitorNetworks(addressSpaceDeps),
	}
	// The scheduler cleans each enabled environment at its slot, as the system, through the Runner Clean now uses. It
	// reads a policy through the Runner and starts after the sweep of interrupted runs above (RESEARCH F11).
	janitorSched := &janitor.Scheduler{
		Envs: func(ctx context.Context) ([]string, error) {
			rows, err := st.RQ.ListEnvironments(ctx)
			if err != nil {
				return nil, err
			}
			ids := make([]string, 0, len(rows))
			for _, row := range rows {
				if row.Enabled != 0 {
					ids = append(ids, row.ID)
				}
			}
			return ids, nil
		},
		Runner: janitorDeps.Runner, Clock: bo.janitorClock, Loc: time.Local, Log: log,
	}
	janitorDeps.Scheduler = janitorSched
	// Every environment is checked for image updates at its slot, every 6 hours by default, as the system, through the
	// one fleet-deduplicated checker. The scheduler's schedule also sets how old a check may be before it reads stale.
	updatePolicies := &updates.PolicyStore{Q: st.Q, W: st.Write}
	updateSched := &updates.Scheduler{
		Envs: func(ctx context.Context) ([]string, error) {
			rows, err := st.RQ.ListEnvironments(ctx)
			if err != nil {
				return nil, err
			}
			ids := make([]string, 0, len(rows))
			for _, row := range rows {
				if row.Enabled != 0 {
					ids = append(ids, row.ID)
				}
			}
			return ids, nil
		},
		Policy: updatePolicies, Service: updateService, Loc: time.Local, Log: log,
	}
	updateService.StaleAfter = updateSched.StaleAfter
	// Every hook of the scan service is set before its loops start (D-03, D-10, D-18, D-21).
	vulnScanSvc.wire(vulnScanWiring{
		Mirror: vdb.mirror, Agents: agentSvc, Janitor: janitorDeps.Runner, Busy: busyFor(updateService.Checker, jobHub),
		// The scan-before-switch gate (phase 35): the one gate every deploy and image update asks.
		Nodes: aggregator, Clusters: clusters, Checker: checker, Audit: aud,
		Kind: func(ctx context.Context, envID string) (string, error) {
			e, err := envSvc.Get(ctx, envID)
			return e.Kind, err
		},
	})
	updateService.NextCheck = updateSched.Next
	// A workload reads updating while an image update of it runs, and busy while another operation holds the environment's lock.
	updateService.Locks, updateService.UpdateRuns = stackLocks, &updates.RunStore{Q: st.Q, W: st.Write}
	// The digest an update last failed with is remembered per workload, read by the judge and written by the applier (D-14).
	updateFailures := &updates.FailureStore{Q: st.Q, W: st.Write}
	updateService.Failures = updateFailures
	// An image update is one job under the environment's operation lock, shared with deploys and the janitor; its runs are on
	// record before the engine is touched.
	updateApplier := &updates.Applier{
		Service: updateService, Runs: &updates.RunStore{Q: st.Q, W: st.Write}, Locks: stackLocks, Jobs: jobHub, Aggregator: aggregator,
		Resolver: resolver, Audit: aud, ConvergeTimeout: cfg.StackConvergeTimeout,
		ManagedStack: api.NewManagedStackLookup(stackops.Repo{Store: st, Vault: vlt}), SelfContainerID: selfID, Failures: updateFailures, Log: log,
		Scan: scanGateOf(vulnScanSvc),
	}
	// An image update a restart interrupted is found again on startup and rolled back like any failed update (IMG-07, D-12). It starts
	// once the stack operations are marked interrupted and the environments are being watched.
	updateRecovery := &updates.Recovery{
		Runs: updateApplier.Runs, Applier: updateApplier, Log: log,
		// Taken here, before any listener serves a request, so a run a user starts later is never mistaken for an interrupted one.
		Boot: time.Now(),
		ActorOf: func(ctx context.Context, key string) audit.Actor {
			if strings.HasPrefix(key, "system:") {
				return audit.Actor{Type: audit.ActorSystem, ID: key, Name: key}
			}
			name := key
			if u, uerr := st.RQ.GetUserByID(ctx, key); uerr == nil && u.Username != "" {
				name = u.Username
			}
			return audit.Actor{Type: audit.ActorUser, ID: key, Name: name}
		},
	}
	stacksDeps := api.StacksDeps{Aggregator: aggregator, Clusters: clusters, Resolver: resolver, Platforms: stackops.NewPlatformMemo(), Audit: aud, Checker: checker, Jobs: jobHub, Store: st, Vault: vlt, Ingress: ingressStore, IngressCerts: certStore, IngressRoutes: routeSources{Reconciler: ingressRecon, Service: ingressSvc, hub: ingressHub}, ConvergeTimeout: cfg.StackConvergeTimeout, Locks: stackLocks, Self: selfIdentity, AddressSpaces: addressSpaces, Drift: driftStore, DriftRecheck: driftMonitor.Recheck, RevisionsKept: inst.StackRevisionsKept, SelfContainerID: selfID, SelfNamespace: selfNamespace, GitConns: gitConns, GitSync: gitDeps.Sync, GitDeployed: gitDeps.Sync.Deployed, GitRolledBack: gitDeps.Sync.RolledBack, GitDeployFailed: gitDeps.Sync.DeployFailed, Envs: envSvc, Updates: updateService, Scan: scanGateOf(vulnScanSvc), ScanReview: scanReviewOf(vulnScanSvc), Log: log}.WithDeployCancels()
	// The claims of a stack whose deploy was cut off go back to its last good revision's before anything is served, so a
	// crash never leaves a failed revision's hostnames held (D-45). A failure is logged and never stops the start.
	if err := api.RestoreInterruptedIngressClaims(ctx, stacksDeps, interrupted); err != nil {
		log.Error("the hostname claims of interrupted stack operations could not all be put back", "error", err)
	}
	// The ingress deployer shares the stack routes' operation lock and the job hub, so an enable and a stack operation exclude
	// each other. Its stack side lists the stacks to redeploy.
	ingressDeps := ingressDeployDeps{
		Log: log, Store: st, Audit: aud, Aggregator: aggregator, Clusters: clusters, Envs: envSvc, Ingress: ingressStore, Notifier: ingressNotifier, Tokens: ingressSvc, Hub: ingressHub, Broker: broker,
		Jobs: jobHub, Locks: stackLocks, Resolver: resolver, AddressSpaces: addressSpaces, Instance: inst, Pins: rt.WelcomePins,
		OwnHTTP01InUse: ownHTTP01InUse(acmeWire.mgr), Clock: bo.janitorClock,
		Self:     selfReader(socketPath, selfID),
		SelfURLs: selfURLs,
		// TierPlan connects its own container on a standalone host, and reads its route's certificate (D-04, D-09).
		SocketPath: socketPath, SelfID: selfID, IngressCerts: certStore,
		Stacks: api.NewIngressStacks(stackops.Repo{Store: st, Vault: vlt}, ingressStore, clusters.ClusterRead, ingressHostRead(aggregator)),
		CurrentBundle: func(envID string) (string, bool) {
			b, ok := ingressRecon.Current(envID)
			return b.ID, ok
		},
		Gate: imageGate,
	}
	ingressDeployParts := ingressDeployOf(ingressDeps)
	ingressDeploy := ingressdeploy.New(ingressDeployParts)
	// Every observation of a self network reaches the holder, which keeps only TierPlan's own environment's.
	ingressDeploy.OnSelfObserved(selfRt.Observe)
	// The environment's route list derives TierPlan's own route's row from the deployer's facts (A-07).
	stacksDeps.SelfRoute = ingressDeploy
	gitDeps.Sync.SetDeployer(api.NewStackDeployer(stacksDeps).GitDeployer())
	updateRecovery.Stack = api.RecoverStackUpdate(stacksDeps)
	// The ingress deploy routes, and the HTTPS status's line about TierPlan's own route, which is derived through them.
	ingressDeployAPI := api.IngressDeployDeps{Service: ingressDeploy, Jobs: jobHub, Checker: checker, Log: log, Routes: stacksDeps}
	authn := auth.NewAuthenticator(st, cfg.SessionIdleTimeout, inst.CookieScope, nil)
	if bo.wrapAuth != nil {
		authn = bo.wrapAuth(authn)
	}
	// One credential per request: a TierPlan bearer, or else the session (D-02, D-03).
	// Failed bearer attempts have a limiter of their own: bearerFailBurst at once, then one per bearerFailEvery
	// per address, so a broken script cannot lock browser sign-in (D-12).
	bearerLimiter := auth.NewIPLimiter(bearerFailEvery, bearerFailBurst, bearerFailIdle, bo.tokenClock)
	// A token's last use is kept in memory and written once a minute, never on the request path (D-13).
	tokenUsage := auth.NewTokenUsage(st, log, bo.tokenClock)
	bearer := auth.NewBearer(st, auth.BearerOptions{Now: bo.tokenClock, Limiter: bearerLimiter, Usage: tokenUsage, Enabled: inst.APITokensEnabled, Audit: aud, Log: log})
	authn = auth.NewCompositeAuthenticator(bearer, authn)
	// The check for new TierPlan releases makes no request before it is run in the background below.
	releases := buildReleases(st, inst, info.Path, bo.releaseCheck, log)
	// A skip of the running version or of a lower one is over (D-30): removed before anything reads it.
	if err := releases.ForgetInstalledSkip(ctx); err != nil {
		log.Warn("release check: the skip of an installed release was not removed", "error", err)
	}
	// What an update of the server covers beside it, and what carries it out afterwards (Phase 54).
	roll := newRollout(rolloutDeps{
		releases: releases.Checks(), store: st, audit: aud,
		fleet:   rolloutFleet{envs: envSvc, aggregator: aggregator, claim: ingressStore.SystemClaim},
		ingress: ingressDeploy.RolloutPort(), agents: updater, clock: bo.rolloutClock, limits: bo.rolloutLimits, log: log,
	})
	if wake := roll.wake(); wake != nil {
		// The coordinator looks again when an agent connects and when a proxy node reports.
		tunnelHub.WithUpdateObserver(agentArrivals{Updater: updater, wake: wake})
		ingressHub.OnReport(wake)
	}
	selfUpdate := buildSelfUpdate(socketPath, bo.self, info.Path, releases, st.DiskSize, bo.freeBytes, func() []selfupdate.Busy {
		return busyNow(jobHub, stackLocks, inflight, updater, backups, restart, &restoreApplying, info.Path, log)
	}, log)
	// What the bell knows of the compose or stack file, which it reads apart from the request.
	fileFacts := selfupdate.NewFileFacts(ctx, selfUpdate.Install, time.Now)
	// What starts a one-click update of this server, and carries it on once the server has closed.
	updateDriver := buildUpdateDriver(driver.Options{
		Install: selfUpdate, Releases: releases, Gate: updateGate{hold, roll.coordinator}, Jobs: jobHub, Git: gitDeps.Sync, Store: st, Audit: aud,
		JobStore: jobStore, DataDir: info.Path, SocketPath: socketPath, SelfID: selfID, DatabaseSize: st.DiskSize,
		Restart: func(drive func(context.Context) error) bool { return restart.request(RestartRequest{Drive: drive}) },
		Clock:   updateClock, Log: log, Rollout: roll.driver,
	})
	router := NewRouter(RouterDeps{
		Hold: hold,
		Options: httpx.Options{
			Fallback:       spa,
			Checker:        checker,
			Authenticator:  authn,
			EnvResolver:    envSvc,
			Auditor:        refusals,
			MutationGuard:  auth.NewCSRFGuard(sessions),
			TrustedProxies: cfg.TrustedProxies,
			// The self network's subnet and the route host's origin, read on every request (D-06, D-07).
			LiveTrustedProxies: selfRt.TrustedPrefixes,
			ExtraOrigins:       selfRt.ExtraOrigins,
			Proxy:              proxyObs,
			PublicOrigin:       inst.PublicOrigin,
			BasePath:           inst.BasePath,
			Logger:             log,
			// Strict-Transport-Security is the policy's decision (D-10): only on a
			// response to a request that came over TLS, an X-Forwarded-Proto header
			// decides nothing here, and never over TierPlan's own self-signed
			// certificate, which a browser could not click through once regenerated
			// (WR-09).
			HSTS: hsts.Header,
		},
		System: api.SystemDeps{Ready: ready},
		Setup:  setupDeps,
		Auth: api.AuthDeps{
			Login:    login,
			Sessions: sessions,
			Instance: inst,
			Store:    st,
			Checker:  checker,
			Log:      log,
		},
		Account: api.AccountDeps{
			Sessions: sessions,
			Instance: inst,
			Store:    st,
			Audit:    aud,
			DataDir:  info,
			Vault:    vlt,
			Proxy:    proxyObs,
			Checker:  checker,
			Refusals: refusals,
			Unknown:  agentSvc.Unknown(),
			HTTPS: func(ctx context.Context) ([]acme.Alert, error) {
				var served acme.Served
				if sc := rt.served(); sc.Leaf != nil {
					served = acme.Served{Source: sc.Source, NotBefore: sc.Leaf.NotBefore, NotAfter: sc.Leaf.NotAfter}
				}
				return acmeWire.mgr.Alerts(ctx, served)
			},
			IngressCerts:  certMgr.Alerts,
			IngressRender: ingressRecon.Failures,
			VulnDBStates:  vdb.mirror.Store.List,
			ScanningInUse: vdbOpts.ScanningInUse,
			ReleaseNotice: releases.Notice,
			FileOutdated:  fileFacts.Outdated,
			UpdateDriver:  updateDriver,
			UpdateFiles:   exchange.Open(info.Path),
			ListenPort:    listenPort(cfg.Listen),
			// The password budget shared with the token routes (see pwLimiter).
			Limiter: pwLimiter,
			Log:     log,
		},
		Access: api.AccessDeps{
			Access: accessSvc, Store: st, Checker: checker, Instance: inst, Sessions: sessions,
			// Opening or using a link: 5 attempts at once, then one every 12 seconds,
			// per client address, like the setup token (T-03-40).
			Limiter:         auth.NewIPLimiter(12*time.Second, 5, 10*time.Minute, nil),
			PasswordLimiter: pwLimiter,
			AnonAudit:       anonAudit,
			Log:             log,
		},
		LocalHost:        api.LocalHostDeps{DockerHost: cfg.DockerHost, Log: log, Envs: envSvc},
		Environments:     api.EnvironmentsDeps{Envs: envSvc, Agents: agentSvc, Instance: inst, TLSPin: tlsPin, TLSTrust: agentTrust, Checker: checker, Updater: updater, Changed: vulnScanSvc.changed, Log: log},
		UnknownAgents:    api.UnknownAgentsDeps{Unknown: agentSvc.Unknown(), Store: st, Log: log},
		Agents:           api.AgentsDeps{Agents: agentSvc, Local: envSvc, Live: tunnelHub, Cluster: clusters, Instance: inst, TLSPin: tlsPin, TLSTrust: agentTrust, Updater: updater, Log: log},
		Dashboard:        api.DashboardDeps{Aggregator: aggregator, Clusters: clusters, Checker: checker, SelfContainerID: selfID, Store: st, AddressSpaces: addressSpaces, Updates: updateService, Log: log},
		Fleet:            api.FleetDeps{Envs: envSvc, Aggregator: aggregator, Clusters: clusters, Updates: updateService, AddressSpaces: addressSpaces, Checker: checker, Store: st, Log: log},
		Networks:         api.NetworksDeps{Aggregator: aggregator, Clusters: clusters, AddressSpaces: addressSpaces, Audit: aud, SelfContainerID: selfID, Log: log},
		AddressSpace:     addressSpaceDeps,
		Janitor:          janitorDeps,
		Services:         api.ServicesDeps{Aggregator: aggregator, Clusters: clusters, Resolver: resolver, AddressSpaces: addressSpaces, Audit: aud, Checker: checker, Store: st, Updates: updateService, Scan: scanGateOf(vulnScanSvc), Locks: stackLocks, Jobs: jobHub, Inflight: inflight, Self: selfIdentity, Log: log},
		Updates:          api.UpdatesDeps{Updates: updateService, Checker: checker, Store: st, Audit: aud, Policies: updatePolicies, Scheduler: updateSched, Applier: updateApplier, Stacks: stacksDeps, Log: log},
		RestartLoop:      api.RestartLoopDeps{Store: st, Clusters: clusters, Aggregator: aggregator, Audit: aud, Log: log},
		Secrets:          api.SecretsDeps{Inflight: inflight, Aggregator: aggregator, Clusters: clusters, Resolver: resolver, Audit: aud, Checker: checker, Store: st, Self: selfIdentity, Log: log},
		Configs:          api.ConfigsDeps{Inflight: inflight, Aggregator: aggregator, Clusters: clusters, Resolver: resolver, Audit: aud, Checker: checker, Store: st, Self: selfIdentity, Log: log},
		Nodes:            api.NodesDeps{Aggregator: aggregator, Clusters: clusters, Audit: aud, Checker: checker, Agents: agentSvc, Live: tunnelHub, SelfContainerID: selfID, VIP: ingressDeploy, Inflight: inflight, Log: log},
		Volumes:          api.VolumesDeps{Aggregator: aggregator, Clusters: clusters, Audit: aud, Checker: checker, Log: log},
		Images:           api.ImagesDeps{Aggregator: aggregator, Clusters: clusters, Audit: aud, Checker: checker, SelfContainerID: selfID, Store: st, StackImages: stackops.ImageFacts{Repo: janitorFacts.Repo, Log: log}, Now: janitorNow, Locks: stackLocks, Exporting: vulnScanSvc.service.InFlight(), Log: log},
		Pulls:            api.PullsDeps{Aggregator: aggregator, Jobs: jobHub, Audit: aud, Checker: checker, Resolver: resolver, Log: log},
		Jobs:             api.JobsDeps{Hub: jobHub, Store: jobStore, Checker: checker, Log: log, Waits: jobWaits, TokensEnabled: inst.APITokensEnabled, IdempotencySecret: vlt.Subkey(vault.LabelIdempotencyHMAC)},
		Stacks:           stacksDeps,
		Ingress:          api.IngressDeps{Store: ingressStore, DNSProviders: acmeDNS.Providers, Audit: aud, Checker: checker, CertSweep: certMgr.SweepNow, Log: log},
		IngressCerts:     api.IngressCertDeps{Manager: certMgr, Store: certStore, Domains: ingressStore, Audit: aud, Checker: checker, Log: log},
		Registries:       api.RegistriesDeps{Store: registryStore, Envs: envSvc, Aggregator: aggregator, Audit: aud, Checker: checker, Egress: registryEgress, Clients: registryClients, Version: buildinfo.Get().Version, Log: log},
		Git:              gitDeps,
		GitHooks:         api.GitHookDeps{Repo: stackops.Repo{Store: st, Vault: vlt}, Sync: gitDeps.Sync, Access: accessSvc, Audit: aud, Log: log},
		Tags:             api.TagsDeps{Resolver: resolver, Tags: registry.NewTagService(registryClients, registryEgress, buildinfo.Get().Version, log), Checker: checker, Aggregator: aggregator, Envs: envSvc, Audit: aud, Log: log},
		Containers:       api.ContainersDeps{Aggregator: aggregator, Audit: aud, Checker: checker, SelfContainerID: selfID, Clusters: clusters, Store: st, Updates: updateService, Locks: stackLocks, Log: log},
		Events:           api.EventsDeps{Aggregator: aggregator, Log: log},
		Logs:             api.LogsDeps{Aggregator: aggregator, Audit: aud, Checker: checker, Log: log},
		ServiceLogs:      api.ServiceLogsDeps{Clusters: clusters, Audit: aud, Checker: checker, Log: log},
		Stats:            api.StatsDeps{Aggregator: aggregator, Clusters: clusters, Hub: statsHub, Log: log},
		Shells:           api.ShellsDeps{Aggregator: aggregator, Registry: shellRegistry, Audit: aud, Checker: checker, Instance: inst, ExtraOrigins: selfRt.ExtraOrigins, SelfContainerID: selfID, Store: st, Log: log},
		EnvStream:        api.EnvStreamDeps{Broker: broker, Checker: checker, Log: log},
		Recent:           api.RecentDeps{Store: st, Envs: envSvc, Checker: checker, Refusals: refusals, Log: log},
		Audit:            api.AuditDeps{Store: st, RetentionDays: cfg.AuditRetentionDays, Checker: checker, Refusals: refusals, Log: log},
		VulnDB:           vdb.apiDeps(st, aud, tunnelHub, log),
		VulnDBBell:       vdb.bellDeps(tunnelHub, scanSrc),
		VulnFindingsBell: vulnScanSvc.findingsBellDeps(),
		VulnScan: vulnScanSvc.apiDeps(api.VulnScanDeps{
			Store: st, Policy: vsPolicy, Checker: checker, Audit: aud, Envs: envSvc, Log: log,
			// A committed policy write reloads the cache, so the hub, the mirror and the bell follow it at once (D-19, D-24).
			Changed: vulnScanSvc.changed,
		}),
		Settings: api.SettingsDeps{Instance: inst, Store: st, Audit: aud, Agents: settingsAgents{svc: agentSvc, hub: tunnelHub}, IngressHosts: ingressStore.InstallClaimHosts, Releases: releases, SelfUpdate: selfUpdate, FileFacts: fileFacts, UpdateDriver: updateDriver, RolloutPlanner: roll.planner, RolloutWake: roll.wake(), UpdateDownloads: updateDriver, UpdateFiles: exchange.Open(info.Path), TLSPin: tlsPin, Log: log},
		HTTPS: api.HTTPSDeps{
			Served:    func() api.ServedCertificate { return rt.servedWith(trust) },
			CertFiles: cfg.TLSCertFile != "", CertFile: cfg.TLSCertFile, KeyFile: cfg.TLSKeyFile, AgentTrust: agentTrust, Log: log, ACME: acmeWire.mgr, HSTS: hstsAPI{p: hsts}, Jobs: jobHub, ListenPort: listenPort(cfg.Listen), Audit: aud,
			// TierPlan's own ingress route, read and derived by the same helper as its card on the ingress page (D-16, A-06).
			SelfRoute: ingressDeployAPI.SelfRouteLine},
		Backup: api.BackupDeps{Store: st, Vault: vlt, Audit: aud, Instance: inst, DataDir: info.Path, Dir: backupDir, Scheduler: backups, AppVersion: buildinfo.Get().Version, MaxUploadBytes: cfg.BackupMaxUpload, Log: log},
		Restore: api.RestoreDeps{
			Uploads: backup.NewUploads(info.Path, cfg.BackupMaxUpload), Vault: vlt, Audit: aud, Instance: inst,
			Setup: setupDeps, DataDir: info.Path, AppVersion: buildinfo.Get().Version, Log: log, Jobs: jobHub, Applying: &restoreApplying,
			// Five tries at once, then one every 12 seconds, per signed-in user.
			Limiter: auth.NewIPLimiter(12*time.Second, 5, 10*time.Minute, nil),
			Restart: func(swap func(context.Context) error) bool { return restart.request(RestartRequest{Swap: swap}) },
		},
		AgentConnect: tunnelHub.Handler(),
		// The ingress nodes dial in here, and the typed API lists and revokes them (Phase 22). The bundle a node should
		// hold is the reconciler's current one.
		IngressConnect: ingressHub.Handler(),
		IngressDeploy:  ingressDeployAPI,
		IngressNodes: api.IngressNodesDeps{
			Service: ingressSvc, Live: ingressHub.Live, Issuer: ingressDeploy,
			CurrentBundle: func(envID string) (string, bool) {
				b, ok := ingressRecon.Current(envID)
				return b.ID, ok
			},
			Checker: checker,
			Log:     log,
		},
	})
	// A route that skipped the policy seam stops startup, before anything listens (D-44).
	if err := httpx.VerifyAllGuarded(router); err != nil {
		jobHub.Close()
		statsHub.Close()
		tunnelHub.Close()
		ingressHub.Close()
		aggregator.Close()
		hub.Close()
		monitor.StopAll()
		_ = st.Close()
		return nil, err
	}
	challenges := acmeWire.challenges
	// TIERPLAN_ACME=off over a stored Let's Encrypt setup with HSTS on would serve the self-signed
	// certificate to browsers that hold the policy (D-26), so start-up stops before it can.
	startErr := refuseACMEOffUnderHSTS(ctx, cfg, st, acme.NewStore(st, vlt))
	// A stored Let's Encrypt certificate is served before the server listens (ACME-04).
	if startErr == nil {
		if err := acmeWire.mgr.Start(ctx); err != nil {
			startErr = fmt.Errorf("start Let's Encrypt: %w", err)
		}
	}
	// Certificates that were ordering when the last process stopped are queued again before anything is served.
	if startErr == nil {
		if err := certMgr.Start(ctx); err != nil {
			startErr = fmt.Errorf("start the per-hostname certificates: %w", err)
		}
	}
	if startErr != nil {
		jobHub.Close()
		statsHub.Close()
		tunnelHub.Close()
		ingressHub.Close()
		aggregator.Close()
		hub.Close()
		monitor.StopAll()
		_ = st.Close()
		return nil, startErr
	}
	srv = &Server{
		unlock:     unlock,
		restart:    restart,
		listening:  listening,
		refusals:   refusals,
		releases:   releases,
		tokenUsage: tokenUsage,
		cfg:        cfg,
		log:        log,
		dataDir:    info,
		store:      st,
		vault:      vlt,
		audit:      aud,
		setup:      gate,
		inst:       inst,
		session:    sessions,
		envs:       envSvc,
		monitor:    monitor,
		drift:      driftMonitor,
		gitSync:    gitDeps.Sync,
		snapshots:  snapshots,
		hub:        hub,
		clusters:   clusters,
		aggregator: aggregator,
		broker:     broker,
		shells:     shellRegistry,
		jobs:       jobHub,
		jobWaits:   jobWaits,
		stats:      statsHub,
		resolver:   resolver,
		tunnel:     tunnelHub,
		scanSrc:    scanSrc,
		scans:      vulnScanSvc,
		opLocks:    stackLocks,
		vulnDB:     vdb,
		agents:     agentSvc,
		updater:    updater,
		router:     router,
		https:      rt,
		hsts:       hsts,
		acme:       acmeWire.mgr,
		challenge:  challenges.Handler(),

		ingressCerts:     certMgr,
		ingressCertStore: certStore,
		ingressRecon:     ingressRecon,
		ingressHub:       ingressHub,
		ingressGate:      ingressDeployParts.Hold,
		rolloutPlanner:   roll.planner,
		rollout:          roll,
		hold:             hold,
		updateDriver:     updateDriver,
		fileFacts:        fileFacts,
		update: &updateWatch{
			starter: starter{folder: exchange.Open(info.Path), version: buildinfo.Get().Version}, start: bo.updateStart,
			dataDir: info.Path, socketPath: socketPath, containerID: selfID, clock: updateClock, step: bo.heldStep, log: log,
			deps:    outcome.Deps{Store: st, Audit: aud, Jobs: jobStore, Folder: exchange.Open(info.Path), Version: buildinfo.Get().Version, Log: log, Rollout: roll.outcome},
			rollout: roll.store, settleStep: bo.settleStep,
			settled: make(chan struct{}), lifted: make(chan struct{}), followed: make(chan struct{}),
		},
		probation: newProbation(info.Path, bo.updateStart, buildinfo.Get().Version, bo.self.ContainerID, log),
	}

	// bg is the context of the background work, which background.go starts.
	bg, stop := context.WithCancel(ctx)
	srv.stopBackground = stop
	// A fetch of the mirror ends when the server stops, and the previous DB stays in use.
	vdb.mirror.Base = bg
	// The header is decided once before anything is served; a worker decides it again as time passes.
	hsts.Recompute(ctx)
	settingsClock := bo.settingsClock
	if settingsClock == nil {
		settingsClock = stackops.RealClock()
	}
	work := backgroundDeps{
		watcher:   &instance.Watcher{Inst: inst, Store: st, Clock: settingsClock, Every: instance.SettingsPollInterval, Log: log},
		anonAudit: anonAudit, agentAudit: agentAudit, ingressAudit: ingressAudit, addressSpaces: addressSpaces,
		certClock: tlsClock, certs: tlsSrc, installer: acmeWire.installer, ingressDeploy: ingressDeploy,
		backups: backups, jobStore: jobStore, janitor: janitorSched, updates: updateSched, updateRecovery: updateRecovery,
		noReleaseSched: bo.noReleaseSched, noJanitorSched: bo.noJanitorSched, noUpdateSched: bo.noUpdateSched,
		rollout: roll.coordinator,
	}
	// The observers first: the workers find the environments being watched.
	if err := srv.startObservers(bg, work); err != nil {
		stop()
		srv.background.Wait()
		srv.shutdownGitSync()
		driftMonitor.Stop()
		jobHub.Close()
		statsHub.Close()
		tunnelHub.Close()
		ingressHub.Close()
		aggregator.Close()
		hub.Close()
		monitor.StopAll()
		_ = st.Close()
		return nil, fmt.Errorf("start environment monitors: %w", err)
	}
	switch {
	case held:
		srv.startHeld(bg, work)
	case !bo.observersOnly:
		// Build starts them, once it has told how an update ended and settled the rollout.
		srv.startWork = func() {
			work.rollout.HostsMayConnect()
			srv.startWorkers(bg, work)
		}
	}
	return srv, nil
}

// ACME is the Let's Encrypt manager, for the routes and for tests that drive it.
func (s *Server) ACME() *acme.Manager { return s.acme }

// Store is the migrated database, for the dependencies later plans add.
func (s *Server) Store() *store.Store { return s.store }

// Refusals is the coalescer of signed-in users' refusals. Tests sweep it to close
// a window without waiting a minute.
func (s *Server) Refusals() *auth.RefusalCoalescer { return s.refusals }

// TokenUsage is the recorder of personal tokens' last uses. Tests call Flush on it
// instead of waiting a minute.
func (s *Server) TokenUsage() *auth.TokenUsage { return s.tokenUsage }

// Vault is the loaded master key, for the dependencies later plans add.
func (s *Server) Vault() *vault.Vault { return s.vault }

// Resolver is the registry credential resolver: AuthFor gives the header for an image.
func (s *Server) Resolver() *registry.Resolver { return s.resolver }

// Audit is the audit-log writer every mutation records through.
func (s *Server) Audit() *audit.Writer { return s.audit }

// SetupGate is the first-run gate; the setup completion endpoint consumes it.
func (s *Server) SetupGate() *auth.SetupGate { return s.setup }

// Instance is the cached instance name and public URL.
func (s *Server) Instance() *instance.Instance { return s.inst }

// Sessions creates and describes server-side sessions; plan 12's
// authenticator and login endpoint build on it.
func (s *Server) Sessions() *auth.Sessions { return s.session }

// Environments is the environment registry.
func (s *Server) Environments() *envs.Service { return s.envs }

// Aggregator is the read and write path to one node's engine. Tests drive
// node-targeted calls through it.
func (s *Server) Aggregator() *envs.Aggregator { return s.aggregator }

// Snapshots is the per-environment resource snapshot cache; the events feed
// invalidates it when Docker reports a change.
func (s *Server) Snapshots() *envs.Snapshots { return s.snapshots }

// Hub is the per-environment Docker events hub.
func (s *Server) Hub() *envs.Hub { return s.hub }

// Clusters is the cluster reader of swarm environments. The server reads every
// environment itself every 15 seconds; a test that needs a read at a given moment
// calls Refresh.
func (s *Server) Clusters() *envs.Clusters { return s.clusters }

// TLSPin is the SPKI pin ("sha256/" and base64) of the certificate TierPlan
// generated for itself, which an install command carries so the agent can trust
// it (D-06). It is empty when TierPlan serves a supplied certificate or plain
// HTTP: the first is the operator's to pin, the second has nothing to pin.
func (s *Server) TLSPin() string { return s.https.Pin() }

// Tunnel holds the live agent connections.
func (s *Server) Tunnel() *tunnel.Hub { return s.tunnel }

// ScanSettings is the source the tunnel hub reads an environment's scan setting from: the scan policy cache, unless a
// test set WithScanSetting. A test reads it to see what the hub is told.
func (s *Server) ScanSettings() tunnel.ScanSettingSource { return s.scanSrc }

// Agents creates agent environments and enrols agents.
func (s *Server) Agents() *agents.Service { return s.agents }

// gitSyncGrace is how long Close waits for the checks of git stacks to end once they are told to. A fetch that is
// cancelled ends within a moment; the wait only runs out for a call that does not look at its context.
const gitSyncGrace = 15 * time.Second

// shutdownGitSync ends the detached git checks and waits for them for gitSyncGrace; a wait that runs out is logged
// and Close goes on.
func (s *Server) shutdownGitSync() {
	if s.gitSync == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitSyncGrace)
	defer cancel()
	if err := s.gitSync.Shutdown(ctx); err != nil {
		s.log.Warn("a git check was still running when the server closed", "error", err)
	}
}

// Close stops background work, including the events streams and the
// environment monitors, and releases the database. Run calls it on exit; it is
// safe to call again.
func (s *Server) Close() error {
	// First, so that the jobs the background work ends as it stops read interrupted, not cancelled. A server can be closed
	// without ever having had a stop signal.
	s.jobs.BeginStop()
	s.update.stop()
	s.stopBackground()
	s.background.Wait()
	s.update.release()
	// A fetch of the DB mirror runs under the background context and writes its state row: it ends before the
	// database closes.
	s.vulnDB.mirror.Wait()
	// A read of the install for the bell reads the database: it ends before that closes.
	s.fileFacts.Close()
	// The checks of git stacks, and the automatic deploys that follow them, run apart from the poller (and a webhook
	// starts them too). They are ended and waited for before the jobs and the database close, so none writes to either
	// afterwards.
	s.shutdownGitSync()
	// Before the database closes: a check in flight reads it.
	s.drift.Stop()
	// Before the database closes, so the end of each shell is still audited.
	s.shells.CloseAll("server_shutdown")
	// Pulls in flight are cancelled and waited for, so their audit rows are written.
	s.jobs.Close()
	// Before the aggregator, so no sample is asked of an engine that is going away.
	s.stats.Close()
	s.broker.Close()
	s.updater.Close()
	s.tunnel.Close()
	s.ingressHub.Close()
	s.aggregator.Close()
	s.hub.Close()
	s.monitor.StopAll()
	// The lock goes last: until the database is closed, an offline restore must
	// still be kept out. A restore that is about to swap the database and re-exec
	// keeps it, so no one can take the directory in between (T-03-106).
	err := s.store.Close()
	if s.keepLock.Load() {
		return err
	}
	return errors.Join(err, s.unlock())
}

// DataDir reports the prepared data directory, for the admin banner (plan 14).
func (s *Server) DataDir() datadir.Info { return s.dataDir }

// Routes lists every route the server registered behind the policy, with the
// requirement each one declares. The enforcement test calls every one of them as
// every principal archetype, so a route cannot be added without it being proven
// refused for whoever lacks its requirement.
func (s *Server) Routes() []httpx.RouteRecord { return s.router.Routes() }

// Handler is the root HTTP handler: the router behind StripBasePath, so a
// request under the public URL's path reaches the same routes whether or not a
// proxy stripped the prefix. It runs before chi and every middleware (D-50).
func (s *Server) Handler() http.Handler {
	return httpx.StripBasePath(s.inst.BasePath)(s.router.Handler())
}

// Run serves until ctx is cancelled, then shuts down gracefully within 10s. When
// a restore or an update of TierPlan asks for a restart it stops serving the same way, closes the database
// but not the data-directory lock, and returns a *RestartError (errors.Is
// ErrRestart); the caller then runs Restart.
func (s *Server) Run(ctx context.Context) error {
	defer func() { _ = s.Close() }()
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s (TIERPLAN_LISTEN): %w", s.cfg.Listen, err)
	}
	s.listeningOnce.Do(func() { close(s.listening) })
	return s.run(ctx, ln)
}

// Listening returns a channel that Run closes once it has bound its address, so
// a caller that started Run in a goroutine learns that the server is accepting
// connections from the server itself rather than from a timer. It stays open
// when the address cannot be bound; Run's error says why.
func (s *Server) Listening() <-chan struct{} { return s.listening }

func (s *Server) run(ctx context.Context, ln net.Listener) error {
	err := s.serve(ctx, ln)
	req, restart := s.restart.take()
	if !restart {
		return err
	}
	// The request is a restore's or an update's, and the log says which.
	asked := "a restore"
	if req.Drive != nil {
		asked = "an update of TierPlan"
	}
	if ctx.Err() != nil {
		// A stop signal arrived as well. A process that was told to stop does not
		// start another one; the next start clears a staged restore, and records an
		// update that had not begun as stopped.
		if req.Drive != nil {
			s.log.Warn("an update of TierPlan asked for a restart but TierPlan is stopping; nothing was changed")
		} else {
			s.log.Warn("a restore asked for a restart but TierPlan is stopping; the restore was not applied")
		}
		return err
	}
	if err != nil {
		s.log.Warn("the server stopped with an error while "+asked+" was waiting for it", "error", err)
	}
	s.keepLock.Store(true)
	if cerr := s.Close(); cerr != nil {
		s.log.Warn("closing the server for "+asked, "error", cerr)
	}
	return &RestartError{Request: req}
}

// httpServer is the http.Server the process serves with: production's read
// timeout. TLS is not on it: the sniffing listener decides per connection. A plain request
// reaches only the challenge handler; Handler() itself stays scheme-free.
func (s *Server) httpServer() *http.Server {
	return newHTTPServer(plainOrFull(s.sickAfterReady(s.Handler()), s.challenge), nil, defaultReadTimeout)
}

func (s *Server) serve(ctx context.Context, ln net.Listener) error {
	srv := s.httpServer()
	// Shutdown waits for open requests, and an events stream never ends by
	// itself. Closing the hub ends every stream, so a restart is not held up for
	// the whole shutdown timeout by a browser that has the feed open.
	srv.RegisterOnShutdown(s.aggregator.Close)
	srv.RegisterOnShutdown(s.hub.Close)
	// The health stream is open as long as a tab is, so it ends the same way.
	srv.RegisterOnShutdown(s.broker.Close)
	// http.Server.Shutdown ignores hijacked connections, and every browser shell is
	// one. Closing the registry tells each attached browser why and ends its process
	// attach, so a shell does not outlive the shutdown.
	srv.RegisterOnShutdown(func() { s.shells.CloseAll("server_shutdown") })
	// http.Server.Shutdown ignores hijacked connections, and every agent
	// tunnel is one. Closing the hub sends each a close frame so the agents
	// reconnect with backoff instead of waiting on a dead session (Pitfall 5).
	srv.RegisterOnShutdown(s.tunnel.Close)
	// http.Server.Shutdown ignores hijacked connections, and every ingress node session is one. Closing the hub sends
	// each a close frame with the reason shutdown, so the nodes reconnect with backoff (D-29, T-22-47).
	srv.RegisterOnShutdown(s.ingressHub.Close)
	// A wait on a job holds its request open for up to 50 seconds. Releasing the waits answers each at once with the job as it
	// stands, so a stop or a self-update is not held up (D-16). The job hub is not closed here: closing it cancels the running
	// jobs, and a wait must end only itself (D-28).
	if s.jobWaits != nil {
		srv.RegisterOnShutdown(s.jobWaits.Stop)
	}
	errc := make(chan error, 1)
	// Every mode serves through the one sniffing listener, which tells TLS from plain HTTP on each
	// connection (D-01); plain carries only the ACME challenge, so the scheme is always https.
	const scheme = "https"
	go func() { errc <- srv.Serve(newSniffListener(ln, s.https, nil)) }()
	// ln is bound, so connections are accepted from here on. Run has closed this already; a caller that
	// serves a listener of its own (the ACME rigs) is announced here.
	s.listeningOnce.Do(func() { close(s.listening) })
	// The message and the "addr" key are a contract: scripts/smoke.sh binds port 0
	// and reads the port the kernel assigned from this line (WR-07). ln.Addr is the
	// bound address, so ":0" shows as the real port.
	s.log.Info("tierplan listening", "addr", ln.Addr().String(), "scheme", scheme)
	// A server that an update started says that it is up, now that it listens.
	if s.probation != nil {
		defer s.reportReady(ctx, ln.Addr().String())()
	}

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		return s.shutdown(srv, false)
	case <-s.restart.requested():
		// The request that asked for the restart is still being answered; Shutdown
		// waits for it, so the browser gets its 202 before the listener goes.
		return s.shutdown(srv, true)
	}
}

// shutdown stops the HTTP server gracefully. For a restart a connection that does
// not finish in time is cut instead of failing the restart: the process is about
// to be replaced anyway.
func (s *Server) shutdown(srv *http.Server, restarting bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := srv.Shutdown(ctx)
	// Shutdown runs the shell hook on a goroutine it does not wait for. CloseAll
	// waits for every shell's end to be audited, so nothing is lost when the
	// database closes after serve returns.
	s.shells.CloseAll("server_shutdown")
	if err != nil {
		if restarting {
			s.log.Warn("some connections were still open at the restart and were closed", "error", err)
			_ = srv.Close()
			return nil
		}
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	return nil
}

// settingsAgents gives the settings routes what they know of agents: the agents
// service counts the enrolled ones, and the hub says which are connected and tells
// them a new address (D-19).
type settingsAgents struct {
	svc *agents.Service
	hub *tunnel.Hub
}

func (a settingsAgents) EnrolledAgentIDs(ctx context.Context) ([]string, error) {
	return a.svc.EnrolledAgentIDs(ctx)
}
func (a settingsAgents) Connected(agentID string) bool    { return a.hub.Session(agentID) != nil }
func (a settingsAgents) PushURLs(urls, pins []string) int { return a.hub.PushURLs(urls, pins) }
func (a settingsAgents) Pins() []string                   { return a.hub.Pins() }

var _ api.SettingsAgents = settingsAgents{}

// ingressHostRead reads on the one node of a standalone environment, for the stacks the ingress asks to be redeployed
// (D-16, D-18): the node is named by stackops.Deps.StandaloneNode and reached by ID through the aggregator, so a host that
// is not connected is envs.ErrNodeUnavailable and nothing is sent.
func ingressHostRead(agg *envs.Aggregator) api.HostReadFunc {
	deps := stackops.Deps{Aggregator: agg}
	return func(ctx context.Context, envID string, fn func(*dockerx.Client) error) error {
		node, err := deps.StandaloneNode(ctx, envID)
		if err != nil {
			return err
		}
		return agg.OnNode(ctx, envID, node, fn)
	}
}

// listenPort is the port in a listen address such as ":7480" or "0.0.0.0:7480"; 0 when it has none.
func listenPort(addr string) int {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 0 || n > 65535 {
		return 0
	}
	return n
}
