-- SPDX-License-Identifier: Apache-2.0
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- Service accounts (Phase 42, D-01 to D-03, AM-01, AM-02): a users row of kind 'service' that cannot sign in.
--
-- A service account is a principal for automation. It owns API tokens, takes role assignments and team
-- memberships like a person, but it has no password, no session, no invite and never the instance-admin flag. The
-- database holds those rules, so a handler that writes the wrong row cannot break them.
--
-- users gains:
--   kind         'user' for a person, 'service' for a service account. Every existing row reads 'user'. The CHECK
--                allows only those two values and says that a 'service' row has instance_admin = 0 and an empty
--                password_hash (D-02). A 'user' row is unconstrained, so existing rows, including an invited user
--                whose hash is empty, are untouched.
--   description  free text of the service account (what it is for). Empty for a person.
--   created_by   the ID of the admin who created the service account. Empty for a person, and no foreign key: it
--                is history, read for display, and must survive the admin being deleted.
--
-- SQLite validates a CHECK on ADD COLUMN against existing rows, and the CHECK short-circuits on kind = 'user'.
-- Because the CHECK names instance_admin and password_hash, it is evaluated again on any UPDATE of those columns.
--
-- Two triggers hold what a CHECK cannot:
--   users_kind_immutable   kind never changes. Without it an invited human (empty hash, not admin) could be turned
--                          into a service account, or a service account back into a person. A BEFORE trigger fires
--                          ahead of the CHECK, so a kind change on an admin reports this message.
--   user_links_human_only  a user_links row (invite or password reset) is refused for a service account.

-- +goose Up
ALTER TABLE users ADD COLUMN kind TEXT NOT NULL DEFAULT 'user'
    CHECK (kind IN ('user', 'service') AND (kind = 'user' OR (instance_admin = 0 AND password_hash = '')));
ALTER TABLE users ADD COLUMN description TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN created_by TEXT NOT NULL DEFAULT '';

-- +goose StatementBegin
CREATE TRIGGER users_kind_immutable BEFORE UPDATE OF kind ON users
WHEN OLD.kind <> NEW.kind
BEGIN
    SELECT RAISE(ABORT, 'users.kind never changes');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER user_links_human_only BEFORE INSERT ON user_links
WHEN (SELECT kind FROM users WHERE id = NEW.user_id) = 'service'
BEGIN
    SELECT RAISE(ABORT, 'a service account takes no invite or reset link');
END;
-- +goose StatementEnd

-- +goose Down
-- The runner never runs a Down section (D-84: store.Migrate refuses a downgrade); this follows the convention of
-- 00036 to 00055. Only the triggers are dropped: removing the three columns needs ALTER TABLE DROP COLUMN, which a
-- section that never runs does not need to carry.
DROP TRIGGER user_links_human_only;
DROP TRIGGER users_kind_immutable;
