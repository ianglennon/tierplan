// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup

// Class says what a backup does with one database table (D-29).
type Class int

// Table classes.
const (
	// Included tables travel in a backup as they are, after sealed values are
	// re-wrapped and the audit chain is re-signed.
	Included Class = iota + 1
	// Excluded tables are never in a backup: they hold credentials that must
	// not leave the instance or state that only means something on it.
	Excluded
	// Special tables are written by the export and restore code itself, not
	// copied row by row.
	Special
)

// String names the class for test and log output.
func (c Class) String() string {
	switch c {
	case Included:
		return "included"
	case Excluded:
		return "excluded"
	case Special:
		return "special"
	default:
		return "unclassified"
	}
}

// Tables classifies every table of the migrated schema. A table missing here, or
// listed here but gone from the schema, fails TestEveryTableIsClassifiedForBackups,
// so a migration cannot add a table that a backup silently omits (T-03-12).
var Tables = map[string]Class{
	// Identity and access.
	"users":                    Included,
	"roles":                    Included,
	"role_assignments":         Included,
	"assignment_extras":        Included,
	"teams":                    Included,
	"team_members":             Included,
	"user_recent_environments": Included,
	"user_shell_prefs":         Included, // how each user likes to open a shell in an image; no secrets
	"owned_resources":          Included,

	// Environments and their agents.
	"environments": Included,
	"env_cas":      Included, // CA keys are sealed; RewrapAll moves them to the restoring instance's key
	"agents":       Included,
	"agent_blocks": Included,

	// The server's own TLS certificates (Phase 13.1): the key is sealed under the row's ID and
	// registered in vault.SealedColumns, so RewrapAll moves it on export and restore. That is what
	// keeps the agent pin (the key's hash) across a restore.
	"tls_certs": Included,

	// Let's Encrypt over HTTP-01 (Phase 14). The account key is sealed under its directory URL and
	// registered in vault.SealedColumns, so RewrapAll moves it with the rest; the state row carries the
	// ledger and the pause a restore sets; the runs are the history. An open order is the in-flight
	// work of the source instance, and a restore must not resurrect it: it is left out, and its
	// sealed certificate key (also registered) goes with it. The issued certificate is the tls_certs
	// row "acme", covered above.
	"acme_account": Included, // key_sealed is re-wrapped by RewrapAll
	"acme_state":   Included, // the ledger, the mode and the pause
	"acme_runs":    Included, // history
	"acme_orders":  Excluded, // an in-flight order never comes back with a restore

	// Let's Encrypt over DNS-01 (Phase 15). The Cloudflare token is sealed under its provider's name
	// and registered in vault.SealedColumns, so RewrapAll moves it and a restored instance can renew
	// after Resume. The record ledger holds the provider's own record IDs: a restored clone must never
	// delete records by the IDs of the install it was copied from, so it stays behind.
	"acme_dns_credentials": Included, // token_sealed is re-wrapped by RewrapAll
	"acme_dns_records":     Excluded, // a restored clone must never delete records by the source install's IDs

	// The HSTS toggle and the progress of its ramp (Phase 16). The toggle is the admin's choice and
	// travels; the ramp restarts on restore (16-12), because a restored clone may have a different
	// certificate history.
	"https_state": Included, // the toggle travels; the ramp restarts on restore (16-12)

	// The ingress model (Phase 18): the switch and its version, the domains, the reserved names, and the
	// claims and routes a stack's labels turned into. The domain's DNS token is sealed under the domain's
	// ID and registered in vault.SealedColumns, so RewrapAll moves it. The claims and routes are what a
	// restore must bring back, and nothing in them names a source-install resource the way
	// acme_dns_records does.
	"ingress_env":       Included, // access_logs, paused and the ensure state (Phase 24) travel too; a restore sets paused (24-13)
	"ingress_domains":   Included, // token_sealed is re-wrapped by RewrapAll
	"ingress_reserved":  Included,
	"ingress_hostnames": Included,
	"ingress_routes":    Included,

	// Per-hostname certificates (Phase 20). The certificate and its sealed key travel (key_sealed is sealed
	// under the row's ID and re-wrapped by RewrapAll); a restored instance is paused until a person resumes
	// it (D-32), so it never orders in the source install's name. The account key travels the same way.
	// The issuance ledger is the rate-limit budget, a property of the CA and the registered domain and not
	// of this instance (D-38). An open order is the in-flight work of the source instance and, like
	// acme_orders, never comes back with a restore; its sealed key goes with it.
	"ingress_certs":          Included, // the certificate and its sealed key; a restored instance is paused (D-32)
	"ingress_acme_account":   Included, // key_sealed is re-wrapped by RewrapAll
	"ingress_cert_state":     Included, // the pause and the terms acknowledgement
	"ingress_cert_issuances": Included, // the budget belongs to the CA and the registered domain, not the instance (D-38)
	"ingress_cert_orders":    Excluded, // an in-flight order never comes back with a restore, as acme_orders

	// The proxy nodes an environment enrolled over the ingress channel (Phase 22). A restored server
	// still recognises its nodes by their stored public keys, so the node rows travel; a node enrolled
	// after the backup was taken must enrol again. They hold no sealed column, so vault.SealedColumns
	// does not change. The join token table is classified with the credentials that never travel below.
	"ingress_nodes": Included,

	// The ingress deployment (Phase 24). The new ingress_env columns, access_logs, paused and the ensure
	// state, travel with ingress_env above, and a restore sets paused on every environment (24-13), so a
	// restored install observes before it manages. A pending wipe is a duty: the private keys it names are
	// still on those nodes after a restore, so a restored install keeps the duty to wipe them. It runs
	// only once the environment's ingress is resumed (paused is cleared).
	"ingress_pending_wipes": Included,

	// The virtual IP (Phase 26). The configuration travels; its key_sealed is sealed under the environment's
	// ID and re-wrapped by RewrapAll, so a backup carries only the sealed form. The move history is bounded
	// to 500 rows per environment and travels with the configuration.
	"ingress_vip":       Included, // key_sealed is re-wrapped by RewrapAll
	"ingress_vip_moves": Included, // the history travels with the configuration

	// Instance settings, the audit log and the backup schedule.
	"settings":        Included,
	"audit_log":       Included, // re-signed under the restoring instance's key
	"backup_schedule": Included, // the passphrase is sealed; RewrapAll moves it

	// Registry credentials (Phase 5): the secret column is sealed under the credential's ID and
	// registered in vault.SealedColumns, so RewrapAll moves it with the rest.
	"registry_credentials": Included,

	// Git connections (Phase 9): credentials and the repositories that use them. The credential's
	// token or private key is sealed under the credential's ID and registered in
	// vault.SealedColumns, so RewrapAll moves it with the rest. A repository holds an address, a
	// public CA bundle and the host key a person trusted; no secret.
	"git_credentials": Included, // secret_sealed is re-wrapped by RewrapAll
	"git_repos":       Included,

	// Restart-loop mutes (Phase 6): which flagged services and containers a user chose to stop
	// being told about. They belong to their environment and hold no secret; the thresholds are
	// columns of environments and travel with it.
	"restart_loop_mutes": Included,

	// Compose stacks (Phase 7): the stacks, their draft and revision snapshots, the files and
	// variables of each snapshot and the deploy history. Secret variables and secret files are
	// sealed under row-bound contexts and registered in vault.SealedColumns, so RewrapAll moves
	// their sealed values with the rest.
	"stacks":               Included,
	"stack_snapshots":      Included,
	"stack_snapshot_files": Included, // content_sealed is re-wrapped by RewrapAll
	"stack_snapshot_vars":  Included, // value_sealed is re-wrapped by RewrapAll
	"stack_deploys":        Included,

	// Git-backed stacks (Phase 9): a stack's repository, ref, folder and sync settings travel with it; the
	// webhook secret is sealed under the stack's ID and registered in vault.SealedColumns. The state of the
	// last check is derived, so a restored instance checks again rather than trusting a stale answer.
	"stack_git":       Included, // webhook_secret_sealed is re-wrapped by RewrapAll
	"stack_git_state": Excluded, // derived state, re-checked after a restore

	// The server's mirror of the Trivy vulnerability DB (Phase 31, D-17): which blob is promoted and how the
	// last checks went. A restored server mirrors again rather than trust an old row; the settings that
	// drive the mirror live in the Included settings table.
	"vuln_db_state": Excluded, // re-mirrored after a restore (Phase 31 D-17)

	// The scan service (Phase 32). The policy is configuration and travels: the instance defaults (one seeded
	// row, scanning off) and each environment's overrides, where a NULL field follows the default. No secret.
	// Everything else is derived by scanning: the latest result of each piece of image content, its findings,
	// its package inventory, the aliases from an engine's image ID to that content, and the backoff of holders
	// whose content is not known yet. A restored instance scans again rather than trust old rows (D-19).
	"vuln_scan_defaults":   Included,
	"vuln_scan_env_policy": Included,
	"vuln_results":         Excluded, // rebuilt by scanning (Phase 32 D-19)
	"vuln_findings":        Excluded, // rebuilt by scanning (Phase 32 D-19)
	"vuln_inventories":     Excluded, // rebuilt by scanning (Phase 32 D-19)
	"vuln_aliases":         Excluded, // rebuilt by scanning (Phase 32 D-19)
	"vuln_failures":        Excluded, // rebuilt by scanning (Phase 32 D-19)

	// The findings policy (Phase 33). The ignores (D-14), the ledger of findings the bell has raised, the bell's
	// per-environment baseline state and its mutes (D-16c) travel in a backup: the scan results are rebuilt by
	// scanning after a restore, and without the ledger the restore would raise every finding on them again. They
	// belong to their environment (or, for an all-environment ignore, to none) and hold no secret.
	"vuln_ignores":     Included,
	"vuln_notified":    Included,
	"vuln_alert_env":   Included,
	"vuln_alert_mutes": Included,

	// Networks and address pools (Phase 10): when TierPlan first saw each network and last saw it in use
	// (the orphan check's 24-hour grace clock, which the Phase 11 janitor reads too). It belongs to its
	// environment and holds no secret.
	"network_seen": Included,

	// What a person asked the janitor and the orphan check never to remove or list (Phase 11, D-12):
	// networks, containers and images in one table, which replaced the Phase 10 network_keeps table. An
	// older backup is migrated forward on restore, so its network keeps arrive here. It belongs to its
	// environment and holds no secret.
	"janitor_keeps": Included,

	// When the janitor first saw each image without a name (Phase 11, D-07), which its image grace period is
	// measured from. It is derived from what the engines show: a restored instance starts every clock again,
	// which can only delay a removal by one grace period, never bring one forward.
	"image_dangling_seen": Excluded,

	// When TierPlan first saw each image on each node (Phase 48, D-04), which a bulk delete of unused images goes
	// by where the engine has no time of its own. It is derived from what the engines show: a restored instance
	// starts every hour again, which can only delay a bulk delete.
	"image_first_seen": Excluded,

	// The janitor's record (Phase 11): each run and every item it removed or failed to remove, so
	// what was cleaned up and by whom survives a restore. Both belong to their environment and hold
	// no secret.
	"janitor_runs":      Included,
	"janitor_run_items": Included,
	// The crash evidence saved before a crashed container was removed: why it stopped and the masked, capped tail
	// of its log. It belongs to its run and goes with it.
	"janitor_evidence": Included,

	// The janitor's policy (Phase 11): the instance defaults (one seeded row), each environment's
	// overrides and each swarm node's. A NULL field follows the level above, so nothing here is a
	// copy of a default. No secret.
	"janitor_defaults":    Included,
	"janitor_env_policy":  Included,
	"janitor_node_policy": Included,

	// What the registries last answered about the tag of each image (Phase 12, D-04): the digest, per
	// platform, and when and how the last check ended, keyed by registry, repository, tag and the
	// credential that asked. Badges survive a restore and the fleet view loads without calling a
	// registry. It is matched to the running digests live, so it states no fact about Docker, and it
	// holds no credential and no registry text.
	"image_checks": Included,

	// When each environment is checked for image updates (Phase 12, D-01): the instance defaults (one
	// seeded row, every 6 hours) and each environment's overrides. A NULL field follows the default, so
	// nothing here is a copy of a default. No secret.
	"image_update_defaults":   Included,
	"image_update_env_policy": Included,

	// What a person asked TierPlan to stop offering image updates for (Phase 12, D-15, D-16): skips of one
	// remote version of a workload and ignores of an image or a workload, each in one environment. They
	// are a person's choices, not derived, and hold no secret.
	"image_update_ignores": Included,

	// The record of every image update (Phase 12, IMG-06): which environment, workload and images, the
	// state it ended in, who ran it and the revisions it wrote, so what was updated and by whom survives
	// a restore. It belongs to its environment and holds no credential.
	"image_update_runs": Included,

	// The digest an image update last failed with, per workload (Phase 12, D-14): so a badge keeps saying
	// "Update failed, rolled back" for that exact digest and the update is not offered again until a newer
	// one appears. It belongs to its environment and holds no credential.
	"image_update_failures": Included,

	// Credentials and state that must not travel: a restored instance starts with
	// no sessions, no outstanding invite or reset links, no agent join tokens and
	// an empty run history.
	"sessions":        Excluded,
	"user_links":      Excluded,
	"env_join_tokens": Excluded,
	// A join token never travels: a restored server is enrolled into with a new token, as for agents.
	"ingress_join_tokens": Excluded,
	"backup_runs":         Excluded,
	// API tokens never travel: a restored instance starts with none (CP-9).
	"api_tokens":     Excluded,
	"api_token_envs": Excluded,
	// The record of jobs and the idempotency keys of their starts (Phase 49, D-09): what this instance was doing, with
	// keyed hashes made under its own master key. A restored instance starts with none.
	"jobs":             Excluded,
	"idempotency_keys": Excluded,
	// What the release check found (Phase 50, D-31): derived from the registry and checked again after a restore. The
	// restore also deletes any row of them that a file carries.
	"release_check_state": Excluded,
	"release_versions":    Excluded,

	// A rollout of an update and its rows (Phase 54, D-30): belongs to this install's own update. A restored server may
	// be on another version and its hosts in any state, so an old hold would be wrong. The restore also deletes any row
	// of them that a file carries.
	"rollout_runs":       Excluded,
	"rollout_components": Excluded,

	// Bookkeeping written by the export and restore code itself.
	"app_meta":         Special, // instance identity and the audit-prune anchor; carried by hand
	"goose_db_version": Special, // the schema version; the backup records it in its header
	"sqlite_sequence":  Special, // SQLite's AUTOINCREMENT counters; present only if a table uses AUTOINCREMENT
}
