/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: GetAPITokenForAdminRevoke :one
-- One unrevoked token by ID, whoever owns it, with the kind of its owner (D-09). The owner's state is not
-- checked: an admin revokes the token of a disabled account too.
SELECT t.id, t.name, t.owner_id, u.kind AS owner_kind
FROM api_tokens t
JOIN users u ON u.id = t.owner_id
WHERE t.id = ? AND t.revoked_at IS NULL;
