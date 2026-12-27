// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package selfupdate reads what TierPlan knows of its own install, for the About page and for the update of the
// server itself. It has two rules. It changes nothing on a host: it only reads, and the one other request it sends is
// a probe that cannot match any container (Preflight). And it returns codes and values, never sentences, which the
// caller words (D-08), and never the value of an environment variable (D-12). It knows nothing of HTTP, because an
// update calls it too (D-15).
package selfupdate

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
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
	// OtherUser is true when the server runs as a user other than the one its image gives it. False means it does not, or
	// that it is not known.
	OtherUser bool
	// DataDir is the data directory.
	DataDir string
	// Target says which release there is to move to (release.Service.Target). Nil means that none can be named.
	Target func(context.Context) (release.Target, error)
	// RunningVersion is the version of this server, with its v.
	RunningVersion string
	// DatabaseSize is the size of the database with its write-ahead log (store.Store.DiskSize), FreeBytes the space
	// that is free on the volume of a folder (store.FreeBytes) and Busy the work that is in progress, as kinds and
	// counts. Preflight asks them; a nil one makes its check one that could not be made.
	DatabaseSize func() (int64, error)
	FreeBytes    func(string) (uint64, error)
	Busy         func(context.Context) ([]Busy, error)
	// Timeout bounds the reads of the engine of one answer, however many; the release is read within as long again.
	// Zero means DefaultTimeout.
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

// warn logs a read that failed, with its error. One that failed because the request was given up says nothing of the
// host, so it is logged at Debug.
func (s *Service) warn(msg string, err error, args ...any) {
	level := slog.LevelWarn
	if errors.Is(err, context.Canceled) {
		level = slog.LevelDebug
	}
	s.o.Log.Log(context.Background(), level, msg, append(args, "error", err)...)
}

// Install says how TierPlan was installed, whether that install can be updated in one click and how to update it by
// hand, read now and not from a cache (D-01). It returns no error: a read that failed is the shape Unreadable with its
// reason, or a NoCommand, and is logged with the step that failed.
func (s *Service) Install(ctx context.Context) Install {
	engineCtx, cancel := context.WithTimeout(ctx, s.o.Timeout)
	defer cancel()
	in := s.identify(engineCtx)
	s.addManual(ctx, engineCtx, &in)
	return in
}

// identify is the shape of the install with its capability, which Install and Preflight both answer with.
func (s *Service) identify(ctx context.Context) Install {
	in := s.read(ctx)
	// A known shape has its capability from read, which holds the engine's client. Without a shape there is nothing
	// more to read.
	if in.doc == nil {
		in.Capability = capabilityOf(in, capabilityFacts{})
	}
	return in
}

// addManual sets Manual or NoCommand, one of the two. The release is read after the shape, within a time of its own,
// so that an engine that used all of the first does not hide it, and nothing that fails here changes the shape or the
// capability (D-26).
func (s *Service) addManual(ctx, engineCtx context.Context, in *Install) {
	if s.o.Target == nil {
		in.NoCommand = NoCommandReleaseUnreadable
		return
	}
	releaseCtx, cancel := context.WithTimeout(ctx, s.o.Timeout)
	defer cancel()
	target, err := s.o.Target(releaseCtx)
	switch {
	case err != nil:
		s.warn("there is no manual command: the release to move to could not be read", err)
		in.NoCommand = NoCommandReleaseUnreadable
	case target.None != "":
		in.NoCommand = NoCommand(target.None)
	case target.Image() == "":
		s.o.Log.Warn("there is no manual command: the offered release is not verified", "version", target.Version)
		in.NoCommand = NoCommandReleaseUnreadable
	default:
		if in.Shape == DockerRun && !losesData(*in) && !unknownVolume(*in) {
			in.image = s.ownImage(engineCtx, in.doc.Image)
		}
		m, err := manualFor(*in, target, s.o.RunningVersion)
		if err != nil {
			s.o.Log.Warn("the manual steps could not be written, only the image is named", "error", err)
		}
		m.DataDir = s.o.DataDir
		in.Manual = &m
	}
}

// ownImage is what the image ref, which the server's container is made from, gives a container. One that cannot be read
// is the zero value, with which the docker run command names everything that could have come from the image.
func (s *Service) ownImage(ctx context.Context, ref string) dockerx.ImageConfig {
	const step = "inspect the own image"
	cli, err := s.dialSelf()
	if err != nil {
		s.warn("TierPlan's own image could not be read", err, "step", step)
		return dockerx.ImageConfig{}
	}
	defer func() { _ = cli.Close() }()
	image, err := cli.SelfImage(ctx, ref)
	if err != nil {
		s.warn("TierPlan's own image could not be read", err, "step", step)
	}
	return image.Config
}
