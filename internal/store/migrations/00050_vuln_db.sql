-- SPDX-License-Identifier: AGPL-3.0-or-later
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- The server's mirror of the Trivy vulnerability DB (Phase 31, D-17): one row per DB schema in use. The
-- blobs live on disk under <data>/vulndb/<schema>/; this table says which one is promoted and how the last
-- checks went. It is state, not configuration: it is excluded from backups, so a restored server starts
-- unfilled and mirrors again instead of trusting an old row. The settings are in the settings table.
--
-- Every instant is INTEGER unix nanoseconds, 0 meaning "not set".
--
-- vuln_db_state:
--   schema                the DB schema this row describes (2 today). Rows exist only for a schema that is
--                         in use (D-16): the server's own scanner pin plus any schema an agent reported.
--   upstream_ref          the reference the last check or promotion read from, for the "where from" line.
--   manifest_digest       the manifest digest last read from upstream_ref, so a HEAD that answers the same
--                         digest skips the manifest GET (D-13).
--   digest                the promoted blob's OCI layer digest; '' means the schema has never been filled.
--   size                  the promoted blob's compressed size in bytes.
--   sha256                the hex part of digest, kept as its own column because D-17 names it.
--   unpacked_size         the promoted blob's unpacked size, which promotion check 3 compares the next
--                         build against (D-15).
--   built_at              metadata.json UpdatedAt of the promoted blob; check 5 needs the next one to be
--                         strictly newer.
--   fetched_at            when the promoted blob was downloaded.
--   last_check_at         when upstream was last asked, whether or not that changed anything.
--   last_error_code       why the last check or promotion failed: '' for none, else one of the ten D-15
--                         codes. A failure never touches the promoted columns above.
--   last_error_detail     a short human line for last_error_code.
--   consecutive_failures  failed checks since the last good one; 0 after a promotion or any check that
--                         found nothing new (which also clears last_error_code and last_error_detail).
--   prev_digest           the digest promoted before this one: the blob kept for rollback.
--   last_reported_at      when a server scanner pin or an agent hello last named this schema; a schema not
--                         reported for 14 days is dropped (D-16).
--   refusal_code          the code an agent gave when it refused the promoted blob (D-15), recorded
--                         against digest; '' when none did.
--   refusal_count         how many refusals have been recorded against digest.
--   updated_at            when the row was last written.
--
-- The columns beyond D-17's list serve the HEAD-first skip (manifest_digest), D-15 check 3
-- (unpacked_size), the rollback blob (prev_digest), D-16's 14-day drop (last_reported_at) and D-15's agent
-- refusals (refusal_code, refusal_count).

-- +goose Up
CREATE TABLE vuln_db_state (
    schema               INTEGER PRIMARY KEY CHECK (schema BETWEEN 1 AND 1000),
    upstream_ref         TEXT    NOT NULL DEFAULT '',
    manifest_digest      TEXT    NOT NULL DEFAULT '',
    digest               TEXT    NOT NULL DEFAULT '',
    size                 INTEGER NOT NULL DEFAULT 0,
    sha256               TEXT    NOT NULL DEFAULT '',
    unpacked_size        INTEGER NOT NULL DEFAULT 0,
    built_at             INTEGER NOT NULL DEFAULT 0,
    fetched_at           INTEGER NOT NULL DEFAULT 0,
    last_check_at        INTEGER NOT NULL DEFAULT 0,
    last_error_code      TEXT    NOT NULL DEFAULT '' CHECK (last_error_code IN
        ('', 'fetch_failed', 'digest_mismatch', 'truncated', 'bad_layout', 'size_out_of_band',
         'wrong_schema', 'older_build', 'bad_db_file', 'signature_invalid', 'no_space')),
    last_error_detail    TEXT    NOT NULL DEFAULT '',
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    prev_digest          TEXT    NOT NULL DEFAULT '',
    last_reported_at     INTEGER NOT NULL DEFAULT 0,
    refusal_code         TEXT    NOT NULL DEFAULT '',
    refusal_count        INTEGER NOT NULL DEFAULT 0,
    updated_at           INTEGER NOT NULL DEFAULT 0
);

-- +goose Down
DROP TABLE vuln_db_state;
