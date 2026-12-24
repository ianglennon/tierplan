// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"net/http"

	"github.com/ianglennon/tierplan/internal/release"
)

// ReleaseCheckOptions adjusts how the server checks for new releases of TierPlan. Every field is a
// test seam: its zero value is what production runs.
type ReleaseCheckOptions struct {
	// Transport makes the check's requests, behind its guard. Nil is the network.
	Transport http.RoundTripper
	// EmbeddedRoot is the sigstore trusted root signatures are judged against. Nil is the one built in.
	EmbeddedRoot []byte
	// Ended is told what each round came to.
	Ended func(release.Outcome)
}

// WithReleaseCheck sets ReleaseCheckOptions for Build.
func WithReleaseCheck(o ReleaseCheckOptions) Option {
	return func(b *buildOptions) { b.releaseCheck = o }
}
