// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

// ScanAgentTooOld is the scan state of a connected agent that sent no scan facts
// in its handshake. The UI and the API show it as "needs an update"; it is never
// shown as clean and never as "not scanned yet".
const ScanAgentTooOld = "agent_too_old"

// ScanSetting is what an environment's scan setting says.
type ScanSetting int

const (
	// ScanSettingUnset means the source has no answer for the environment. The
	// server sends nothing: a DB the operator placed by hand is never removed by a
	// reconnect (D-03a).
	ScanSettingUnset ScanSetting = iota
	// ScanSettingOn means scanning is on. The scanner starts lazily, on the first
	// scan, so a reconnect sends nothing.
	ScanSettingOn
	// ScanSettingOff means scanning is off for the environment.
	ScanSettingOff
)

// ScanSettingSource answers what the scan setting of an environment is. Phase 32
// supplies the real one; until then the hub has none and answers "unset" for every
// environment. It is called from the goroutine that reads one agent's control
// stream, so it must return at once.
type ScanSettingSource interface {
	ScanSetting(envID string) ScanSetting
}

// WithScanSetting sets where the hub reads an environment's scan setting. A nil
// source keeps the default: no answer, so nothing is ever sent at hello. Call it
// before the hub serves.
func (h *Hub) WithScanSetting(src ScanSettingSource) *Hub {
	h.scanSetting = src
	return h
}

// reconcileScan is the hello half of "scanning off" (D-03 channel 2): an agent that
// missed an explicit off, because it was offline, is told at its next hello when
// its environment's setting is off and it still holds a scanner container or
// volume. It returns at once in every case, as the UpdateObserver contract needs:
// the ScanOff itself runs on its own goroutine under a bounded context.
//
// At hello the facts are fresh, so a ScanOff is sent only to an agent whose facts
// say it holds a scanner container or volume. At runtime (live is true) they are
// not: Session.Facts is the hello copy, and the scanner is created lazily by the
// first scan after it, so an agent that said "nothing" at hello may hold both now.
// A live reconcile therefore sends to every agent that reported scan facts;
// ScanOff is idempotent and says Removed=false when there was nothing to remove
// (WR-02).
func (h *Hub) reconcileScan(s *Session, live bool) {
	send := h.scanSetting != nil && s.Facts.Scan != nil &&
		h.scanSetting.ScanSetting(s.EnvID) == ScanSettingOff &&
		(live || s.Facts.Scan.Container || s.Facts.Scan.Volume)
	if h.onScanReconcile != nil {
		h.onScanReconcile(s.AgentID, send)
	}
	if !send {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), ScanOffTimeout)
		defer cancel()
		res, err := s.ScanOff(ctx)
		if err != nil {
			h.log.Warn("could not tell an agent to remove its scanner", "agent_id", s.AgentID, "environment_id", s.EnvID, "error", err)
			return
		}
		h.log.Info("told an agent to remove its scanner", "agent_id", s.AgentID, "environment_id", s.EnvID, "removed", res.Removed, "error_code", res.Error)
	}()
}

// ReconcileScanEnv applies the current scan setting of environment envID to every
// live session of it at once, where a hello applies it to one agent (D-24, D-03a):
// when it is off, each agent that reported scan facts is sent a ScanOff, whatever
// its hello said it held, because the hello is older than the scanner (WR-02), on
// its own goroutine within the session's MaxScanOffStreams; when it is
// on, each agent is offered the mirror's DB under the eligibility of a hello. An
// unset setting, or a hub with no source, does nothing. It returns before any
// transfer or ScanOff completes. Caller: the policy change hook, plan 32-22, when
// the scan setting of an environment changes.
func (h *Hub) ReconcileScanEnv(envID string) {
	if h.scanSetting == nil {
		return
	}
	setting := h.scanSetting.ScanSetting(envID)
	if setting == ScanSettingUnset {
		return
	}
	for _, s := range h.Sessions() {
		if s.EnvID != envID {
			continue
		}
		switch setting {
		case ScanSettingOff:
			h.reconcileScan(s, true)
		case ScanSettingOn:
			h.offerDB(s)
		}
	}
}

// ScanView is what the hub knows of the scanning of one live agent: the scan facts
// from its handshake, already cleaned, and its vulnerability DB view.
type ScanView struct {
	// Facts is a copy of the agent's scan facts as of its handshake. They are not
	// refreshed while the session lives: V, Scanner and the limits hold, but State,
	// Reason, Container and Volume can be older than the agent. Decide nothing from
	// those four that a scan result or a ScanOff answer can say better.
	Facts wire.ScanFacts
	// DB is the agent's DB build and schema, and the state of the transfer to it.
	DB AgentDB
}

// ScanView returns the scan facts and the DB view of the live session of agentID,
// and false when it has no live session or reported no scan facts (an agent too old
// to scan). Caller: the scan service (plan 32-14), to place a job on an agent that
// can take it.
func (h *Hub) ScanView(agentID string) (ScanView, bool) {
	s := h.Session(agentID)
	if s == nil || s.isGone() || s.Facts.Scan == nil {
		return ScanView{}, false
	}
	return ScanView{Facts: *s.Facts.Scan, DB: s.agentDB()}, true
}

// cleanScanFacts makes the scan facts of a handshake safe to keep, as
// wire.ScanFacts documents: every string is stripped of control and format
// characters and cut to wire.MaxScanFactText at a character boundary; a DB value
// other than present, absent or unknown is unknown; a DBUpdatedAt that is not RFC
// 3339 is dropped; a State that does not check is unavailable and a Reason that
// does not check is dropped; and a negative number is zero. It returns a new
// value, or nil for nil (an agent too old to scan).
func cleanScanFacts(f *wire.ScanFacts) *wire.ScanFacts {
	if f == nil {
		return nil
	}
	text := func(s string) string { return cleanText(s, wire.MaxScanFactText, false) }
	c := *f
	c.V = max(c.V, 0)
	c.Scanner = text(c.Scanner)
	c.ScannerVersion = text(c.ScannerVersion)
	c.ScannerDigest = text(c.ScannerDigest)
	switch c.DB {
	case wire.ScanDBPresent, wire.ScanDBAbsent, wire.ScanDBUnknown:
	default:
		c.DB = wire.ScanDBUnknown
	}
	c.DBSchema = max(c.DBSchema, 0)
	// A schema outside the range the DB stream accepts is no schema: such an agent
	// is never offered a DB (D-16).
	if c.DBSyncSchema < 0 || c.DBSyncSchema > dbwire.MaxSchema {
		c.DBSyncSchema = 0
	}
	c.DBUpdatedAt = text(c.DBUpdatedAt)
	if _, err := time.Parse(time.RFC3339, c.DBUpdatedAt); err != nil {
		c.DBUpdatedAt = ""
	}
	if !wire.ValidScanState(c.State) {
		c.State = wire.ScanStateUnavailable
	}
	if !wire.ValidScanReason(c.Reason) {
		c.Reason = ""
	}
	c.Limits = wire.ScanLimits{
		MemoryBytes: max(c.Limits.MemoryBytes, 0), NanoCPUs: max(c.Limits.NanoCPUs, 0),
		Concurrency: max(c.Limits.Concurrency, 0), MaxImageBytes: max(c.Limits.MaxImageBytes, 0),
		BudgetSeconds: max(c.Limits.BudgetSeconds, 0),
	}
	return &c
}

// scanStateOf maps what an agent reported about scanning to the state the live view
// carries. An agent without scan facts is too old; a state this server does not
// know reads as unavailable, and a reason is kept only when it is one it knows.
func scanStateOf(f *wire.ScanFacts) (state, reason string) {
	if f == nil {
		return ScanAgentTooOld, ""
	}
	state = wire.ScanStateUnavailable
	if wire.ValidScanState(f.State) {
		state = f.State
	}
	if wire.ValidScanReason(f.Reason) {
		reason = f.Reason
	}
	return state, reason
}
