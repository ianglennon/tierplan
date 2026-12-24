// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/release/releasetest"
)

// TestSourceReadsReferrersUpToALimit holds the source to maxReferrers referrers of an image, and to
// saying in the log that it stopped: an image whose signature it did not reach reads as unsigned,
// which must not happen without a trace.
func TestSourceReadsReferrersUpToALimit(t *testing.T) {
	const signatures = 2 // what a release has
	index := releasetest.Refs()[ServerRepository]["0.4.0"]
	for _, tc := range []struct {
		name string
		// padding is how many referrers without a bundle come before the signatures.
		padding, bundles int
		logged           bool
	}{
		{"a release as it is", 0, 2, false},
		{"as many as are read", maxReferrers - signatures, 2, false},
		{"one more", maxReferrers - signatures + 1, 1, true},
		{"the signatures past the limit", maxReferrers, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := releasetest.NewRegistry()
			registry.Pad(ServerRepository, "v0.4.0", tc.padding)
			var log bytes.Buffer
			source := newGHCR(t.Context(), &http.Client{Transport: registry}, "tierplan/v0.3.0", slog.New(slog.NewTextHandler(&log, nil)))

			bundles, err := source.Bundles(t.Context(), ServerRepository, index)
			if err != nil {
				t.Fatal(err)
			}
			if len(bundles) != tc.bundles {
				t.Errorf("%d bundles, want %d", len(bundles), tc.bundles)
			}
			if logged := strings.Contains(log.String(), "more referrers than are read"); logged != tc.logged {
				t.Errorf("limit logged: %v, want %v; log: %s", logged, tc.logged, log.String())
			}
			manifests := 0
			for _, req := range registry.Requests() {
				if strings.Contains(req.Path, "/manifests/sha256:") {
					manifests++
				}
			}
			if want := min(tc.padding+signatures, maxReferrers); manifests != want {
				t.Errorf("%d referrers were read, want %d", manifests, want)
			}
		})
	}
}

// watchedCtx is a context that never ends and counts who watches it. context.AfterFunc uses the method
// of that name when a context has one.
type watchedCtx struct {
	context.Context
	done     chan struct{}
	watchers atomic.Int32
}

func (c *watchedCtx) Done() <-chan struct{} { return c.done }

func (c *watchedCtx) AfterFunc(func()) (stop func() bool) {
	c.watchers.Add(1)
	var stopped atomic.Bool
	return func() bool {
		if stopped.Swap(true) {
			return false
		}
		c.watchers.Add(-1)
		return true
	}
}

// TestBoundTransportLeavesNothing: a request that is over is not watched any more, while the round it
// belonged to goes on.
func TestBoundTransportLeavesNothing(t *testing.T) {
	body := func(req *http.Request) (*http.Response, error) {
		res := answer(req, http.StatusOK, nil)
		res.Body = io.NopCloser(strings.NewReader("an answer"))
		return res, nil
	}
	for _, tc := range []struct {
		name string
		does roundTripFunc
		end  func(*http.Response) error
	}{
		{"no answer", func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }, nil},
		{"an answer without a body", func(req *http.Request) (*http.Response, error) { return answer(req, http.StatusOK, nil), nil }, nil},
		{"an answer closed before it is read", body, func(res *http.Response) error { return res.Body.Close() }},
		{"an answer read to its end", body, func(res *http.Response) error { _, err := io.ReadAll(res.Body); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			round := &watchedCtx{Context: context.Background(), done: make(chan struct{})}
			var sent context.Context
			bound := boundTransport{ctx: round, next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				sent = req.Context()
				if round.watchers.Load() != 1 {
					t.Error("the round is not watched during the request")
				}
				return tc.does(req)
			})}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://ghcr.io/v2/", nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := bound.RoundTrip(req)
			if err == nil {
				defer func() { _ = res.Body.Close() }()
			} else if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatal(err)
			}
			if tc.end != nil {
				if sent.Err() != nil {
					t.Fatal("the request ended before its answer was read")
				}
				if err := tc.end(res); err != nil {
					t.Fatal(err)
				}
			}
			if sent.Err() == nil || round.watchers.Load() != 0 {
				t.Errorf("after the request its context is %v and %d watch the round, want it ended and none", sent.Err(), round.watchers.Load())
			}
		})
	}
}
