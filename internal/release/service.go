// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
)

// requestTimeout bounds every request of the check, reading the answer included.
const requestTimeout = 30 * time.Second

// roundLimit is how long one round may take.
const roundLimit = 2 * time.Minute

// CheckResult is what became of a call of CheckNow.
type CheckResult int

// The three of them. The zero value is that there was an error instead.
const (
	CheckStarted CheckResult = iota + 1
	CheckJoined
	CheckRefused
)

// ErrUnavailable is what CheckNow answers in a build that does not check for releases. While the
// check is off in one that does, it answers ErrOff.
var ErrUnavailable = errors.New("this server does not check for releases")

// Clock is the time the check reads and waits on. stackops.Clock is one.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type wallClock struct{}

func (wallClock) Now() time.Time                         { return time.Now() }
func (wallClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Options are what New makes a Service of.
type Options struct {
	// Store is the server's database, where results are kept.
	Store *store.Store
	// DataDir is the server's data directory, where a trusted root is to be cached.
	DataDir string
	// Version is the running version and SourceURL the source it was built from
	// (buildinfo.Get()). Between them they say whether this build checks at all (D-01).
	Version   string
	SourceURL string
	// Enabled says whether the check is on. Nil means on. A build that does not check is off
	// whatever it says.
	Enabled func() bool
	// Transport makes the requests, behind a Guard. Nil is the network.
	Transport http.RoundTripper
	// EmbeddedRoot is the trusted root in place of the built-in one, for tests.
	EmbeddedRoot []byte
	// Clock is the time. Nil is the wall clock.
	Clock Clock
	// Log receives what goes wrong. Nil means slog.Default().
	Log *slog.Logger
	// Ended, when set, is told what each round came to. It is a test seam.
	Ended func(Outcome)
}

// Outcome is what a round came to.
type Outcome struct {
	// Cancelled says that the check was off, or the server stopped, before the round's result was
	// stored: nothing was recorded.
	Cancelled bool
	// Offer is the version the round offers, with its v; empty when it offers none.
	Offer string
	// Code says why the round failed; empty when it did not.
	Code string
	// Err is what failed or cancelled the round, for the log. No route carries its text.
	Err error
}

// Service is the release check of one server. Make it with New and run it with Run.
type Service struct {
	store     *store.Store
	build     Build
	enabled   func() bool
	guard     *Guard
	client    *http.Client
	userAgent string
	trust     Trust
	verifier  Verifier
	// source makes the release source of one round. It is a field for the tests only.
	source func() Source
	clock  Clock
	log    *slog.Logger
	ended  func(Outcome)
	// wake holds the one round that was asked for and has not begun.
	wake chan struct{}

	mu       sync.Mutex
	checking bool
}

// New makes the service. It makes no request and reads no file.
func New(o Options) *Service {
	s := &Service{
		store: o.Store,
		build: BuildFrom(o.Version, o.SourceURL), userAgent: userAgentOf(o.Version),
		verifier: NewSigstore(), clock: o.Clock, log: o.Log, ended: o.Ended,
		wake: make(chan struct{}, 1),
	}
	if s.clock == nil {
		s.clock = wallClock{}
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.enabled = func() bool { return s.build.Unavailable == "" && (o.Enabled == nil || o.Enabled()) }
	base := o.Transport
	if base == nil {
		base = newBase(userAgentOf(o.Version))
	}
	s.guard = NewGuard(base, o.Version, s.enabled, s.clock)
	s.client = newClient(s.guard)
	s.trust = newTrust(o.DataDir, s.client, s.userAgent, o.EmbeddedRoot, s.log)
	s.source = func() Source { return newGHCR(s.client, s.userAgent, s.log) }
	return s
}

// Run makes the rounds that CheckNow asks for, one at a time, until ctx ends. A round in progress
// then ends with it.
func (s *Service) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
			s.round(ctx)
		}
	}
}

// CheckNow asks for a round, which Run makes. It returns at once; while a round is waiting or
// running it asks for no other. It asks for none and answers ErrUnavailable when this build does not
// check, or ErrOff while the check is off.
func (s *Service) CheckNow(context.Context) (CheckResult, time.Duration, error) {
	if s.build.Unavailable != "" {
		return 0, 0, ErrUnavailable
	}
	if !s.enabled() {
		return 0, 0, ErrOff
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checking {
		s.checking = true
		s.wake <- struct{}{} // there is room: nothing is waiting while checking is false
	}
	return CheckStarted, 0, nil
}

// SwitchChanged is told that the check was turned on or off.
func (s *Service) SwitchChanged(bool) {}
