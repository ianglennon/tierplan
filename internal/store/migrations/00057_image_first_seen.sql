-- SPDX-License-Identifier: Apache-2.0
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- When TierPlan first saw each image on each node (Phase 48, D-04).
--
-- A bulk delete of unused images leaves alone an image that arrived or was tagged less than an hour ago. The
-- engine's own time of that (Metadata.LastTagTime) is not enough: the classic image store leaves it empty after a
-- pull and after a load, and an image's creation time is when it was built. So TierPlan keeps its own time for
-- every image, and uses it where the engine has none.
--
-- The table is derived from what the engines show: a row is made the first time a read finds the image on its node
-- and is deleted when the image is gone from a node that reported, so an image pulled again starts a new hour. It is
-- left out of backups, because a restored instance that starts every hour again can only delay a delete.
--
-- node_id is the ID of the node the image is on. first_seen_at is UTC unix nanoseconds.

-- +goose Up
CREATE TABLE image_first_seen (
    env_id        TEXT NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    node_id       TEXT NOT NULL,
    image_id      TEXT NOT NULL,
    first_seen_at INTEGER NOT NULL,
    PRIMARY KEY (env_id, node_id, image_id)
);

-- +goose Down
-- The runner never runs a Down section (D-84: store.Migrate refuses a downgrade); this follows the convention.
DROP TABLE image_first_seen;
