// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"log/slog"
	"net/http"

	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/instance"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/store"
)

// ReleaseCheckOptions adjusts how the server checks for new releases of TierPlan. Every field is a
// test seam: its zero value is what production runs.
type ReleaseCheckOptions struct {
	// Transport makes the check's requests, behind its guard. Nil is the network.
	Transport http.RoundTripper
	// EmbeddedRoot is the sigstore trusted root signatures are judged against. Nil is the one built in.
	EmbeddedRoot []byte
	// Enabled is a condition of the test's own for the check to be on, over the build rule and the
	// switch. Nil is none. It cannot turn the check on where either has it off.
	Enabled func() bool
	// Clock is the time the check reads and waits on. Nil is the wall clock.
	Clock release.Clock
	// Ended is told what each round came to.
	Ended func(release.Outcome)
}

// WithReleaseCheck sets ReleaseCheckOptions for Build. It is a Go option only, like WithVulnDB: no
// flag, setting or environment variable reaches it, so a production build checks over the network
// and against the built-in trusted root.
func WithReleaseCheck(o ReleaseCheckOptions) Option {
	return func(b *buildOptions) { b.releaseCheck = o }
}

// buildReleases makes the release check of the running build. It starts nothing: Build runs it in
// the background, where it waits to be asked. The check is on where the build rule and the switch of
// inst both say so; the switch is asked on each use, from memory, so that a request that starts after
// it went off is refused (D-20).
func buildReleases(st *store.Store, inst *instance.Instance, dataDir string, o ReleaseCheckOptions, log *slog.Logger) *release.Service {
	info := buildinfo.Get()
	enabled := func() bool { return inst.ReleaseCheckEnabled() && (o.Enabled == nil || o.Enabled()) }
	return release.New(release.Options{
		Store: st, DataDir: dataDir, Version: info.Version, SourceURL: info.SourceURL,
		Enabled: enabled, Transport: o.Transport, EmbeddedRoot: o.EmbeddedRoot, Clock: o.Clock,
		Log: log, Ended: o.Ended,
	})
}
