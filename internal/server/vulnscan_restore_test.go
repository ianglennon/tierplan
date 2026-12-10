// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"bytes"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// scanResultTables are the tables that hold what scanning produced. A backup leaves them out, and a restored install
// rebuilds them by scanning (D-19, D-26).
var scanResultTables = []string{"vuln_results", "vuln_findings", "vuln_inventories", "vuln_aliases", "vuln_failures"}

// restoreCopy backs up src, restores the backup into a new data directory with a master key of its own, through
// TierPlan's own restore, and opens the restored store.
func restoreCopy(t *testing.T, src *store.Store, live *vault.Vault) *store.Store {
	t.Helper()
	var file bytes.Buffer
	if _, err := backup.Export(testsupport.Context(t), src, live, t.TempDir(), &file, []byte(restoreBackupPass),
		backup.ExportOptions{AppVersion: "v0.1.1", InstanceName: "A"}); err != nil {
		t.Fatalf("export the backup: %v", err)
	}

	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target, err := vault.LoadOrCreate("", dir, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if target.KeyID() == live.KeyID() {
		t.Fatal("the new data directory generated the old master key")
	}
	schema, err := store.TargetSchema()
	if err != nil {
		t.Fatal(err)
	}
	staged, err := backup.Stage(testsupport.Context(t), bytes.NewReader(file.Bytes()), []byte(restoreBackupPass), dir, schema)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	defer staged.Discard()
	if err := staged.Prepare(testsupport.Context(t), target, backup.PrepareOptions{Source: "cli", AppVersion: "v0.1.1"}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, err := staged.Swap(testsupport.Context(t), dir, time.Now().UTC()); err != nil {
		t.Fatalf("Swap: %v", err)
	}
	restored, err := store.Open(testsupport.Context(t), dir)
	if err != nil {
		t.Fatalf("open the restored database: %v", err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	return restored
}

// newRestoredRig is the scan service over a restored store: a hub that answers for it and the same wiring as the server's,
// with fake agents and the scheduler on a clock of the test's.
func newRestoredRig(t *testing.T, st *store.Store) *idRig {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	r := &scanRig{st: st, holders: &holderList{}}
	var err error
	if r.policy, r.cache, err = buildVulnScanPolicy(testsupport.Context(t), st, log); err != nil {
		t.Fatal(err)
	}
	r.srv = tunneltest.Start(t, tunneltest.Options{Store: st, Configure: func(h *tunnel.Hub) *tunnel.Hub {
		return h.WithTiming(10*time.Second, 30*time.Second).WithScanSetting(r.cache)
	}})
	r.aud = audit.NewWriter(st, r.srv.Vault, log, nil)
	r.jobs = jobs.New(jobs.Options{})
	t.Cleanup(r.jobs.Close)
	r.vs = buildVulnScan(vulnScanInputs{Store: st, Hub: r.srv.Hub, Holders: r.holders, Jobs: r.jobs, Audit: r.aud, Policy: r.cache, Log: log})
	rig := &idRig{scanRig: r}
	rig.init()
	return rig
}

// The gate switches of both policy tables come back from a restore as they were, an environment's NULL included, so a
// restored install blocks where it blocked and follows its defaults where it followed them (Phase 35 D-01).
func TestScanRestoreKeepsGateSwitches(t *testing.T) {
	srv := tunneltest.Start(t, tunneltest.Options{})
	st := srv.Store
	ctx := testsupport.Context(t)
	for _, q := range []string{
		`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at, env_type) VALUES ('env-a', 'agent', 'A', '', 1, 1, 1, 'standalone')`,
		`UPDATE vuln_scan_defaults SET block_enabled = 1, override_allowed = 0 WHERE id = 1`,
		`INSERT INTO vuln_scan_env_policy (env_id, block_enabled) VALUES ('env-a', 0)`,
	} {
		if _, err := st.Write.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	restored := restoreCopy(t, st, srv.Vault)

	var blockEnabled, overrideAllowed int
	if err := restored.Read.QueryRow(`SELECT block_enabled, override_allowed FROM vuln_scan_defaults WHERE id = 1`).Scan(&blockEnabled, &overrideAllowed); err != nil || blockEnabled != 1 || overrideAllowed != 0 {
		t.Errorf("the restored defaults hold block_enabled %d and override_allowed %d (%v), want 1 and 0", blockEnabled, overrideAllowed, err)
	}
	var envBlock, envOverride sql.NullInt64
	if err := restored.Read.QueryRow(`SELECT block_enabled, override_allowed FROM vuln_scan_env_policy WHERE env_id = 'env-a'`).Scan(&envBlock, &envOverride); err != nil {
		t.Fatalf("the environment policy did not come back: %v", err)
	}
	if !envBlock.Valid || envBlock.Int64 != 0 || envOverride.Valid {
		t.Errorf("the restored environment policy holds block_enabled %v and override_allowed %v, want 0 and NULL", envBlock, envOverride)
	}
}

// SC5 (D-19, D-26): a backup leaves out the five result tables and keeps the two policy tables, so a restored install
// starts with its policy and no results, and its first pass rebuilds them by scanning.
func TestScanRestoreRebuilds(t *testing.T) {
	t.Run("rebuilds", func(t *testing.T) {
		rig := newIDRig(t)
		env := rig.srv.NewEnvironment(t, "Production")
		ctx := testsupport.Context

		// A policy of the install and of the environment, so that there is something in the two policy tables to keep.
		d, version, err := rig.policy.Defaults(ctx(t))
		if err != nil {
			t.Fatal(err)
		}
		d.EnvCap = 3
		if _, err := rig.policy.SetDefaults(ctx(t), rig.st.Q, d, version, "tester", time.Now()); err != nil {
			t.Fatal(err)
		}
		on, spec := true, "15 4 * * *"
		cur, version, err := rig.policy.Env(ctx(t), env.ID)
		if err != nil {
			t.Fatal(err)
		}
		cur.Enabled, cur.Schedule = &on, &spec
		if _, err := rig.policy.SetEnv(ctx(t), rig.st.Q, env.ID, cur, version, "tester", time.Now()); err != nil {
			t.Fatal(err)
		}
		rig.vs.changed(ctx(t))

		// A scan fills four of the result tables, and a failed holder the fifth.
		c := rig.world.content(300, idPlatform, idFinding("CVE-2026-0300", "HIGH"))
		node := rig.dial(t, env, "node-1", nil)
		rig.hold(node, c, c.digest, dockerx.StoreKindClassic, idLayers)
		rig.startService(t)
		rig.startPeriodic(t)
		rig.pass(t, 1)
		if s := rig.only(t, env.ID); s.State != "scanned" {
			t.Fatalf("the image reads %+v before the backup, want scanned", s)
		}
		now := time.Now()
		if err := rig.vs.store.RecordFailure(ctx(t), vulnscan.Failure{
			Scope: vulnscan.ScopeShared, InspectID: idDigest(990), Platform: idPlatform, EnvID: env.ID, Code: "scanner_error",
			At: now, Next: now.Add(time.Hour), Attempts: 1,
		}); err != nil {
			t.Fatal(err)
		}
		for _, table := range scanResultTables {
			if n := rig.count(t, `SELECT count(*) FROM `+table); n == 0 {
				t.Fatalf("%s is empty before the backup, so the restore proves nothing about it", table)
			}
		}

		// The rig's mirror credential is sealed with a key of its own, not the one the backup is made under.
		if _, err := rig.st.Write.Exec(`DELETE FROM registry_credentials`); err != nil {
			t.Fatal(err)
		}
		restored := restoreCopy(t, rig.st, rig.srv.Vault)

		for _, table := range scanResultTables {
			if n := countRows(t, restored, `SELECT count(*) FROM `+table); n != 0 {
				t.Errorf("%s holds %d rows after the restore, want none: it is not part of a backup", table, n)
			}
		}
		policy := &vulnscan.PolicyStore{Q: restored.Q, W: restored.Write}
		if got, _, err := policy.Defaults(ctx(t)); err != nil || got.EnvCap != 3 {
			t.Errorf("the restored defaults are %+v (%v), want the policy of the install back, with an environment cap of 3", got, err)
		}
		if got, _, err := policy.Env(ctx(t), env.ID); err != nil || got.Enabled == nil || !*got.Enabled || got.Schedule == nil || *got.Schedule != spec {
			t.Errorf("the restored policy of the environment is %+v (%v), want it back, on, at %q", got, err, spec)
		}

		// The first pass over the restored store scans and stores the result again.
		after := newRestoredRig(t, restored)
		if pol := after.cache.Effective(env.ID); !pol.Enabled || pol.Schedule != spec {
			t.Fatalf("the restored policy cache says %+v, want scanning on at %q", pol, spec)
		}
		again := after.world.content(300, idPlatform, idFinding("CVE-2026-0300", "HIGH"))
		id := node.conn.Identity
		hello := after.connect(t, env.ID, "node-1", tunneltest.Agent{Identity: &id})
		after.hold(hello, again, again.digest, dockerx.StoreKindClassic, idLayers)
		after.startService(t)
		after.startPeriodic(t)
		if s := after.only(t, env.ID); s.State != "not_scanned" {
			t.Fatalf("the restored install reads the image as %+v, want not_scanned: nothing was restored", s)
		}

		after.pass(t, 1)

		if reqs := after.world.requests(); len(reqs) != 1 {
			t.Fatalf("%d requests reached the agent after the restore (%v), want the one that rebuilds the result", len(reqs), requestsAt(reqs))
		}
		if s := after.only(t, env.ID); s.State != "scanned" || s.Counts != (vulnscan.Counts{High: 1}) {
			t.Errorf("after the first pass the image reads %+v, want the result scanned again", s)
		}
		for _, table := range []string{"vuln_results", "vuln_findings", "vuln_inventories", "vuln_aliases"} {
			if n := countRows(t, restored, `SELECT count(*) FROM `+table); n == 0 {
				t.Errorf("%s is still empty after the first pass", table)
			}
		}
	})

	// A backup taken before any scan restores the policy rows and leaves the result tables empty, with no error.
	t.Run("before any scan", func(t *testing.T) {
		srv := tunneltest.Start(t, tunneltest.Options{})
		policy := &vulnscan.PolicyStore{Q: srv.Store.Q, W: srv.Store.Write}
		d, version, err := policy.Defaults(testsupport.Context(t))
		if err != nil {
			t.Fatal(err)
		}
		d.EnvCap = 3
		if _, err := policy.SetDefaults(testsupport.Context(t), srv.Store.Q, d, version, "tester", time.Now()); err != nil {
			t.Fatal(err)
		}
		for _, table := range scanResultTables {
			if n := countRows(t, srv.Store, `SELECT count(*) FROM `+table); n != 0 {
				t.Fatalf("%s holds %d rows before any scan", table, n)
			}
		}

		restored := restoreCopy(t, srv.Store, srv.Vault)

		for _, table := range scanResultTables {
			if n := countRows(t, restored, `SELECT count(*) FROM `+table); n != 0 {
				t.Errorf("%s holds %d rows after the restore, want none", table, n)
			}
		}
		got, _, err := (&vulnscan.PolicyStore{Q: restored.Q, W: restored.Write}).Defaults(testsupport.Context(t))
		if err != nil || got.EnvCap != 3 {
			t.Errorf("the restored defaults are %+v (%v), want the policy back, with an environment cap of 3", got, err)
		}
		if n := countRows(t, restored, `SELECT count(*) FROM vuln_scan_defaults`); n != 1 {
			t.Errorf("vuln_scan_defaults holds %d rows after the restore, want its one row", n)
		}
	})
}

// A backup keeps the findings policy: the thresholds, every ignore, the record of what the bell has raised, the
// bell's per-environment state and its mutes. Scan results are rebuilt by scanning, so without the ledger a
// restore would raise every finding on them again (Phase 33 D-14, D-16c).
func TestScanRestoreKeepsFindingsPolicy(t *testing.T) {
	srv := tunneltest.Start(t, tunneltest.Options{})
	st := srv.Store
	ctx := testsupport.Context(t)
	for _, q := range []string{
		`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at, env_type) VALUES ('env-a', 'agent', 'A', '', 1, 1, 1, 'standalone')`,
		`UPDATE vuln_scan_defaults SET notify_min = 40, block_min = 70 WHERE id = 1`,
		`INSERT INTO vuln_scan_env_policy (env_id, notify_min) VALUES ('env-a', 90)`,
		`INSERT INTO vuln_ignores (id, vuln_id, pkg, repository, env_id, category, reason, expires_at, created_by, created_at, updated_by, updated_at)
			VALUES ('ign-env', 'CVE-2026-0001', 'openssl', 'docker.io/library/nginx', 'env-a', 'accepted_risk', 'waiting on the vendor', 5000, 'u1', 10, 'u1', 11)`,
		`INSERT INTO vuln_ignores (id, vuln_id, category, reason, created_by, created_at, updated_by, updated_at)
			VALUES ('ign-all', 'CVE-2026-0002', 'not_affected', 'not reachable', 'u1', 12, 'u1', 13)`,
		`INSERT INTO vuln_notified (env_id, repository, vuln_id, pkg, first_crossed_at, last_crossed_at, baseline, active, score_tenths, fixable)
			VALUES ('env-a', 'docker.io/library/nginx', 'CVE-2026-0001', 'openssl', 20, 21, 1, 1, 93, 1)`,
		`INSERT INTO vuln_alert_env (env_id, created_at, baselined_at, scanning_off_since, upgrade, baseline_critical, baseline_high, baseline_medium, baseline_low, baseline_images)
			VALUES ('env-a', 30, 31, 32, 1, 1, 2, 3, 4, 5)`,
		`INSERT INTO vuln_alert_mutes (env_id, repository, muted_by, muted_at) VALUES ('env-a', 'docker.io/library/nginx', 'u1', 40)`,
	} {
		if _, err := st.Write.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	restored := restoreCopy(t, st, srv.Vault)

	var notify, block int
	if err := restored.Read.QueryRow(`SELECT notify_min, block_min FROM vuln_scan_defaults WHERE id = 1`).Scan(&notify, &block); err != nil || notify != 40 || block != 70 {
		t.Errorf("the restored defaults hold notify %d and block %d (%v), want 40 and 70", notify, block, err)
	}
	var envNotify int
	var envBlock sql.NullInt64
	if err := restored.Read.QueryRow(`SELECT notify_min, block_min FROM vuln_scan_env_policy WHERE env_id = 'env-a'`).Scan(&envNotify, &envBlock); err != nil || envNotify != 90 || envBlock.Valid {
		t.Errorf("the restored environment policy holds notify %d and block %v (%v), want 90 and NULL", envNotify, envBlock, err)
	}
	var vuln, pkg, repo, category, reason, by string
	var envID sql.NullString
	var expires sql.NullInt64
	var created, updated int64
	if err := restored.Read.QueryRow(`SELECT vuln_id, pkg, repository, env_id, category, reason, expires_at, created_by, created_at, updated_at FROM vuln_ignores WHERE id = 'ign-env'`).
		Scan(&vuln, &pkg, &repo, &envID, &category, &reason, &expires, &by, &created, &updated); err != nil {
		t.Fatalf("the environment ignore did not come back: %v", err)
	}
	if vuln != "CVE-2026-0001" || pkg != "openssl" || repo != "docker.io/library/nginx" || envID.String != "env-a" || category != "accepted_risk" ||
		reason != "waiting on the vendor" || expires.Int64 != 5000 || by != "u1" || created != 10 || updated != 11 {
		t.Errorf("the environment ignore came back changed: %v %v %v %v %v %v %v %v %v %v", vuln, pkg, repo, envID, category, reason, expires, by, created, updated)
	}
	if err := restored.Read.QueryRow(`SELECT env_id, expires_at FROM vuln_ignores WHERE id = 'ign-all'`).Scan(&envID, &expires); err != nil || envID.Valid || expires.Valid {
		t.Errorf("the all-environment ignore came back with env %v and expiry %v (%v), want NULL and NULL", envID, expires, err)
	}
	var first, last, baseline, active, score, fixable int
	if err := restored.Read.QueryRow(`SELECT first_crossed_at, last_crossed_at, baseline, active, score_tenths, fixable FROM vuln_notified
		WHERE env_id = 'env-a' AND repository = 'docker.io/library/nginx' AND vuln_id = 'CVE-2026-0001' AND pkg = 'openssl'`).
		Scan(&first, &last, &baseline, &active, &score, &fixable); err != nil || first != 20 || last != 21 || baseline != 1 || active != 1 || score != 93 || fixable != 1 {
		t.Errorf("the ledger row came back as %d %d %d %d %d %d (%v)", first, last, baseline, active, score, fixable, err)
	}
	var marker [9]int
	if err := restored.Read.QueryRow(`SELECT created_at, baselined_at, scanning_off_since, upgrade, baseline_critical, baseline_high, baseline_medium, baseline_low, baseline_images
		FROM vuln_alert_env WHERE env_id = 'env-a'`).
		Scan(&marker[0], &marker[1], &marker[2], &marker[3], &marker[4], &marker[5], &marker[6], &marker[7], &marker[8]); err != nil ||
		marker != [9]int{30, 31, 32, 1, 1, 2, 3, 4, 5} {
		t.Errorf("the alert state came back as %v (%v)", marker, err)
	}
	if n := countRows(t, restored, `SELECT count(*) FROM vuln_alert_mutes WHERE env_id = 'env-a' AND repository = 'docker.io/library/nginx' AND muted_by = 'u1' AND muted_at = 40`); n != 1 {
		t.Errorf("the mute came back %d times, want once", n)
	}
}

// alertRestoreT0 is the time of the reconcilers' clocks in the restore tests: both servers read the same one, so a
// crossing's time is the same instant before the backup and after the restore.
var alertRestoreT0 = time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)

// alertRestoreFirst is the install of the restore tests: one scanning environment whose baseline closed long ago, and the
// findings reconciler on a clock the test owns. The reconciler is not started: a test calls ReconcileEnv itself.
func alertRestoreFirst(t *testing.T) (*idRig, tunneltest.Environment) {
	t.Helper()
	rig := newIDRig(t)
	env := rig.srv.NewEnvironment(t, "Production")
	rig.setEnvScan(t, env.ID, true)
	rig.vs.reconciler.Clock = newStepClock(alertRestoreT0)
	ctx := testsupport.Context(t)
	if _, err := rig.vs.alerts.EnsureMarker(ctx, env.ID, alertRestoreT0.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.vs.alerts.CloseBaseline(ctx, env.ID, alertRestoreT0.Add(-47*time.Hour), envs.VulnBaselineCounts{}); err != nil {
		t.Fatal(err)
	}
	return rig, env
}

// alertRestoreHold says that the node holds the content c under the image name, as rig.hold does for one fixed name.
func alertRestoreHold(rig *idRig, n *fakeNode, c *worldContent, name string) {
	n.hold(c.digest, c)
	h := vulnscan.Holder{
		EnvID: n.envID, AgentID: n.agentID, NodeID: n.name, Role: "worker", Connected: true, StoreKind: dockerx.StoreKindClassic,
		InspectID: c.digest, Platform: c.platform, Hint: vulnscan.HintOf(c.platform, idLayers), Used: true, Names: []string{name},
	}
	rig.mu.Lock()
	rig.byEnv[n.envID] = append(rig.byEnv[n.envID], h)
	hs := slices.Clone(rig.byEnv[n.envID])
	rig.mu.Unlock()
	rig.holders.set(n.envID, hs...)
}

// alertRestoreSecond is the restored install: the backup of first restored into a new data directory, the scan service
// over it, and the node holding the same contents again with no result yet. It reads the same clock as the first.
func alertRestoreSecond(t *testing.T, first *idRig, env tunneltest.Environment, node *fakeNode, hold func(second *idRig, n *fakeNode)) *idRig {
	t.Helper()
	// The rig's mirror credential is sealed with a key of its own, not the one the backup is made under.
	if _, err := first.st.Write.Exec(`DELETE FROM registry_credentials`); err != nil {
		t.Fatal(err)
	}
	restored := restoreCopy(t, first.st, first.srv.Vault)
	second := newRestoredRig(t, restored)
	second.vs.reconciler.Clock = newStepClock(alertRestoreT0)
	id := node.conn.Identity
	n := second.connect(t, env.ID, "node-1", tunneltest.Agent{Identity: &id})
	hold(second, n)
	second.startService(t)
	second.startPeriodic(t)
	return second
}

// alertRestoreLedger is the ledger of the environment, ordered, through the reconciler's own store.
func alertRestoreLedger(t *testing.T, rig *idRig, envID string) []vulnscan.LedgerRow {
	t.Helper()
	rows, err := rig.vs.alerts.Ledger(testsupport.Context(t), envID)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(rows, func(a, b vulnscan.LedgerRow) int {
		return strings.Compare(a.Repository+"\x00"+a.VulnID+"\x00"+a.Pkg, b.Repository+"\x00"+b.VulnID+"\x00"+b.Pkg)
	})
	return rows
}

// alertRestoreBell is what the bell reads for the environment on the install's clock, over its 7 days.
func alertRestoreBell(t *testing.T, rig *idRig, envID string) envs.VulnFindingFacts {
	t.Helper()
	facts, err := rig.vs.findingsBellDeps().Facts(testsupport.Context(t), alertRestoreT0.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return facts[envID]
}

// alertRestoreSame fails unless the ledger is exactly want: the same identities, active, with the same times, the same
// score and the same fix flag, and none of them from a baseline.
func alertRestoreSame(t *testing.T, when string, got, want []vulnscan.LedgerRow) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("the ledger holds %d identities %s (%+v), want the %d it held before the backup (%+v)", len(got), when, got, len(want), want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Identity != w.Identity || !g.Active || g.Baseline != w.Baseline || !g.FirstCrossedAt.Equal(w.FirstCrossedAt) ||
			!g.LastCrossedAt.Equal(w.LastCrossedAt) || g.Tenths != w.Tenths || g.Fixable != w.Fixable {
			t.Errorf("the identity %+v reads %+v %s, want it active and as it was before the backup, %+v", w.Identity, g, when, w)
		}
	}
}

// D-16c and SC3: a restore keeps the ledger and the baseline, the results come back by scanning, and none of that raises
// anything: every identity that was active stays active with the time it crossed at, and the bell reads the same.
func TestScanRestoreRaisesNothing(t *testing.T) {
	t.Run("rescan raises nothing", func(t *testing.T) {
		first, env := alertRestoreFirst(t)
		ctx := testsupport.Steps(t)
		c := first.world.content(300, idPlatform, idFinding("CVE-2026-0300", "HIGH"))
		node := first.dial(t, env, "node-1", nil)
		alertRestoreHold(first, node, c, "registry.example/app:1")
		first.startService(t)
		first.startPeriodic(t)
		first.pass(t, 1)
		if err := first.vs.reconciler.ReconcileEnv(ctx(), env.ID, true); err != nil {
			t.Fatal(err)
		}
		before := alertRestoreLedger(t, first, env.ID)
		if len(before) != 1 || !before[0].Active || before[0].Baseline || !before[0].LastCrossedAt.Equal(alertRestoreT0) {
			t.Fatalf("the ledger before the backup is %+v, want one active identity that crossed at %v", before, alertRestoreT0)
		}
		marker, ok, err := first.vs.alerts.Marker(ctx(), env.ID)
		if err != nil || !ok || marker.BaselinedAt.IsZero() {
			t.Fatalf("the marker before the backup is %+v (%v, %v), want a baseline that closed", marker, ok, err)
		}
		bellBefore := alertRestoreBell(t, first, env.ID)
		if len(bellBefore.New) != 1 {
			t.Fatalf("the bell before the backup reads %+v, want the one crossing", bellBefore)
		}

		second := alertRestoreSecond(t, first, env, node, func(s *idRig, n *fakeNode) {
			again := s.world.content(300, idPlatform, idFinding("CVE-2026-0300", "HIGH"))
			alertRestoreHold(s, n, again, "registry.example/app:1")
		})
		for _, table := range scanResultTables {
			if n := countRows(t, second.st, `SELECT count(*) FROM `+table); n != 0 {
				t.Fatalf("%s holds %d rows after the restore, want none: the rescans have not run", table, n)
			}
		}

		// Before the rescans: the image is held and has no result, so nothing is known about it, and what was told stays.
		if err := second.vs.reconciler.ReconcileEnv(ctx(), env.ID, false); err != nil {
			t.Fatal(err)
		}
		alertRestoreSame(t, "after the restore, before any rescan", alertRestoreLedger(t, second, env.ID), before)

		// After the rescans.
		second.pass(t, 1)
		if s := second.only(t, env.ID); s.State != "scanned" {
			t.Fatalf("the image reads %+v after the rescan, want scanned", s)
		}
		if err := second.vs.reconciler.ReconcileEnv(ctx(), env.ID, true); err != nil {
			t.Fatal(err)
		}
		alertRestoreSame(t, "after the rescan", alertRestoreLedger(t, second, env.ID), before)
		after, ok, err := second.vs.alerts.Marker(ctx(), env.ID)
		if err != nil || !ok || !after.BaselinedAt.Equal(marker.BaselinedAt) {
			t.Errorf("the marker after the restore is %+v (%v, %v), want the baseline closed at %v, not a new one", after, ok, err, marker.BaselinedAt)
		}
		if got := alertRestoreBell(t, second, env.ID); !slices.Equal(got.New, bellBefore.New) || !got.BaselinedAt.Equal(bellBefore.BaselinedAt) {
			t.Errorf("the bell after the restore reads %+v, want what it read before the backup, %+v", got, bellBefore)
		}
	})

	// D-14 and D-16b: the ignores and mutes of a backup keep applying to the rebuilt results.
	t.Run("ignores and mutes", func(t *testing.T) {
		first, env := alertRestoreFirst(t)
		ctx := testsupport.Steps(t)
		const mutedRepo = "registry.example/muted"
		node := first.dial(t, env, "node-1", nil)
		contents := func(s *idRig) []*worldContent {
			return []*worldContent{
				s.world.content(301, idPlatform, idFinding("CVE-2026-0301", "HIGH")),
				s.world.content(302, idPlatform, idFinding("CVE-2026-0302", "HIGH")),
				s.world.content(303, idPlatform, idFinding("CVE-2026-0303", "HIGH")),
			}
		}
		names := []string{"registry.example/app:1", "registry.example/ignored:1", "registry.example/muted:1"}
		hold := func(s *idRig, n *fakeNode) {
			for i, c := range contents(s) {
				alertRestoreHold(s, n, c, names[i])
			}
		}
		hold(first, node)

		// The policy of the install: an ignore of the second finding in this environment and a mute of the third repository.
		tx, err := first.st.Write.BeginTx(ctx(), nil)
		if err != nil {
			t.Fatal(err)
		}
		q := first.st.Q.WithTx(tx)
		if _, err := first.vs.ignores.Create(ctx(), q, vulnscan.IgnoreInput{
			VulnID: "CVE-2026-0302", EnvID: env.ID, Category: "accepted_risk", Reason: "not reachable",
		}, "tester", alertRestoreT0); err != nil {
			t.Fatal(err)
		}
		if _, err := first.vs.alerts.Mute(ctx(), q, env.ID, mutedRepo, "tester", alertRestoreT0); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		first.startService(t)
		first.startPeriodic(t)
		first.pass(t, 1)
		if err := first.vs.reconciler.ReconcileEnv(ctx(), env.ID, true); err != nil {
			t.Fatal(err)
		}
		before := alertRestoreLedger(t, first, env.ID)
		var ids []string
		for _, r := range before {
			ids = append(ids, r.VulnID)
		}
		if want := []string{"CVE-2026-0301", "CVE-2026-0303"}; !slices.Equal(ids, want) {
			t.Fatalf("the ledger before the backup holds %v, want %v: the ignored finding writes no identity", ids, want)
		}
		if m := alertRestoreBell(t, first, env.ID).Muted; !m[mutedRepo] {
			t.Fatalf("the bell before the backup mutes %v, want %q", m, mutedRepo)
		}

		second := alertRestoreSecond(t, first, env, node, hold)
		second.pass(t, 1)
		if err := second.vs.reconciler.ReconcileEnv(ctx(), env.ID, true); err != nil {
			t.Fatal(err)
		}
		alertRestoreSame(t, "after the restore and the rescan", alertRestoreLedger(t, second, env.ID), before)
		for _, r := range alertRestoreLedger(t, second, env.ID) {
			if r.VulnID == "CVE-2026-0302" {
				t.Errorf("the ignored finding has an identity after the restore: %+v", r)
			}
		}
		bell := alertRestoreBell(t, second, env.ID)
		if !bell.Muted[mutedRepo] {
			t.Errorf("the bell after the restore mutes %v, want %q", bell.Muted, mutedRepo)
		}
		for _, n := range bell.New {
			if n.VulnID == "CVE-2026-0302" {
				t.Errorf("the bell after the restore tells of the ignored finding: %+v", n)
			}
		}
	})
}
