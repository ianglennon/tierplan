// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"fmt"

	"github.com/ianglennon/tierplan/agent/internal/config"
	"github.com/ianglennon/tierplan/agent/internal/privdrop"
	"github.com/ianglennon/tierplan/agent/internal/state"
	"github.com/ianglennon/tierplan/agent/internal/version"
)

// runHealthcheck is the image's HEALTHCHECK, `tierplan-agent healthcheck` (D-41).
// It exits 0 when the version of this binary has completed a handshake with
// TierPlan on this host, as the state directory records it, and 1 otherwise. The
// proof of another version never counts. An agent whose version is on record
// stays healthy while TierPlan is away.
//
// It reads no address and no join token, and opens no connection and no Docker
// socket. The engine runs it as root with every capability but SETUID and SETGID
// dropped, which cannot open UID 1000's private state directory (G-02-5), so it
// drops to UID 1000 first and joins no group. The engine keeps its output and
// inspect shows it, so it is a fixed line that names no server, ID or token.
func runHealthcheck(d deps) int {
	dir := d.getenv("TIERPLAN_AGENT_STATE_DIR")
	if dir == "" {
		dir = config.DefaultStateDir
	}
	if _, err := d.drop(privdrop.Options{}); err != nil {
		_, _ = fmt.Fprintln(d.stderr, "tierplan-agent: the health check could not drop its privileges")
		return 1
	}
	proven, err := state.ConnectedVersion(dir)
	if err != nil || proven == "" || proven != version.Version {
		_, _ = fmt.Fprintln(d.stderr, "tierplan-agent: this version has not connected to TierPlan from this host yet")
		return 1
	}
	return 0
}
