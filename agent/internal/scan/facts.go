// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"errors"
	"time"
	"unicode/utf8"

	"github.com/ianglennon/tierplan/agent/internal/scan/pin"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

// scannerName is the scanner the agent runs, as ScanFacts.Scanner says it.
const scannerName = "trivy"

// factsCache is what the agent knows about its scanner and the DB on the volume,
// filled by Refresh and by each job's trailer and guarded by Service.mu. A zero
// value reads as a DB that was never probed: unknown, with no container or volume
// known.
type factsCache struct {
	// db is a wire.ScanDB* value; "" means unknown.
	db          string
	dbSchema    int
	dbUpdatedAt string
	container   bool
	volume      bool
	// hostReason is why the engine or the host rules scanning out (engine_unreachable,
	// host_too_small); scannerReason is why the scanner image cannot be used
	// (scanner_unavailable). Either is cleared by the next success of what set it.
	hostReason    string
	scannerReason string
}

// cutText cuts s to wire.MaxScanFactText bytes at a character boundary, so a long
// engine message or file text cannot grow the hello.
func cutText(s string) string {
	if len(s) <= wire.MaxScanFactText {
		return s
	}
	n := wire.MaxScanFactText
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Facts is the scan capability the agent reports in its hello (D-19). It answers
// from the cache and makes no engine call, so it never delays the hello: before
// Refresh has run the DB is unknown and the limits are zero.
func (s *Service) Facts() *wire.ScanFacts {
	choice, pinErr := pin.Select(s.pin, s.cfg.Version, s.cfg.Override)

	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.facts
	f := &wire.ScanFacts{
		V:              scanProto(choice, pinErr),
		Scanner:        scannerName,
		ScannerVersion: cutText(s.pin.TrivyVersion),
		DB:             wire.ScanDBUnknown,
		Container:      c.container,
		Volume:         c.volume,
		Limits: wire.ScanLimits{
			BudgetSeconds: int(DefaultBudget / time.Second),
		},
	}
	if pinErr == nil {
		f.ScannerDigest = cutText(choice.Digest)
	}
	if s.cfg.On {
		// The server offers only this schema (D-16); a host that turned scanning off
		// takes no DB, so it reports none.
		f.DBSyncSchema = s.pin.DBSchema
	}
	switch c.db {
	case wire.ScanDBPresent:
		f.DB, f.DBSchema, f.DBUpdatedAt = c.db, c.dbSchema, cutText(c.dbUpdatedAt)
	case wire.ScanDBAbsent:
		f.DB = c.db
	}
	if s.hostSet {
		f.Limits.MemoryBytes = s.host.PerScanMemory
		f.Limits.NanoCPUs = s.host.NanoCPUs
		f.Limits.Concurrency = s.host.Concurrency
		f.Limits.MaxImageBytes = s.host.MaxImageBytes
	}
	f.State, f.Reason = s.stateLocked(pinErr)
	return f
}

// scanProto is the ScanFacts.V the agent reports: ScanProtoRematch only when the
// scanner image it would run can re-match an inventory, and 1 otherwise, so the
// server never sends a rematch to a wrapper that cannot run it (D-08a).
func scanProto(choice pin.Choice, pinErr error) int {
	if pinErr == nil && choice.Rematch {
		return wire.ScanProtoRematch
	}
	return 1
}

// canRematch says whether this agent's scanner can re-match an inventory.
func (s *Service) canRematch() bool {
	choice, err := pin.Select(s.pin, s.cfg.Version, s.cfg.Override)
	return err == nil && choice.Rematch
}

// stateLocked is the hello's state and reason, in priority order (D-07, D-07a,
// D-06b, D-16): the host owner's off, a scan_off, anything that makes scanning
// unavailable, a running job, else idle.
func (s *Service) stateLocked(pinErr error) (state, reason string) {
	switch {
	case !s.cfg.On:
		r := s.cfg.OffReason
		if r != wire.ScanReasonReadOnly && r != wire.ScanReasonHostOff {
			r = wire.ScanReasonHostOff
		}
		return wire.ScanStateDisabledByHost, r
	case s.off:
		return wire.ScanStateOff, ""
	case s.facts.hostReason != "":
		return wire.ScanStateUnavailable, s.facts.hostReason
	case errors.Is(pinErr, pin.ErrUnpublished):
		return wire.ScanStateUnavailable, wire.ScanReasonScannerUnpublished
	case s.facts.scannerReason != "":
		return wire.ScanStateUnavailable, s.facts.scannerReason
	case len(s.q.running) > 0:
		return wire.ScanStateRunning, ""
	}
	return wire.ScanStateIdle, ""
}

// noteHost records what a limits call learned about the host: the reason it
// cannot scan, or that it can.
func (s *Service) noteHost(err error) {
	reason := ""
	if err != nil {
		reason = wire.ScanReasonEngineUnreachable
		var se *scanError
		if errors.As(err, &se) && se.Reason != "" {
			reason = se.Reason
		}
	}
	s.mu.Lock()
	s.facts.hostReason = reason
	s.mu.Unlock()
}

// noteEnsure records the outcome of making the scanner container ready. A refusal
// that lasts until somebody acts makes the scanner unavailable until a later
// ensure succeeds (AG-11): a failed pull, a local image that is not the pinned one
// (scanner_digest_mismatch), a sandbox read-back that stayed wrong
// (sandbox_mismatch), and a foreign object holding the scanner's name. Each of
// those carries the reason scanner_unavailable. Other failures (an engine error
// while creating) leave the reason as it was.
func (s *Service) noteEnsure(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.facts.scannerReason = ""
		return
	}
	var se *scanError
	if errors.As(err, &se) && se.Reason == wire.ScanReasonScannerUnavailable {
		s.facts.scannerReason = se.Reason
	}
}

// noteTrailer takes the DB a job's scan used from the wrapper's trailer (D-19a):
// the volume held that DB, so the DB is present.
func (s *Service) noteTrailer(t *scanwire.Trailer) {
	if t == nil || t.DBSchema <= 0 {
		return
	}
	at, err := time.Parse(time.RFC3339, t.DBUpdatedAt)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.facts.db, s.facts.dbSchema = wire.ScanDBPresent, t.DBSchema
	s.facts.dbUpdatedAt = at.UTC().Format(time.RFC3339)
	s.facts.volume = true
	s.mu.Unlock()
}
