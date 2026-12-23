// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package store_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/store"
)

// migratedFresh is a new database at the schema this binary embeds.
func migratedFresh(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(context.Background(), s, store.MigrateOptions{AppVersion: "v0.1.0", DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAFreshDatabaseHasTheRowsTheAppExpects(t *testing.T) {
	s := migratedFresh(t)
	for table, want := range map[string]int{"roles": 3, "janitor_defaults": 1, "image_update_defaults": 1} {
		var n int
		if err := s.Read.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil || n != want {
			t.Errorf("%s has %d rows (%v), want %d", table, n, err, want)
		}
	}
}

func TestSchemaConstraints(t *testing.T) {
	s := migratedFresh(t)
	for _, q := range []string{
		`INSERT INTO users (id, username, password_hash, created_at, updated_at, password_changed_at) VALUES ('u-1', 'ada', 'x', 1, 1, 1)`,
		`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at, env_type) VALUES ('env-a', 'agent', 'A', '', 1, 1, 1, 'standalone')`,
		`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at, env_type) VALUES ('env-b', 'agent', 'B', '', 1, 1, 1, 'standalone')`,
	} {
		if _, err := s.Write.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	assertRestartLoopChecks(t, s)
	assertRestartLoopMutesTableWorks(t, s)
	assertShellPrefsTableWorks(t, s, "u-1")
	assertIngressTablesWork(t, s)
}

func assertRestartLoopChecks(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	const failures = `UPDATE environments SET restart_loop_failures = ? WHERE id = 'env-a'`
	const window = `UPDATE environments SET restart_loop_window_minutes = ? WHERE id = 'env-a'`
	for _, c := range []struct {
		name, query string
		val         int
		want        bool
	}{
		{"restart_loop_failures", failures, 1, false}, {"restart_loop_failures", failures, 2, true},
		{"restart_loop_failures", failures, 50, true}, {"restart_loop_failures", failures, 51, false},
		{"restart_loop_window_minutes", window, 0, false}, {"restart_loop_window_minutes", window, 1, true},
		{"restart_loop_window_minutes", window, 120, true}, {"restart_loop_window_minutes", window, 121, false},
	} {
		_, err := s.Write.ExecContext(ctx, c.query, c.val)
		if (err == nil) != c.want {
			t.Errorf("%s = %d: accepted = %v, want %v (%v)", c.name, c.val, err == nil, c.want, err)
		}
	}
	if _, err := s.Write.ExecContext(ctx, `UPDATE environments SET restart_loop_failures = 3, restart_loop_window_minutes = 10 WHERE id = 'env-a'`); err != nil {
		t.Fatal(err)
	}
}

// assertRestartLoopMutesTableWorks checks the mutes' uniqueness per environment, kind and
// target, the kinds the table accepts, and that a removed environment takes its mutes.
func assertRestartLoopMutesTableWorks(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	const ins = `INSERT INTO restart_loop_mutes (env_id, kind, target_id, name, muted_by, muted_at) VALUES (?, ?, ?, 'web', 'u-1', 5)`
	if _, err := s.Write.ExecContext(ctx, ins, "env-b", "service", "svc-1"); err != nil {
		t.Fatalf("insert a mute: %v", err)
	}
	if _, err := s.Write.ExecContext(ctx, ins, "env-b", "service", "svc-1"); err == nil {
		t.Errorf("a second mute of the same target was accepted")
	}
	if _, err := s.Write.ExecContext(ctx, ins, "env-b", "container", "svc-1"); err != nil {
		t.Errorf("the same id as a container is its own target: %v", err)
	}
	if _, err := s.Write.ExecContext(ctx, ins, "env-b", "stack", "svc-2"); err == nil {
		t.Errorf("a kind outside service and container was accepted")
	}
	if _, err := s.Write.ExecContext(ctx, `DELETE FROM environments WHERE id = 'env-b'`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.Read.QueryRowContext(ctx, `SELECT COUNT(*) FROM restart_loop_mutes WHERE env_id = 'env-b'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d mutes outlived their environment (%v)", n, err)
	}
}

// assertShellPrefsTableWorks writes and reads a remembered choice for the user, and checks
// that the table refuses a shell it does not know and goes with its user.
func assertShellPrefsTableWorks(t *testing.T, s *store.Store, userID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO user_shell_prefs (user_id, image, shell, command, run_as, working_dir, updated_at) VALUES (?, 'nginx:1.27', 'bash', '', 'root', '', 5)`, userID); err != nil {
		t.Fatalf("insert a shell preference: %v", err)
	}
	var shell, runAs string
	if err := s.Read.QueryRowContext(ctx, `SELECT shell, run_as FROM user_shell_prefs WHERE user_id = ? AND image = 'nginx:1.27'`, userID).Scan(&shell, &runAs); err != nil || shell != "bash" || runAs != "root" {
		t.Errorf("preference = %q as %q (%v), want bash as root", shell, runAs, err)
	}
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO user_shell_prefs (user_id, image, shell, updated_at) VALUES (?, 'other', 'zsh', 6)`, userID); err == nil {
		t.Errorf("a shell outside auto, bash, sh, ash and custom was accepted")
	}
}

// A database as v0.1.0 left it (migrated to 00036 only) gains tls_certs when the next binary
// migrates it, and the rows it already held are untouched.
func TestTLSCertsTableArrivesOnA00036Database(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.1.0", DataDir: dir, Migrations: plus(t, 0)}); err != nil {
		t.Fatal(err)
	}
	if hasTable(t, s, "tls_certs") {
		t.Fatal("a database at 00036 already has tls_certs")
	}
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, created_at, updated_at, password_changed_at) VALUES ('u-1', 'ada', 'x', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}

	res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.2.0", DataDir: dir})
	if err != nil {
		t.Fatalf("migrate from 00036: %v", err)
	}
	if res.From != 36 || res.To < 37 {
		t.Errorf("From, To = %d, %d; want 36 and at least 37", res.From, res.To)
	}
	if !hasTable(t, s, "tls_certs") {
		t.Error("tls_certs is missing after migrating a 00036 database")
	}
	var name string
	if err := s.Read.QueryRowContext(ctx, `SELECT username FROM users WHERE id = 'u-1'`).Scan(&name); err != nil || name != "ada" {
		t.Errorf("the existing user row = %q, %v; want ada", name, err)
	}
	assertTLSCertsTableWorks(t, s)
}

func TestTLSCertsTableExistsInAFreshDatabase(t *testing.T) {
	s := migratedFresh(t)
	if !hasTable(t, s, "tls_certs") {
		t.Fatal("tls_certs is missing from a fresh database")
	}
	assertTLSCertsTableWorks(t, s)
}

func hasTable(t *testing.T, s *store.Store, name string) bool {
	t.Helper()
	var n int
	if err := s.Read.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// assertTLSCertsTableWorks checks the id is free (the default certificate and later sources each
// use their own) and unique, and that every column is required.
func assertTLSCertsTableWorks(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	const ins = `INSERT INTO tls_certs (id, cert_pem, key_sealed, created_at, updated_at) VALUES (?, 'c', 'k', 1, 1)`
	for _, id := range []string{"selfsigned", "acme"} {
		if _, err := s.Write.ExecContext(ctx, ins, id); err != nil {
			t.Errorf("insert %q: %v", id, err)
		}
	}
	if _, err := s.Write.ExecContext(ctx, ins, "selfsigned"); err == nil {
		t.Error("a second row with the same id was accepted")
	}
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO tls_certs (id, cert_pem, created_at, updated_at) VALUES ('nokey', 'c', 1, 1)`); err == nil {
		t.Error("a row without a sealed key was accepted")
	}
}

// upTo37 is the embedded migrations as far as 00037, which is what a build before Phase 14 knew.
func upTo37(t *testing.T) fstest.MapFS {
	t.Helper()
	m := fstest.MapFS{}
	for _, f := range []string{"00036_baseline.sql", "00037_tls_certs.sql"} {
		data, err := os.ReadFile("migrations/" + f) //nolint:gosec // a test reads the embedded migration files by their fixed names
		if err != nil {
			t.Fatal(err)
		}
		m[f] = &fstest.MapFile{Data: data}
	}
	return m
}

func TestACMETablesExistInAFreshDatabase(t *testing.T) {
	s := migratedFresh(t)
	assertACMETablesWork(t, s)
}

// A database as the build before Let's Encrypt left it (migrated to 00037) gains the ACME tables, and
// the self-signed certificate row it already held is untouched.
func TestACMETablesArriveOnA00037Database(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.1.0", DataDir: dir, Migrations: upTo37(t)}); err != nil {
		t.Fatal(err)
	}
	if hasTable(t, s, "acme_state") {
		t.Fatal("a database at 00037 already has acme_state")
	}
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO tls_certs (id, cert_pem, key_sealed, created_at, updated_at) VALUES ('selfsigned', 'cert', 'v1.k1-x.sealed', 11, 12)`); err != nil {
		t.Fatal(err)
	}

	res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.2.0", DataDir: dir})
	if err != nil {
		t.Fatalf("migrate from 00037: %v", err)
	}
	if res.From != 37 || res.To < 38 {
		t.Errorf("From, To = %d, %d; want 37 and at least 38", res.From, res.To)
	}
	var cert, sealed string
	var created, updated int64
	if err := s.Read.QueryRowContext(ctx, `SELECT cert_pem, key_sealed, created_at, updated_at FROM tls_certs WHERE id = 'selfsigned'`).Scan(&cert, &sealed, &created, &updated); err != nil {
		t.Fatalf("the selfsigned row after migrating: %v", err)
	}
	if cert != "cert" || sealed != "v1.k1-x.sealed" || created != 11 || updated != 12 {
		t.Errorf("the selfsigned row changed: %q %q %d %d", cert, sealed, created, updated)
	}
	assertACMETablesWork(t, s)
}

// assertACMETablesWork checks the four tables exist, the state singleton is seeded empty and the
// CHECK constraints refuse what the code never writes.
func assertACMETablesWork(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	for _, table := range []string{"acme_account", "acme_state", "acme_orders", "acme_runs"} {
		if !hasTable(t, s, table) {
			t.Errorf("%s is missing", table)
		}
	}
	var n int
	var mode, paused string
	var failures, lastAttempt int64
	if err := s.Read.QueryRowContext(ctx, `SELECT COUNT(*), MIN(mode), MIN(paused_reason), MIN(consecutive_failures), MIN(last_attempt_at) FROM acme_state`).Scan(&n, &mode, &paused, &failures, &lastAttempt); err != nil {
		t.Fatal(err)
	}
	if n != 1 || mode != "off" || paused != "" || failures != 0 || lastAttempt != 0 {
		t.Errorf("acme_state = %d rows, mode %q, pause %q, %d failures, last attempt %d; want one empty row in mode off", n, mode, paused, failures, lastAttempt)
	}
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO acme_state (id) VALUES (2)`); err == nil {
		t.Error("a second acme_state row was accepted")
	}
	if _, err := s.Write.ExecContext(ctx, `UPDATE acme_state SET mode = 'sometimes'`); err == nil {
		t.Error("a mode outside off and active was accepted")
	}
	const order = `INSERT INTO acme_orders (id, directory_url, order_url, kind, names, cert_key_sealed, stage, status, created_at, updated_at) VALUES (?, 'd', 'o', ?, '[]', 'k', 'created', ?, 1, 1)`
	if _, err := s.Write.ExecContext(ctx, order, "o-1", "issue", "open"); err != nil {
		t.Errorf("a valid order was refused: %v", err)
	}
	if _, err := s.Write.ExecContext(ctx, order, "o-2", "other", "open"); err == nil {
		t.Error("an order of a kind other than issue and renew was accepted")
	}
	if _, err := s.Write.ExecContext(ctx, order, "o-3", "renew", "pending"); err == nil {
		t.Error("an order status other than open and closed was accepted")
	}
}

// upTo40 is the embedded migrations as far as 00040, which is what a build before the review fix that
// keeps the zone name in the DNS record ledger knew.
func upTo40(t *testing.T) fstest.MapFS {
	t.Helper()
	m := fstest.MapFS{}
	for _, f := range []string{
		"00036_baseline.sql", "00037_tls_certs.sql", "00038_acme.sql", "00039_acme_issuing_account.sql", "00040_acme_dns.sql",
	} {
		data, err := os.ReadFile("migrations/" + f) //nolint:gosec // a test reads the embedded migration files by their fixed names
		if err != nil {
			t.Fatal(err)
		}
		m[f] = &fstest.MapFile{Data: data}
	}
	return m
}

// A DNS ledger row written before 00041 keeps working: its zone name reads ”, and a row written after
// carries one.
func TestACMEDNSRecordsGainAZoneNameOnA00040Database(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.1.0", DataDir: dir, Migrations: upTo40(t)}); err != nil {
		t.Fatal(err)
	}
	const ins = `INSERT INTO acme_dns_records (id, provider, zone_id, record_id, name, value, owner_kind, owner_id, created_at)
		VALUES (?, 'cloudflare', 'zone-1', 'rec-1', '_acme-challenge.a.example.org', 'v', 'order', 'order-1', 1)`
	if _, err := s.Write.ExecContext(ctx, ins, "old-row"); err != nil {
		t.Fatal(err)
	}

	res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.2.0", DataDir: dir})
	if err != nil {
		t.Fatalf("migrate from 00040: %v", err)
	}
	if res.From != 40 || res.To < 41 {
		t.Errorf("From, To = %d, %d; want 40 and at least 41", res.From, res.To)
	}
	var name string
	if err := s.Read.QueryRowContext(ctx, `SELECT zone_name FROM acme_dns_records WHERE id = 'old-row'`).Scan(&name); err != nil || name != "" {
		t.Errorf("zone_name of the old row = %q, %v; want ''", name, err)
	}
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO acme_dns_records (id, provider, zone_id, zone_name, record_id, name, value, owner_kind, owner_id, created_at)
		VALUES ('new-row', 'cloudflare', 'zone-1', 'example.org', 'rec-2', '_acme-challenge.b.example.org', 'v', 'order', 'order-1', 2)`); err != nil {
		t.Fatalf("a row with a zone name: %v", err)
	}
}

// upTo41 is the embedded migrations as far as 00041.
func upTo41(t *testing.T) fstest.MapFS {
	t.Helper()
	m := upTo40(t)
	data, err := os.ReadFile("migrations/00041_acme_dns_zone_name.sql") //nolint:gosec // a test reads the embedded migration files by their fixed names
	if err != nil {
		t.Fatal(err)
	}
	m["00041_acme_dns_zone_name.sql"] = &fstest.MapFile{Data: data}
	return m
}

// A DNS ledger row written before 00042 keeps its zone name and reads an empty account ID; a row
// written after carries one.
func TestACMEDNSRecordsGainAnAccountIDOnA00041Database(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.1.0", DataDir: dir, Migrations: upTo41(t)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO acme_dns_records (id, provider, zone_id, zone_name, record_id, name, value, owner_kind, owner_id, created_at)
		VALUES ('old-row', 'cloudflare', 'zone-1', 'example.org', 'rec-1', '_acme-challenge.a.example.org', 'v', 'order', 'order-1', 1)`); err != nil {
		t.Fatal(err)
	}

	res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.2.0", DataDir: dir})
	if err != nil {
		t.Fatalf("migrate from 00041: %v", err)
	}
	if res.From != 41 || res.To < 42 {
		t.Errorf("From, To = %d, %d; want 41 and at least 42", res.From, res.To)
	}
	var zone, account string
	if err := s.Read.QueryRowContext(ctx, `SELECT zone_name, account_id FROM acme_dns_records WHERE id = 'old-row'`).Scan(&zone, &account); err != nil || zone != "example.org" || account != "" {
		t.Errorf("old row = zone %q, account %q, %v; want its zone name kept and an empty account ID", zone, account, err)
	}
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO acme_dns_records (id, provider, zone_id, zone_name, account_id, record_id, name, value, owner_kind, owner_id, created_at)
		VALUES ('new-row', 'cloudflare', 'zone-1', 'example.org', 'acct-1', 'rec-2', '_acme-challenge.b.example.org', 'v', 'order', 'order-1', 2)`); err != nil {
		t.Fatalf("a row with an account ID: %v", err)
	}
}

// assertIngressTablesWork checks the ingress tables' constraints on raw SQL: one owner per hostname
// install-wide, lower-case names, one route per hostname and path, the restrict on a domain in use,
// the cascade from a stack and the guarded config_version trigger, and that an environment holding
// all of it can still be removed.
func assertIngressTablesWork(t *testing.T, s *store.Store) {
	t.Helper()
	exec := func(q string, args ...any) error {
		_, err := s.Write.Exec(q, args...)
		return err
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if err := exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustFail := func(what, q string, args ...any) {
		t.Helper()
		if err := exec(q, args...); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := s.Write.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	const claim = `INSERT INTO ingress_hostnames (hostname, env_id, domain_id, owner_kind, stack_id, claimed_by, claimed_at) VALUES (?, ?, ?, 'stack', ?, 'u-1', 1)`
	const route = `INSERT INTO ingress_routes (id, env_id, hostname, name, path_prefix, service, port, created_at, updated_at) VALUES (?, ?, ?, '', ?, 'web', 80, 1, 1)`

	// Its own environments: earlier assertions remove env-b. env-i3 is the one removed at the end.
	for _, e := range []string{"env-i1", "env-i2", "env-i3"} {
		mustExec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at, env_type) VALUES (?, 'agent', ?, '', 1, 1, 1, 'standalone')`, e, e)
	}
	for _, d := range [][2]string{{"dom-a", "env-i1"}, {"dom-b", "env-i2"}, {"dom-c", "env-i3"}} {
		mustExec(`INSERT INTO ingress_domains (id, env_id, suffix, created_by, created_at, updated_at) VALUES (?, ?, 'example.org', 'u-1', 1, 1)`, d[0], d[1])
	}
	for _, st := range [][2]string{{"stack-a", "env-i1"}, {"stack-b", "env-i2"}, {"stack-c", "env-i3"}} {
		mustExec(`INSERT INTO stacks (id, env_id, name, target, created_by, created_at) VALUES (?, ?, 'web', 'standalone', 'u-1', 1)`, st[0], st[1])
	}

	// One owner per hostname, whichever environment asks (D-01).
	mustExec(claim, "app.example.org", "env-i1", "dom-a", "stack-a")
	mustFail("a second claim of one hostname from another environment", claim, "app.example.org", "env-i2", "dom-b", "stack-b")
	mustFail("an upper-case hostname", claim, "App.example.org", "env-i2", "dom-b", "stack-b")
	// A route needs a claimed hostname and is unique per hostname and path prefix.
	mustFail("a route for an unclaimed hostname", route, "r-x", "env-i2", "other.example.org", "/")
	mustExec(route, "r-1", "env-i1", "app.example.org", "/")
	mustFail("a second route on one hostname and path prefix", route, "r-2", "env-i1", "app.example.org", "/")
	mustExec(route, "r-3", "env-i1", "app.example.org", "/api")

	// A domain in use cannot be deleted; its claim and routes survive (D-10).
	mustFail("the deletion of a domain that holds a claim", `DELETE FROM ingress_domains WHERE id = 'dom-a'`)
	if n := count(`SELECT COUNT(*) FROM ingress_hostnames WHERE hostname = 'app.example.org'`); n != 1 {
		t.Errorf("the claim is gone after a refused domain deletion: %d rows", n)
	}
	if n := count(`SELECT COUNT(*) FROM ingress_routes WHERE hostname = 'app.example.org'`); n != 2 {
		t.Errorf("the routes are gone after a refused domain deletion: %d rows", n)
	}

	// A domain with only reserved names deletes, and its reserved rows go with it.
	mustExec(`INSERT INTO ingress_reserved (domain_id, hostname, created_by, created_at) VALUES ('dom-b', 'admin.example.org', 'u-1', 1)`)
	mustFail("an upper-case reserved name", `INSERT INTO ingress_reserved (domain_id, hostname, created_by, created_at) VALUES ('dom-b', 'Admin.example.org', 'u-1', 1)`)
	mustExec(`DELETE FROM ingress_domains WHERE id = 'dom-b'`)
	if n := count(`SELECT COUNT(*) FROM ingress_reserved WHERE domain_id = 'dom-b'`); n != 0 {
		t.Errorf("%d reserved rows outlived their domain", n)
	}

	// Deleting a stack removes its claims and routes and moves config_version (D-23). Not by exactly
	// one: it rises per cascaded claim row.
	version := func(env string) int {
		t.Helper()
		var n int
		err := s.Write.QueryRow(`SELECT config_version FROM ingress_env WHERE env_id = ?`, env).Scan(&n)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return n
	}
	before := version("env-i1")
	mustExec(`DELETE FROM stacks WHERE id = 'stack-a'`)
	if n := count(`SELECT COUNT(*) FROM ingress_hostnames WHERE env_id = 'env-i1'`); n != 0 {
		t.Errorf("%d claims outlived their stack", n)
	}
	if n := count(`SELECT COUNT(*) FROM ingress_routes WHERE env_id = 'env-i1'`); n != 0 {
		t.Errorf("%d routes outlived their stack", n)
	}
	if after := version("env-i1"); after <= before {
		t.Errorf("config_version = %d after a stack deletion, want more than %d", after, before)
	}

	// An environment holding a domain, a claim and a stack can be removed (RESEARCH Pitfall 1), and the
	// guarded trigger does not fail on the way.
	mustExec(claim, "c.example.org", "env-i3", "dom-c", "stack-c")
	mustExec(route, "r-c", "env-i3", "c.example.org", "/")
	mustExec(`DELETE FROM environments WHERE id = 'env-i3'`)
	for _, table := range []string{"ingress_domains", "ingress_hostnames", "ingress_routes", "ingress_env", "stacks"} {
		if n := count(`SELECT COUNT(*) FROM ` + table + ` WHERE env_id = 'env-i3'`); n != 0 {
			t.Errorf("%s keeps %d rows of a removed environment", table, n)
		}
	}
}

// upTo51 is the embedded migrations as far as 00051, the last before the findings policy (Phase 33).
func upTo51(t *testing.T) fstest.MapFS {
	t.Helper()
	m := fstest.MapFS{}
	for _, f := range []string{
		"00036_baseline.sql", "00037_tls_certs.sql", "00038_acme.sql", "00039_acme_issuing_account.sql", "00040_acme_dns.sql",
		"00041_acme_dns_zone_name.sql", "00042_acme_dns_account_id.sql", "00043_https_state.sql", "00044_ingress.sql",
		"00045_ingress_certs.sql", "00046_ingress_nodes.sql", "00047_ingress_deploy.sql", "00048_ingress_vip.sql",
		"00049_ingress_self.sql", "00050_vuln_db.sql", "00051_vuln_scan.sql",
	} {
		data, err := os.ReadFile("migrations/" + f) //nolint:gosec // a test reads the embedded migration files by their fixed names
		if err != nil {
			t.Fatal(err)
		}
		m[f] = &fstest.MapFile{Data: data}
	}
	return m
}

// migrateFrom51 opens a store, migrates it to 00051, runs setup on it, and migrates it on to the embedded latest.
func migrateFrom51(t *testing.T, setup func(exec func(q string, args ...any))) *store.Store {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.3.0", DataDir: dir, Migrations: upTo51(t)}); err != nil {
		t.Fatal(err)
	}
	setup(func(q string, args ...any) {
		t.Helper()
		if _, err := s.Write.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	})
	res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.4.0", DataDir: dir})
	if err != nil {
		t.Fatalf("migrate from 00051: %v", err)
	}
	if res.From != 51 || res.To < 52 {
		t.Fatalf("migrated from %d to %d, want from 51 to at least 52", res.From, res.To)
	}
	return s
}

const insertTestEnv = `INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at, env_type) VALUES (?, 'agent', ?, '', 1, 1, 1, 'standalone')`

// An install upgraded from 00051 keeps its defaults row and reads the default thresholds; an environment's
// overrides read NULL, which follows the defaults; the four new tables exist (Phase 33 D-06, D-07).
func TestVulnFindingsPolicyArrivesOnA00051Database(t *testing.T) {
	s := migrateFrom51(t, func(exec func(string, ...any)) {
		exec(`UPDATE vuln_scan_defaults SET env_cap = 3 WHERE id = 1`)
		exec(insertTestEnv, "env-a", "A")
		exec(`INSERT INTO vuln_scan_env_policy (env_id, enabled) VALUES ('env-a', 1)`)
	})
	var envCap, notify, block int
	if err := s.Read.QueryRow(`SELECT env_cap, notify_min, block_min FROM vuln_scan_defaults WHERE id = 1`).Scan(&envCap, &notify, &block); err != nil {
		t.Fatal(err)
	}
	if envCap != 3 || notify != 70 || block != 90 {
		t.Errorf("the defaults read env_cap %d, notify_min %d, block_min %d; want 3, 70, 90", envCap, notify, block)
	}
	var envNotify, envBlock sql.NullInt64
	if err := s.Read.QueryRow(`SELECT notify_min, block_min FROM vuln_scan_env_policy WHERE env_id = 'env-a'`).Scan(&envNotify, &envBlock); err != nil {
		t.Fatal(err)
	}
	if envNotify.Valid || envBlock.Valid {
		t.Errorf("the environment row reads notify_min %v and block_min %v, want NULL for both", envNotify, envBlock)
	}
	for _, name := range []string{"vuln_ignores", "vuln_notified", "vuln_alert_env", "vuln_alert_mutes"} {
		if !hasTable(t, s, name) {
			t.Errorf("table %s is missing after the upgrade", name)
		}
	}
}

// upTo52 is the embedded migrations as far as 00052, the last before the gate policy (Phase 35).
func upTo52(t *testing.T) fstest.MapFS {
	t.Helper()
	m := upTo51(t)
	data, err := os.ReadFile("migrations/00052_vuln_findings_policy.sql") //nolint:gosec // a test reads the embedded migration file by its fixed name
	if err != nil {
		t.Fatal(err)
	}
	m["00052_vuln_findings_policy.sql"] = &fstest.MapFile{Data: data}
	return m
}

// migrateFrom52 opens a store, migrates it to 00052, runs setup on it, and migrates it on to the embedded latest.
func migrateFrom52(t *testing.T, setup func(exec func(q string, args ...any))) *store.Store {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.4.0", DataDir: dir, Migrations: upTo52(t)}); err != nil {
		t.Fatal(err)
	}
	setup(func(q string, args ...any) {
		t.Helper()
		if _, err := s.Write.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	})
	res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.5.0", DataDir: dir})
	if err != nil {
		t.Fatalf("migrate from 00052: %v", err)
	}
	if res.From != 52 || res.To < 53 {
		t.Fatalf("migrated from %d to %d, want from 52 to at least 53", res.From, res.To)
	}
	return s
}

// An install upgraded from 00052 keeps its defaults row and reads blocking off and overrides allowed; an
// environment's overrides read NULL for both, which follows the defaults. No environment blocks until a person turns
// blocking on (Phase 35 D-01, D-26).
func TestVulnGatePolicyArrivesOnA00052Database(t *testing.T) {
	s := migrateFrom52(t, func(exec func(string, ...any)) {
		exec(`UPDATE vuln_scan_defaults SET enabled = 1, block_min = 80 WHERE id = 1`)
		exec(insertTestEnv, "env-a", "A")
		exec(`INSERT INTO vuln_scan_env_policy (env_id, enabled, block_min) VALUES ('env-a', 1, 60)`)
	})
	var enabled, blockMin, blockEnabled, overrideAllowed int
	if err := s.Read.QueryRow(`SELECT enabled, block_min, block_enabled, override_allowed FROM vuln_scan_defaults WHERE id = 1`).
		Scan(&enabled, &blockMin, &blockEnabled, &overrideAllowed); err != nil {
		t.Fatal(err)
	}
	if enabled != 1 || blockMin != 80 || blockEnabled != 0 || overrideAllowed != 1 {
		t.Errorf("the defaults read enabled %d, block_min %d, block_enabled %d, override_allowed %d; want 1, 80, 0, 1", enabled, blockMin, blockEnabled, overrideAllowed)
	}
	var envBlockMin int
	var envBlock, envOverride sql.NullInt64
	if err := s.Read.QueryRow(`SELECT block_min, block_enabled, override_allowed FROM vuln_scan_env_policy WHERE env_id = 'env-a'`).
		Scan(&envBlockMin, &envBlock, &envOverride); err != nil {
		t.Fatal(err)
	}
	if envBlockMin != 60 || envBlock.Valid || envOverride.Valid {
		t.Errorf("the environment row reads block_min %d, block_enabled %v, override_allowed %v; want 60, NULL, NULL", envBlockMin, envBlock, envOverride)
	}
}

// Migration 00052 marks the environments that were already scanning (their effective setting is on and they hold a
// scanned result of their own) and no others (Phase 33 D-16a).
func TestVulnFindingsPolicyUpgradeMarkers(t *testing.T) {
	const result = `INSERT INTO vuln_results (digest, platform, scope, status, source_env_id, first_seen_at, last_seen_at) VALUES (?, 'linux/amd64', 'shared', ?, ?, 1, 1)`
	s := migrateFrom51(t, func(exec func(string, ...any)) {
		exec(`UPDATE vuln_scan_defaults SET enabled = 1 WHERE id = 1`)
		for _, e := range []string{"env-a", "env-b", "env-c", "env-d"} {
			exec(insertTestEnv, e, e)
		}
		exec(`INSERT INTO vuln_scan_env_policy (env_id, enabled) VALUES ('env-b', NULL)`)
		exec(`INSERT INTO vuln_scan_env_policy (env_id, enabled) VALUES ('env-c', 0)`)
		exec(result, "sha256:a", "scanned", "env-a")
		exec(result, "sha256:b", "scanned", "env-b")
		exec(result, "sha256:c", "scanned", "env-c")
		exec(result, "sha256:d", "failed", "env-d")
	})
	rows, err := s.Read.Query(`SELECT env_id, upgrade, baselined_at FROM vuln_alert_env ORDER BY env_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string][2]int{}
	for rows.Next() {
		var env string
		var upgrade, baselined int
		if err := rows.Scan(&env, &upgrade, &baselined); err != nil {
			t.Fatal(err)
		}
		got[env] = [2]int{upgrade, baselined}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]int{"env-a": {1, 0}, "env-b": {1, 0}}
	if len(got) != len(want) || got["env-a"] != want["env-a"] || got["env-b"] != want["env-b"] {
		t.Errorf("the upgrade markers are %v, want only env-a and env-b with upgrade 1 and baselined_at 0", got)
	}
}

// Deleting an environment deletes its ignores, ledger, marker and mutes, and keeps the all-environment ignores
// (Phase 33 D-14, T-33-04).
func TestVulnFindingsPolicyCascadesWithTheEnvironment(t *testing.T) {
	s := migrateFrom51(t, func(exec func(string, ...any)) {})
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.Write.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(insertTestEnv, "env-a", "A")
	exec(`INSERT INTO vuln_ignores (id, vuln_id, env_id, category) VALUES ('ign-env', 'CVE-1', 'env-a', 'mitigated')`)
	exec(`INSERT INTO vuln_ignores (id, vuln_id, category) VALUES ('ign-all', 'CVE-2', 'not_affected')`)
	exec(`INSERT INTO vuln_notified (env_id, repository, vuln_id, pkg) VALUES ('env-a', 'r', 'CVE-1', 'p')`)
	exec(`INSERT INTO vuln_alert_env (env_id) VALUES ('env-a')`)
	exec(`INSERT INTO vuln_alert_mutes (env_id, repository) VALUES ('env-a', 'r')`)

	exec(`DELETE FROM environments WHERE id = 'env-a'`)

	count := func(q string) int {
		t.Helper()
		var n int
		if err := s.Read.QueryRow(q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	if n := count(`SELECT count(*) FROM vuln_ignores`); n != 1 {
		t.Errorf("%d ignores remain, want only the all-environment one", n)
	}
	if n := count(`SELECT count(*) FROM vuln_ignores WHERE id = 'ign-all' AND env_id IS NULL`); n != 1 {
		t.Error("the all-environment ignore was removed with the environment")
	}
	for _, table := range []string{"vuln_notified", "vuln_alert_env", "vuln_alert_mutes"} {
		if n := count(`SELECT count(*) FROM ` + table); n != 0 {
			t.Errorf("%s keeps %d rows of a deleted environment", table, n)
		}
	}
}

// An ignore's category is one of the three the policy names.
func TestVulnIgnoreCategoryIsChecked(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(context.Background(), s, store.MigrateOptions{AppVersion: "v0.4.0", DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write.Exec(`INSERT INTO vuln_ignores (id, vuln_id, category) VALUES ('x', 'CVE-1', 'fixed')`); err == nil {
		t.Error("an ignore with category 'fixed' was accepted")
	}
	if _, err := s.Write.Exec(`INSERT INTO vuln_ignores (id, vuln_id, category) VALUES ('y', 'CVE-1', 'accepted_risk')`); err != nil {
		t.Errorf("an ignore with category accepted_risk was refused: %v", err)
	}
}

// upTo53 is the embedded migrations as far as 00053, the schema v0.3.1 ships, the last before the token schema
// (Phase 39).
func upTo53(t *testing.T) fstest.MapFS {
	t.Helper()
	m := upTo52(t)
	data, err := os.ReadFile("migrations/00053_vuln_gate_policy.sql") //nolint:gosec // a test reads the embedded migration file by its fixed name
	if err != nil {
		t.Fatal(err)
	}
	m["00053_vuln_gate_policy.sql"] = &fstest.MapFile{Data: data}
	return m
}

// migrateFrom53 opens a store, migrates it to 00053, runs setup on it, and migrates it on to the embedded latest. It
// returns the store and the version the second migration started from.
func migrateFrom53(t *testing.T, setup func(exec func(q string, args ...any))) (*store.Store, int64) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.3.1", DataDir: dir, Migrations: upTo53(t)}); err != nil {
		t.Fatal(err)
	}
	setup(func(q string, args ...any) {
		t.Helper()
		if _, err := s.Write.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	})
	res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.4.0", DataDir: dir})
	if err != nil {
		t.Fatalf("migrate from 00053: %v", err)
	}
	return s, res.From
}

// A v0.3.1 database (schema 53) holding users, an environment, a role assignment and a session gains the token
// tables with their constraints and keeps its rows (Phase 39 D-11, roadmap success criterion 4). A 'listed' token
// whose environment is deleted keeps no environment rows and stays 'listed', so it grants nothing (D-10, T-39-23).
func TestAPITokensArriveOnA00053Database(t *testing.T) {
	ctx := context.Background()
	s, from := migrateFrom53(t, func(exec func(string, ...any)) {
		exec(`INSERT INTO users (id, username, password_hash, created_at, updated_at, password_changed_at) VALUES ('u-1', 'ada', 'x', 1, 1, 1)`)
		exec(`INSERT INTO users (id, username, password_hash, created_at, updated_at, password_changed_at) VALUES ('u-2', 'bob', 'y', 2, 2, 2)`)
		exec(insertTestEnv, "env-a", "A")
		exec(`INSERT INTO role_assignments (id, principal_type, principal_id, role_id, env_id, created_at) VALUES ('ra-1', 'user', 'u-2', 'operator', 'env-a', 3)`)
		exec(`INSERT INTO sessions (id_hash, user_id, created_at, last_seen_at, remember, ip, user_agent, public_id) VALUES (x'01', 'u-1', 4, 4, 0, '192.0.2.1', 'ua', 'pub-1')`)
	})
	if from != 53 {
		t.Fatalf("migrated from %d, want 53", from)
	}
	if v, err := s.SchemaVersion(ctx); err != nil || v != 58 {
		t.Fatalf("SchemaVersion = %d, %v; want 58", v, err)
	}
	for _, name := range []string{"api_tokens", "api_token_envs"} {
		if !hasTable(t, s, name) {
			t.Fatalf("table %s is missing after the upgrade", name)
		}
	}
	assertColumns(t, s, "api_tokens", []string{
		"id", "owner_id", "name", "hash", "hint", "mode", "env_scope", "created_at", "created_by",
		"expires_at", "revoked_at", "revoked_by", "last_used_at", "last_used_ip",
		"prev_hash", "prev_hint", "prev_expires_at",
	})
	assertColumns(t, s, "api_token_envs", []string{"token_id", "env_id"})

	exec := func(q string, args ...any) error {
		_, err := s.Write.ExecContext(ctx, q, args...)
		return err
	}
	const ins = `INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by) VALUES (?, 'u-1', 'ci', ?, 'h', ?, ?, 5, 'u-1')`
	if err := exec(ins, "tok-bad-mode", []byte{0xa0}, "admin", "all"); err == nil {
		t.Error("a token with mode 'admin' was accepted")
	}
	if err := exec(ins, "tok-bad-scope", []byte{0xa1}, "read", "some"); err == nil {
		t.Error("a token with env_scope 'some' was accepted")
	}
	if err := exec(ins, "tok-1", []byte{0xb0}, "read", "listed"); err != nil {
		t.Fatalf("insert tok-1: %v", err)
	}
	if err := exec(ins, "tok-dup", []byte{0xb0}, "write", "all"); err == nil {
		t.Error("a second token with the same hash was accepted")
	}
	if err := exec(ins, "tok-2", []byte{0xb1}, "write", "listed"); err != nil {
		t.Fatalf("insert tok-2: %v", err)
	}
	if err := exec(insertTestEnv, "env-b", "B"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO api_token_envs (token_id, env_id) VALUES ('tok-1', 'env-b')`,
		`INSERT INTO api_token_envs (token_id, env_id) VALUES ('tok-2', 'env-a')`,
	} {
		if err := exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var expires sql.NullInt64
	var lastIP string
	if err := s.Read.QueryRowContext(ctx, `SELECT expires_at, last_used_ip FROM api_tokens WHERE id = 'tok-1'`).Scan(&expires, &lastIP); err != nil {
		t.Fatal(err)
	}
	if expires.Valid || lastIP != "" {
		t.Errorf("a new token reads expires_at %v and last_used_ip %q; want NULL (never) and ''", expires, lastIP)
	}

	count := func(q string) int {
		t.Helper()
		var n int
		if err := s.Read.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}

	// The token's only environment goes: its row goes with it, and the token stays 'listed' with no rows.
	if err := exec(`DELETE FROM environments WHERE id = 'env-b'`); err != nil {
		t.Fatalf("delete env-b: %v", err)
	}
	if n := count(`SELECT count(*) FROM api_token_envs WHERE token_id = 'tok-1'`); n != 0 {
		t.Errorf("tok-1 keeps %d environment rows after its environment was deleted, want 0", n)
	}
	if n := count(`SELECT count(*) FROM api_tokens WHERE id = 'tok-1' AND env_scope = 'listed'`); n != 1 {
		t.Error("tok-1 is gone or no longer 'listed' after its environment was deleted")
	}

	// The token goes: its environment rows go with it, and the environment stays.
	if err := exec(`DELETE FROM api_tokens WHERE id = 'tok-2'`); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM api_token_envs WHERE token_id = 'tok-2'`); n != 0 {
		t.Errorf("tok-2 leaves %d environment rows behind, want 0", n)
	}

	// The rows the v0.3.1 database held are as they were.
	var u1, u2 string
	if err := s.Read.QueryRowContext(ctx, `SELECT username FROM users WHERE id = 'u-1'`).Scan(&u1); err != nil {
		t.Fatal(err)
	}
	if err := s.Read.QueryRowContext(ctx, `SELECT username FROM users WHERE id = 'u-2'`).Scan(&u2); err != nil {
		t.Fatal(err)
	}
	if u1 != "ada" || u2 != "bob" {
		t.Errorf("the users read %q and %q, want ada and bob", u1, u2)
	}
	var sessUser, sessIP string
	if err := s.Read.QueryRowContext(ctx, `SELECT user_id, ip FROM sessions WHERE public_id = 'pub-1'`).Scan(&sessUser, &sessIP); err != nil {
		t.Fatal(err)
	}
	if sessUser != "u-1" || sessIP != "192.0.2.1" {
		t.Errorf("the session reads user %q and ip %q, want u-1 and 192.0.2.1", sessUser, sessIP)
	}
	if n := count(`SELECT count(*) FROM environments WHERE id = 'env-a' AND name = 'A'`); n != 1 {
		t.Error("the environment is missing or changed")
	}
	if n := count(`SELECT count(*) FROM role_assignments WHERE id = 'ra-1' AND principal_type = 'user' AND principal_id = 'u-2' AND role_id = 'operator' AND env_id = 'env-a'`); n != 1 {
		t.Error("the role assignment is missing or changed")
	}
}

// upTo54 is the embedded migrations as far as 00054, the token schema of Phase 39, the last before the rotation
// columns (Phase 41).
func upTo54(t *testing.T) fstest.MapFS {
	t.Helper()
	m := upTo53(t)
	data, err := os.ReadFile("migrations/00054_api_tokens.sql") //nolint:gosec // a test reads the embedded migration file by its fixed name
	if err != nil {
		t.Fatal(err)
	}
	m["00054_api_tokens.sql"] = &fstest.MapFile{Data: data}
	return m
}

// migrateFrom54 opens a store, migrates it to 00054, runs setup on it, and migrates it on to the embedded latest. It
// returns the store and the version the second migration started from.
func migrateFrom54(t *testing.T, setup func(exec func(q string, args ...any))) (*store.Store, int64) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.4.0-pre", DataDir: dir, Migrations: upTo54(t)}); err != nil {
		t.Fatal(err)
	}
	setup(func(q string, args ...any) {
		t.Helper()
		if _, err := s.Write.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	})
	res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.4.0", DataDir: dir})
	if err != nil {
		t.Fatalf("migrate from 00054: %v", err)
	}
	return s, res.From
}

// upTo55 is the embedded migrations as far as 00055, the token rotation columns of Phase 41, the last before the
// service-account columns (Phase 42).
func upTo55(t *testing.T) fstest.MapFS {
	t.Helper()
	m := upTo54(t)
	data, err := os.ReadFile("migrations/00055_api_token_rotation.sql") //nolint:gosec // a test reads the embedded migration file by its fixed name
	if err != nil {
		t.Fatal(err)
	}
	m["00055_api_token_rotation.sql"] = &fstest.MapFile{Data: data}
	return m
}

// migrateFrom55 opens a store, migrates it to 00055, runs setup on it, and migrates it on to the embedded latest. It
// returns the store and the version the second migration started from.
func migrateFrom55(t *testing.T, setup func(exec func(q string, args ...any))) (*store.Store, int64) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.4.0-pre", DataDir: dir, Migrations: upTo55(t)}); err != nil {
		t.Fatal(err)
	}
	setup(func(q string, args ...any) {
		t.Helper()
		if _, err := s.Write.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	})
	res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.4.0", DataDir: dir})
	if err != nil {
		t.Fatalf("migrate from 00055: %v", err)
	}
	return s, res.From
}

// A schema-54 database holding a token migrates to the latest schema and the token still authenticates through the bearer path
// (Phase 41 D-09, research Pitfall 6).
func TestAPITokenRotationColumnsArriveOnA00054Database(t *testing.T) {
	ctx := context.Background()
	raw, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, from := migrateFrom54(t, func(exec func(string, ...any)) {
		exec(`INSERT INTO users (id, username, password_hash, created_at, updated_at, password_changed_at) VALUES ('u-1', 'ada', 'x', 1, 1, 1)`)
		exec(`INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by) VALUES ('tok-1', 'u-1', 'ci', ?, ?, 'read', 'all', 5, 'u-1')`,
			auth.HashToken(raw), auth.TokenHint(raw))
	})
	if from != 54 {
		t.Fatalf("migrated from %d, want 54", from)
	}
	if v, err := s.SchemaVersion(ctx); err != nil || v != 58 {
		t.Fatalf("SchemaVersion = %d, %v; want 58", v, err)
	}

	t.Run("the migrated token still authenticates", func(t *testing.T) {
		fixed := time.Unix(0, 100)
		b := auth.NewBearer(s, auth.BearerOptions{Now: func() time.Time { return fixed }, Enabled: func() bool { return true }})
		r := httptest.NewRequest(http.MethodGet, "/api/v1/environments", nil)
		p, err := b.Authenticate(r, raw)
		if err != nil || p == nil || p.ID != "u-1" || p.Token == nil || p.Token.ID != "tok-1" {
			t.Fatalf("Authenticate = %+v, %v; want the owner u-1 through token tok-1", p, err)
		}
	})

	exec := func(q string, args ...any) error {
		_, err := s.Write.ExecContext(ctx, q, args...)
		return err
	}
	const ins = `INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by, prev_hash) VALUES (?, 'u-1', 'ci', ?, 'h', 'read', 'all', 5, 'u-1', ?)`

	t.Run("the columns are the old fourteen then the three rotation columns", func(t *testing.T) {
		assertColumns(t, s, "api_tokens", []string{
			"id", "owner_id", "name", "hash", "hint", "mode", "env_scope", "created_at", "created_by",
			"expires_at", "revoked_at", "revoked_by", "last_used_at", "last_used_ip",
			"prev_hash", "prev_hint", "prev_expires_at",
		})
	})

	t.Run("the migrated row reads NULL for every rotation column", func(t *testing.T) {
		var h []byte
		var hint sql.NullString
		var exp sql.NullInt64
		if err := s.Read.QueryRowContext(ctx, `SELECT prev_hash, prev_hint, prev_expires_at FROM api_tokens WHERE id = 'tok-1'`).Scan(&h, &hint, &exp); err != nil {
			t.Fatal(err)
		}
		if h != nil || hint.Valid || exp.Valid {
			t.Errorf("the migrated token reads prev_hash %v, prev_hint %v, prev_expires_at %v; want all NULL", h, hint, exp)
		}
	})

	t.Run("many rows may have no previous hash", func(t *testing.T) {
		for i, id := range []string{"tok-n1", "tok-n2"} {
			if err := exec(ins, id, []byte{0xc0, byte(i)}, nil); err != nil {
				t.Fatalf("insert %s with prev_hash NULL: %v", id, err)
			}
		}
	})

	t.Run("two tokens cannot hold the same previous hash", func(t *testing.T) {
		if err := exec(ins, "tok-p1", []byte{0xd0}, []byte{0xee}); err != nil {
			t.Fatalf("insert tok-p1: %v", err)
		}
		err := exec(ins, "tok-p2", []byte{0xd1}, []byte{0xee})
		if err == nil {
			t.Fatal("a second token with the same non-NULL prev_hash was accepted")
		}
		if !strings.Contains(err.Error(), "UNIQUE constraint failed") {
			t.Errorf("the refusal reads %q, want a UNIQUE constraint error", err)
		}
	})

	t.Run("the unique index exists and prev_expires_at has none", func(t *testing.T) {
		rows, err := s.Read.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'api_tokens' AND name LIKE 'api_tokens_prev%'`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var got []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			got = append(got, name)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0] != "api_tokens_prev_hash" {
			t.Errorf("api_tokens has prev indexes %v, want only api_tokens_prev_hash", got)
		}
	})

	t.Run("a fresh database has the same columns and index", func(t *testing.T) {
		f := migratedFresh(t)
		assertColumns(t, f, "api_tokens", []string{
			"id", "owner_id", "name", "hash", "hint", "mode", "env_scope", "created_at", "created_by",
			"expires_at", "revoked_at", "revoked_by", "last_used_at", "last_used_ip",
			"prev_hash", "prev_hint", "prev_expires_at",
		})
		var n int
		if err := f.Read.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'api_tokens_prev_hash'`).Scan(&n); err != nil || n != 1 {
			t.Errorf("a fresh database has %d api_tokens_prev_hash indexes (%v), want 1", n, err)
		}
	})
}

// assertColumns checks a table has exactly the named columns, in order.
func assertColumns(t *testing.T, s *store.Store, table string, want []string) {
	t.Helper()
	rows, err := s.Read.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		got = append(got, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%s has columns %v, want %v", table, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s has columns %v, want %v", table, got, want)
		}
	}
}
