// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"bytes"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/dockerx"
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
