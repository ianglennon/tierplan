/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: TouchAPITokenUsed :exec
-- Records a token's last use. It never moves the instant backwards, so a late flush of an
-- older batch cannot undo a newer one (D-13).
UPDATE api_tokens SET last_used_at = sqlc.arg(used_at), last_used_ip = sqlc.arg(used_ip)
WHERE id = sqlc.arg(id) AND (last_used_at IS NULL OR last_used_at < sqlc.arg(used_at));
