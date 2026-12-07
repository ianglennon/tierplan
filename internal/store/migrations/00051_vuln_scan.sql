-- SPDX-License-Identifier: AGPL-3.0-or-later
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- The scan service's persisted side (Phase 32): the two-level policy, the latest result of each piece of
-- image content, its raw findings, the package inventory a re-match reads, the aliases that map what an
-- engine calls an image to the content key, and the backoff of a holder whose key is not known yet.
--
-- Every instant is INTEGER unix nanoseconds, 0 meaning "not set".
--
-- Two tables are configuration and travel in a backup: vuln_scan_defaults and vuln_scan_env_policy. The
-- other five are state rebuilt by scanning (Phase 32 D-19) and are excluded. What is "waiting" or "running"
-- is never stored here: that lives only in the in-memory queue (D-14), so a restart cannot leave a row in
-- such a state. Which node holds which image is not stored either: Docker is the source of truth for that.
--
-- vuln_scan_defaults: the instance defaults, always exactly one row (D-17a), seeded with the policy of an
-- environment nobody has configured: scanning off (opt-in), daily at 03:30 server time.
--   enabled              1 when the environments that follow the default scan on a schedule.
--   schedule             a five-field cron expression, read in the server's time zone (D-18).
--   schedule_preset      the name the page shows it by: hourly, every_6h, daily, weekly or custom.
--   memory_bytes         a lower memory limit for a scan job (D-17); 0 means the agent's own ceiling.
--   nano_cpus            a lower CPU limit in billionths of a CPU; 0 means the agent's ceiling.
--   max_image_bytes      the largest image a job exports; 0 means the agent's ceiling.
--   budget_seconds       the time budget of one job; 0 means the agent's ceiling.
--   env_cap              how many scans one environment runs at once (D-13), 1 to 16.
--   global_cap           how many scans run at once across all environments (D-13), 1 to 16.
--   rematch_concurrency  how many re-matches run at once (D-10), 1 to 8.
--   version              counts the saves, so a save made from a stale read is refused.
--   updated_by           who saved it last; updated_at when (0 for the seeded row).
--
-- vuln_scan_env_policy: one environment's overrides. A missing row and a row of NULLs both mean "follow
-- every default". schedule and schedule_preset are set together or not at all.
--   env_id               the environment, and the row goes with it.
--   enabled              NULL follows the default; 0 stops the scheduled passes (a person can still scan
--                        on demand); 1 runs them.
--   schedule             NULL follows the default.
--   schedule_preset      the name of schedule; NULL together with schedule.
--   share_results        NULL means on (D-03): 1 lets this environment's results serve every environment
--                        that holds the same content; 0 keeps them for this environment alone.
--   memory_bytes, nano_cpus, max_image_bytes, budget_seconds
--                        NULL follows the default; a value only lowers the agent's ceiling (D-17).
--   version              0 while the environment has no row; each save counts one up, so a save made from a
--                        stale read is refused.
--   updated_by           who saved it last; updated_at when.
--
-- vuln_results: the latest result per piece of content and scope (D-25): one header, replaced atomically by
-- the next full scan or re-match. There is no history table.
--   id                   the row's own ID, which the findings and the inventory reference.
--   digest, platform     the content key (D-04): the image's config digest and the platform it was built
--                        for. Never an image name, a tag or an engine's own ID.
--   scope                'shared' for a result every environment that holds the content may read, or the ID
--                        of one environment that does not share its results (D-03). With digest and
--                        platform it is the natural key.
--   manifest_digest      the manifest digest the scan saw, recorded beside the key; '' when not known.
--   status               scanned (findings are stored), failed (the last attempt failed and may be tried
--                        again) or unscannable (it will not be tried again until something changes).
--   via                  scan for a full scan, rematch for a re-evaluation of the stored inventory against
--                        a newer DB (D-01, D-09), so a re-match is never presented as a full scan.
--   source_env_id        D-01: the environment whose holder produced the result.
--   source_agent_id      D-01: the agent that produced it; a revoked agent marks its results (D-03).
--   source_node_id       D-01: the swarm node ID or engine ID of the holder.
--   scanner_name, scanner_version, scanner_digest
--                        D-01: the scanner and the pin digest the agent reported.
--   db_schema            D-01: the DB schema of the scan.
--   db_built_at          D-01: the DB build the findings were matched against; a result older than the
--                        mirror's build is due a re-match (D-10).
--   scanned_at           D-01: when the scan or re-match ended.
--   os_family, os_name   the operating system the scanner detected; '' when none.
--   os_eosl              1 when that operating system is past end of support life.
--   analysable           1 when an OS or any package was detected; 0 is "nothing to analyse", which is not
--                        the same as clean.
--   count_critical, count_high, count_medium, count_low, count_unknown
--                        findings by severity, so a list needs no read of vuln_findings.
--   source_revoked       1 when the agent that produced the result was revoked or retired (D-03); it stays
--                        visible, marked, until a scan replaces it.
--   stale_db             1 when a re-match is due but no holder has a DB at least as new as the mirror's
--                        (D-10a).
--   last_attempt_at, last_error, attempts, next_attempt_at
--                        D-15: when the last attempt ran, the code it ended with ('' for a success), how
--                        many content-bound failures in a row there have been, and the earliest time the
--                        next attempt is allowed (0 means at the next pass).
--   backoff_scanner_version, backoff_limits
--                        D-15: the scanner version and the environment's limits the backoff was recorded
--                        under; a change of either resets it.
--   last_rematch_at      when a re-match last wrote this result (D-10 pacing: one per key per 24 hours).
--   first_seen_at        when the content was first seen; kept by every later write.
--   last_seen_at         when a pass of an environment that holds the content last saw it; a result not
--                        seen for 30 days is deleted (D-25).
--
-- vuln_findings: the raw findings of a result, deleted with it. cvss is the agent-normalised CVSS map as
-- JSON with every source, version and vector (30 D-18), so a later score rule needs no re-scan; '' when the
-- finding has no score.
--   result_id            the result the finding belongs to.
--   vuln_id              the advisory ID (CVE-..., GHSA-...).
--   pkg, pkg_type        the package and its type (os, python, node, ...).
--   installed, fixed     the installed version and the first fixed one; fixed is '' when none is known.
--   status               the scanner's own status word ('' when none).
--   severity             the scanner's severity word.
--   data_source          where the advisory came from; '' when not named.
--
-- vuln_inventories: the compact package inventory of a result, gzip-compressed, that a re-match reads
-- instead of exporting the image again (D-07). It is internal input and is never shown or downloaded.
--   result_id            the result it belongs to, and it goes with it.
--   gz                   the compressed inventory.
--   size                 the length of gz in bytes (at most 8 MiB).
--   sha256               the hex sha256 of gz, checked again before a re-match sends it.
--   created_at           when it was stored.
--
-- vuln_aliases: what an engine calls an image, mapped to the content key (D-04, D-04a). Before the first
-- export the server knows only an inspect ID and a platform. A row is written only from one ingested,
-- matched report for that inspect ID, so it has no source column: the report is the source. It is scoped
-- like a result, so an environment that does not share cannot redirect another's planning.
--   scope, inspect_id, platform
--                        the primary key: the result scope, the ID the holder's engine names the image
--                        by, and the platform. platform is also the platform of the key.
--   store_kind           classic, containerd, or '' when the holder's store kind was not known; informational
--                        only and never read to resolve a key.
--   digest               the config digest of the key the alias resolves to.
--   learned_at           when the alias was first written; last_seen_at when a pass last saw its holder
--                        (an alias not seen for 30 days is deleted, D-25).
--
-- vuln_failures: the backoff (D-15) of a holder whose content key is not known yet: a failure before the
-- first export has no key to hold a header under, and a pre-send grouping value is never stored as a key
-- (D-04). So the row is keyed by what the holder's own engine names the image: its inspect ID and platform,
-- in a scope. It is per content in a scope, not per agent, as the result header's backoff is: a failure
-- bound to the content (too large, timeout) on one holder also holds back another holder of the same
-- inspect ID. The row goes when a report for that holder is ingested.
--   scope, inspect_id, platform
--                        the primary key, as for vuln_aliases.
--   env_id               the environment of the holder that failed.
--   last_attempt_at, last_error, attempts, next_attempt_at
--                        as the same columns of vuln_results.
--   scanner_version, limits
--                        the scanner version and limits the backoff was recorded under (D-15).
--   last_seen_at         when a pass last saw the holder; a row not seen for 30 days is deleted (D-25).

-- +goose Up
CREATE TABLE vuln_scan_defaults (
    id                  INTEGER PRIMARY KEY CHECK (id = 1),
    enabled             INTEGER NOT NULL,
    schedule            TEXT    NOT NULL,
    schedule_preset     TEXT    NOT NULL,
    memory_bytes        INTEGER NOT NULL DEFAULT 0,
    nano_cpus           INTEGER NOT NULL DEFAULT 0,
    max_image_bytes     INTEGER NOT NULL DEFAULT 0,
    budget_seconds      INTEGER NOT NULL DEFAULT 0,
    env_cap             INTEGER NOT NULL DEFAULT 2 CHECK (env_cap BETWEEN 1 AND 16),
    global_cap          INTEGER NOT NULL DEFAULT 4 CHECK (global_cap BETWEEN 1 AND 16),
    rematch_concurrency INTEGER NOT NULL DEFAULT 2 CHECK (rematch_concurrency BETWEEN 1 AND 8),
    version             INTEGER NOT NULL DEFAULT 1,
    updated_by          TEXT    NOT NULL DEFAULT '',
    updated_at          INTEGER NOT NULL DEFAULT 0
);

INSERT INTO vuln_scan_defaults (id, enabled, schedule, schedule_preset)
VALUES (1, 0, '30 3 * * *', 'daily');

CREATE TABLE vuln_scan_env_policy (
    env_id          TEXT PRIMARY KEY REFERENCES environments (id) ON DELETE CASCADE,
    enabled         INTEGER,
    schedule        TEXT,
    schedule_preset TEXT,
    share_results   INTEGER,
    memory_bytes    INTEGER,
    nano_cpus       INTEGER,
    max_image_bytes INTEGER,
    budget_seconds  INTEGER,
    version         INTEGER NOT NULL DEFAULT 0,
    updated_by      TEXT    NOT NULL DEFAULT '',
    updated_at      INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE vuln_results (
    id                      INTEGER PRIMARY KEY,
    digest                  TEXT    NOT NULL,
    platform                TEXT    NOT NULL,
    scope                   TEXT    NOT NULL CHECK (scope <> ''),
    manifest_digest         TEXT    NOT NULL DEFAULT '',
    status                  TEXT    NOT NULL CHECK (status IN ('scanned', 'failed', 'unscannable')),
    via                     TEXT    NOT NULL DEFAULT 'scan' CHECK (via IN ('scan', 'rematch')),
    source_env_id           TEXT    NOT NULL DEFAULT '',
    source_agent_id         TEXT    NOT NULL DEFAULT '',
    source_node_id          TEXT    NOT NULL DEFAULT '',
    scanner_name            TEXT    NOT NULL DEFAULT '',
    scanner_version         TEXT    NOT NULL DEFAULT '',
    scanner_digest          TEXT    NOT NULL DEFAULT '',
    db_schema               INTEGER NOT NULL DEFAULT 0,
    db_built_at             INTEGER NOT NULL DEFAULT 0,
    scanned_at              INTEGER NOT NULL DEFAULT 0,
    os_family               TEXT    NOT NULL DEFAULT '',
    os_name                 TEXT    NOT NULL DEFAULT '',
    os_eosl                 INTEGER NOT NULL DEFAULT 0,
    analysable              INTEGER NOT NULL DEFAULT 0,
    count_critical          INTEGER NOT NULL DEFAULT 0,
    count_high              INTEGER NOT NULL DEFAULT 0,
    count_medium            INTEGER NOT NULL DEFAULT 0,
    count_low               INTEGER NOT NULL DEFAULT 0,
    count_unknown           INTEGER NOT NULL DEFAULT 0,
    source_revoked          INTEGER NOT NULL DEFAULT 0,
    stale_db                INTEGER NOT NULL DEFAULT 0,
    last_attempt_at         INTEGER NOT NULL DEFAULT 0,
    last_error              TEXT    NOT NULL DEFAULT '',
    attempts                INTEGER NOT NULL DEFAULT 0,
    next_attempt_at         INTEGER NOT NULL DEFAULT 0,
    backoff_scanner_version TEXT    NOT NULL DEFAULT '',
    backoff_limits          TEXT    NOT NULL DEFAULT '',
    last_rematch_at         INTEGER NOT NULL DEFAULT 0,
    first_seen_at           INTEGER NOT NULL DEFAULT 0,
    last_seen_at            INTEGER NOT NULL DEFAULT 0,
    UNIQUE (digest, platform, scope)
);

CREATE INDEX vuln_results_source_agent ON vuln_results (source_agent_id);
CREATE INDEX vuln_results_last_seen ON vuln_results (last_seen_at);
CREATE INDEX vuln_results_db_built ON vuln_results (db_built_at);

CREATE TABLE vuln_findings (
    result_id   INTEGER NOT NULL REFERENCES vuln_results (id) ON DELETE CASCADE,
    vuln_id     TEXT    NOT NULL CHECK (vuln_id <> ''),
    pkg         TEXT    NOT NULL,
    pkg_type    TEXT    NOT NULL,
    installed   TEXT    NOT NULL,
    fixed       TEXT    NOT NULL DEFAULT '',
    status      TEXT    NOT NULL DEFAULT '',
    severity    TEXT    NOT NULL,
    cvss        TEXT    NOT NULL DEFAULT '',
    data_source TEXT    NOT NULL DEFAULT ''
);

CREATE INDEX vuln_findings_result ON vuln_findings (result_id);

CREATE TABLE vuln_inventories (
    result_id  INTEGER PRIMARY KEY REFERENCES vuln_results (id) ON DELETE CASCADE,
    gz         BLOB    NOT NULL,
    size       INTEGER NOT NULL,
    sha256     TEXT    NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE TABLE vuln_aliases (
    scope        TEXT    NOT NULL CHECK (scope <> ''),
    inspect_id   TEXT    NOT NULL,
    platform     TEXT    NOT NULL,
    store_kind   TEXT    NOT NULL DEFAULT '' CHECK (store_kind IN ('', 'classic', 'containerd')),
    digest       TEXT    NOT NULL,
    learned_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL,
    PRIMARY KEY (scope, inspect_id, platform)
);

CREATE INDEX vuln_aliases_last_seen ON vuln_aliases (last_seen_at);

CREATE TABLE vuln_failures (
    scope           TEXT    NOT NULL CHECK (scope <> ''),
    inspect_id      TEXT    NOT NULL,
    platform        TEXT    NOT NULL,
    env_id          TEXT    NOT NULL DEFAULT '',
    last_attempt_at INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT    NOT NULL DEFAULT '',
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    scanner_version TEXT    NOT NULL DEFAULT '',
    limits          TEXT    NOT NULL DEFAULT '',
    last_seen_at    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (scope, inspect_id, platform)
);

CREATE INDEX vuln_failures_last_seen ON vuln_failures (last_seen_at);

-- +goose Down
DROP TABLE vuln_failures;
DROP TABLE vuln_aliases;
DROP TABLE vuln_inventories;
DROP TABLE vuln_findings;
DROP TABLE vuln_results;
DROP TABLE vuln_scan_env_policy;
DROP TABLE vuln_scan_defaults;
