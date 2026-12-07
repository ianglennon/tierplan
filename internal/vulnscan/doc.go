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
// Where things are: key.go (the content key and hint), queue.go (the in-memory queue and its caps), planner.go
// (late-bound holder choice), holders.go (live holders), service.go (the dispatcher that runs an item through the
// hub), ingest.go (the trust boundary of a report) and store.go (results, findings, inventories, aliases and
// backoff), backoff.go, policy.go and source.go (the scan policy and its cache), periodic.go (scheduled passes),
// ondemand.go (on-demand scans), rematch.go (re-evaluation after a DB promotion), revoke.go (revoked agents), gc.go
// (retention), inflight.go (images under export, for the janitor) and view.go (the read model).
package vulnscan
