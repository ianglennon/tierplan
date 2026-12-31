// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/acme/dns"
	"github.com/ianglennon/tierplan/internal/acme/dns/dnstest"
	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/dockerx"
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
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/selfid"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/shells"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/internal/vulndb"
)

// Sign-in, sign-out and /api/me (plan 12, AUTH-02, AUTH-03, AUTH-08). Negative
// cases are mandatory (D-81).

const (
	authUA     = "auth-test/1.0"
	authIP     = "203.0.113.9"
	authIdle   = 12 * time.Hour
	authRemain = 30 * 24 * time.Hour
)

var authHash = sync.OnceValue(func() string {
	h, err := auth.HashPassword(goodPassword)
	if err != nil {
		panic(err)
	}
	return h
})

// syncBuffer is the server's log as a test reads it: handlers write it from their own
// goroutines while the test looks, so it takes a lock.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type authFixture struct {
	// envsChanged counts the calls of EnvironmentsDeps.Changed: the environments added, removed or folded away.
	envsChanged atomic.Int64
	h           http.Handler
	st          *store.Store
	v           *vault.Vault
	aud         *audit.Writer
	sess        *auth.Sessions
	inst        *instance.Instance
	clk         *fakeClock
	logs        *syncBuffer
	limiter     *auth.IPLimiter
	// dataInfo and acctVault feed the account routes (plan 14). A test sets them
	// before calling build; the defaults are a persisted directory and the
	// environment-keyed vault.
	dataInfo datadir.Info
	// backupDir is where the scheduled backups are listed from (plan 03-27); it is
	// not made until a test writes into it.
	backupDir string
	// scheduler is told when a test saves the backup schedule.
	scheduler interface{ Notify() }
	acctVault *vault.Vault
	// janitorPolicy, when set, is the policy of every environment's janitor (plan 11-15); nil means the stored policy.
	janitorPolicy func() janitor.Policy
	// proxy feeds the proxy items of GET /api/warnings (plan 02-25); nil means none.
	proxy *httpx.ProxyObserver
	// refusals feeds the refusal_burst items of GET /api/warnings (plan 03-10); nil means none.
	refusals *auth.RefusalCoalescer
	// pwLimiter is the per-user throttle on POST /api/me/password; nil means none.
	pwLimiter *auth.IPLimiter
	// settingsChecker answers the settings routes' own questions of permission in place of the router's; nil means
	// that they ask the router's.
	settingsChecker *rbac.Checker
	// hold is the gate that keeps changes out during an update; nil means none.
	hold *httpx.Hold
	// rolloutPlanner lists what an update covers beside the server; nil means none.
	rolloutPlanner api.SettingsRolloutPlanner
	// rolloutWake is what a decision about a halted rollout wakes; nil means none.
	rolloutWake func()
	// updateStarter is what the start of an update of TierPlan itself is made with; nil means none.
	updateStarter api.UpdateStarter
	// selfUpdate is what the server reads its own install and its readiness with; nil means none.
	selfUpdate *selfupdate.Service
	// updateDownloads is what downloads the image of a release of TierPlan; nil means none.
	updateDownloads api.UpdateDownloader
	// updateFiles is the folder that says how an update of TierPlan itself went; nil means none.
	updateFiles *exchange.Folder
	// fleet, when set, is registered as the fleet routes with the environment registry and checker of the
	// fixture (plan 12-26); a test sets it and calls build again.
	fleet *api.FleetDeps
	// localHost feeds GET /api/local-host (plan 15).
	localHost api.LocalHostDeps
	// https feeds the HTTPS routes (phase 14); a test sets it and calls build again.
	https api.HTTPSDeps
	// httpsAlerts feeds the https_ items of GET /api/warnings (phase 17); nil means none.
	httpsAlerts func(context.Context) ([]acme.Alert, error)
	// renderFailures feeds the ingress_render_failed item of GET /api/warnings (phase 21); nil means none. A test
	// sets it before the request, and it is read through a closure so it can change between two reads.
	renderFailures func() []ingressrecon.Failure
	// vulnDBStates and scanningInUse feed the vuln_db_stale item of GET /api/warnings (phase 31); nil means no
	// rows and scanning not in use. A test sets them before the request, and they are read through closures.
	vulnDBStates  func(context.Context) ([]vulndb.State, error)
	scanningInUse func() bool
	// releaseNotice feeds the release_available item of GET /api/warnings (phase 50); nil means no notice. A test
	// sets it before the request, and it is read through a closure.
	releaseNotice func(context.Context) (string, error)
	// fileFacts is what the bell and the install route share of the compose or stack file; nil means none. A test sets
	// it and calls build again.
	fileFacts *selfupdate.FileFacts
	// registryEgress is the policy the credential tests dial through (plan 05-11); a test
	// that talks to a registry of its own sets one that trusts that registry's certificate.
	registryEgress registry.EgressPolicy
	// gitClient is the client behind the git test routes (plan 09-01); nil builds a go-git one that
	// dials through registryEgress.
	gitClient gitx.Client
	// gitOnCheck is told when a sync check a request started has ended (plan 09-14); gitSync is the service behind
	// the git routes, set when the routes are built.
	gitOnCheck func(stackID string, outcome gitsync.Outcome, err error)
	gitSync    *gitsync.Service
	// gitTriggered is told after each check a webhook delivery started, and whether another follows (plan 09-22).
	gitTriggered func(stackID string, outcome gitsync.Outcome, err error, more bool)
	// gitJoined is told when a caller starts or joins the check of a stack (plan 09-14, 09-22).
	gitJoined func(stackID string, waiting int)
	// envSvc, when set, is the environment registry behind the environment
	// routes and the {envId} resolver (plan 16). Without it, no environment
	// exists and the environment routes are never called.
	envSvc *envs.Service
	// addressSpaces is the address reader build made for the routes; nil before build or
	// without an aggregator.
	addressSpaces *envs.AddressSpaces
	// updateHeads, when set, is the registry the image update checks ask (plan 12-37); without it the routes
	// are built with no update checks. updateStore replaces the SQLite store the checks are kept in.
	updateHeads updates.Heads
	updateStore updates.Store
	// updateInspect replaces how the image text of a container whose list row shows an image ID is read
	// (plan 12-06).
	updateInspect func(ctx context.Context, envID string, ids []string) (map[string]string, error)
	// updateApplier, when set, changes the applier of image updates the routes are built with (plan 12-15): a test
	// sets its clock, its convergence timeout or the stacks it reads as managed.
	updateApplier func(*updates.Applier)
	// self is what the server knows of its own container (D-55); nil knows nothing, so nothing is refused as its own.
	self *selfid.Source
	// stackEnvs, when set, wraps the environment lookup of the stack and update routes, so a test can hold one.
	stackEnvs func(httpx.EnvResolver) httpx.EnvResolver
	// fleetRunTimeout is how long a fleet update run may take, zero for the default.
	fleetRunTimeout time.Duration
	// scanGate, when set, is the scan-before-switch gate the stack routes, the deployers and the image update applier are
	// built with (plan 35-08); nil means no gate.
	scanGate stackops.ScanGate
	// scanReview, when set, is what the deploy review reads the stored vulnerability state of the incoming images from (plan
	// 35-09); nil leaves the review's vuln and gate fields out.
	scanReview api.ScanReview
	// snaps, when set with envSvc, is the snapshot cache behind the summary and
	// list routes (plan 18); agg is the aggregator over it that the routes read
	// through (plan 02-11).
	snaps *envs.Snapshots
	agg   *envs.Aggregator
	// hub, when set with envSvc, is the events hub behind the events routes
	// (plan 21); eventsHeartbeat and eventsMaxStreams tune them for a test.
	hub              *envs.Hub
	eventsHeartbeat  time.Duration
	eventsMaxStreams int
	// eventsMaxLifetime caps how long one stream may live; zero is the default.
	eventsMaxLifetime time.Duration
	// jobHub holds the pulls (plan 05-01); it is made when a test builds the routes.
	// stackCheckDeadline bounds one check of a stack and stackOnCheck is called as a check starts
	// (plan 07-06); zero and nil are the defaults.
	stackCheckDeadline time.Duration
	stackOnCheck       func(context.Context)
	// stackOnChanges is called as a read of a revision's changes holds its slot (plan 08-04).
	stackOnChanges func(context.Context)
	// stackOnAdoptCheck is called as an adopt check holds its slot (plan 08-14).
	stackOnAdoptCheck func(context.Context)
	// stackOnDrift is called as a read of a stack for drift holds its slot (plan 08-19).
	stackOnDrift func(context.Context)
	// stackDriftRecheck is called when an operation on a stack ends, as the background drift check is asked (plan 08-21).
	stackDriftRecheck func(envID, stackID string)
	// stackLocks is the operation lock the stack routes and a StackDeployer share; stackDeps is what the routes
	// were registered with (set by build), for a test that deploys without a request (plan 09-03).
	stackLocks *stackops.Locks
	// exporting is what the image routes are told the scan service is exporting; nil is an empty set.
	exporting janitor.ExportSet
	// imagesDeps, when set, changes what the image routes are built with, so that a test can leave a
	// source of the guards out.
	imagesDeps func(*api.ImagesDeps)
	stackDeps  api.StacksDeps
	// stackBeforeJob is called in a deploy just before its job starts (plan 07-18).
	stackBeforeJob func(context.Context)
	// stackRolledBack, when set, takes the place of git sync's hook for an accepted roll back.
	stackRolledBack func(context.Context, stackops.Stack, stackops.Snapshot, audit.Actor)
	// stackBeforeLock is called just before a stack operation takes the environment's lock, which is after the
	// operation read everything it judged the request with and before it writes anything (plan 24 review, IN-05).
	stackBeforeLock func(envID string)
	// ingressNotifier, when set, is the notifier of the stack routes' ingress store: a test subscribes to hear which
	// environments the stack pipeline woke the reconciler for (plan 24-25).
	ingressNotifier *ingress.Notifier
	// stackIngressRoutes is what the stack routes' state is read from besides the store and the engine (plan 24-25).
	stackIngressRoutes api.RouteSources
	// stackSelfRoute, when set, is what the routes list and the ingress status read TierPlan's own route's facts from in
	// place of the deployer (plan 28-34).
	stackSelfRoute api.SelfRouteReader
	// stackReadEnv is called before the stacks of an environment are read for the All stacks list (plan 07-24).
	stackReadEnv func(context.Context, string) error
	// stackClock is the clock the waits of a stack deploy run on; nil is the wall clock (plan 12-23).
	stackClock stackops.Clock
	// stackUp replaces the Compose SDK's up in a standalone deploy (plan 07-20).
	stackUp func(context.Context, *dockerx.Client, *types.Project, dockerx.ComposeUpOptions, func(dockerx.ComposeEvent)) error
	// stackStop and stackStart replace the Compose SDK's stop and start of a standalone stack (plan 07-26).
	stackStop, stackStart func(context.Context, *dockerx.Client, *types.Project) error
	// stackDown replaces the Compose SDK's down in the removal of a standalone stack (plan 07-27).
	stackDown func(context.Context, *dockerx.Client, string) error
	// jobWaits holds the waits of GET /api/jobs/{jobId}?wait=true; the build makes it when a test leaves it nil.
	// jobWaitRecheck is how often an open wait re-checks its credential, zero for the default.
	jobWaits       *api.JobWaits
	jobWaitRecheck time.Duration
	// jobRecord is what the unified job route reads for a job the hub does not have; nil for none.
	jobRecord api.JobRecord
	// jobNow is the clock an idempotency key's age is judged by; nil for the fixture's clock.
	jobNow func() time.Time
	// pullsHeartbeat, pullsMaxStreams and pullsMaxLifetime tune the pull stream, and
	// pullsNodeTimeout the longest one node may pull; zero is the default.
	jobHub           *jobs.Hub
	pullsHeartbeat   time.Duration
	pullsMaxStreams  int
	pullsMaxLifetime time.Duration
	pullsNodeTimeout time.Duration
	// logsHeartbeat, logsMaxStreams and logsMaxLifetime tune the container log stream
	// (plan 04-19); zero is the default. logsWrap, when set, wraps the aggregator the
	// stream reads through, so a test can make the node refuse as a busy agent does.
	logsHeartbeat   time.Duration
	logsMaxStreams  int
	logsMaxLifetime time.Duration
	logsWrap        func(api.LogsSource) api.LogsSource
	// serviceLogsHeartbeat, serviceLogsMaxStreams and serviceLogsMaxLifetime tune the service
	// log stream (plan 06-29); zero is the default.
	serviceLogsHeartbeat   time.Duration
	serviceLogsRefresh     time.Duration
	serviceLogsMaxStreams  int
	serviceLogsMaxLifetime time.Duration
	// serviceLogsBurstEnded is called when a service log stream has taken its opening burst as
	// complete (newSvcLogsFix sets it, and tests await it through svcLogsFix.awaitBurstEnd).
	serviceLogsBurstEnded func()
	// stackLogs tunes the log stream and the download of a stack (plan 07-29); zero is the default.
	// Its Now is the fixture's clock unless a test sets one.
	stackLogs api.StackLogsTuning
	// serviceLogsMaxPageBytes, serviceLogsMaxDownloadBytes and serviceLogsMaxDownloads tune the
	// page and the download of a service's log (plan 06-31).
	serviceLogsMaxPageBytes     int
	serviceLogsMaxDownloadBytes int
	serviceLogsMaxDownloads     int
	// statsHub, when set, is the sampler behind the container stats stream (plan 06-32);
	// statsHeartbeat, statsMaxStreams and statsMaxLifetime tune the stream, zero is the default.
	statsHub         *api.StatsHub
	statsHeartbeat   time.Duration
	statsMaxStreams  int
	statsMaxLifetime time.Duration
	// logsMaxPageBytes shortens how much one page of earlier lines may hold (plan 04-20).
	logsMaxPageBytes int
	// volumeSizesTimeout shortens the per-node time limit of the volume sizes route.
	volumeSizesTimeout time.Duration
	// shellsReg is the registry behind the shell routes (plan 04-22); build makes it on
	// first use and keeps it across builds. shellsPending and shellsControls shorten the
	// time a session waits for its browser and tune the byte bridge.
	shellsReg      *shells.Registry
	shellsPending  time.Duration
	shellsControls shells.Controls
	// shellsExtraOrigins is the shell routes' ExtraOrigins (D-07); nil is none.
	shellsExtraOrigins func() []string
	// brk, when set with envSvc, is the health broker behind GET
	// /api/environments/stream (plan 02-12); envStreamHeartbeat, envStreamMaxStreams
	// and envStreamMaxLifetime tune that stream for a test.
	brk                  *envs.Broker
	envStreamHeartbeat   time.Duration
	envStreamMaxStreams  int
	envStreamMaxLifetime time.Duration
	// auditRetention feeds GET /api/audit (plan 24).
	auditRetention int
	// tlsPin is the pin TierPlan's own self-signed certificate would have; empty
	// means it serves none (plan 02-09).
	tlsPin string
	// tlsTrust is how agents installed now trust the server: pin, public or unverified. Empty leaves
	// the answer to be derived from tlsPin.
	tlsTrust string
	// agentSvc and liveAgents, when set, replace the agents service the agent routes
	// use and say which tunnel hub the node list reads live state from (plan 02-15).
	// A test with a real hub sets them to the tunneltest server's, so a revoke closes
	// a real session.
	agentSvc   *agents.Service
	liveAgents api.AgentSessions
	// nodeVIP, when set, is the virtual IP hook of the node routes.
	nodeVIP api.VIPHandoffs
	// inflight counts the changes of several steps that hold no lock.
	inflight *stackops.Inflight
	// clusters is the cluster reader of a swarm fixture; nil elsewhere.
	clusters *envs.Clusters
	// hostRouteFile is the route file mounted into TierPlan's own container, as the subnet check
	// reads it for the local host; empty means none is mounted.
	hostRouteFile string
	// agentCluster says which agent leads a swarm, for the role in the node list.
	agentCluster api.AgentCluster
	// updater and serverVersion are what the agent update routes use, when set.
	updater       *agents.Updater
	serverVersion string
	// settingsAgents, when set, is what the settings routes count agents with and
	// push new addresses through (plan 02-26).
	settingsAgents api.SettingsAgents
	// vulndb, when set, registers the vulnerability DB routes (phase 31) over these dependencies. A test sets it
	// and rebuilds the router; the store and audit writer default to the fixture's.
	vulndb *api.VulnDBDeps
	// vulnscan, when set, registers the scan service routes (phase 32) over these dependencies. A test sets it and
	// rebuilds the router; the store, the audit writer and the checker default to the fixture's, so a test sets only
	// the fields its routes need.
	vulnscan *api.VulnScanDeps
	// settingsIngressHosts, when set, is the install's ingress hostnames the settings
	// routes check the agent URL and the public URL against (plan 28-23).
	settingsIngressHosts func(context.Context) (map[string]ingress.ClaimInfo, error)
	// releaseVersion is the version the release check of the settings routes runs as; empty means a release
	// build. A test that sets it rebuilds the router.
	releaseVersion string
	// releaseOptions, when set, adjusts that check before it is made.
	releaseOptions func(*release.Options)
	releases       *release.Service
	// envWarningsNow is the clock of GET /api/environments/warnings; nil means the wall clock.
	envWarningsNow func() time.Time
	// envWarningsVIP reads the virtual IP facts of the same route; nil lists none.
	envWarningsVIP api.VIPFactsReader
	// envWarningsVulnDB reads the vulnerability DB facts of the same route (Phase 31); nil lists none.
	envWarningsVulnDB *api.VulnDBBellDeps
	// envWarningsVulnFindings reads the findings facts of the same route (Phase 33); nil lists none.
	envWarningsVulnFindings *api.VulnFindingsBellDeps
	// inviteTTL is TIERPLAN_INVITE_TTL as the access service sees it; zero is the 72 hour
	// default. inviteLimiter throttles the public invite routes per address and
	// inviteAudit records their refusals; nil means a generous limiter and the writer
	// itself (plan 03-11).
	inviteTTL     time.Duration
	inviteLimiter *auth.IPLimiter
	inviteAudit   httpx.Auditor
	// access is the service behind the user and invite routes, built with the router.
	access *access.Service
	// restore is what the restore routes (plan 03-25) restart through and keep
	// their upload in; build creates it on first use and keeps it across builds.
	restore *restoreHook
	// restoreBurst narrows the restore routes' per-user limiter for this fixture
	// when set before a build; 0 keeps restoreLimiterBurst.
	restoreBurst int
	// unknown is the registry of agents refused unknown_agent that the unknown-agents
	// route and the warnings read (plan 03-28); newAuthFixture makes one.
	unknown *agents.UnknownAgents
	// ingressProv is the fake DNS provider behind the ingress domain routes, and ingressStore the store they write
	// (phase 18). newAuthFixture gives the provider the zone example.com and a token that it accepts, ingressToken.
	ingressProv  *dnstest.FakeProvider
	ingressStore *ingressstore.Store
	// ingressSweeps counts how many times the ingress routes asked for a DNS sweep (IngressDeps.CertSweep).
	ingressSweeps atomic.Int32
	// ingressCerts and ingressCertStore are the per-hostname certificate manager and store behind the certificate routes
	// (phase 20). The manager is never Run in an API test; the fixture clock is its clock, so a test moves time by
	// moving f.clk.
	ingressCerts     *ingresscert.Manager
	ingressCertStore *ingresscert.Store
	// ingressCertCfg is the configuration the certificate manager is built with. The zero value points both issuers at
	// Let's Encrypt, which no API test may call: a test that reads the directories sets it to a fake directory and
	// builds again.
	ingressCertCfg config.Config
	// ingressCertNoClock registers the certificate routes without a clock, as the server does, so the routes fall back
	// to time.Now (Phase 20 review CR-01).
	ingressCertNoClock bool
	// ingressNodes is the ingress node service behind the join token and node routes (phase 22), over the fixture's store,
	// audit writer and clock. A test enrols nodes through it and sets what it knows of the swarm with WithNodeLists.
	ingressNodes *ingresshub.Service
	// ingressLive and ingressCurrentBundle are what the node list reads of the hub and of the bundle store when a test sets
	// them before a build; left nil the routes are registered without them, as a server with no hub is.
	ingressLive          func(nodeID string) bool
	ingressCurrentBundle func(envID string) (string, bool)
	// ingressDeploy and ingressDeployJobs are the deployer and the job hub behind the ingress preview, enable and job
	// routes (phase 24); a test sets both and builds again. Left nil the routes answer 503 ingress_unavailable.
	ingressDeploy     *ingressdeploy.Service
	ingressDeployJobs *jobs.Hub
	// ingressIssuer, when set, makes the join token in place of the deployer: a test plays an answer the deployer gives.
	ingressIssuer api.IngressTokenIssuer
}

// fixtureClock is the fixture's fake clock as a stackops.Clock. After is never used: the manager is not Run.
type fixtureClock struct{ c *fakeClock }

func (c fixtureClock) Now() time.Time                         { return c.c.now() }
func (c fixtureClock) After(d time.Duration) <-chan time.Time { return make(chan time.Time) }

func newAuthFixture(t *testing.T, cfg config.Config) *authFixture {
	t.Helper()
	f := &authFixture{inflight: &stackops.Inflight{}, st: storetest.New(t), clk: &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}, logs: &syncBuffer{}, unknown: agents.NewUnknownAgents()}
	// The fixture lets go of its router when the test ends. Go's testing package keeps a
	// finished parallel test, with the closures its cleanups leave behind, until the whole
	// binary ends, and those closures reach this fixture: the broker, the tunnel hub and the
	// agent updater hold the environment service, whose cluster reader holds the address
	// reader, whose grace reads f.janitorPolicy. Every test's router, with all of its OpenAPI
	// schemas, then lived to the end of the run (TestFinishedFixtureLetsGoOfItsRouter). This
	// cleanup is registered before anything that uses the router, so it runs after them all.
	t.Cleanup(func() { f.h = nil })
	log := slog.New(slog.NewJSONHandler(f.logs, nil))
	v, err := vault.LoadOrCreate(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)), t.TempDir(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f.v = v
	f.acctVault = v
	f.dataInfo = datadir.Info{Path: t.TempDir(), Persisted: true}
	f.backupDir = filepath.Join(t.TempDir(), "backups")
	f.aud = audit.NewWriter(f.st, v, log, f.clk.now)
	if f.inst, err = instance.Load(context.Background(), f.st, cfg); err != nil {
		t.Fatal(err)
	}
	f.sess = auth.NewSessions(f.st, v, authIdle, authRemain, f.clk.now)
	f.limiter = auth.NewIPLimiter(time.Second, 1000, 10*time.Minute, f.clk.now)
	f.ingressProv = dnstest.NewFakeProvider()
	f.ingressProv.AddZone("example.com")
	f.addUser(t, "admin", true)
	f.h = f.build(t)
	return f
}

// releaseCheck is the check for new releases the settings routes are given, kept in f.releases. It is not
// run unless a test runs it, so it makes no round, and its transport is a fake registry.
func (f *authFixture) releaseCheck(log *slog.Logger) *release.Service {
	version := f.releaseVersion
	if version == "" {
		version = "v0.3.0"
	}
	o := release.Options{
		Store: f.st, DataDir: f.dataInfo.Path, Version: version, SourceURL: buildinfo.SourceURL,
		Enabled: f.inst.ReleaseCheckEnabled, Transport: releasetest.NewRegistry(), Log: log,
	}
	if f.releaseOptions != nil {
		f.releaseOptions(&o)
	}
	f.releases = release.New(o)
	return f.releases
}

// build assembles the router from the fixture's long-lived parts, the way
// server.Build does. Calling it again is a restart: everything in memory is
// new, everything in the database is kept.
func (f *authFixture) build(t *testing.T) http.Handler {
	t.Helper()
	log := slog.New(slog.NewJSONHandler(f.logs, nil))
	login := auth.NewLogin(f.st, f.sess, f.aud, 5, 30*time.Minute, f.limiter, log, f.clk.now)
	checker := rbac.NewChecker(f.st, rbac.WithTokenWrites(f.inst.APITokenWritesEnabled))
	// The composite, like the server: a bearer token or else the session cookie (Phase 40, D-02).
	composite := auth.NewCompositeAuthenticator(
		auth.NewBearer(f.st, auth.BearerOptions{Now: f.clk.now, Enabled: f.inst.APITokensEnabled}),
		auth.NewAuthenticator(f.st, authIdle, f.inst.CookieScope, f.clk.now))
	opts := httpx.Options{
		Checker:       checker,
		Authenticator: composite,
		Auditor:       f.aud,
		MutationGuard: auth.NewCSRFGuard(f.sess),
		PublicOrigin:  f.inst.PublicOrigin,
		Logger:        log,
		Hold:          f.hold,
	}
	if f.envSvc != nil {
		opts.EnvResolver = f.envSvc
	}
	r := httpx.New(opts)
	api.RegisterAuth(r, api.AuthDeps{Login: login, Sessions: f.sess, Instance: f.inst, Store: f.st, Checker: checker, Log: log})
	api.RegisterAccount(r, api.AccountDeps{
		Sessions: f.sess, Instance: f.inst, Store: f.st, Audit: f.aud,
		DataDir: f.dataInfo, Vault: f.acctVault, Limiter: f.pwLimiter, Proxy: f.proxy, Log: log,
		Checker: checker, Refusals: refusalSource(f.refusals), Now: f.clk.now, Unknown: f.unknown,
		HTTPS: f.httpsAlerts, ListenPort: 7480,
		IngressRender: func() []ingressrecon.Failure {
			if f.renderFailures == nil {
				return nil
			}
			return f.renderFailures()
		},
		VulnDBStates: func(ctx context.Context) ([]vulndb.State, error) {
			if f.vulnDBStates == nil {
				return nil, nil
			}
			return f.vulnDBStates(ctx)
		},
		ScanningInUse: func() bool { return f.scanningInUse != nil && f.scanningInUse() },
		ReleaseNotice: func(ctx context.Context) (string, error) {
			if f.releaseNotice == nil {
				return "", nil
			}
			return f.releaseNotice(ctx)
		},
		FileOutdated: func(ctx context.Context) (*selfupdate.FileFact, bool) {
			if f.fileFacts == nil {
				return nil, false
			}
			return f.fileFacts.Outdated(ctx)
		},
		UpdateDriver: f.updateStarter, UpdateFiles: f.updateFiles,
		// The manager is built later in the fixture, so the feed reads it when asked.
		IngressCerts: func(ctx context.Context) ([]ingresscert.Alert, error) {
			if f.ingressCerts == nil {
				return nil, nil
			}
			return f.ingressCerts.Alerts(ctx)
		},
	})
	f.access = access.New(f.st, f.aud, checker, f.inviteTTL)
	f.access.Now = f.clk.now
	inviteLimiter := f.inviteLimiter
	if inviteLimiter == nil {
		inviteLimiter = auth.NewIPLimiter(time.Second, 1000, 10*time.Minute, f.clk.now)
	}
	accessDeps := api.AccessDeps{
		Access: f.access, Store: f.st, Checker: checker, Instance: f.inst, Sessions: f.sess,
		Limiter: inviteLimiter, PasswordLimiter: f.pwLimiter, AnonAudit: f.inviteAudit, Now: f.clk.now, Log: log,
	}
	api.RegisterAccess(r, accessDeps)
	settingsAccess := accessDeps
	if f.settingsChecker != nil {
		settingsAccess.Checker = f.settingsChecker
	}
	api.RegisterSettings(r, api.SettingsDeps{Instance: f.inst, Store: f.st, Audit: f.aud, Agents: f.settingsAgents, IngressHosts: f.settingsIngressHosts, Releases: f.releaseCheck(log), Access: settingsAccess, SelfUpdate: f.selfUpdate, FileFacts: f.fileFacts, UpdateDriver: f.updateStarter, UpdateDownloads: f.updateDownloads, UpdateFiles: f.updateFiles, Starts: f.settingsStarts(checker, log), TLSPin: func() string { return settingsTestPin }, RolloutPlanner: f.rolloutPlanner, RolloutWake: f.rolloutWake, Log: log})
	if f.vulndb != nil {
		vd := *f.vulndb
		if vd.Store == nil {
			vd.Store = f.st
		}
		if vd.Audit == nil {
			vd.Audit = f.aud
		}
		api.RegisterVulnDB(r, vd)
	}
	if f.vulnscan != nil {
		vs := *f.vulnscan
		if vs.Store == nil {
			vs.Store = f.st
		}
		if vs.Audit == nil {
			vs.Audit = f.aud
		}
		if vs.Checker == nil {
			vs.Checker = checker
		}
		vs.Starts = api.NewJobStarts(f.jobsDeps(f.jobHub, checker, log))
		api.RegisterVulnScan(r, vs)
	}
	httpsDeps := f.https
	httpsDeps.Starts = api.NewJobStarts(f.jobsDeps(f.jobHub, checker, log))
	api.RegisterHTTPS(r, httpsDeps)
	api.RegisterLocalHost(r, f.localHost)
	api.RegisterEnvironments(r, api.EnvironmentsDeps{
		Envs: f.envSvc, Agents: agents.NewService(f.st, f.v, f.aud, f.clk.now), Instance: f.inst,
		TLSPin: func() string { return f.tlsPin }, TLSTrust: func() string { return f.tlsTrust }, Checker: checker, Updater: f.updater, Log: log,
		Changed: func(context.Context) { f.envsChanged.Add(1) },
	})
	if f.fleet != nil && f.envSvc != nil {
		fleetDeps := *f.fleet
		fleetDeps.Envs = f.envSvc
		if fleetDeps.Checker == nil {
			// A test may bring a checker of its own, to hold the permissions apart in a way the default roles do not.
			fleetDeps.Checker = checker
		}
		api.RegisterFleet(r, fleetDeps)
	}
	agentSvc := f.agentSvc
	if agentSvc == nil {
		agentSvc = agents.NewService(f.st, f.v, f.aud, f.clk.now)
	}
	var foldedNodes api.FoldedNodes
	if f.envSvc != nil {
		foldedNodes = f.envSvc
	}
	api.RegisterAgents(r, api.AgentsDeps{
		Agents: agentSvc, Local: foldedNodes, Live: f.liveAgents, Cluster: f.agentCluster, Instance: f.inst, TLSPin: func() string { return f.tlsPin }, TLSTrust: func() string { return f.tlsTrust },
		Updater: f.updater, ServerVersion: f.serverVersion, Log: log,
	})
	gitx.InstallTransport(registry.NewEgressPolicy(nil))
	gitClient := f.gitClient
	if gitClient == nil {
		gitClient = gitx.NewGoGit(gitx.Options{Policy: f.registryEgress, Log: log, Root: t.TempDir()})
	}
	gitConns := gitconn.NewStore(f.st, f.v, f.clk.now)
	gitDeps := api.GitDeps{
		Git: gitClient, Conns: gitConns, Envs: f.envSvc, Audit: f.aud, Checker: checker, Log: log, Now: f.clk.now, OnCheck: f.gitOnCheck,
		Access: f.access, Instance: f.inst,
		Sync: gitsync.New(gitsync.Deps{
			Git: gitClient, Conns: gitConns, Repo: stackops.Repo{Store: f.st, Vault: f.v}, Audit: f.aud, Log: log, Now: f.clk.now,
			Access: f.access, Triggered: f.gitTriggered, Joined: f.gitJoined,
		}),
	}
	gitsync.RegisterOwnedKinds()
	f.gitSync = gitDeps.Sync
	var updateSvc *updates.Service
	if f.updateHeads != nil {
		var store updates.Store = updates.SQLStore{Q: f.st.Q, W: f.st.Write}
		if f.updateStore != nil {
			store = f.updateStore
		}
		runs := updates.NewRunIndex()
		updateSvc = &updates.Service{
			Store: store, Resolver: registry.NewResolver(registry.NewStore(f.st, f.v, f.clk.now)), Clusters: f.clusters, Aggregator: f.agg, Runs: runs,
			Checker: &updates.Checker{Heads: f.updateHeads, Store: store, Runs: runs, Now: f.clk.now, Log: log}, Now: f.clk.now,
			ImageTexts: &updates.ImageTextCache{Inspect: updates.InspectImageTexts(f.agg), Now: f.clk.now},
			Ignores:    &updates.IgnoreStore{Q: f.st.Q, W: f.st.Write},
			Self:       f.self,
		}
		if f.updateInspect != nil {
			updateSvc.ImageTexts.Inspect = f.updateInspect
		}
	}
	if f.envSvc != nil {
		api.RegisterEnvWarnings(r, api.EnvWarningsDeps{
			Envs: f.envSvc, Checker: checker, Clusters: f.clusters, Repo: &stackops.Repo{Store: f.st, Vault: f.v}, Updates: updateSvc, Now: f.envWarningsNow, VIP: f.envWarningsVIP, VulnDB: f.envWarningsVulnDB, VulnFindings: f.envWarningsVulnFindings, Log: log,
			Agents: api.AgentsDeps{
				Agents: agentSvc, Live: f.liveAgents, Instance: f.inst, TLSPin: func() string { return f.tlsPin },
				Updater: f.updater, ServerVersion: f.serverVersion,
			},
		})
	}
	if f.envSvc != nil && f.agg != nil {
		// As on a real server, the bulk rules of a remove read the lock the stack routes and the janitor share.
		if f.stackLocks == nil {
			f.stackLocks = stackops.NewLocks()
		}
		api.RegisterContainers(r, api.ContainersDeps{Aggregator: f.agg, Audit: f.aud, Checker: checker, SelfContainerID: f.envSvc.SelfContainerID(), Clusters: f.clusters, Store: f.st, Updates: updateSvc, Locks: f.stackLocks, Log: log})
		// The address reader of a real server. A fixture of one standalone engine has no cluster
		// reader; the reader needs one to tell a swarm from a host, so it gets a bare one.
		addrClusters := f.clusters
		if addrClusters == nil {
			addrClusters = envs.NewClusters(f.envSvc, f.snaps, envs.ClusterOptions{Now: f.clk.now})
		}
		addressSpaces := envs.NewAddressSpaces(f.envSvc, f.agg, addrClusters, envs.AddressSpaceOptions{Now: f.clk.now, Log: log})
		// As on a real server, the cluster views carry the summaries, so health and the
		// overview show an environment that is out of address space.
		addrClusters.WithAddressSpaces(addressSpaces)
		f.addressSpaces = addressSpaces
		// The route reader of a real server: through the tunnel hub when the fixture has one.
		var routeSrc envs.HostNetSource
		if src, ok := f.liveAgents.(envs.HostNetSource); ok {
			routeSrc = src
		}
		hostRoutes := envs.NewHostRoutes(f.envSvc, routeSrc, envs.HostRoutesOptions{Now: f.clk.now, LocalRouteFile: f.hostRouteFile, Log: log})
		api.RegisterDashboard(r, api.DashboardDeps{Aggregator: f.agg, Clusters: f.clusters, Checker: checker, SelfContainerID: f.envSvc.SelfContainerID(), Store: f.st, AddressSpaces: addressSpaces, Updates: updateSvc, Log: log})
		api.RegisterAddressSpace(r, api.AddressSpaceDeps{
			AddressSpaces: addressSpaces, Aggregator: f.agg, Clusters: addrClusters, Store: f.st, Audit: f.aud, Checker: checker, HostRoutes: hostRoutes, Now: f.clk.now, Log: log,
		})
		if f.jobHub == nil {
			f.jobHub = jobs.New(jobs.Options{})
			t.Cleanup(f.jobHub.Close)
		}
		// The clock of a janitor run is the fixture's, so containers dated against it are past grace.
		janitorClock := nowClock(f.clk.now)
		janitorRuns := &janitor.SQLStore{St: f.st}
		janitorPolicies := janitor.PolicyStore{St: f.st}
		// As on a real server, the orphan list judges by the grace the janitor's policy gives the environment.
		addressSpaces.WithGrace(func(ctx context.Context, envID string) (time.Duration, error) {
			if f.janitorPolicy != nil {
				return f.janitorPolicy().Grace, nil
			}
			p, err := janitorPolicies.Effective(ctx, envID)
			return p.Grace, err
		})
		starts := api.NewJobStarts(f.jobsDeps(f.jobHub, checker, log))
		// The janitor asks the stack records which stacks and projects still exist, as the server does.
		janitorFacts := stackops.NetFacts{Repo: stackops.Repo{Store: f.st, Vault: f.v}, Locks: f.stackLocks}
		janitorDeps := api.JanitorDeps{
			Aggregator: f.agg, Clusters: addrClusters, Store: f.st, Audit: f.aud, Checker: checker, Locks: f.stackLocks, Jobs: f.jobHub,
			Starts: starts, Clock: janitorClock, Now: f.clk.now, Log: log, Runs: janitorRuns, Policies: janitorPolicies, AddressSpaces: addressSpaces, StackFacts: janitorFacts,
			JanitorFacts: stackops.JanitorFacts{Repo: stackops.Repo{Store: f.st, Vault: f.v}},
			Runner: &janitor.Runner{
				Engine: api.NewJanitorEngine(f.agg, addrClusters, janitorFacts, janitor.KeepStore{St: f.st}, log, api.WithStackDeclarations(stackops.JanitorFacts{Repo: stackops.Repo{Store: f.st, Vault: f.v}}), api.WithEngineClock(f.clk.now)), Locks: f.stackLocks, Jobs: f.jobHub, Clock: janitorClock, Store: janitorRuns, Audit: f.aud, Log: log, Retention: janitorPolicies.Retention, Nodes: janitorPolicies.Nodes,
				Policy: func(ctx context.Context, envID string) (janitor.Policy, error) {
					if f.janitorPolicy != nil {
						return f.janitorPolicy(), nil
					}
					return janitorPolicies.Effective(ctx, envID)
				},
				Networks: api.NewJanitorNetworks(api.AddressSpaceDeps{AddressSpaces: addressSpaces, Aggregator: f.agg, Clusters: addrClusters, Store: f.st, Audit: f.aud, Checker: checker, Now: f.clk.now, Log: log}),
			},
		}
		api.RegisterJanitor(r, janitorDeps)
		api.RegisterJanitorTaskHistory(r, janitorDeps)
		api.RegisterNetworks(r, api.NetworksDeps{Aggregator: f.agg, Clusters: f.clusters, AddressSpaces: addressSpaces, Audit: f.aud, SelfContainerID: f.envSvc.SelfContainerID(), AllocationWait: atOnceWait(), Log: log})
		api.RegisterServices(r, api.ServicesDeps{
			Aggregator: f.agg, Clusters: f.clusters, Resolver: registry.NewResolver(registry.NewStore(f.st, f.v, f.clk.now)),
			AddressSpaces: addressSpaces, Audit: f.aud, Checker: checker, Store: f.st, AllocationWait: atOnceWait(), Updates: updateSvc,
			Scan: f.scanGate, Locks: f.stackLocks, Jobs: f.jobHub, Starts: starts, Inflight: f.inflight, Self: f.self, Log: log,
		})
		// Schedules are read in UTC so that a test's expected time does not depend on the zone of the machine.
		var applier *updates.Applier
		if updateSvc != nil {
			updateSvc.Locks, updateSvc.UpdateRuns = f.stackLocks, &updates.RunStore{Q: f.st.Q, W: f.st.Write, Now: f.clk.now}
			// The digest an update failed with is remembered as a server does (IMG-07, D-14).
			failures := &updates.FailureStore{Q: f.st.Q, W: f.st.Write, Now: f.clk.now}
			updateSvc.Failures = failures
			applier = &updates.Applier{
				Service: updateSvc, Runs: &updates.RunStore{Q: f.st.Q, W: f.st.Write, Now: f.clk.now}, Locks: f.stackLocks, Jobs: f.jobHub,
				Aggregator: f.agg, Resolver: registry.NewResolver(registry.NewStore(f.st, f.v, f.clk.now)), Audit: f.aud,
				ManagedStack: api.NewManagedStackLookup(stackops.Repo{Store: f.st, Vault: f.v}), Failures: failures, Log: log,
			}
			applier.Scan = f.scanGate
			if f.updateApplier != nil {
				f.updateApplier(applier)
			}
		}
		api.RegisterRestartLoop(r, api.RestartLoopDeps{Store: f.st, Clusters: f.clusters, Aggregator: f.agg, Audit: f.aud, Log: log})
		rotateResolver := registry.NewResolver(registry.NewStore(f.st, f.v, f.clk.now))
		api.RegisterSecrets(r, api.SecretsDeps{Inflight: f.inflight, Aggregator: f.agg, Clusters: f.clusters, Resolver: rotateResolver, Audit: f.aud, Checker: checker, Store: f.st, Self: f.self, Log: log})
		api.RegisterConfigs(r, api.ConfigsDeps{Inflight: f.inflight, Aggregator: f.agg, Clusters: f.clusters, Resolver: rotateResolver, Audit: f.aud, Checker: checker, Store: f.st, Self: f.self, Log: log})
		api.RegisterNodes(r, api.NodesDeps{
			Aggregator: f.agg, Clusters: f.clusters, Audit: f.aud, Checker: checker, Agents: agentSvc, Live: f.liveAgents,
			SelfContainerID: f.envSvc.SelfContainerID(), VIP: f.nodeVIP, Inflight: f.inflight, Log: log,
		})
		api.RegisterVolumes(r, api.VolumesDeps{Aggregator: f.agg, Clusters: f.clusters, Audit: f.aud, Checker: checker, SizesTimeout: f.volumeSizesTimeout, Log: log})
		// A server always wires the scan service's set, so the fixture does too: an empty one unless a test
		// sets its own. The routes take a set that is not wired as unread, and remove nothing.
		exporting := f.exporting
		if exporting == nil {
			exporting = exports{}
		}
		images := api.ImagesDeps{Aggregator: f.agg, Clusters: f.clusters, Audit: f.aud, Checker: checker, SelfContainerID: f.envSvc.SelfContainerID(), Store: f.st, StackImages: stackops.ImageFacts{Repo: stackops.Repo{Store: f.st, Vault: f.v}, Log: log}, Now: f.clk.now, Locks: f.stackLocks, Exporting: exporting, Log: log}
		if f.imagesDeps != nil {
			f.imagesDeps(&images)
		}
		api.RegisterImages(r, images)
		if f.jobHub == nil {
			f.jobHub = jobs.New(jobs.Options{})
			t.Cleanup(f.jobHub.Close)
		}
		api.RegisterPulls(r, api.PullsDeps{
			Starts:     starts,
			Aggregator: f.agg, Jobs: f.jobHub, Audit: f.aud, Checker: checker, Heartbeat: f.pullsHeartbeat,
			Resolver:          registry.NewResolver(registry.NewStore(f.st, f.v, f.clk.now)),
			MaxStreamsPerUser: f.pullsMaxStreams, MaxLifetime: f.pullsMaxLifetime, NodeTimeout: f.pullsNodeTimeout, Log: log,
		})
		stackLogs := f.stackLogs
		if stackLogs.Now == nil {
			stackLogs.Now = f.clk.now
		}
		// The certificate store of a real server, which the stack review reads the state of each hostname's certificate from and
		// the ingress certificate routes use.
		if f.ingressCertStore == nil {
			f.ingressCertStore = ingresscert.NewStore(ingresscert.StoreDeps{St: f.st, Vault: f.v, Now: f.clk.now, Audit: f.aud})
		}
		stackDeps := api.StacksDeps{
			IngressCerts: f.ingressCertStore, IngressRoutes: f.stackIngressRoutes,
			Logs:       stackLogs,
			Aggregator: f.agg, Clusters: f.clusters, Resolver: registry.NewResolver(registry.NewStore(f.st, f.v, f.clk.now)),
			// One memo for every stack route, as the server builds it: a deploy that follows a review asks no registry for platforms.
			Platforms: stackops.NewPlatformMemo(),
			Updates:   updateSvc,
			Audit:     f.aud, Checker: checker, Jobs: f.jobHub, Store: f.st, Vault: f.v, Log: log, RevisionsKept: f.inst.StackRevisionsKept,
			// The ingress store of a real server: the editor check and the review judge a stack's hostnames through it, and the tests seed it.
			Ingress: ingressstore.New(ingressstore.Deps{St: f.st, Vault: f.v, Now: f.clk.now, Notifier: f.ingressNotifier}),
			// The address reader of a real server, which the editor's check compares an explicit subnet with.
			AddressSpaces: addressSpaces,
			GitConns:      gitConns, GitSync: gitDeps.Sync, GitDeployed: gitDeps.Sync.Deployed, GitRolledBack: gitDeps.Sync.RolledBack, GitDeployFailed: gitDeps.Sync.DeployFailed,
			CheckDeadline: f.stackCheckDeadline, OnCheck: f.stackOnCheck, OnChanges: f.stackOnChanges, OnAdoptCheck: f.stackOnAdoptCheck, OnDrift: f.stackOnDrift, DriftRecheck: f.stackDriftRecheck, BeforeJob: f.stackBeforeJob, Clock: f.stackClock, Up: f.stackUp, StopProject: f.stackStop, StartProject: f.stackStart, DownProject: f.stackDown, ReadEnv: f.stackReadEnv,
		}
		// The deployer of a background service shares the locks and the environment lookup of the routes.
		if f.stackLocks == nil {
			f.stackLocks = stackops.NewLocks()
		}
		stackDeps.Locks, stackDeps.Envs = f.stackLocks, f.envSvc
		if f.stackEnvs != nil {
			stackDeps.Envs = f.stackEnvs(stackDeps.Envs)
		}
		if f.stackRolledBack != nil {
			stackDeps.GitRolledBack = f.stackRolledBack
		}
		stackDeps.Scan = f.scanGate
		stackDeps.Starts = starts
		stackDeps.ScanReview = f.scanReview
		// As the server does: the stack routes are handed the identity, and the lists take the container and the namespace
		// from the same read.
		if f.self != nil {
			id := f.self.Identity()
			stackDeps.Self, stackDeps.SelfContainerID, stackDeps.SelfNamespace = f.self, id.ContainerID, id.StackNamespace
		}
		if f.stackBeforeLock != nil {
			stackDeps.Locks = beforeLock{Locks: f.stackLocks, before: f.stackBeforeLock}
		}
		// TierPlan's own route's facts come from the deployer, as on a server, unless the test gives its own reader.
		switch {
		case f.stackSelfRoute != nil:
			stackDeps.SelfRoute = f.stackSelfRoute
		case f.ingressDeploy != nil:
			stackDeps.SelfRoute = f.ingressDeploy
		}
		stackDeps = stackDeps.WithDeployCancels() // as the server does, before the deps are copied
		f.stackDeps = stackDeps
		// The image update routes deploy a stack through the stack's own engine, so they hold the same deps and the same lock.
		api.RegisterUpdates(r, api.UpdatesDeps{
			Updates: updateSvc, Checker: checker, Store: f.st, Audit: f.aud, Policies: &updates.PolicyStore{Q: f.st.Q, W: f.st.Write},
			Scheduler: &updates.Scheduler{Loc: time.UTC}, Applier: applier, Stacks: stackDeps, Starts: starts, Now: f.clk.now, Log: log,
			FleetRunTimeout: f.fleetRunTimeout,
		})
		// A git stack with auto-deploy on deploys through the same deployer a background service would use.
		gitDeps.Sync.SetDeployer(api.NewStackDeployer(stackDeps).GitDeployer())
		api.RegisterStacks(r, stackDeps)
		var logsSrc api.LogsSource = f.agg
		if f.logsWrap != nil {
			logsSrc = f.logsWrap(logsSrc)
		}
		api.RegisterLogs(r, api.LogsDeps{
			Aggregator: logsSrc, Audit: f.aud, Checker: checker, Heartbeat: f.logsHeartbeat, MaxStreamsPerUser: f.logsMaxStreams,
			MaxLifetime: f.logsMaxLifetime, MaxPageBytes: f.logsMaxPageBytes, Now: f.clk.now, Log: log,
		})
		if f.statsHub != nil {
			api.RegisterStats(r, api.StatsDeps{
				Aggregator: f.agg, Clusters: f.clusters, Hub: f.statsHub, Heartbeat: f.statsHeartbeat,
				MaxStreamsPerUser: f.statsMaxStreams, MaxLifetime: f.statsMaxLifetime, Log: log,
			})
		}
		if f.clusters != nil {
			api.RegisterServiceLogs(r, api.ServiceLogsDeps{
				Clusters: f.clusters, Audit: f.aud, Checker: checker, Heartbeat: f.serviceLogsHeartbeat,
				TaskRefresh: f.serviceLogsRefresh, MaxStreamsPerUser: f.serviceLogsMaxStreams, MaxLifetime: f.serviceLogsMaxLifetime,
				MaxPageBytes: f.serviceLogsMaxPageBytes, MaxDownloadBytes: f.serviceLogsMaxDownloadBytes, MaxServerDownloads: f.serviceLogsMaxDownloads,
				Now: f.clk.now, BurstEnded: f.serviceLogsBurstEnded, Log: log,
			})
		}
		if f.shellsReg == nil {
			f.shellsReg = shells.NewRegistry(nil)
		}
		api.RegisterShells(r, api.ShellsDeps{
			Aggregator: f.agg, Registry: f.shellsReg, Audit: f.aud, Checker: checker, Instance: f.inst, SelfContainerID: f.envSvc.SelfContainerID(),
			PendingTTL: f.shellsPending, Controls: f.shellsControls, ExtraOrigins: f.shellsExtraOrigins, Store: f.st, Now: f.clk.now, Log: log,
		})
	}
	if f.envSvc != nil && f.agg != nil && f.hub != nil {
		api.RegisterEvents(r, api.EventsDeps{Aggregator: f.agg, Heartbeat: f.eventsHeartbeat, MaxStreamsPerUser: f.eventsMaxStreams, MaxLifetime: f.eventsMaxLifetime, Log: log})
	}
	if f.envSvc != nil && f.brk != nil {
		api.RegisterEnvStream(r, api.EnvStreamDeps{
			Broker: f.brk, Checker: checker, Heartbeat: f.envStreamHeartbeat,
			MaxStreamsPerUser: f.envStreamMaxStreams, MaxLifetime: f.envStreamMaxLifetime, Log: log,
		})
	}
	api.RegisterRegistries(r, api.RegistriesDeps{Store: registry.NewStore(f.st, f.v, f.clk.now), Now: f.clk.now, Envs: f.envSvc, Aggregator: f.agg, Audit: f.aud, Checker: checker, Egress: f.registryEgress, Version: "test", Log: log})
	f.ingressStore = ingressstore.New(ingressstore.Deps{St: f.st, Vault: f.v, Now: f.clk.now})
	ingressBase := f.ingressProv.Factory(ingressToken)
	api.RegisterIngress(r, api.IngressDeps{
		Store: f.ingressStore,
		// The fake accepts two tokens, so a replacement can be told from the token it replaces.
		DNSProviders: map[string]dns.Factory{"cloudflare": func(token string) dns.Provider {
			if token == ingressNextToken {
				token = ingressToken
			}
			return ingressBase(token)
		}},
		Audit: f.aud, Checker: checker, Log: log,
		CertSweep: func() { f.ingressSweeps.Add(1) },
	})
	if f.ingressCertStore == nil {
		f.ingressCertStore = ingresscert.NewStore(ingresscert.StoreDeps{St: f.st, Vault: f.v, Now: f.clk.now, Audit: f.aud})
	}
	certHub := jobs.New(jobs.Options{})
	t.Cleanup(certHub.Close)
	certMgr, certErr := ingresscert.New(ingresscert.Deps{
		Store: f.ingressCertStore, Domains: f.ingressStore, Jobs: certHub, Clock: fixtureClock{f.clk},
		Config: f.ingressCertCfg, DNS: acme.DNSDeps{Providers: map[string]dns.Factory{"cloudflare": ingressBase}},
		Ledger: acme.NewStore(f.st, f.v), Log: log, UserAgent: "tierplan-test/0",
	})
	if certErr != nil {
		t.Fatal(certErr)
	}
	f.ingressCerts = certMgr
	certNow := f.clk.now
	if f.ingressCertNoClock {
		certNow = nil
	}
	api.RegisterIngressCerts(r, api.IngressCertDeps{
		Manager: f.ingressCerts, Store: f.ingressCertStore, Domains: f.ingressStore, Audit: f.aud, Checker: checker, Log: log, Now: certNow,
	})
	f.ingressNodes = ingresshub.NewService(f.st, f.aud, f.clk.now)
	nodesDeps := api.IngressNodesDeps{Service: f.ingressNodes, Live: f.ingressLive, CurrentBundle: f.ingressCurrentBundle, Checker: checker, Log: log}
	if f.ingressDeploy != nil {
		nodesDeps.Issuer = f.ingressDeploy
	}
	if f.ingressIssuer != nil {
		nodesDeps.Issuer = f.ingressIssuer
	}
	api.RegisterIngressNodes(r, nodesDeps)
	// The status derives TierPlan's own route through the stack routes' deps, as on a server.
	ingressStarts := api.NewJobStarts(f.jobsDeps(f.ingressDeployJobs, checker, log))
	ingressDeploy := api.IngressDeployDeps{Service: f.ingressDeploy, Jobs: f.ingressDeployJobs, Checker: checker, Log: log, Starts: ingressStarts}
	api.RegisterIngressVIP(r, ingressDeploy)
	api.RegisterIngressSelfRoute(r, ingressDeploy)
	ingressDeploy.Routes = f.stackDeps
	api.RegisterIngressDeploy(r, ingressDeploy)
	api.RegisterGit(r, gitDeps)
	api.RegisterGitHooks(r, api.GitHookDeps{
		Repo: stackops.Repo{Store: f.st, Vault: f.v, Now: f.clk.now}, Sync: gitDeps.Sync, Access: f.access, Audit: f.aud, Log: log, Now: f.clk.now,
	})
	if f.envSvc != nil && f.agg != nil {
		api.RegisterGitStacks(r, f.stackDeps, gitDeps)
	}
	regStore := registry.NewStore(f.st, f.v, f.clk.now)
	api.RegisterTags(r, api.TagsDeps{
		Resolver: registry.NewResolver(regStore), Tags: registry.NewTagService(nil, f.registryEgress, "test", log),
		Checker: checker, Aggregator: f.agg, Envs: f.envSvc, Audit: f.aud, Now: f.clk.now, Log: log,
	})
	api.RegisterUnknownAgents(r, api.UnknownAgentsDeps{Unknown: f.unknown, Store: f.st, Now: f.clk.now, Log: log})
	api.RegisterRecent(r, api.RecentDeps{Store: f.st, Envs: f.envSvc, Checker: checker, Refusals: f.aud, Now: f.clk.now, Log: log})
	api.RegisterAudit(r, api.AuditDeps{Store: f.st, RetentionDays: f.auditRetention, Now: f.clk.now, Checker: checker, Refusals: f.aud, Log: log})
	api.RegisterBackup(r, api.BackupDeps{Store: f.st, Vault: f.v, Audit: f.aud, Instance: f.inst, DataDir: f.dataInfo.Path, Dir: f.backupDir, Scheduler: f.scheduler, AppVersion: "v9.9.9", Now: f.clk.now, Log: log})
	api.RegisterRestore(r, f.restoreDeps(log))
	// A fixture that never built the hub (a first build, before the environment service exists) gets a hub
	// of its own for this route and keeps f.jobHub unset: a hub made here would be cleaned up before the
	// fake engine is stopped, and the engine would wait for pulls nobody cancels.
	jobHub := f.jobHub
	if jobHub == nil {
		jobHub = jobs.New(jobs.Options{})
		t.Cleanup(jobHub.Close)
	}
	api.RegisterJobs(r, f.jobsDeps(jobHub, checker, log))
	if err := httpx.VerifyAllGuarded(r); err != nil {
		t.Fatal(err)
	}
	return r.Handler()
}

// settingsStarts is what the start route of the settings shares with the other starts; nil until a test has a hub.
func (f *authFixture) settingsStarts(checker *rbac.Checker, log *slog.Logger) *api.JobStarts {
	if f.jobHub == nil {
		return nil
	}
	return api.NewJobStarts(f.jobsDeps(f.jobHub, checker, log))
}

// jobsDeps are the dependencies of the job route and of the start routes, which share one set of waits.
func (f *authFixture) jobsDeps(hub *jobs.Hub, checker *rbac.Checker, log *slog.Logger) api.JobsDeps {
	if f.jobWaits == nil {
		f.jobWaits = api.NewJobWaits(0)
	}
	now := f.jobNow
	if now == nil {
		now = f.clk.now
	}
	return api.JobsDeps{Hub: hub, Store: f.jobRecord, Checker: checker, Log: log, Waits: f.jobWaits, RecheckEvery: f.jobWaitRecheck, TokensEnabled: f.inst.APITokensEnabled,
		IdempotencySecret: []byte("test-idempotency-secret-32-bytes"), Now: now}
}

func (f *authFixture) addUser(t *testing.T, name string, admin bool) string {
	t.Helper()
	ctx := context.Background()
	id := "id-" + name
	n := f.clk.now().UnixNano()
	tx, err := f.st.Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := f.st.Q.WithTx(tx).InsertUser(ctx, sqlc.InsertUserParams{
		ID: id, Username: name, PasswordHash: authHash(), CreatedAt: n, UpdatedAt: n, PasswordChangedAt: n,
	}); err != nil {
		t.Fatal(err)
	}
	if admin {
		if err := rbac.GrantInstanceAdminTx(ctx, tx, f.st.Q, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return id
}

type authReq struct {
	method, path, body string
	cookie, csrf       string // cookie is the raw session ID
	ip                 string
	// headers are added to the request as sent.
	headers map[string]string
	// ctx is the request's context when set, so a test can end the request while it runs.
	ctx context.Context
}

func (f *authFixture) do(t *testing.T, h http.Handler, r authReq) *httptest.ResponseRecorder {
	t.Helper()
	var body *strings.Reader
	if r.body != "" {
		body = strings.NewReader(r.body)
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(r.method, r.path, body)
	if r.ctx != nil {
		req = req.WithContext(r.ctx)
	}
	req.Header.Set("User-Agent", authUA)
	if r.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.RemoteAddr = authIP + ":40000"
	if r.ip != "" {
		req.RemoteAddr = r.ip + ":40000"
	}
	if r.cookie != "" {
		req.AddCookie(&http.Cookie{Name: auth.CookieName(f.inst.CookieScope()), Value: r.cookie}) //nolint:gosec // a request cookie as a browser sends it
	}
	if r.csrf != "" {
		req.Header.Set("X-CSRF-Token", r.csrf)
	}
	for k, v := range r.headers {
		req.Header.Set(k, v)
	}
	if r.method != http.MethodGet {
		if origin := f.inst.PublicOrigin(); origin != "" {
			req.Header.Set("Origin", origin)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func (f *authFixture) call(t *testing.T, r authReq) *httptest.ResponseRecorder {
	t.Helper()
	return f.do(t, f.h, r)
}

func loginBody(user, password string, remember bool) string {
	b, _ := json.Marshal(map[string]any{"username": user, "password": password, "remember": remember})
	return string(b)
}

type loginResp struct {
	User struct {
		ID            string `json:"id"`
		Username      string `json:"username"`
		DisplayName   string `json:"displayName"`
		InstanceAdmin bool   `json:"instanceAdmin"`
	} `json:"user"`
	CSRFToken string `json:"csrfToken"`
}

// signIn signs admin in and returns the raw session ID and the CSRF token.
func (f *authFixture) signIn(t *testing.T, user string, remember bool) (cookie, csrf string) {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody(user, goodPassword, remember)})
	if rec.Code != http.StatusOK {
		t.Fatalf("sign-in as %s: %d %s", user, rec.Code, rec.Body)
	}
	c := sessionCookie(rec)
	if c == nil {
		t.Fatal("sign-in set no session cookie")
	}
	var r loginResp
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	return c.Value, r.CSRFToken
}

type auditEntry struct{ Action, ActorType, ActorID, TargetID, Result, Reason, IP, UserAgent string }

func (f *authFixture) audits(t *testing.T, action string) []auditEntry {
	t.Helper()
	rows, err := f.st.Read.Query(`SELECT action, actor_type, actor_id, target_id, result, reason, ip, user_agent
		FROM audit_log WHERE action = ? ORDER BY seq`, action)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []auditEntry
	for rows.Next() {
		var e auditEntry
		if err := rows.Scan(&e.Action, &e.ActorType, &e.ActorID, &e.TargetID, &e.Result, &e.Reason, &e.IP, &e.UserAgent); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *authFixture) sessionCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// --- POST /api/auth/login --------------------------------------------------

func TestLoginSignsInWithABrowserSessionCookieAndReturnsTheUserAndCSRFToken(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("Admin", goodPassword, false)})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var got loginResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.User.ID != "id-admin" || got.User.Username != "admin" || !got.User.InstanceAdmin || got.CSRFToken == "" {
		t.Fatalf("body = %+v", got)
	}
	if strings.Contains(rec.Body.String(), `"role"`) {
		t.Fatalf("body = %s, want no role field", rec.Body)
	}
	c := sessionCookie(rec)
	if c == nil || c.Name != "__Host-tierplan_session" || !c.Secure || c.Value == "" {
		t.Fatalf("cookie = %+v", c)
	}
	if c.MaxAge != 0 || !c.Expires.IsZero() {
		t.Fatalf("a browser-session cookie must have no Max-Age or Expires: %+v", c)
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" {
		t.Fatalf("cookie flags = %+v", c)
	}
	if want := f.sess.CSRFToken(auth.HashSessionID(c.Value)); got.CSRFToken != want {
		t.Fatalf("csrfToken = %q, want the session's token %q", got.CSRFToken, want)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
}

func TestLoginRememberMeSetsAThirtyDayCookieAndSession(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", goodPassword, true)})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	c := sessionCookie(rec)
	if c == nil || c.MaxAge != 2592000 {
		t.Fatalf("cookie = %+v, want Max-Age 2592000", c)
	}
	row, err := f.st.RQ.GetSessionByHash(context.Background(), auth.HashSessionID(c.Value))
	if err != nil || row.Remember != 1 || !row.AbsoluteExpiresAt.Valid {
		t.Fatalf("session row = %+v, %v; want remembered with an absolute expiry", row, err)
	}
}

func TestLoginOverHTTPSUsesTheHostPrefixedSecureCookie(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{PublicURL: "https://tierplan.example"})
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", goodPassword, false)})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	c := sessionCookie(rec)
	if c == nil || c.Name != "__Host-tierplan_session" || !c.Secure || !c.HttpOnly || c.Domain != "" {
		t.Fatalf("cookie = %+v", c)
	}
}

func TestLoginUnknownUserWrongPasswordLockedAndDisabledAreByteIdentical(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.addUser(t, "locked", false)
	f.addUser(t, "off", false)
	for range 5 {
		f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("locked", "wrong wrong wrong", false)})
	}
	if _, err := f.st.Write.Exec(`UPDATE users SET disabled = 1 WHERE username = 'off'`); err != nil {
		t.Fatal(err)
	}

	cases := map[string]string{
		"unknown user":   loginBody("nobody", goodPassword, false),
		"wrong password": loginBody("admin", "wrong wrong wrong", false),
		"locked account": loginBody("locked", goodPassword, false), // the right password
		"disabled":       loginBody("off", goodPassword, false),
		"malformed name": loginBody("a b", goodPassword, false),
	}
	var first *httptest.ResponseRecorder
	for name, body := range cases {
		rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: body})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401: %s", name, rec.Code, rec.Body)
		}
		if got := problemType(t, rec); got != "invalid_credentials" {
			t.Fatalf("%s: problem type = %q, want invalid_credentials", name, got)
		}
		var p struct{ Detail string }
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Detail != "Invalid username or password." {
			t.Fatalf("%s: detail = %q (%v)", name, p.Detail, err)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Fatalf("%s: a failed sign-in set a cookie", name)
		}
		if first == nil {
			first = rec
			continue
		}
		if rec.Body.String() != first.Body.String() {
			t.Fatalf("%s: body %q differs from %q (D-30)", name, rec.Body, first.Body)
		}
		if rec.Header().Get("Content-Type") != first.Header().Get("Content-Type") {
			t.Fatalf("%s: content type differs", name)
		}
	}
	if f.sessionCount(t) != 0 {
		t.Fatal("a failed sign-in created a session")
	}
}

func TestLoginWithAnExistingSessionRotatesIt(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	oldCookie, oldCSRF := f.signIn(t, "admin", false)

	rec := f.call(t, authReq{
		method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", goodPassword, false),
		cookie: oldCookie, csrf: oldCSRF,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	fresh := sessionCookie(rec)
	if fresh == nil || fresh.Value == oldCookie {
		t.Fatalf("the session ID was not rotated: %+v", fresh)
	}
	if got := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: oldCookie}); got.Code != http.StatusUnauthorized {
		t.Fatalf("the old session after rotation: %d, want 401", got.Code)
	}
	if got := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: fresh.Value}); got.Code != http.StatusOK {
		t.Fatalf("the new session: %d, want 200", got.Code)
	}
	if n := f.sessionCount(t); n != 1 {
		t.Fatalf("sessions = %d, want 1", n)
	}
}

func TestLoginWhileHoldingASessionStillNeedsItsCSRFToken(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, _ := f.signIn(t, "admin", false)
	rec := f.call(t, authReq{
		method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", goodPassword, false), cookie: cookie,
	})
	if rec.Code != http.StatusForbidden || problemType(t, rec) != "csrf_failed" {
		t.Fatalf("status = %d, type %q: %s; want 403 csrf_failed (D-36: every session mutation carries the token)", rec.Code, problemType(t, rec), rec.Body)
	}
	if n := f.sessionCount(t); n != 1 {
		t.Fatalf("a refused sign-in changed the sessions: %d", n)
	}
}

func TestLoginIsRateLimitedPerAddressWithTheSameError(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.limiter = auth.NewIPLimiter(time.Hour, 2, time.Hour, f.clk.now)
	h := f.build(t)
	post := func(ip, pw string) *httptest.ResponseRecorder {
		return f.do(t, h, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", pw, false), ip: ip})
	}
	a := post("198.51.100.4", "wrong wrong wrong")
	post("198.51.100.4", "wrong wrong wrong")
	limited := post("198.51.100.4", goodPassword) // the right password, but the address is spent
	if limited.Code != http.StatusUnauthorized || limited.Body.String() != a.Body.String() {
		t.Fatalf("rate-limited answer = %d %s, want the same 401 body as a wrong password (%s)", limited.Code, limited.Body, a.Body)
	}
	if f.sessionCount(t) != 0 {
		t.Fatal("a rate-limited attempt signed in")
	}
	if got := post("198.51.100.5", goodPassword); got.Code != http.StatusOK {
		t.Fatalf("another address: %d, want 200", got.Code)
	}
}

func TestLoginAndFailedLoginAreAuditedWithIPAndUserAgent(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", "wrong wrong wrong", false)})
	f.signIn(t, "admin", false)

	failed := f.audits(t, audit.ActionAuthLoginFailed)
	if len(failed) != 1 || failed[0].Reason != "bad_password" || failed[0].IP != authIP || failed[0].UserAgent != authUA || failed[0].ActorType != "anonymous" {
		t.Fatalf("auth.login_failed = %+v", failed)
	}
	ok := f.audits(t, audit.ActionAuthLogin)
	if len(ok) != 1 || ok[0].ActorID != "id-admin" || ok[0].IP != authIP || ok[0].UserAgent != authUA || ok[0].Result != "success" {
		t.Fatalf("auth.login = %+v", ok)
	}
}

func TestLoginFiveWrongPasswordsLockTheAccountAndAuditIt(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	for range 5 {
		f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", "wrong wrong wrong", false)})
	}
	if rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", goodPassword, false)}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("right password while locked: %d, want 401", rec.Code)
	}
	if got := f.audits(t, audit.ActionAuthLocked); len(got) != 1 {
		t.Fatalf("auth.locked entries = %d, want 1", len(got))
	}
	f.clk.t = f.clk.t.Add(30*time.Minute + time.Second)
	f.signIn(t, "admin", false) // the lock expired on its own
}

func TestLoginNeverEchoesOrLogsThePassword(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	const secret = "an-attempted-secret-9876"
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", secret, false)})
	if strings.Contains(rec.Body.String(), secret) || strings.Contains(f.logs.String(), secret) {
		t.Fatal("an attempted password was echoed or logged")
	}
	good := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", goodPassword, false)})
	if strings.Contains(good.Body.String(), goodPassword) || strings.Contains(f.logs.String(), goodPassword) {
		t.Fatal("the password was echoed or logged")
	}
}

// A password typed into the username box is stored nowhere (CR-01, D-39,
// AUTH-08): not in the table, the list, either export or the container log. The
// third string is a valid-looking name, so only "no account matched" can keep it
// out.
func TestLoginWithAPasswordTypedAsTheUsernameLeavesNoTraceInTheAuditLogItsExportsOrTheLog(t *testing.T) {
	t.Parallel()
	f := newAuditFix(t)
	typed := []string{"Tr0ub4dor&3 hunter", "correct horse battery staple!", "hunter2hunter2"}
	for _, name := range typed {
		rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody(name, "wrong wrong wrong", false)})
		if rec.Code != http.StatusUnauthorized || problemType(t, rec) != "invalid_credentials" {
			t.Fatalf("username %q: status = %d, type %q: %s; want the one 401 invalid_credentials", name, rec.Code, problemType(t, rec), rec.Body)
		}
	}

	bodies := map[string]string{}
	for label, path := range map[string]string{
		"list":        "/api/audit?action=auth.login_failed",
		"export csv":  "/api/audit/export?format=csv",
		"export json": "/api/audit/export?format=json",
	} {
		rec := f.get(t, path, f.cookie)
		if rec.code != http.StatusOK {
			t.Fatalf("GET %s: status = %d: %s", path, rec.code, rec.body)
		}
		bodies[label] = rec.body
	}
	bodies["container log"] = f.logs.String()
	for _, name := range typed {
		for label, body := range bodies {
			if strings.Contains(body, name) {
				t.Errorf("the typed string %q appears in the %s", name, label)
			}
		}
		var hits int
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log
			WHERE target_id LIKE ?1 OR details LIKE ?1 OR reason LIKE ?1 OR actor_name LIKE ?1 OR actor_id LIKE ?1`,
			"%"+name+"%").Scan(&hits); err != nil {
			t.Fatal(err)
		}
		if hits != 0 {
			t.Errorf("the typed string %q is in %d audit_log rows", name, hits)
		}
	}

	failed := f.audits(t, audit.ActionAuthLoginFailed)
	if len(failed) != len(typed) {
		t.Fatalf("auth.login_failed entries = %d, want %d", len(failed), len(typed))
	}
	for _, e := range failed {
		if e.TargetID != "(unknown user)" || e.Reason != "unknown_user" {
			t.Errorf("entry = %+v, want target (unknown user) and reason unknown_user", e)
		}
	}
}

func TestLoginRejectsAnOversizedBodyFieldsWithoutTouchingTheAccount(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody(strings.Repeat("x", 65), goodPassword, false)})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a 65-character username: %d, want 422", rec.Code)
	}
	rec = f.call(t, authReq{method: http.MethodPost, path: "/api/auth/login", body: loginBody("admin", strings.Repeat("x", 1025), false)})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a 1025-character password: %d, want 422", rec.Code)
	}
	if f.sessionCount(t) != 0 {
		t.Fatal("an oversized sign-in created a session")
	}
}

// --- GET /api/me -----------------------------------------------------------

type meResp struct {
	User struct {
		ID            string `json:"id"`
		Username      string `json:"username"`
		DisplayName   string `json:"displayName"`
		InstanceAdmin bool   `json:"instanceAdmin"`
	} `json:"user"`
	CSRFToken   string `json:"csrfToken"`
	Permissions struct {
		Global       []string            `json:"global"`
		Environments map[string][]string `json:"environments"`
	} `json:"permissions"`
	Access map[string]struct {
		Role    string   `json:"role"`
		Extras  []string `json:"extras"`
		Sources []struct {
			Kind     string `json:"kind"`
			TeamID   string `json:"teamId"`
			TeamName string `json:"teamName"`
		} `json:"sources"`
	} `json:"access"`
	Requirements map[string]struct {
		Kind string `json:"kind"`
		Role string `json:"role"`
	} `json:"requirements"`
	Administrators []string `json:"administrators"`
}

// getMe signs name in and returns the decoded /api/me body and the raw body.
func (f *authFixture) getMe(t *testing.T, name string) (meResp, string) {
	t.Helper()
	cookie, _ := f.signIn(t, name, false)
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/me as %s: %d %s", name, rec.Code, rec.Body)
	}
	var got meResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got, rec.Body.String()
}

// addTeam makes a team of the named users and returns its ID.
func (f *authFixture) addTeam(t *testing.T, name string, members ...string) string {
	t.Helper()
	id := "team-" + name
	if _, err := f.st.Write.Exec(`INSERT INTO teams (id, name, created_at, updated_at) VALUES (?, ?, 0, 0)`, id, name); err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if _, err := f.st.Write.Exec(`INSERT INTO team_members (team_id, user_id, created_at) VALUES (?, ?, 0)`, id, "id-"+m); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// addTeamRole gives a team a role on one environment.
func (f *authFixture) addTeamRole(t *testing.T, teamID, envID, role string) {
	t.Helper()
	if _, err := f.st.Write.Exec(`INSERT INTO role_assignments (id, principal_type, principal_id, role_id, env_id, created_at)
		VALUES (?, 'team', ?, ?, ?, 0)`, "ra-"+teamID+"-"+envID, teamID, role, envID); err != nil {
		t.Fatal(err)
	}
}

func TestMeReturnsTheUserCSRFTokenAndEffectivePermissions(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var got meResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.User.ID != "id-admin" || got.User.Username != "admin" || !got.User.InstanceAdmin || got.CSRFToken != csrf {
		t.Fatalf("body = %+v, want the user and the same CSRF token the sign-in returned", got)
	}

	var wantGlobal, wantEnv []string
	for _, p := range rbac.All() {
		if p.Scope == rbac.ScopeGlobal {
			wantGlobal = append(wantGlobal, string(p.Name))
		} else {
			wantEnv = append(wantEnv, string(p.Name))
		}
	}
	slices.Sort(wantGlobal)
	slices.Sort(wantEnv)
	if !slices.Equal(got.Permissions.Global, wantGlobal) {
		t.Fatalf("global permissions = %v, want %v", got.Permissions.Global, wantGlobal)
	}
	if !slices.Equal(got.Permissions.Environments["*"], wantEnv) || len(got.Permissions.Environments) != 1 {
		t.Fatalf("environment permissions = %v, want only %q: %v", got.Permissions.Environments, "*", wantEnv)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
}

func TestMeForAUserWithNoRoleHasEmptyPermissionListsNotNull(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.addUser(t, "plain", false)
	cookie, _ := f.signIn(t, "plain", false)
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"global":[]`) || !strings.Contains(rec.Body.String(), `"environments":{}`) {
		t.Fatalf("body = %s, want empty lists, not null", rec.Body)
	}
	var got meResp
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.User.InstanceAdmin {
		t.Fatal("a user with no grant is not an instance admin")
	}
	if !strings.Contains(rec.Body.String(), `"access":{}`) || !strings.Contains(rec.Body.String(), `"administrators":["admin"]`) {
		t.Fatalf("body = %s, want empty access and the administrators", rec.Body)
	}
}

func TestMeForTheFirstAdminIsAnInstanceAdminWithOneAllEnvironmentsEntry(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	got, raw := f.getMe(t, "admin")
	if !got.User.InstanceAdmin || got.User.DisplayName != "" {
		t.Fatalf("user = %+v", got.User)
	}
	var generic struct {
		User map[string]any `json:"user"`
	}
	if err := json.Unmarshal([]byte(raw), &generic); err != nil {
		t.Fatal(err)
	}
	if _, has := generic.User["role"]; has {
		t.Fatalf("user = %v, want no role field", generic.User)
	}
	if len(got.Access) != 1 {
		t.Fatalf("access = %+v, want only %q", got.Access, "*")
	}
	all := got.Access["*"]
	var wantExtras []string
	for _, p := range rbac.All() {
		if p.Scope == rbac.ScopeEnvironment && p.Extra {
			wantExtras = append(wantExtras, string(p.Name))
		}
	}
	slices.Sort(wantExtras)
	if all.Role != "admin" || !slices.Equal(all.Extras, wantExtras) || len(all.Sources) != 1 || all.Sources[0].Kind != "instance" {
		t.Fatalf("access[*] = %+v, want admin, extras %v and the one source instance", all, wantExtras)
	}
	if len(got.Requirements) != len(rbac.All()) {
		t.Fatalf("%d requirements for %d permissions", len(got.Requirements), len(rbac.All()))
	}
	for perm, want := range map[string]struct{ kind, role string }{
		"containers.exec":        {"extra", "operator"},
		"environments.read":      {"role", "viewer"},
		"environments.configure": {"role", "admin"},
		"users.manage":           {"instance", ""},
	} {
		if r := got.Requirements[perm]; r.Kind != want.kind || r.Role != want.role {
			t.Errorf("requirements[%s] = %+v, want %+v", perm, r, want)
		}
	}
	if !strings.Contains(raw, `"administrators":[]`) {
		t.Fatalf("body = %s, want administrators as an empty array", raw)
	}
}

func TestMeShowsATeamAndADirectGrantAsSourcesOfTheHigherRole(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.addUser(t, "dev", false)
	f.addEnvRole(t, "dev", "env-a", "viewer")
	team := f.addTeam(t, "ops", "dev")
	f.addTeamRole(t, team, "env-a", "operator")

	got, raw := f.getMe(t, "dev")
	if got.User.InstanceAdmin {
		t.Fatal("dev is not an instance admin")
	}
	a, ok := got.Access["env-a"]
	if !ok || len(got.Access) != 1 {
		t.Fatalf("access = %+v, want only env-a", got.Access)
	}
	if a.Role != "operator" || len(a.Extras) != 0 {
		t.Fatalf("access[env-a] = %+v, want operator with no extras", a)
	}
	if len(a.Sources) != 2 || a.Sources[0].Kind != "team" || a.Sources[0].TeamName != "ops" || a.Sources[0].TeamID != team || a.Sources[1].Kind != "direct" {
		t.Fatalf("sources = %+v, want team ops then direct", a.Sources)
	}
	if !strings.Contains(raw, `"extras":[]`) || !strings.Contains(raw, `"administrators":[]`) {
		t.Fatalf("body = %s, want empty arrays, not null", raw)
	}
}

func TestMeListsTheActiveInstanceAdminsOnlyForAUserWithNoEnvironmentAccess(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.addInstanceAdmin(t, "zed")
	f.addInstanceAdmin(t, "gone")
	f.addInstanceAdmin(t, "off")
	f.addUser(t, "nobody", false)
	f.addUser(t, "viewer", false)
	f.addEnvRole(t, "viewer", "env-a", "viewer")
	if _, err := f.st.Write.Exec(`UPDATE users SET deleted_at = 1 WHERE id = 'id-gone'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Write.Exec(`UPDATE users SET disabled = 1 WHERE id = 'id-off'`); err != nil {
		t.Fatal(err)
	}

	got, _ := f.getMe(t, "nobody")
	if want := []string{"admin", "zed"}; !slices.Equal(got.Administrators, want) {
		t.Fatalf("administrators = %v, want %v (sorted, without the disabled and the deleted)", got.Administrators, want)
	}
	if len(got.Access) != 0 {
		t.Fatalf("access = %+v, want none", got.Access)
	}
	if got, _ := f.getMe(t, "viewer"); len(got.Administrators) != 0 {
		t.Fatalf("a user with access was told the administrators: %v", got.Administrators)
	}
	if got, _ := f.getMe(t, "zed"); len(got.Administrators) != 0 {
		t.Fatalf("an instance admin was told the administrators: %v", got.Administrators)
	}
}

func TestMeWithoutASessionIs401AndAuditedAsADeniedRead(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	denied := f.audits(t, audit.ActionPermissionDenied)
	if len(denied) != 1 || denied[0].ActorType != "anonymous" || denied[0].Result != "denied" || denied[0].TargetID != "GET /api/me" {
		t.Fatalf("permission.denied entries = %+v", denied)
	}
}

func TestMeWithAGarbageOrForeignCookieIs401(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	for _, v := range []string{"garbage", strings.Repeat("A", 43), strings.Repeat("A", 5000)} {
		if rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: v}); rec.Code != http.StatusUnauthorized {
			t.Errorf("cookie %.12q: %d, want 401", v, rec.Code)
		}
	}
}

func TestAnHTTPSInstanceIgnoresABareSessionCookie(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{PublicURL: "https://tierplan.example"})
	raw, _ := f.signIn(t, "admin", false)
	me := func(name string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
		req.RemoteAddr = authIP + ":40000"
		req.AddCookie(&http.Cookie{Name: name, Value: raw}) //nolint:gosec // a request cookie as a browser sends it
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := me("tierplan_session"); got != http.StatusUnauthorized {
		t.Fatalf("a bare cookie on https: %d, want 401 (WR-01)", got)
	}
	if got := me("__Host-tierplan_session"); got != http.StatusOK {
		t.Fatalf("the __Host- cookie on https: %d, want 200", got)
	}
}

func TestABareSessionCookieIsIgnored(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	raw, _ := f.signIn(t, "admin", false)
	me := func(name string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
		req.RemoteAddr = authIP + ":40000"
		req.AddCookie(&http.Cookie{Name: name, Value: raw}) //nolint:gosec // a request cookie as a browser sends it
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := me("tierplan_session"); got != http.StatusUnauthorized {
		t.Fatalf("a bare cookie with no public URL: %d, want 401 (TLS-11: it is neither issued nor accepted)", got)
	}
	if got := me("__Host-tierplan_session"); got != http.StatusOK {
		t.Fatalf("the __Host- cookie with no public URL: %d, want 200", got)
	}
}

func TestMeSessionSurvivesAServerRestart(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	restarted := f.build(t) // new Authenticator and Login, same database
	rec := f.do(t, restarted, authReq{method: http.MethodGet, path: "/api/me", cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("after a restart: %d, want 200 (D-32: sessions live in SQLite)", rec.Code)
	}
	var got meResp
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.CSRFToken != csrf {
		t.Fatal("the CSRF token changed across a restart")
	}
}

func TestMeSessionEndsAfterTwelveHoursIdleButARememberedOneDoesNot(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	plain, _ := f.signIn(t, "admin", false)
	kept, _ := f.signIn(t, "admin", true)

	f.clk.t = f.clk.t.Add(authIdle + time.Second)
	if rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: plain}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("browser session idle 12h+1s: %d, want 401", rec.Code)
	}
	if rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: kept}); rec.Code != http.StatusOK {
		t.Fatalf("remembered session idle 12h+1s: %d, want 200 (D-31)", rec.Code)
	}
	f.clk.t = f.clk.t.Add(authRemain)
	if rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: kept}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("remembered session past 30 days: %d, want 401", rec.Code)
	}
}

// --- POST /api/auth/logout -------------------------------------------------

func TestLogoutEndsOnlyThisDevicesSessionClearsTheCookieAndIsAudited(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	phone, _ := f.signIn(t, "admin", false)
	laptop, laptopCSRF := f.signIn(t, "admin", true)

	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/logout", cookie: laptop, csrf: laptopCSRF})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	c := sessionCookie(rec)
	if c == nil || c.Value != "" || c.MaxAge >= 0 || !c.HttpOnly {
		t.Fatalf("the cookie was not cleared: %+v", c)
	}
	if got := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: laptop}); got.Code != http.StatusUnauthorized {
		t.Fatalf("the signed-out session: %d, want 401", got.Code)
	}
	if got := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: phone}); got.Code != http.StatusOK {
		t.Fatalf("the other device after logout: %d, want 200 (D-33)", got.Code)
	}
	out := f.audits(t, audit.ActionAuthLogout)
	if len(out) != 1 || out[0].ActorID != "id-admin" || out[0].IP != authIP || out[0].UserAgent != authUA {
		t.Fatalf("auth.logout = %+v", out)
	}
}

func TestLogoutWithoutAValidCSRFTokenIs403AndKeepsTheSession(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	for name, token := range map[string]string{"missing": "", "wrong": "not-the-token", "truncated": csrf[:8]} {
		rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/logout", cookie: cookie, csrf: token})
		if rec.Code != http.StatusForbidden || problemType(t, rec) != "csrf_failed" {
			t.Fatalf("%s token: %d %q, want 403 csrf_failed", name, rec.Code, problemType(t, rec))
		}
	}
	if got := f.call(t, authReq{method: http.MethodGet, path: "/api/me", cookie: cookie}); got.Code != http.StatusOK {
		t.Fatalf("the session after refused logouts: %d, want 200", got.Code)
	}
	denied := f.audits(t, audit.ActionPermissionDenied)
	if len(denied) != 3 || denied[0].Reason != "csrf" || denied[0].ActorID != "id-admin" {
		t.Fatalf("csrf denials = %+v, want 3 audited with reason csrf", denied)
	}
	if len(f.audits(t, audit.ActionAuthLogout)) != 0 {
		t.Fatal("a refused logout was audited as a logout")
	}
}

func TestLogoutAnotherSessionsTokenIsRefused(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	a, _ := f.signIn(t, "admin", false)
	_, bCSRF := f.signIn(t, "admin", false)
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/logout", cookie: a, csrf: bCSRF})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a token from another session: %d, want 403", rec.Code)
	}
}

func TestLogoutWithoutASessionOrWithAnExpiredOneIs401(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	if rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/logout"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session: %d, want 401", rec.Code)
	}
	cookie, csrf := f.signIn(t, "admin", false)
	f.clk.t = f.clk.t.Add(authIdle + time.Minute)
	if rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/logout", cookie: cookie, csrf: csrf}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("an expired session: %d, want 401", rec.Code)
	}
}

func TestMutationFromAnotherOriginIsRefusedBeforeLogin(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{PublicURL: "https://tierplan.example"})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(loginBody("admin", goodPassword, false)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || problemType(t, rec) != "origin_mismatch" {
		t.Fatalf("cross-origin login: %d %q, want 403 origin_mismatch", rec.Code, problemType(t, rec))
	}
	if f.sessionCount(t) != 0 {
		t.Fatal("a cross-origin login created a session")
	}
}

// refusalSource keeps a nil coalescer a nil interface, so the warnings handler
// sees "none" rather than a typed nil.
func refusalSource(c *auth.RefusalCoalescer) interface{ Bursts(time.Time) []auth.Burst } {
	if c == nil {
		return nil
	}
	return c
}

// atOnceWait is the read-back wait of the network routes with a clock that fires at once, so no
// API test waits on the wall clock for the swarm to allocate a network. The attempts are the real
// default; the fake allocates at once unless FakeConfig.SwarmUnallocated says otherwise.
func atOnceWait() dockerx.AllocationWait {
	return dockerx.AllocationWait{After: func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}}
}

// beforeLock is the operation lock with a hook that runs just before an environment's lock is taken.
type beforeLock struct {
	*stackops.Locks
	before func(envID string)
}

func (l beforeLock) TryAcquire(envID string, h stackops.Holder) (func(), stackops.Holder, bool) {
	l.before(envID)
	return l.Locks.TryAcquire(envID, h)
}
