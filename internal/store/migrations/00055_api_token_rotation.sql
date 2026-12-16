-- SPDX-License-Identifier: Apache-2.0
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- Token rotation (Phase 41, D-09): the previous secret of a rotated token, kept for a short overlap.
--
-- A rotated token keeps its row, so its ID, its environments and its audit trail stay put. The old secret moves
-- into prev_* and works until prev_expires_at; a second rotation inside the overlap replaces prev_*.
--
-- api_tokens gains:
--   prev_hash        the SHA-256 of the previous secret, never the secret itself. NULL when there is no
--                    overlap. It is UNIQUE (through the index below), so one presented hash matches at most one
--                    token's previous secret.
--   prev_hint        the display hint of the previous secret. NULL when there is no overlap.
--   prev_expires_at  INTEGER UTC unix nanoseconds: the previous secret works while now is before it. NULL when
--                    there is no overlap. No index: the end of the overlap is a time comparison at lookup (D-10).
--
-- All three are NULL by default, so every existing row reads NULL and its token keeps working.
--
-- SQLite refuses ALTER TABLE ADD COLUMN with a UNIQUE constraint, so the uniqueness of prev_hash is a unique
-- index, which allows many NULLs and refuses two equal non-NULL values.

-- +goose Up
ALTER TABLE api_tokens ADD COLUMN prev_hash BLOB;
ALTER TABLE api_tokens ADD COLUMN prev_hint TEXT;
ALTER TABLE api_tokens ADD COLUMN prev_expires_at INTEGER;

CREATE UNIQUE INDEX api_tokens_prev_hash ON api_tokens (prev_hash);

-- +goose Down
-- The runner never runs a Down section (D-84: store.Migrate refuses a downgrade); this follows the convention of
-- 00036 to 00054. Only the index is dropped: removing the three columns needs ALTER TABLE DROP COLUMN, which a
-- section that never runs does not need to carry.
DROP INDEX api_tokens_prev_hash;
