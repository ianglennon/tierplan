-- SPDX-License-Identifier: Apache-2.0
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- API tokens (Phase 39, D-11): the schema only. Nothing in Phase 39 reads or writes these tables; Phase 40 mints,
-- looks up and revokes tokens against them, and later phases add what they need with their consumers.
--
-- Every instant is INTEGER UTC unix nanoseconds, as for users and sessions.
--
-- api_tokens: one personal API token.
--   id                   the token's own ID.
--   owner_id             the user the token acts as. No cascade: a user is tombstoned, never deleted, so a hard
--                        delete of a user who holds tokens fails closed.
--   name                 the owner's label for it.
--   hash                 the SHA-256 of the secret, never the secret itself, so a copy of the database holds no
--                        usable token.
--   hint                 a display hint; Phase 40 decides its content. No token prefix is encoded here.
--   mode                 'read' or 'write'.
--   env_scope            'all', or 'listed' for exactly the environments in api_token_envs. A 'listed' token
--                        with no rows there grants nothing (D-10), and deleting its environments never widens
--                        it to 'all'.
--   created_at, created_by
--                        when it was made and by whom.
--   expires_at           when it ends; NULL means never.
--   revoked_at, revoked_by
--                        when and by whom it was revoked; NULL while it is live.
--   last_used_at, last_used_ip
--                        when and from where it was last used; NULL and '' until then.
--
-- api_token_envs: the environments of a 'listed' token. A row goes with its token and with its environment.
--
-- Users gain no kind column here: that is Phase 42's.
--
-- Neither table travels in a backup (CP-9): a restored instance starts with no tokens.

-- +goose Up
CREATE TABLE api_tokens (
    id           TEXT    PRIMARY KEY,
    owner_id     TEXT    NOT NULL REFERENCES users (id),
    name         TEXT    NOT NULL,
    hash         BLOB    NOT NULL UNIQUE,
    hint         TEXT    NOT NULL,
    mode         TEXT    NOT NULL CHECK (mode IN ('read', 'write')),
    env_scope    TEXT    NOT NULL CHECK (env_scope IN ('all', 'listed')),
    created_at   INTEGER NOT NULL,
    created_by   TEXT    NOT NULL,
    expires_at   INTEGER,
    revoked_at   INTEGER,
    revoked_by   TEXT,
    last_used_at INTEGER,
    last_used_ip TEXT    NOT NULL DEFAULT ''
);

CREATE INDEX api_tokens_owner ON api_tokens (owner_id);

CREATE TABLE api_token_envs (
    token_id TEXT NOT NULL REFERENCES api_tokens (id) ON DELETE CASCADE,
    env_id   TEXT NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    PRIMARY KEY (token_id, env_id)
);

CREATE INDEX api_token_envs_env ON api_token_envs (env_id);

-- +goose Down
-- The runner never runs a Down section (D-84: store.Migrate refuses a downgrade); this follows the convention of
-- 00036 to 00053 (D-11 as amended on 2026-12-15).
DROP TABLE api_token_envs;
DROP TABLE api_tokens;
