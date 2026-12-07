// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package vulnscan is the server's scan service (Phase 32): the scan policy, the
// in-memory queue with its caps, the planner that picks a holder for each piece of
// content, the periodic passes, ingest and storage of results, re-evaluation against
// a newly promoted DB, backoff, retention and GC.
//
// Docker is never mirrored. Which images exist and where is computed live from the
// environments' snapshots; the only things stored are TierPlan's own derived results,
// keyed by content (a config digest and a platform, see Key) and never by the name or
// ID an engine gives an image. Queued and scanning exist only in memory, so a restart
// cannot leave a stored row stuck in either state.
//
// This file set is built up by plan: identity types (key.go) and the queue
// (queue.go) first; the planner, ingest, store and schedules follow.
package vulnscan
