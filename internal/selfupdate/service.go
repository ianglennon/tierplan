// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package selfupdate reads what TierPlan knows of its own install, for the About page and for the update of the
// server itself. It has two rules. It changes nothing on a host: it only reads. And it returns codes and values,
// never sentences, which the caller words (D-08), and never the value of an environment variable (D-12). It knows
// nothing of HTTP, because an update calls it too (D-15).
package selfupdate

import (
	"context"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/release"
)

// NoCommand says why there is no command: a release.NoTarget, or NoCommandReleaseUnreadable.
type NoCommand string

// NoCommandReleaseUnreadable is that the release information could not be read, or that the offered release is not
// verified, so that no version and no digest can be named (D-10).
const NoCommandReleaseUnreadable NoCommand = "release_unreadable"

// DefaultTimeout bounds one whole answer, however many reads it takes.
const DefaultTimeout = 5 * time.Second

// Options are what a Service reads with.
type Options struct {
	// SocketPath is the Docker socket of the server's own host. Empty means there is none.
	SocketPath string
	// SelfID is the ID of the container TierPlan runs in. Empty means it is not known.
	SelfID string
	// MountInfo is the text of the server's own /proc/self/mountinfo. Empty means it is not known.
	MountInfo string
	// InContainer is true when the server is known to run in a container. False means it is not known.
	InContainer bool
	// DataDir is the data directory.
	DataDir string
	// Target says which release there is to move to (release.Service.Target). Nil means that none can be named.
	Target func(context.Context) (release.Target, error)
	// RunningVersion is the version of this server, with its v.
	RunningVersion string
	// Timeout bounds one whole answer. Zero means DefaultTimeout.
	Timeout time.Duration
	// Log receives the reads that failed. Nil means slog.Default().
	Log *slog.Logger
}

// Service reads TierPlan's own install.
type Service struct {
	o Options
}

// New makes a Service. It makes no request.
func New(o Options) *Service {
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Service{o: o}
}

// Install says how TierPlan was installed and whether that install can be updated in one click, read now and not from a cache (D-01). It returns no error: a read that
// failed is the shape Unreadable with its reason, and is logged with the step that failed.
func (s *Service) Install(ctx context.Context) Install {
	ctx, cancel := context.WithTimeout(ctx, s.o.Timeout)
	defer cancel()
	in := s.read(ctx)
	// A known shape has its capability from read, which holds the engine's client. Without a shape there is nothing
	// more to read.
	if in.doc == nil {
		in.Capability = capabilityOf(in, capabilityFacts{})
	}
	return in
}
