// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build swarm

package agents_test

import (
	"context"
	"flag"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// sharedSwarmCases are the swarm tests that leave the swarm itself as they found it:
// they make their own services, secrets, configs, networks and volumes, and install
// and remove agents, but never stop, remove, demote or promote a node, leave the swarm
// or need a shape other than three managers and a worker. They take turns on one swarm
// (TestSwarmShared). Each still gets its own TierPlan and agent environment, so no
// audit row, agent row or detector state passes from one to the next. A test that
// changes the swarm itself stays a TestSwarm function with a swarm of its own.
var sharedSwarmCases = []struct {
	name string
	run  func(*testing.T, *swarmFix)
}{
	{"AddressSpacePools", sharedAddressSpacePools},
	{"ConstraintsMatchPlacement", sharedConstraintsMatchPlacement},
	{"Enrol", sharedEnrol},
	{"HostRoutes", sharedHostRoutes},
	{"ImagePullFanOut", sharedImagePullFanOut},
	{"ImageUpdate", sharedImageUpdate},
	{"ImageUpdateAutoRollback", sharedImageUpdateAutoRollback},
	{"ImageUpdateHealth", sharedImageUpdateHealth},
	{"ImageUpdateRollback", sharedImageUpdateRollback},
	{"Janitor", sharedJanitor},
	{"NetworkConnect", sharedNetworkConnect},
	{"Networks", sharedNetworks},
	{"NodeIDTemplate", sharedNodeIDTemplate},
	{"OrphanMatrix", sharedOrphanMatrix},
	{"PrivatePullEveryNode", sharedPrivatePullEveryNode},
	{"RealEngineFacts", sharedRealEngineFacts},
	{"RealEvents", sharedRealEvents},
	{"RestartLoop", sharedRestartLoop},
	{"RevokeBlocksReenrol", sharedRevokeBlocksReenrol},
	{"RotateToken", sharedRotateToken},
	{"RoutesNodeLocalCalls", sharedRoutesNodeLocalCalls},
	{"SecretRotate", sharedSecretRotate},
	{"ServiceAutoRollback", sharedServiceAutoRollback},
	{"ServiceLifecycle", sharedServiceLifecycle},
	{"ServiceLogsMerged", sharedServiceLogsMerged},
	{"StackAdoptResolvedRoundTrip", sharedStackAdoptResolvedRoundTrip},
	{"StackAdoptRoundTrip", sharedStackAdoptRoundTrip},
	{"StackDeployNetworkFull", sharedStackDeployNetworkFull},
	{"StackDeployNetworkFullOnEveryNode", sharedStackDeployNetworkFullOnEveryNode},
	{"StackDeployParity", sharedStackDeployParity},
	{"StackDeployTasksFailed", sharedStackDeployTasksFailed},
	{"StackDrift", sharedStackDrift},
	{"StackHistoryRollback", sharedStackHistoryRollback},
	{"StackImageUpdate", sharedStackImageUpdate},
	{"StackLifecycle", sharedStackLifecycle},
	{"StackPin", sharedStackPin},
	{"StackRedeployIdempotent", sharedStackRedeployIdempotent},
	{"StackReviewEmptyAfterDeploy", sharedStackReviewEmptyAfterDeploy},
	{"StackUpdateImages", sharedStackUpdateImages},
	{"StatsFromWorker", sharedStatsFromWorker},
	{"SubnetOverlap", sharedSubnetOverlap},
	{"UninstallOnRemove", sharedUninstallOnRemove},
	{"UnusedImages", sharedUnusedImages},
	{"VirtualIP", sharedVirtualIP},
	{"Volumes", sharedVolumes},
	{"WorkerScan", sharedWorkerScan},
	{"WorkerShellAndLogs", sharedWorkerShellAndLogs},
}

// sharedCaseOptions are the server options a shared case starts its TierPlan with, by case
// name, over the defaults every case gets. A case missing here gets the defaults. They are
// the Go-level test hooks of servertest, never settings of a real server.
var sharedCaseOptions = map[string]func(*servertest.Options){
	// Janitor moves the janitor's clock and the address-space reader's two days on, so the task containers and
	// the orphan overlay it makes are past the 24-hour grace period at once.
	"Janitor": func(o *servertest.Options) {
		o.JanitorClock = func() *janitorShift { c := &janitorShift{}; c.by.Store(int64(janitorSwarmShift)); return c }()
		o.AddressSpaceClock = func() time.Time { return time.Now().Add(janitorSwarmShift) }
	},
	// UnusedImages moves the janitor's clock itself, past the hour after a pull, once its images are listed.
	"UnusedImages": func(o *servertest.Options) {
		unusedShift.by.Store(0)
		o.JanitorClock = unusedShift
	},
	// WorkerScan scans on a real worker, so scanning is on for the environment.
	"WorkerScan": func(o *servertest.Options) { o.ScanSetting = swarmScanOn{} },
	// ImageUpdateHealth gives the server the shortest converge timeout it takes, so an update to a build that never becomes
	// healthy is judged within a minute and the case measures that.
	imageUpdateHealthCase: func(o *servertest.Options) {
		o.Env = map[string]string{"TIERPLAN_STACK_CONVERGE_TIMEOUT": "1m"}
	},
	// OrphanMatrix moves the address-space reader's clock a day and an hour on, so every
	// network it makes is past the 24-hour orphan grace period at once.
	"OrphanMatrix": func(o *servertest.Options) {
		o.AddressSpaceClock = func() time.Time { return time.Now().Add(25 * time.Hour) }
	},
}

// TestSwarmShared runs sharedSwarmCases as subtests on one swarm of three managers and
// a worker, in an order shuffled like -shuffle shuffles tests. After each case the swarm
// is reset to the state it started in and checked; a swarm that does not pass the
// check is removed and a new one started, so a case never runs on what another left.
// TIERPLAN_SWARM_SHARED_SEED replays an order: the seed is logged at the start.
func TestSwarmShared(t *testing.T) {
	var sw *dockertest.Swarm
	var base dockertest.SwarmBaseline
	fresh := func() {
		t.Helper()
		sw = dockertest.StartSwarm(t, "", 3, 1)
		dockertest.LoadAgentImage(t, sw.Nodes()...)
		bctx, cancel := context.WithTimeout(context.Background(), testsupport.Deadline)
		b, err := sw.Baseline(bctx)
		cancel()
		if err != nil {
			t.Fatalf("record the swarm's baseline: %v", err)
		}
		base = b
	}
	fresh()

	// resetOrReplace brings the swarm back to its baseline before the next case. The last
	// case's TierPlan has stopped (its cleanup ran when the subtest ended), so its agents
	// are disconnected; the reset removes them with everything else. A swarm that fails
	// the reset is removed and a new one started, so no case runs on what another left.
	resetOrReplace := func() {
		t.Helper()
		rctx, cancel := context.WithTimeout(context.Background(), testsupport.Deadline*10)
		err := sw.Reset(rctx, base)
		cancel()
		if err == nil {
			return
		}
		t.Logf("the swarm could not be reset, so the next case gets a new one: %v", err)
		tctx, cancel := context.WithTimeout(context.Background(), testsupport.Deadline*4)
		if terr := sw.Terminate(tctx); terr != nil {
			t.Logf("remove the old swarm: %v", terr)
		}
		cancel()
		fresh()
	}

	order := sharedOrder(t, len(sharedSwarmCases))
	dirty := false // a case has run on the swarm since its last reset
	for _, idx := range order {
		c := sharedSwarmCases[idx]
		if dirty {
			resetOrReplace()
			dirty = false
		}
		t.Run(c.name, func(t *testing.T) {
			dirty = true // a case -run filters out never gets here
			dumpOnFailure(t, sw.Nodes()...)
			opts := servertest.Options{Host: sw.Gateway}
			if apply := sharedCaseOptions[c.name]; apply != nil {
				apply(&opts)
			}
			srv := servertest.Start(t, opts)
			c.run(t, &swarmFix{sw: sw, srv: srv, env: srv.CreateAgentEnvironment("")})
		})
	}
}

// sharedOrder is the order to run n cases in. It follows go test's -shuffle: off keeps
// the listed order, a number is the seed, and on picks one. TIERPLAN_SWARM_SHARED_SEED
// overrides all three, to replay an order from a log.
func sharedOrder(t *testing.T, n int) []int {
	t.Helper()
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	setting := "off"
	if f := flag.Lookup("test.shuffle"); f != nil {
		setting = f.Value.String()
	}
	if env := os.Getenv("TIERPLAN_SWARM_SHARED_SEED"); env != "" {
		setting = env
	}
	if setting == "off" {
		t.Log("shared swarm cases in listed order (-shuffle off)")
		return order
	}
	seed, err := strconv.ParseInt(setting, 10, 64)
	if err != nil {
		seed = time.Now().UnixNano()
	}
	rand.New(rand.NewPCG(uint64(seed), 0)).Shuffle(n, func(i, j int) { order[i], order[j] = order[j], order[i] }) //nolint:gosec // a test order that must replay from its seed, not a secret
	t.Logf("shared swarm cases shuffled with seed %d (replay with TIERPLAN_SWARM_SHARED_SEED=%d)", seed, seed)
	return order
}
