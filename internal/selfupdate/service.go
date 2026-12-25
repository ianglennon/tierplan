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
)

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

// Install says how TierPlan was installed, read now and not from a cache (D-01). It returns no error: a read that
// failed is the shape Unreadable with its reason, and is logged with the step that failed.
func (s *Service) Install(ctx context.Context) Install {
	ctx, cancel := context.WithTimeout(ctx, s.o.Timeout)
	defer cancel()
	cli, err := s.dialSelf()
	if err != nil {
		return s.unreadable("inspect the own container", err)
	}
	defer func() { _ = cli.Close() }()
	doc, err := cli.SelfInspect(ctx, s.o.SelfID)
	if err != nil {
		return s.unreadable("inspect the own container", err)
	}
	in, err := shapeOf(doc)
	if err != nil {
		return s.unreadable("recognise the shape", err)
	}
	in.SocketPath = s.o.SocketPath
	if in.Shape == SwarmStack || in.Shape == SwarmService {
		in.Node = s.swarmNode(ctx, cli)
	}
	return in
}

// unreadable logs the step that failed and is the answer for it.
func (s *Service) unreadable(step string, err error) Install {
	s.o.Log.Warn("the install shape could not be read", "step", step, "error", err)
	return Install{Shape: Unreadable, Reason: ReadFailed, SocketPath: s.o.SocketPath}
}
