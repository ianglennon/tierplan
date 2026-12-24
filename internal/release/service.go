// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"golang.org/x/mod/semver"

	"github.com/ianglennon/tierplan/internal/store"
)

// requestTimeout bounds every request of the check, reading the answer included.
const requestTimeout = 30 * time.Second

// ErrUnavailable is what CheckNow answers when there is no check to make: the build does not check
// for releases, or the check is off.
var ErrUnavailable = errors.New("this server does not check for releases")

// CodeUnexpectedAnswer is why a round failed when nothing more is known about it (D-23).
const CodeUnexpectedAnswer = "unexpected_answer"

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
	// Store is the server's database, where results are to be kept.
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
	// Cancelled says that the check was off before the round ended: nothing was recorded.
	Cancelled bool
	// Offer is the version the round offers, with its v; empty when it offers none.
	Offer string
	// Code says why the round failed; empty when it did not.
	Code string
	// Err is what failed or cancelled the round, for the log. No route carries its text.
	Err error
}

// State is what the check knows, as the server tells it.
type State struct {
	// Running is the running version.
	Running string
	// Unavailable says why this build does not check (UnavailableNotRelease,
	// UnavailableOtherSource); empty when it does.
	Unavailable string
	// Offer is the verified release newer than Running, with its v; empty when there is none.
	Offer string
	// LastCheckAt is when the last round ended and LastOKAt when the last one that did not fail
	// did; zero when none has.
	LastCheckAt time.Time
	LastOKAt    time.Time
	// LastErrorCode is why the last round failed; empty when it did not.
	LastErrorCode string
	// Checking says that a round is running or about to.
	Checking bool
}

// result is what the rounds so far have found. It is held in memory: a restart forgets it.
type result struct {
	offer         string
	lastCheckAt   time.Time
	lastOKAt      time.Time
	lastErrorCode string
}

// Service is the release check of one server. Make it with New and run it with Run.
type Service struct {
	build     Build
	enabled   func() bool
	guard     *Guard
	client    *http.Client
	userAgent string
	trust     Trust
	verifier  Verifier
	clock     Clock
	log       *slog.Logger
	ended     func(Outcome)
	// wake holds the one round that was asked for and has not begun.
	wake chan struct{}

	mu       sync.Mutex
	checking bool
	found    result
}

// New makes the service. It makes no request and reads no file.
func New(o Options) *Service {
	s := &Service{
		build: BuildFrom(o.Version, o.SourceURL), userAgent: "tierplan/" + o.Version,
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
		base = http.DefaultTransport
		if t, ok := base.(*http.Transport); ok {
			base = t.Clone()
		}
	}
	s.guard = NewGuard(base, o.Version, s.enabled)
	s.client = &http.Client{Transport: s.guard, Timeout: requestTimeout}
	s.trust = newTrust(o.DataDir, s.client, o.EmbeddedRoot, s.log)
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
// running it asks for no other. It asks for none and answers ErrUnavailable when this server does
// not check.
func (s *Service) CheckNow(context.Context) error {
	if !s.enabled() {
		return ErrUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checking {
		s.checking = true
		s.wake <- struct{}{} // there is room: nothing is waiting while checking is false
	}
	return nil
}

// State is what the check knows now. The offer is derived against the running version, so an offer
// that has been installed is gone without a request (D-16).
func (s *Service) State(context.Context) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := State{
		Running: s.build.Version, Unavailable: s.build.Unavailable,
		LastCheckAt: s.found.lastCheckAt, LastOKAt: s.found.lastOKAt, LastErrorCode: s.found.lastErrorCode,
		Checking: s.checking,
	}
	if s.found.offer != "" && semver.Compare(s.found.offer, s.build.Version) > 0 {
		st.Offer = s.found.offer
	}
	return st, nil
}

// round looks for a release once and records what it found.
//
// A round during which the check was off, or during which the server stopped, is cancelled and not
// failed: it records nothing (D-20). Off is told by the guard's count of what it refused and not by
// err, since regclient can answer with an error of its own (its retry limit) after a refused
// request, and by asking once more, since the round may have had nothing left to send.
func (s *Service) round(ctx context.Context) {
	refused := s.guard.OffRefusals()
	offer, err := s.find(ctx)
	cancelled := s.guard.OffRefusals() != refused || !s.enabled() || ctx.Err() != nil
	out := s.record(offer, err, cancelled)
	if s.ended != nil {
		s.ended(out)
	}
}

// record keeps what a round found. A round that failed keeps the offer (D-16), and a cancelled one
// leaves everything as it was.
func (s *Service) record(offer string, err error, cancelled bool) Outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checking = false
	if cancelled {
		return Outcome{Cancelled: true, Err: err}
	}
	now := s.clock.Now()
	if err != nil {
		s.log.Warn("release check: the check failed", "reason", CodeUnexpectedAnswer, "error", err)
		s.found.lastCheckAt, s.found.lastErrorCode = now, CodeUnexpectedAnswer
		return Outcome{Code: CodeUnexpectedAnswer, Err: err}
	}
	s.found = result{offer: offer, lastCheckAt: now, lastOKAt: now}
	return Outcome{Offer: offer}
}

// find returns the newest release above the running version when all four of its images exist and
// verify, and "" when it has none to offer. An error says that it could not tell.
func (s *Service) find(ctx context.Context) (string, error) {
	source := newGHCR(s.client, s.userAgent, s.log)
	tags, err := source.Tags(ctx, ServerRepository)
	if err != nil {
		return "", err
	}
	candidates := Candidates(tags, s.build.Version, 1)
	if len(candidates) == 0 {
		return "", nil
	}
	version := candidates[0]
	// Each tag is resolved once, and what is verified is that digest (D-12).
	var digests [len(Images)]string
	for i, image := range Images {
		digests[i], err = source.Digest(ctx, image.Repository, TagOf(version))
		if errors.Is(err, ErrNoTag) {
			s.log.Info("release check: not every image of the release is published", "version", version, "missing", image.Component)
			return "", nil
		}
		if err != nil {
			return "", err
		}
	}
	trust, err := s.trust.Load(ctx)
	if err != nil {
		return "", err
	}
	for i, image := range Images {
		bundles, err := source.Bundles(ctx, image.Repository, digests[i])
		if err != nil {
			return "", err
		}
		err = s.verifier.Verify(trust, version, digests[i], bundles)
		if errors.Is(err, ErrUnverified) {
			s.log.Warn("release check: an image is not signed as this release", "version", version, "component", image.Component, "digest", digests[i], "error", err)
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("verify the %s image of %s: %w", image.Component, version, err)
		}
	}
	return version, nil
}
