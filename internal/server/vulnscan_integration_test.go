// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The scan service, proved through the server's own wiring (phase 32 SC3 to SC5): a real tunnel hub, a real store, the
// real ingester, service, periodic scheduler and viewer, and fake agents that answer the scan streams from a script. The
// holders of each environment are scripted too, because the engine-side facts (the store kind, the inspect ID, the
// layers) are what the cases turn on. Time is a clock the test moves and every wait is a channel the code under test
// signals, so nothing here sleeps.

var (
	// idT0 is where the scheduler's clock starts.
	idT0 = time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	// idDBBuilt is the build time of the DB the fake agents report scanning with.
	idDBBuilt = time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	// idLayers are the layer diff IDs the fake holders report, so two holders of one image share a hint.
	idLayers = []string{"sha256:" + fmt.Sprintf("%064x", 7001), "sha256:" + fmt.Sprintf("%064x", 7002)}
)

const (
	idPlatform = "linux/amd64"
	// passStep moves the scheduler past every environment's next slot and jitter.
	passStep = 48 * time.Hour
)

// idDigest is the n-th digest of the tests.
func idDigest(n int) string { return fmt.Sprintf("sha256:%064x", n) }

// idFinding is one finding of a fake content.
func idFinding(id, severity string) scanwire.Finding {
	return scanwire.Finding{ID: id, Pkg: "openssl", PkgType: "os", Installed: "3.0.1", Fixed: "3.0.2", Severity: severity}
}

// idCounts counts the findings by severity, as the tunnel recounts a report it receives.
func idCounts(fs []scanwire.Finding) scanwire.Counts {
	var c scanwire.Counts
	for _, f := range fs {
		switch f.Severity {
		case "CRITICAL":
			c.Critical++
		case "HIGH":
			c.High++
		case "MEDIUM":
			c.Medium++
		case "LOW":
			c.Low++
		default:
			c.Unknown++
		}
	}
	return c
}

// worldContent is one piece of image content: the config digest and platform that name it and what a scan of it finds.
type worldContent struct {
	digest, platform string

	mu       sync.Mutex
	findings []scanwire.Finding
}

func (c *worldContent) key() vulnscan.Key {
	return vulnscan.Key{Digest: c.digest, Platform: c.platform}
}

func (c *worldContent) setFindings(fs ...scanwire.Finding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.findings = slices.Clone(fs)
}

func (c *worldContent) current() []scanwire.Finding {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.findings)
}

// scanReq is one scan request an agent received.
type scanReq struct {
	node *fakeNode
	req  scanwire.ScanRequest
}

// fakeNode is one node whose agent is connected to the hub and answers scan streams from the world.
type fakeNode struct {
	name, envID, agentID string
	conn                 *tunneltest.Conn

	mu     sync.Mutex
	images map[string]*worldContent
}

func (n *fakeNode) image(inspectID string) *worldContent {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.images[inspectID]
}

func (n *fakeNode) hold(inspectID string, c *worldContent) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.images == nil {
		n.images = map[string]*worldContent{}
	}
	n.images[inspectID] = c
}

// drop ends the agent's connection to the hub, as a lost network does.
func (n *fakeNode) drop() { _ = n.conn.Mux.Close() }

// scanWorld is what every fake agent answers from: the content each image ID is, and a script that may answer a
// request in place of the honest answer.
type scanWorld struct {
	// dbBuilt is the build time of the DB every report says it matched against.
	dbBuilt time.Time
	// arrived is told of each request as it reaches an agent.
	arrived chan scanReq

	mu    sync.Mutex
	seen  []scanReq
	byKey map[vulnscan.Key]*worldContent
	// script, when set, is asked first; a false answer falls through to the honest one.
	script func(n *fakeNode, req scanwire.ScanRequest) ([]any, bool)
}

func newScanWorld() *scanWorld {
	return &scanWorld{dbBuilt: idDBBuilt, arrived: make(chan scanReq, 512), byKey: map[vulnscan.Key]*worldContent{}}
}

// content makes a piece of content the world knows by its key, so a re-match of it can be answered.
func (w *scanWorld) content(n int, platform string, fs ...scanwire.Finding) *worldContent {
	c := &worldContent{digest: idDigest(n), platform: platform, findings: slices.Clone(fs)}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.byKey[c.key()] = c
	return c
}

func (w *scanWorld) setScript(f func(n *fakeNode, req scanwire.ScanRequest) ([]any, bool)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.script = f
}

// requests are the requests the agents received so far, in the order they arrived.
func (w *scanWorld) requests() []scanReq {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.seen)
}

// answer is the frames an agent writes for one request.
func (w *scanWorld) answer(n *fakeNode, req scanwire.ScanRequest) []any {
	r := scanReq{node: n, req: req}
	w.mu.Lock()
	w.seen = append(w.seen, r)
	script := w.script
	w.mu.Unlock()
	w.arrived <- r
	if script != nil {
		if frames, ok := script(n, req); ok {
			return frames
		}
	}
	return w.honest(n, req)
}

// honest is the answer of an agent that scans what it is asked for: a re-match of a key, or the image it holds under
// the ID it was given.
func (w *scanWorld) honest(n *fakeNode, req scanwire.ScanRequest) []any {
	var c *worldContent
	if req.Mode == scanwire.ModeRematch {
		w.mu.Lock()
		c = w.byKey[vulnscan.Key{Digest: req.ConfigDigest, Platform: req.Platform}]
		w.mu.Unlock()
		if c == nil {
			return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Error: scanwire.ErrScannerError}}
		}
		return w.frames(req, c, false)
	}
	if c = n.image(req.Image); c == nil {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Error: scanwire.ErrImageGone}}
	}
	return w.frames(req, c, true)
}

// report is the report of a scan of c.
func (w *scanWorld) report(c *worldContent, ref string) *scanwire.Report {
	fs := c.current()
	return &scanwire.Report{
		V:          scanwire.ReportVersion,
		Image:      scanwire.ImageInfo{Ref: ref, ConfigDigest: c.digest, Platform: c.platform},
		Scanner:    scanwire.ScannerInfo{Name: "trivy", Version: "0.76.2"},
		DB:         scanwire.DBInfo{Schema: 2, UpdatedAt: w.dbBuilt},
		OS:         &scanwire.OSInfo{Family: "debian", Name: "12.5"},
		Analysable: true,
		Findings:   fs,
		Counts:     idCounts(fs),
	}
}

// frames are the accepted frame, the result and, for a full scan, the inventory that goes after it.
func (w *scanWorld) frames(req scanwire.ScanRequest, c *worldContent, withInventory bool) []any {
	res := scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Report: w.report(c, req.Image)}
	out := []any{scanwire.ScanAccepted{T: scanwire.TypeScanAccepted, JobID: req.JobID}}
	if !withInventory {
		return append(out, res)
	}
	inv := []byte("inventory-of-" + c.digest)
	res.InventorySize = int64(len(inv))
	sum := sha256.Sum256(inv)
	return append(out, res,
		scanwire.ScanInventoryChunk{T: scanwire.TypeScanInventoryChunk, JobID: req.JobID, Seq: 0, Data: inv},
		scanwire.ScanInventoryEnd{T: scanwire.TypeScanInventoryEnd, JobID: req.JobID, Size: int64(len(inv)), SHA256: hex.EncodeToString(sum[:])},
	)
}

// swarmNodeFacts are the facts of a swarm node, so that several agents of one environment are different nodes.
func swarmNodeFacts(name string) *wire.Facts {
	return &wire.Facts{
		EngineID: "ENG:" + name, Hostname: name, EngineReachable: true,
		Swarm: &wire.SwarmFacts{State: "active", NodeID: "node-" + name},
	}
}

// idRig is the scan service over a real hub, store and mirror (scanRig), with fake agents and the periodic scheduler on a
// clock of its own. The service runs on the wall clock and is driven by kicks, and the scheduler waits only on the
// test's clock, so a test moves time without the service's timers noticing.
type idRig struct {
	*scanRig
	world *scanWorld
	// schema is the DB schema the fake agents say they read.
	schema int
	// clk is the scheduler's clock and ended is told of each environment whose pass has ended.
	clk   *stepClock
	ended chan []string

	mu    sync.Mutex
	byEnv map[string][]vulnscan.Holder
}

func newIDRig(t *testing.T) *idRig {
	t.Helper()
	r := &idRig{scanRig: newScanRig(t, nil)}
	r.init()
	return r
}

// init gives the rig its world and points the scheduler at the rig's clock. It is run again for a rebuilt scan service.
func (r *idRig) init() {
	if r.world == nil {
		r.world = newScanWorld()
		r.schema = 2
		r.byEnv = map[string][]vulnscan.Holder{}
	}
	r.attach(r.vs)
}

// attach sets up the scheduler of vs: its clock, its time zone and the seam that tells of a pass that ended.
func (r *idRig) attach(vs *vulnScan) {
	r.clk = newStepClock(idT0)
	r.ended = make(chan []string, 64)
	vs.periodic.Clock = r.clk
	vs.periodic.Loc = time.UTC
	vs.periodic.Ended = func(ids []string) { r.ended <- ids }
}

// restart is a restart of the server's scan service: a new service, scheduler, re-match loop and read model over the same
// store, hub and policy. Whatever the old one held in memory is gone.
func (r *idRig) restart() {
	in := vulnScanInputs{
		Store: r.st, Hub: r.srv.Hub, Holders: r.holders, Jobs: r.jobs, Audit: r.aud, Policy: r.cache,
		Log: slog.New(slog.DiscardHandler),
	}
	if r.vdb != nil {
		in.Mirror = r.vdb.built
	}
	r.vs = buildVulnScan(in)
	r.attach(r.vs)
}

// dial enrols an agent into env that answers scan and DB streams from the world.
func (r *idRig) dial(t *testing.T, env tunneltest.Environment, name string, facts *wire.Facts) *fakeNode {
	t.Helper()
	return r.connect(t, env.ID, name, tunneltest.Agent{Token: env.Token, Facts: facts})
}

// connect dials the agent a, which says it scans, and answers its scan and DB streams from the world.
func (r *idRig) connect(t *testing.T, envID, name string, a tunneltest.Agent) *fakeNode {
	t.Helper()
	// The agent holds a DB, as a real one must to scan: a scan for an agent with none waits for the mirror's first
	// DB (the first-pass wait), and the rig's mirror is empty unless a test fills it. The build is old, so any DB the
	// mirror promotes is newer.
	a.Scan = scanFacts(r.schema)
	a.Scan.DB, a.Scan.DBSchema, a.Scan.DBUpdatedAt = wire.ScanDBPresent, r.schema, "2020-01-01T00:00:00Z"
	c := r.srv.Dial(t, a)
	if c.Welcome == nil {
		t.Fatalf("the agent of %s was refused: %+v (err %v)", name, c.Refuse, c.Err)
	}
	n := &fakeNode{name: name, envID: envID, agentID: c.Identity.AgentID, conn: c}
	c.AnswerScanAndDB(t, func(req scanwire.ScanRequest) []any { return r.world.answer(n, req) }, nil, tunneltest.DBPeer{})
	if _, err := r.srv.Hub.AwaitSession(testsupport.Context(t), n.agentID, func(s *tunnel.Session) bool { return s != nil }); err != nil {
		t.Fatalf("waiting for the session of %s: %v", name, err)
	}
	_ = c.OpenControl(t)
	return n
}

// hold says that n holds the content c under inspectID, on an engine of the given store kind, and lists it among the
// holders of n's environment as the live holder source would.
func (r *idRig) hold(n *fakeNode, c *worldContent, inspectID, storeKind string, layers []string) {
	n.hold(inspectID, c)
	h := vulnscan.Holder{
		EnvID: n.envID, AgentID: n.agentID, NodeID: n.name, Role: "worker", Connected: true, StoreKind: storeKind,
		InspectID: inspectID, Platform: c.platform, Hint: vulnscan.HintOf(c.platform, layers), Used: true,
		Names: []string{"registry.example/app:1"},
	}
	r.mu.Lock()
	r.byEnv[n.envID] = append(r.byEnv[n.envID], h)
	hs := slices.Clone(r.byEnv[n.envID])
	r.mu.Unlock()
	r.holders.set(n.envID, hs...)
}

// runLoop runs f until the returned stop is called or the test ends, and waits for it to return.
func (r *idRig) runLoop(t *testing.T, what string, f func(ctx context.Context)) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f(ctx)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			testsupport.Await(t, "the "+what+" to stop", done)
		})
	}
	t.Cleanup(stop)
	return stop
}

// startService runs the scan service's dispatcher.
func (r *idRig) startService(t *testing.T) (stop func()) {
	t.Helper()
	return r.runLoop(t, "scan service", r.vs.service.Run)
}

// startPeriodic runs the scheduler on the rig's clock.
func (r *idRig) startPeriodic(t *testing.T) (stop func()) {
	t.Helper()
	return r.runLoop(t, "scan scheduler", r.vs.periodic.Run)
}

// pass moves the scheduler's clock past every slot and waits until want environments have each ended a pass. The
// scheduler runs two passes at once; the rest start on a later tick, which the loop supplies.
func (r *idRig) pass(t *testing.T, want int) {
	t.Helper()
	r.clk.Tick(t, passStep)
	for got := 0; got < want; {
		testsupport.Await(t, "a scan pass to end", r.ended)
		got++
		if got < want && got%vulnscan.MaxConcurrentPasses == 0 {
			r.clk.Tick(t, vulnscan.DefaultPeriodicTick)
		}
	}
}

// view reads the images of one environment as the API's read model gives them.
func (r *idRig) view(t *testing.T, envID string) []vulnscan.ImageState {
	t.Helper()
	states, err := r.vs.viewer.View(testsupport.Context(t), envID)
	if err != nil {
		t.Fatalf("read the images of %s: %v", envID, err)
	}
	return states
}

// only reads the one image of an environment.
func (r *idRig) only(t *testing.T, envID string) vulnscan.ImageState {
	t.Helper()
	states := r.view(t, envID)
	if len(states) != 1 {
		t.Fatalf("the environment lists %d images, want 1: %+v", len(states), states)
	}
	return states[0]
}

// count is the first column of a query over the store, as a number.
func (r *idRig) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	return countRows(t, r.st, query, args...)
}

func countRows(t *testing.T, st *store.Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.Read.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// setShare turns share_results of one environment on or off, as the API would.
func (r *idRig) setShare(t *testing.T, envID string, share bool) {
	t.Helper()
	ctx := testsupport.Context(t)
	cur, version, err := r.policy.Env(ctx, envID)
	if err != nil {
		t.Fatal(err)
	}
	cur.ShareResults = &share
	if _, err := r.policy.SetEnv(ctx, r.st.Q, envID, cur, version, "tester", time.Now()); err != nil {
		t.Fatalf("save the policy of %s: %v", envID, err)
	}
	r.vs.changed(ctx)
}

// sameImage fails the test unless both entries show one scan: the same counts, the same source, the same time.
func sameImage(t *testing.T, a, b vulnscan.ImageState) {
	t.Helper()
	if a.State != vulnscan.ImageScanned || b.State != vulnscan.ImageScanned {
		t.Fatalf("the images read %q and %q, want both scanned: %+v and %+v", a.State, b.State, a, b)
	}
	if a.Counts != b.Counts || a.Source != b.Source || !a.ScannedAt.Equal(b.ScannedAt) || a.Scope != b.Scope {
		t.Errorf("the two environments read different results: %+v and %+v", a, b)
	}
}

// requestsAt are the nodes the requests reached, in order.
func requestsAt(reqs []scanReq) []string {
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, r.node.name)
	}
	return out
}

// SC3 (D-04, D-04a, D-05, D-06): identical content is exported once install-wide and every holder reads the result.
func TestScanIdentity(t *testing.T) {
	// once: one image on four swarm nodes of one environment and on a standalone host of another is exported once.
	// With the classic store each holder's inspect ID is the config digest, which is the key. With the containerd store
	// the four nodes pulled one reference and share an inspect ID, so the first report's alias covers the rest.
	for _, storeKind := range []string{dockerx.StoreKindClassic, dockerx.StoreKindContainerd} {
		t.Run("once/"+storeKind, func(t *testing.T) {
			rig := newIDRig(t)
			swarm, standalone := rig.srv.NewEnvironment(t, "Swarm"), rig.srv.NewEnvironment(t, "Standalone")
			c := rig.world.content(1, idPlatform, idFinding("CVE-2026-0001", "HIGH"), idFinding("CVE-2026-0002", "LOW"))
			inspectID := c.digest
			if storeKind == dockerx.StoreKindContainerd {
				inspectID = idDigest(900)
			}
			for i := 1; i <= 4; i++ {
				name := fmt.Sprintf("swarm-%d", i)
				rig.hold(rig.dial(t, swarm, name, swarmNodeFacts(name)), c, inspectID, storeKind, idLayers)
			}
			rig.hold(rig.dial(t, standalone, "standalone-1", nil), c, inspectID, storeKind, idLayers)
			rig.startService(t)
			rig.startPeriodic(t)

			// One pass after the other: an agent that answers at once could finish the first environment's scan inside
			// the gap between the second's read of the store and its submit, which a real export, taking seconds, cannot.
			rig.setEnvScan(t, swarm.ID, true)
			rig.pass(t, 1)
			rig.setEnvScan(t, standalone.ID, true)
			rig.pass(t, 2)

			if reqs := rig.world.requests(); len(reqs) != 1 {
				t.Fatalf("%d requests reached the agents (%v), want one export for the five holders", len(reqs), requestsAt(reqs))
			}
			a, b := rig.only(t, swarm.ID), rig.only(t, standalone.ID)
			sameImage(t, a, b)
			if want := (vulnscan.Counts{High: 1, Low: 1}); a.Counts != want {
				t.Errorf("counts = %+v, want %+v", a.Counts, want)
			}
			if a.Nodes != 4 || b.Nodes != 1 {
				t.Errorf("the entries cover %d and %d nodes, want 4 and 1: every holder reads the one result", a.Nodes, b.Nodes)
			}
			if a.Key == nil || b.Key == nil || *a.Key != c.key() || *b.Key != c.key() {
				t.Errorf("the keys are %v and %v, want %v", a.Key, b.Key, c.key())
			}
			if n := rig.count(t, `SELECT count(*) FROM vuln_results WHERE status = 'scanned'`); n != 1 {
				t.Errorf("%d results are stored, want 1", n)
			}
		})
	}

	// platforms: one multi-arch image held as amd64 on one node and arm64 on another is two contents, so it is scanned
	// once per platform and stored under two keys.
	t.Run("platforms", func(t *testing.T) {
		rig := newIDRig(t)
		env := rig.srv.NewEnvironment(t, "Production")
		rig.setEnvScan(t, env.ID, true)
		amd := rig.world.content(10, "linux/amd64", idFinding("CVE-2026-0010", "HIGH"))
		arm := rig.world.content(11, "linux/arm64", idFinding("CVE-2026-0011", "LOW"), idFinding("CVE-2026-0012", "LOW"))
		index := idDigest(901) // the one ID the containerd store lists for the multi-arch image
		rig.hold(rig.dial(t, env, "amd-1", swarmNodeFacts("amd-1")), amd, index, dockerx.StoreKindContainerd, idLayers)
		rig.hold(rig.dial(t, env, "arm-1", swarmNodeFacts("arm-1")), arm, index, dockerx.StoreKindContainerd, []string{idDigest(7003)})
		rig.startService(t)
		rig.startPeriodic(t)

		rig.pass(t, 1)

		reqs := rig.world.requests()
		if len(reqs) != 2 {
			t.Fatalf("%d requests reached the agents (%v), want one for each platform", len(reqs), requestsAt(reqs))
		}
		platforms := []string{reqs[0].req.Platform, reqs[1].req.Platform}
		slices.Sort(platforms)
		if want := []string{"linux/amd64", "linux/arm64"}; !slices.Equal(platforms, want) {
			t.Errorf("the requests were for %v, want %v", platforms, want)
		}
		if n := rig.count(t, `SELECT count(*) FROM vuln_results WHERE status = 'scanned'`); n != 2 {
			t.Errorf("%d results are stored, want one for each platform", n)
		}
		states := rig.view(t, env.ID)
		if len(states) != 2 {
			t.Fatalf("the environment lists %d images, want 2: %+v", len(states), states)
		}
		for _, s := range states {
			want := amd
			if s.Platform == "linux/arm64" {
				want = arm
			}
			if s.State != vulnscan.ImageScanned || s.Key == nil || *s.Key != want.key() {
				t.Errorf("the %s image reads %+v, want scanned as %v", s.Platform, s, want.key())
			}
		}
	})

	// alias: what an engine calls an image is learned only from a report that matched, and only in the scope the
	// result is stored in.
	t.Run("alias", func(t *testing.T) {
		ctx := testsupport.Context
		inspectID := idDigest(902)

		t.Run("containerd first", func(t *testing.T) {
			rig := newIDRig(t)
			b, a := rig.srv.NewEnvironment(t, "Containerd"), rig.srv.NewEnvironment(t, "Classic")
			c := rig.world.content(20, idPlatform, idFinding("CVE-2026-0020", "HIGH"))
			nodeB := rig.dial(t, b, "containerd-1", nil)
			rig.hold(nodeB, c, inspectID, dockerx.StoreKindContainerd, idLayers)
			rig.hold(rig.dial(t, a, "classic-1", nil), c, c.digest, dockerx.StoreKindClassic, idLayers)
			rig.startService(t)
			rig.startPeriodic(t)

			rig.setEnvScan(t, b.ID, true)
			rig.pass(t, 1)
			if reqs := rig.world.requests(); len(reqs) != 1 || reqs[0].node != nodeB {
				t.Fatalf("requests = %v, want one, to the containerd holder", requestsAt(reqs))
			}
			if _, ok, err := rig.vs.store.ResolveAlias(ctx(t), b.ID, inspectID, idPlatform); err != nil || !ok {
				t.Fatalf("the report taught no alias for the containerd holder: %v, %v", ok, err)
			}

			// The classic holder's inspect ID is the config digest, so it finds the result with no request.
			rig.setEnvScan(t, a.ID, true)
			rig.pass(t, 2)
			if reqs := rig.world.requests(); len(reqs) != 1 {
				t.Fatalf("%d requests in all (%v), want the classic holder to read the stored result with none", len(reqs), requestsAt(reqs))
			}
			sameImage(t, rig.only(t, a.ID), rig.only(t, b.ID))
		})

		t.Run("classic first", func(t *testing.T) {
			rig := newIDRig(t)
			a, b, third := rig.srv.NewEnvironment(t, "Classic"), rig.srv.NewEnvironment(t, "Containerd"), rig.srv.NewEnvironment(t, "Another")
			c := rig.world.content(21, idPlatform, idFinding("CVE-2026-0021", "HIGH"))
			nodeA := rig.dial(t, a, "classic-1", nil)
			rig.hold(nodeA, c, c.digest, dockerx.StoreKindClassic, idLayers)
			nodeB := rig.dial(t, b, "containerd-1", nil)
			rig.hold(nodeB, c, inspectID, dockerx.StoreKindContainerd, idLayers)
			nodeC := rig.dial(t, third, "containerd-2", nil)
			rig.hold(nodeC, c, inspectID, dockerx.StoreKindContainerd, idLayers)
			rig.startService(t)
			rig.startPeriodic(t)

			rig.setEnvScan(t, a.ID, true)
			rig.pass(t, 1)
			if reqs := rig.world.requests(); len(reqs) != 1 || reqs[0].node != nodeA {
				t.Fatalf("requests = %v, want one, to the classic holder", requestsAt(reqs))
			}
			if _, ok, _ := rig.vs.store.ResolveAlias(ctx(t), b.ID, inspectID, idPlatform); ok {
				t.Fatal("an alias for the containerd inspect ID exists before any report of that holder")
			}

			// Its alias is learned only from its own report: one export of its own, and one stored row for the key.
			rig.setEnvScan(t, b.ID, true)
			rig.pass(t, 2)
			if reqs := rig.world.requests(); len(reqs) != 2 || reqs[1].node != nodeB {
				t.Fatalf("requests = %v, want the classic holder's and then one to the containerd holder", requestsAt(reqs))
			}
			if n := rig.count(t, `SELECT count(*) FROM vuln_results WHERE digest = ? AND platform = ? AND scope = 'shared'`, c.digest, c.platform); n != 1 {
				t.Errorf("the store holds %d shared rows for the key, want 1", n)
			}
			if _, ok, _ := rig.vs.store.ResolveAlias(ctx(t), b.ID, inspectID, idPlatform); !ok {
				t.Fatal("the containerd holder's own report taught no alias")
			}

			// A further holder with that inspect ID reads the result through the alias, with no request.
			rig.setEnvScan(t, third.ID, true)
			rig.pass(t, 3)
			if reqs := rig.world.requests(); len(reqs) != 2 {
				t.Fatalf("%d requests in all (%v), want the third environment to read through the alias with none", len(reqs), requestsAt(reqs))
			}
			sameImage(t, rig.only(t, third.ID), rig.only(t, a.ID))
		})

		t.Run("not sharing", func(t *testing.T) {
			rig := newIDRig(t)
			private, other := rig.srv.NewEnvironment(t, "Private"), rig.srv.NewEnvironment(t, "Other")
			c := rig.world.content(22, idPlatform, idFinding("CVE-2026-0022", "HIGH"))
			nodeP := rig.dial(t, private, "private-1", nil)
			rig.hold(nodeP, c, inspectID, dockerx.StoreKindContainerd, idLayers)
			nodeO := rig.dial(t, other, "other-1", nil)
			rig.hold(nodeO, c, inspectID, dockerx.StoreKindContainerd, idLayers)
			rig.startService(t)
			rig.startPeriodic(t)

			rig.setShare(t, private.ID, false)
			rig.setEnvScan(t, private.ID, true)
			rig.pass(t, 1)
			if n := rig.count(t, `SELECT count(*) FROM vuln_results WHERE scope = ?`, private.ID); n != 1 {
				t.Fatalf("%d results are stored in the environment's own scope, want 1", n)
			}
			if n := rig.count(t, `SELECT count(*) FROM vuln_results WHERE scope = 'shared'`); n != 0 {
				t.Errorf("%d results are stored in the shared scope, want none from an environment that does not share", n)
			}
			if _, ok, _ := rig.vs.store.ResolveAlias(ctx(t), private.ID, inspectID, idPlatform); !ok {
				t.Error("the environment's own alias was not stored")
			}
			if _, ok, _ := rig.vs.store.ResolveAlias(ctx(t), other.ID, inspectID, idPlatform); ok {
				t.Fatal("another environment sees the alias of an environment that does not share")
			}

			// The other environment is planned for an export of its own.
			rig.setEnvScan(t, other.ID, true)
			rig.pass(t, 2)
			reqs := rig.world.requests()
			if len(reqs) != 2 || reqs[0].node != nodeP || reqs[1].node != nodeO {
				t.Fatalf("requests = %v, want one for each environment", requestsAt(reqs))
			}
			if n := rig.count(t, `SELECT count(*) FROM vuln_results WHERE scope = 'shared'`); n != 1 {
				t.Errorf("%d results are stored in the shared scope, want the other environment's one", n)
			}
		})
	})

	// samelayers: two images with identical layers and platform but different config are two keys: one hint, two
	// requests one after the other, two stored results, and each holder reads its own.
	t.Run("samelayers", func(t *testing.T) {
		rig := newIDRig(t)
		env := rig.srv.NewEnvironment(t, "Production")
		rig.setEnvScan(t, env.ID, true)
		one := rig.world.content(30, idPlatform, idFinding("CVE-2026-0030", "HIGH"))
		two := rig.world.content(31, idPlatform, idFinding("CVE-2026-0031", "CRITICAL"), idFinding("CVE-2026-0032", "LOW"))
		rig.hold(rig.dial(t, env, "node-1", swarmNodeFacts("node-1")), one, idDigest(910), dockerx.StoreKindContainerd, idLayers)
		rig.hold(rig.dial(t, env, "node-2", swarmNodeFacts("node-2")), two, idDigest(911), dockerx.StoreKindContainerd, idLayers)
		// Each request is told how many aliases the store holds when it arrives: the second starts only after the
		// first was stored.
		var mu sync.Mutex
		var aliases []int
		rig.world.setScript(func(*fakeNode, scanwire.ScanRequest) ([]any, bool) {
			n := rig.count(t, `SELECT count(*) FROM vuln_aliases`)
			mu.Lock()
			defer mu.Unlock()
			aliases = append(aliases, n)
			return nil, false
		})
		rig.startService(t)
		rig.startPeriodic(t)

		rig.pass(t, 1)

		reqs := rig.world.requests()
		if len(reqs) != 2 || reqs[0].req.Image == reqs[1].req.Image {
			t.Fatalf("requests = %v, want two, for the two images", requestsAt(reqs))
		}
		mu.Lock()
		got := slices.Clone(aliases)
		mu.Unlock()
		if !slices.Equal(got, []int{0, 1}) {
			t.Errorf("the store held %v aliases as the two requests arrived, want [0 1]: one after the other", got)
		}
		if n := rig.count(t, `SELECT count(*) FROM vuln_results WHERE status = 'scanned'`); n != 2 {
			t.Errorf("%d results are stored, want two keys", n)
		}
		states := rig.view(t, env.ID)
		if len(states) != 2 {
			t.Fatalf("the environment lists %d images, want 2: %+v", len(states), states)
		}
		for _, s := range states {
			want, counts := one, vulnscan.Counts{High: 1}
			if s.Key != nil && *s.Key == two.key() {
				want, counts = two, vulnscan.Counts{Critical: 1, Low: 1}
			}
			if s.State != vulnscan.ImageScanned || s.Key == nil || *s.Key != want.key() || s.Counts != counts {
				t.Errorf("an image reads %+v, want scanned as %v with %+v: no holder reads the other's result", s, want.key(), counts)
			}
		}
	})

	// late: a holder on a fifth node that joins after the scan reads the stored result and causes no export.
	t.Run("late", func(t *testing.T) {
		rig := newIDRig(t)
		env := rig.srv.NewEnvironment(t, "Production")
		rig.setEnvScan(t, env.ID, true)
		c := rig.world.content(40, idPlatform, idFinding("CVE-2026-0040", "HIGH"))
		inspectID := idDigest(920)
		for i := 1; i <= 4; i++ {
			name := fmt.Sprintf("node-%d", i)
			rig.hold(rig.dial(t, env, name, swarmNodeFacts(name)), c, inspectID, dockerx.StoreKindContainerd, idLayers)
		}
		rig.startService(t)
		rig.startPeriodic(t)
		rig.pass(t, 1)
		if reqs := rig.world.requests(); len(reqs) != 1 {
			t.Fatalf("%d requests reached the agents (%v), want one", len(reqs), requestsAt(reqs))
		}

		rig.hold(rig.dial(t, env, "node-5", swarmNodeFacts("node-5")), c, inspectID, dockerx.StoreKindContainerd, idLayers)
		rig.pass(t, 1)

		if reqs := rig.world.requests(); len(reqs) != 1 {
			t.Fatalf("%d requests in all (%v), want the fifth node to cause none", len(reqs), requestsAt(reqs))
		}
		s := rig.only(t, env.ID)
		if s.State != vulnscan.ImageScanned || s.Nodes != 5 || s.Counts != (vulnscan.Counts{High: 1}) {
			t.Errorf("the image reads %+v, want scanned on 5 nodes", s)
		}
	})
}

// submit asks the scan service for a full scan of k for env, as an on-demand scan would, and tells out of its outcome.
func (r *idRig) submit(envID string, k vulnscan.Key, out chan<- vulnscan.Outcome) {
	r.vs.service.Submit(vulnscan.Request{
		Target: vulnscan.Target{Key: &k}, Scope: vulnscan.ScopeShared, EnvID: envID, Priority: vulnscan.PriorityOnDemand, Mode: vulnscan.ModeScan,
		Waiter: vulnscan.Waiter{EnvID: envID, Notify: func(e vulnscan.Event) {
			if e.Kind == vulnscan.EventOutcome {
				out <- e.Outcome
			}
		}},
	})
}

// awaitDBCurrent waits until the hub's view of the node's DB is the one the mirror offered.
func (r *idRig) awaitDBCurrent(t *testing.T, n *fakeNode) {
	t.Helper()
	s, err := r.srv.Hub.AwaitSession(testsupport.Context(t), n.agentID, func(s *tunnel.Session) bool { return s != nil })
	if err != nil {
		t.Fatal(err)
	}
	if a, err := s.AwaitDB(testsupport.Context(t), func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent }); err != nil {
		t.Fatalf("the DB view of %s never became current (last %+v): %v", n.name, a, err)
	}
}

// refusals are the details of the audit rows that say a report was refused, oldest first.
func (r *idRig) refusals(t *testing.T) []map[string]string {
	t.Helper()
	rows, err := r.st.Read.Query(`SELECT details FROM audit_log WHERE action = ? ORDER BY seq`, audit.ActionVulnReportRefused)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []map[string]string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		d := map[string]string{}
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatalf("the details of a refusal are not a JSON object of strings: %v: %s", err, raw)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// seedResult stores a scanned result of c as n produced it, with an inventory and matched against a DB built at dbBuilt.
func (r *idRig) seedResult(t *testing.T, c *worldContent, n *fakeNode, dbBuilt time.Time) {
	t.Helper()
	inv := []byte("inventory-of-" + c.digest)
	sum := sha256.Sum256(inv)
	err := r.vs.store.Save(testsupport.Context(t), vulnscan.SaveInput{
		Key: c.key(), Scope: vulnscan.ScopeShared, Via: vulnscan.ViaScan, DBSchema: r.schema, DBBuiltAt: dbBuilt, ScannedAt: idT0.Add(-48 * time.Hour),
		Source: vulnscan.Source{EnvID: n.envID, AgentID: n.agentID, NodeID: n.name, ScannerName: "trivy", ScannerVersion: "0.76.2"},
		Report: r.world.report(c, "registry.example/app:1"), Inventory: inv, InventorySHA: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		t.Fatalf("seed the result of %v: %v", c.key(), err)
	}
}

// SC4 (D-09, D-10, D-10a): a promoted DB gives the stored results of several environments a re-evaluation of their
// inventories, spread over the window in the round-robin order of the environments, with no export and no full scan.
func TestRematch(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	rig := newIDRig(t)
	rig.schema = blob.Schema
	rig.world.dbBuilt = blob.UpdatedAt
	rig.reg.SetTag("aquasecurity/trivy-db", strconv.Itoa(blob.Schema), registrytest.Artifact(vulndb.ArtifactMediaType, blob.Bytes))
	envA, envB := rig.srv.NewEnvironment(t, "Production"), rig.srv.NewEnvironment(t, "Staging")
	rig.setEnvScan(t, envA.ID, true)
	rig.setEnvScan(t, envB.ID, true)
	rig.vs.wire(vulnScanWiring{Mirror: rig.vdb.mirror})

	nodeA, nodeB := rig.dial(t, envA, "a-1", swarmNodeFacts("a-1")), rig.dial(t, envB, "b-1", nil)
	var contents []*worldContent
	for i, n := range []*fakeNode{nodeA, nodeB, nodeA, nodeB} {
		c := rig.world.content(100+i, idPlatform, idFinding(fmt.Sprintf("CVE-OLD-%d", i), "HIGH"))
		rig.hold(n, c, c.digest, dockerx.StoreKindClassic, idLayers)
		// Each environment produced two results, matched against a DB older than the one that is about to be promoted.
		rig.seedResult(t, c, n, blob.UpdatedAt.Add(-6*time.Hour))
		// With the newer DB the agent finds one more.
		c.setFindings(idFinding(fmt.Sprintf("CVE-OLD-%d", i), "HIGH"), idFinding(fmt.Sprintf("CVE-NEW-%d", i), "HIGH"))
		contents = append(contents, c)
	}
	for _, env := range []string{envA.ID, envB.ID} {
		for _, s := range rig.view(t, env) {
			if s.State != vulnscan.ImageScanned || s.Counts != (vulnscan.Counts{High: 1}) || s.Via != vulnscan.ImageViaFull {
				t.Fatalf("before the promotion an image reads %+v, want the stored scan with one finding", s)
			}
		}
	}
	rig.startService(t)

	// The promotion offers the agents the DB, and wakes the re-match loop, which is not running yet: it learns of the
	// promotion when it starts, after both agents have the new DB.
	ended := make(chan []vulndb.Outcome, 4)
	rig.vdb.sched.Ended = func(o []vulndb.Outcome) { ended <- o }
	if running, err := rig.vdb.sched.RefreshNow(testsupport.Context(t)); err != nil || running {
		t.Fatalf("RefreshNow = %v, %v, want a round started", running, err)
	}
	if o := testsupport.Await(t, "the refresh round to end", ended); len(o) != 1 || o[0].State != vulndb.OutcomePromoted {
		t.Fatalf("the round's outcomes = %+v, want the fixture promoted", o)
	}
	rig.awaitDBCurrent(t, nodeA)
	rig.awaitDBCurrent(t, nodeB)
	if n := len(rig.world.requests()); n != 0 {
		t.Fatalf("%d requests reached the agents before any re-match was due, want none", n)
	}

	clk := newStepClock(idT0)
	rm := rig.vs.rematch
	rm.Clock, rm.Rand = clk, func(int64) int64 { return 0 }
	idle := make(chan struct{}, 8)
	rm.Ended = func() { idle <- struct{}{} }
	rig.runLoop(t, "re-match loop", rm.Run)

	// The results of the two environments are taken in turn, each at its slot of the hour.
	order := []string{envA.ID, envB.ID}
	slices.Sort(order)
	want := []string{order[0], order[1], order[0], order[1]}
	for i, env := range want {
		if i > 0 {
			clk.Tick(t, vulnscan.DefaultRematchWindow/4)
		}
		got := testsupport.Await(t, fmt.Sprintf("re-match request %d", i), rig.world.arrived)
		if got.req.Mode != scanwire.ModeRematch || got.req.Image != "" {
			t.Fatalf("request %d = %+v, want a re-match with no image to export", i, got.req)
		}
		if got.node.envID != env {
			t.Errorf("request %d reached environment %s, want %s: the environments take turns", i, got.node.envID, env)
		}
		if n := len(rig.world.requests()); n != i+1 {
			t.Errorf("%d requests have arrived after slot %d, want %d: none before its slot", n, i, i+1)
		}
	}
	testsupport.Await(t, "the re-match loop to go idle", idle)

	// Every request was a re-match of a different key, carried the stored inventory, and nothing was exported.
	seen := map[string]bool{}
	for _, r := range rig.world.requests() {
		if r.req.Mode != scanwire.ModeRematch {
			t.Errorf("the agents saw a request that is not a re-match: %+v", r.req)
		}
		seen[r.req.ConfigDigest] = true
	}
	if len(seen) != len(contents) {
		t.Errorf("the re-matches were for %d keys, want %d", len(seen), len(contents))
	}
	if chunks := nodeA.conn.ScanInventoryChunks.Load() + nodeB.conn.ScanInventoryChunks.Load(); int(chunks) != len(contents) {
		t.Errorf("the agents received %d inventory chunks, want one for each re-match", chunks)
	}
	for _, env := range []string{envA.ID, envB.ID} {
		for _, s := range rig.view(t, env) {
			if s.State != vulnscan.ImageScanned || s.Via != vulnscan.ImageViaRematch || s.Counts != (vulnscan.Counts{High: 2}) || !s.DBBuiltAt.Equal(vulnscan.BuildTime(blob.UpdatedAt)) {
				t.Errorf("after the re-match an image reads %+v, want via rematch on the new DB build with the new finding", s)
			}
		}
	}
	_, findings, ok, err := rig.vs.viewer.Detail(testsupport.Context(t), envA.ID, contents[0].key())
	if err != nil || !ok {
		t.Fatalf("Detail = %v, %v", ok, err)
	}
	var ids []string
	for _, f := range findings {
		ids = append(ids, f.ID)
	}
	slices.Sort(ids)
	if wantIDs := []string{"CVE-NEW-0", "CVE-OLD-0"}; !slices.Equal(ids, wantIDs) {
		t.Errorf("the findings are %v, want the new CVE beside the old one: %v", ids, wantIDs)
	}
}

// SC5 (D-14, D-15, D-02): a restart leaves nothing scanning, an agent that drops mid-scan has its item retried or ended
// agent_gone, and a report for content that was not asked for, or past its cap, is refused and audited.
func TestScanRestart(t *testing.T) {
	// restart: with a scan held open on the agent the service is stopped and built again over the same store.
	t.Run("restart", func(t *testing.T) {
		rig := newIDRig(t)
		env := rig.srv.NewEnvironment(t, "Production")
		rig.setEnvScan(t, env.ID, true)
		c := rig.world.content(200, idPlatform, idFinding("CVE-2026-0200", "HIGH"))
		rig.hold(rig.dial(t, env, "node-1", nil), c, c.digest, dockerx.StoreKindClassic, idLayers)
		held := make(chan struct{})
		var first atomic.Bool
		rig.world.setScript(func(*fakeNode, scanwire.ScanRequest) ([]any, bool) {
			if first.CompareAndSwap(false, true) {
				return []any{tunneltest.Wait(held)}, true
			}
			return nil, false
		})
		stop := rig.startService(t)
		outcomes := make(chan vulnscan.Outcome, 2)
		rig.submit(env.ID, c.key(), outcomes)
		testsupport.Await(t, "the scan to reach the agent", rig.world.arrived)
		if s := rig.only(t, env.ID); s.State != vulnscan.ImageScanning {
			t.Fatalf("with the scan open the image reads %q, want scanning", s.State)
		}

		stop()
		if o := testsupport.Await(t, "the waiter of the stopped scan to be told", outcomes); o.State != vulnscan.StateCancelled {
			t.Errorf("the scan that was open ended %+v, want cancelled", o)
		}
		rig.restart()
		close(held)
		s := rig.only(t, env.ID)
		if s.State != vulnscan.ImageNotScanned {
			t.Fatalf("after the restart the image reads %q, want not_scanned: nothing reads scanning", s.State)
		}
		if n := rig.count(t, `SELECT count(*) FROM vuln_results`); n != 0 {
			t.Fatalf("%d results are stored after the stopped scan, want none", n)
		}

		// The next pass scans it.
		rig.startService(t)
		rig.startPeriodic(t)
		rig.pass(t, 1)
		if s := rig.only(t, env.ID); s.State != vulnscan.ImageScanned || s.Counts != (vulnscan.Counts{High: 1}) {
			t.Errorf("after the next pass the image reads %+v, want scanned", s)
		}
		if reqs := rig.world.requests(); len(reqs) != 2 {
			t.Errorf("%d requests reached the agent (%v), want the held one and the one of the next pass", len(reqs), requestsAt(reqs))
		}
	})

	// drop: the connection of the agent that was asked is closed mid-scan.
	t.Run("drop", func(t *testing.T) {
		t.Run("another holder", func(t *testing.T) {
			rig := newIDRig(t)
			env := rig.srv.NewEnvironment(t, "Production")
			rig.setEnvScan(t, env.ID, true)
			c := rig.world.content(210, idPlatform, idFinding("CVE-2026-0210", "HIGH"))
			one, two := rig.dial(t, env, "node-1", swarmNodeFacts("node-1")), rig.dial(t, env, "node-2", swarmNodeFacts("node-2"))
			rig.hold(one, c, c.digest, dockerx.StoreKindClassic, idLayers)
			rig.hold(two, c, c.digest, dockerx.StoreKindClassic, idLayers)
			var first atomic.Bool
			rig.world.setScript(func(n *fakeNode, _ scanwire.ScanRequest) ([]any, bool) {
				if first.CompareAndSwap(false, true) {
					n.drop()
					return nil, true
				}
				return nil, false
			})
			rig.startService(t)
			outcomes := make(chan vulnscan.Outcome, 2)
			rig.submit(env.ID, c.key(), outcomes)

			o := testsupport.Await(t, "the item to end", outcomes)
			if o.State != vulnscan.StateScanned || !o.Stored {
				t.Fatalf("the item ended %+v, want a stored scan on the other holder", o)
			}
			reqs := rig.world.requests()
			if len(reqs) != 2 || reqs[0].node == reqs[1].node {
				t.Fatalf("requests = %v, want the dropped holder and then the other", requestsAt(reqs))
			}
			s := rig.only(t, env.ID)
			if s.State != vulnscan.ImageScanned || s.Source.AgentID != reqs[1].node.agentID {
				t.Errorf("the image reads %+v, want scanned by %s", s, reqs[1].node.agentID)
			}
		})

		t.Run("every holder drops", func(t *testing.T) {
			rig := newIDRig(t)
			env := rig.srv.NewEnvironment(t, "Production")
			rig.setEnvScan(t, env.ID, true)
			c := rig.world.content(211, idPlatform, idFinding("CVE-2026-0211", "HIGH"))
			one, two := rig.dial(t, env, "node-1", swarmNodeFacts("node-1")), rig.dial(t, env, "node-2", swarmNodeFacts("node-2"))
			rig.hold(one, c, c.digest, dockerx.StoreKindClassic, idLayers)
			rig.hold(two, c, c.digest, dockerx.StoreKindClassic, idLayers)
			rig.world.setScript(func(n *fakeNode, _ scanwire.ScanRequest) ([]any, bool) {
				n.drop()
				return nil, true
			})
			rig.startService(t)
			outcomes := make(chan vulnscan.Outcome, 2)
			rig.submit(env.ID, c.key(), outcomes)

			o := testsupport.Await(t, "the item to end", outcomes)
			if o.State != vulnscan.StateFailed || o.Code != vulnscan.CodeAgentGone || o.Stored {
				t.Fatalf("the item ended %+v, want failed agent_gone", o)
			}
			if reqs := rig.world.requests(); len(reqs) != 2 || reqs[0].node == reqs[1].node {
				t.Fatalf("requests = %v, want one try on each holder", requestsAt(reqs))
			}
			res, ok, err := rig.vs.store.ResultFor(testsupport.Context(t), c.key(), vulnscan.ScopeShared)
			if err != nil || !ok || res.Status != vulnscan.StatusFailed || res.LastError != vulnscan.CodeAgentGone || res.Attempts != 2 || res.NextAttemptAt.IsZero() {
				t.Fatalf("header = %+v, %v, %v; want failed, agent_gone, two attempts and a next attempt", res, ok, err)
			}
			if s := rig.only(t, env.ID); s.State != vulnscan.ImageFailed || s.Code != vulnscan.CodeAgentGone || s.NextRetry.IsZero() {
				t.Errorf("the image reads %+v, want failed agent_gone with a next try", s)
			}
		})

		t.Run("no other holder", func(t *testing.T) {
			rig := newIDRig(t)
			env := rig.srv.NewEnvironment(t, "Production")
			rig.setEnvScan(t, env.ID, true)
			c := rig.world.content(212, idPlatform, idFinding("CVE-2026-0212", "HIGH"))
			rig.hold(rig.dial(t, env, "node-1", nil), c, c.digest, dockerx.StoreKindClassic, idLayers)
			rig.world.setScript(func(n *fakeNode, _ scanwire.ScanRequest) ([]any, bool) {
				n.drop()
				return nil, true
			})
			rig.startService(t)
			outcomes := make(chan vulnscan.Outcome, 2)
			rig.submit(env.ID, c.key(), outcomes)

			o := testsupport.Await(t, "the item to end", outcomes)
			t.Logf("a lone holder that drops ends the item as %+v", o)
			if o.State == vulnscan.StateScanned || o.Stored {
				t.Fatalf("the item ended %+v, want nothing stored", o)
			}
			if s := rig.only(t, env.ID); s.State == vulnscan.ImageScanning || s.State == vulnscan.ImageScanned {
				t.Errorf("the image reads %q after its only holder dropped", s.State)
			}
		})
	})

	// refused: a report for content that was not asked for, and one whose inventory passes its cap, are refused.
	t.Run("refused", func(t *testing.T) {
		rig := newIDRig(t)
		env := rig.srv.NewEnvironment(t, "Production")
		rig.setEnvScan(t, env.ID, true)
		asked := rig.world.content(220, idPlatform, idFinding("CVE-2026-0220", "HIGH"))
		other := rig.world.content(221, idPlatform, idFinding("CVE-2026-0221", "LOW"))
		big := rig.world.content(222, idPlatform, idFinding("CVE-2026-0222", "HIGH"))
		frame := rig.world.content(223, idPlatform, idFinding("CVE-2026-0223", "HIGH"))
		n := rig.dial(t, env, "node-1", nil)
		for _, c := range []*worldContent{asked, other, big, frame} {
			rig.hold(n, c, c.digest, dockerx.StoreKindClassic, idLayers)
		}
		rig.world.setScript(func(_ *fakeNode, req scanwire.ScanRequest) ([]any, bool) {
			switch req.Image {
			case asked.digest:
				// An agent that answers with the report of other content.
				return rig.world.frames(req, other, true), true
			case big.digest:
				// An agent that announces an inventory past the cap.
				res := scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Report: rig.world.report(big, req.Image), InventorySize: scanwire.MaxInventoryBytes + 1}
				return []any{res}, true
			case frame.digest:
				// An agent that sends a result frame whose length passes the cap.
				over := uint32(scanwire.MaxResultFrameBytes + 1)
				return []any{tunneltest.RawFrame(binary.BigEndian.AppendUint32(nil, over))}, true
			}
			return nil, false
		})
		rig.startService(t)

		outcomes := make(chan vulnscan.Outcome, 2)
		rig.submit(env.ID, asked.key(), outcomes)
		if o := testsupport.Await(t, "the item of another digest's report to end", outcomes); o.State != vulnscan.StateFailed || o.Code != vulnscan.CodeBadReport || o.Stored {
			t.Fatalf("the report of other content ended %+v, want a refusal (bad_report) and nothing stored", o)
		}
		rig.submit(env.ID, big.key(), outcomes)
		if o := testsupport.Await(t, "the item of the oversized inventory to end", outcomes); o.State != vulnscan.StateFailed || o.Code != vulnscan.CodeBadReport || o.Stored {
			t.Fatalf("the oversized inventory ended %+v, want a refusal (bad_report) and nothing stored", o)
		}

		refused := rig.refusals(t)
		if len(refused) != 2 {
			t.Fatalf("%d vuln.report_refused rows, want one for each refusal: %v", len(refused), refused)
		}
		if d := refused[0]; d["expected_digest"] != asked.digest || d["reported_digest"] != other.digest || d["agent"] != n.agentID {
			t.Errorf("the first refusal says %v, want expected %s and reported %s from %s", d, asked.digest, other.digest, n.agentID)
		}
		if d := refused[1]; d["expected_digest"] != big.digest || d["reported_digest"] != big.digest {
			t.Errorf("the second refusal says %v, want the oversized inventory of %s", d, big.digest)
		}

		// A result frame past the cap never reaches the ingester: the stream is cut and the item ends without a result.
		rig.submit(env.ID, frame.key(), outcomes)
		if o := testsupport.Await(t, "the item of the oversized frame to end", outcomes); o.State == vulnscan.StateScanned || o.Stored {
			t.Fatalf("the oversized frame ended %+v, want nothing stored", o)
		}
		if got := len(rig.refusals(t)); got != 2 {
			t.Errorf("%d refusals are audited after the oversized frame, want the same 2", got)
		}
		for _, table := range []string{"vuln_findings", "vuln_inventories", "vuln_aliases"} {
			if n := rig.count(t, `SELECT count(*) FROM `+table); n != 0 {
				t.Errorf("%s holds %d rows after refused reports, want none", table, n)
			}
		}
		if n := rig.count(t, `SELECT count(*) FROM vuln_results WHERE status = 'scanned'`); n != 0 {
			t.Errorf("%d scanned results are stored after refused reports, want none", n)
		}
	})
}
