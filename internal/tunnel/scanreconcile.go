// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"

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
func (h *Hub) reconcileScan(s *Session) {
	send := h.scanSetting != nil && s.Facts.Scan != nil &&
		h.scanSetting.ScanSetting(s.EnvID) == ScanSettingOff &&
		(s.Facts.Scan.Container || s.Facts.Scan.Volume)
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
