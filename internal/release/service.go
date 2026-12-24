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

const (
	// requestTimeout bounds every request of the check, reading the answer included.
	requestTimeout = 30 * time.Second
	// roundLimit is how long one round may take.
	roundLimit = 2 * time.Minute
	// checkEvery is how often a round is started at most when one is asked for, one for the whole
	// install and not for each person (D-03).
	checkEvery = time.Minute
)

// CheckResult is what became of a call of CheckNow.
type CheckResult int

// The three of them. The zero value is that there was an error instead.
const (
	// CheckStarted is that a round was asked for by this call.
	CheckStarted CheckResult = iota + 1
	// CheckJoined is that one was waiting or running already.
	CheckJoined
	// CheckRefused is that the last one was started less than a minute ago.
	CheckRefused
)

// ErrUnavailable is what CheckNow answers in a build that does not check for releases. While the
// check is off in one that does, it answers ErrOff.
var ErrUnavailable = errors.New("this server does not check for releases")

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
	// source makes the release source of one round, whose requests end with ctx. It is a field for the
	// tests only.
	source func(ctx context.Context) Source
	clock  Clock
	log    *slog.Logger
	ended  func(Outcome)
	// wake holds the one round that was asked for and has not begun.
	wake chan struct{}
	// rounded is told that a round has ended, for the Scheduler.
	rounded chan struct{}

	mu sync.Mutex
	// asked says that a round was asked for and has not begun, and askedPerson that Check now was
	// among those who asked for it.
	asked, askedPerson bool
	// byPerson is askedPerson of the round under way, set too by a Check now that joins it.
	byPerson bool
	// stop ends the round under way; nil while there is none. stopped says that the switch has
	// called it: that round stores nothing, so it is no longer one to join.
	stop    context.CancelFunc
	stopped bool
	// startedAt is when a round was last asked for, and attemptedAt when one last ended that was not
	// cancelled, whether or not it could be stored.
	startedAt, attemptedAt time.Time
}

// New makes the service. It makes no request and reads no file.
func New(o Options) *Service {
	s := &Service{
		store: o.Store,
		build: BuildFrom(o.Version, o.SourceURL), userAgent: userAgentOf(o.Version),
		verifier: NewSigstore(), clock: o.Clock, log: o.Log, ended: o.Ended,
		wake: make(chan struct{}, 1), rounded: make(chan struct{}, 1),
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
	s.source = func(ctx context.Context) Source { return newGHCR(ctx, s.client, s.userAgent, s.log) }
	return s
}

// Checks says whether this build ever looks for releases (D-01). One that does not needs no
// Scheduler.
func (s *Service) Checks() bool { return s.build.Unavailable == "" }

// Run makes the rounds that are asked for, by CheckNow, the switch and the Scheduler, one at a time,
// until ctx ends. A round in progress then ends with it.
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

// CheckNow asks for a round, which Run makes, and returns at once. A round that is waiting or running
// is joined, and reads the offered release's notes again as one that CheckNow started does, unless it
// is past the point where it chose what to read. Otherwise one is started, at most one a minute for the whole install (D-03): a call
// within a minute of the last start is refused, and wait is what is left of the minute. It asks for
// none and answers ErrUnavailable when this build does not check, or ErrOff while the check is off.
func (s *Service) CheckNow(context.Context) (result CheckResult, wait time.Duration, err error) {
	if !s.Checks() {
		return 0, 0, ErrUnavailable
	}
	if !s.enabled() {
		return 0, 0, ErrOff
	}
	result, wait = s.ask(true)
	return result, wait, nil
}

// SwitchChanged is told that the check was turned on or off, once the change is in force. Off ends
// the round under way, its request in flight included, and nothing of it is stored (D-20). On asks
// for a round as CheckNow does, under the same one a minute, so that turning the switch off and on is
// no way around it; when that refuses, the schedule applies.
func (s *Service) SwitchChanged(on bool) {
	if on {
		if s.enabled() {
			s.ask(false)
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		s.stopped = true
		s.stop()
	}
}

// ask joins the round that is waiting or running, or asks for one unless the last was started less
// than a minute ago. person says that it is Check now that asks. The caller has seen to it that the
// check is on.
func (s *Service) ask(person bool) (CheckResult, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checkingLocked() {
		// A round that waits comes after the one that may still be ending.
		switch {
		case !person:
		case s.asked:
			s.askedPerson = true
		default:
			s.byPerson = true
		}
		return CheckJoined, 0
	}
	now := s.clock.Now()
	// A clock that was set back to before the last start lets the call through.
	if since := now.Sub(s.startedAt); since >= 0 && since < checkEvery {
		return CheckRefused, checkEvery - since
	}
	s.asked, s.askedPerson, s.startedAt = true, person, now
	select {
	case s.wake <- struct{}{}:
	default: // one is there already, and one round answers both
	}
	return CheckStarted, 0
}

// askedByPerson says whether Check now asked for the round under way, or has joined it.
func (s *Service) askedByPerson() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byPerson
}

// checking says whether a round is running or about to, one that the switch has ended left out.
func (s *Service) checking() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkingLocked()
}

func (s *Service) checkingLocked() bool { return s.asked || (s.stop != nil && !s.stopped) }
