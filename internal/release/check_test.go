// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func (r *roundRig) stored(t *testing.T, version string) sqlc.ReleaseVersion {
	t.Helper()
	row, err := r.store.Q.GetReleaseVersion(testsupport.Context(t), version)
	if err != nil {
		t.Fatalf("the row of %s: %v", version, err)
	}
	return row
}

func (r *roundRig) state(t *testing.T) State {
	t.Helper()
	st, err := r.State(testsupport.Context(t))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// offers runs a round and wants it to offer version, or nothing when version is empty.
func (r *roundRig) offers(t *testing.T, version string) {
	t.Helper()
	if out := r.run(t); out.Err != nil || out.Cancelled || out.Offer != version {
		t.Fatalf("round: %+v, want the offer %q", out, version)
	}
	if got := r.state(t).Offer; got != version {
		t.Fatalf("the state offers %q, want %q", got, version)
	}
}

// ownDigests wants the row of version to hold the digests the four tags point at now.
func (r *roundRig) ownDigests(t *testing.T, version string) {
	t.Helper()
	row := r.stored(t, version)
	for i, got := range []string{row.ServerDigest, row.AgentDigest, row.IngressDigest, row.KeepalivedDigest} {
		if want := r.source.DigestOf(Images[i].Repository, version); got != want {
			t.Errorf("the stored %s digest of %s is %q, want %q", Images[i].Component, version, got, want)
		}
	}
}

// asked is how many calls of the source so far were of each step.
func (r *roundRig) asked() map[string]int {
	out := map[string]int{}
	for _, call := range r.source.Calls() {
		step, _, _ := strings.Cut(call, " ")
		out[step]++
	}
	return out
}

// TestStoredDigestsAreReused: while the four tags give the digests that were verified, the release is
// offered again without another signature check (D-13).
func TestStoredDigestsAreReused(t *testing.T) {
	r := newRoundRig(t, "v0.4.0")
	r.offers(t, "v0.4.0")
	first := r.stored(t, "v0.4.0")
	verifications, loads := r.verifier.Calls(), r.loads
	r.source.Forget()
	r.clock.advance(6 * time.Hour)

	r.offers(t, "v0.4.0")
	if want := map[string]int{releasetest.StepTags: 1, releasetest.StepDigest: len(Images)}; !maps.Equal(r.asked(), want) {
		t.Errorf("asked %v, want the tags and four digests", r.asked())
	}
	if r.verifier.Calls() != verifications || r.loads != loads {
		t.Errorf("%d signatures were checked and the trusted root loaded %d times again, want neither",
			r.verifier.Calls()-verifications, r.loads-loads)
	}
	if again := r.stored(t, "v0.4.0"); again != first {
		t.Errorf("the row changed: %+v, want the first verification kept: %+v", again, first)
	}
	if row := checkState(t, r.store); row.LastOkAt != r.clock.Now().UnixNano() {
		t.Errorf("stored: %+v, want the time of the second round", row)
	}

	// A later release has a row of its own, and the earlier one keeps its digests (D-31).
	r.source.SetTags("0.4.0", "0.5.0")
	r.offers(t, "v0.5.0")
	if got := statuses(t, r.store); !maps.Equal(got, map[string]string{"v0.4.0": "verified", "v0.5.0": "verified"}) {
		t.Errorf("statuses: %v", got)
	}
	r.ownDigests(t, "v0.4.0")
	r.ownDigests(t, "v0.5.0")

	// Only a success is reused.
	bad := newRoundRig(t, "v0.4.0")
	bad.verifier.Refuse("v0.4.0")
	bad.offers(t, "")
	before := bad.verifier.Calls()
	bad.offers(t, "")
	if bad.verifier.Calls() == before {
		t.Error("a release that did not verify was not judged again")
	}
}

// TestMovedTagIsVerifiedAgain: a tag that moved is offered under its new digest only after that was
// verified (D-13, REL-04).
func TestMovedTagIsVerifiedAgain(t *testing.T) {
	const moved = "sha256:moved"
	for _, image := range Images {
		t.Run("the new "+image.Component+" image verifies", func(t *testing.T) {
			r := newRoundRig(t, "v0.4.0")
			r.offers(t, "v0.4.0")
			before := r.verifier.Calls()
			r.source.SetDigest(image.Repository, "v0.4.0", moved)
			r.clock.advance(time.Hour)

			r.offers(t, "v0.4.0")
			if n := r.verifier.Calls() - before; n != len(Images) {
				t.Errorf("%d images were verified again, want all four", n)
			}
			r.ownDigests(t, "v0.4.0")
			if row := r.stored(t, "v0.4.0"); row.VerifiedAt != r.clock.Now().UnixNano() {
				t.Errorf("verified at %d, want the time of the second verification", row.VerifiedAt)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		versions []string
		offer    string
		next     string
	}{
		{"the new image does not verify", []string{"v0.4.0"}, "v0.4.0", ""},
		{"the new image does not verify and the next version does", []string{"v0.4.0", "v0.5.0"}, "v0.5.0", "v0.4.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRoundRig(t, tc.versions...)
			r.offers(t, tc.offer)
			r.source.SetDigest(AgentRepository, tc.offer, moved)
			r.verifier.RefuseDigest(moved)

			r.offers(t, tc.next)
			if row := r.stored(t, tc.offer); row.Status != "unverified" || row.VerifiedAt != 0 || row.AgentDigest != moved {
				t.Errorf("stored: %+v, want it unverified with the digest that was judged", row)
			}
			if got, want := r.state(t).Blocked, (BlockedRelease{Version: tc.offer, Reason: "unverified"}); got != want {
				t.Errorf("blocked: %+v, want %+v", got, want)
			}
		})
	}

	t.Run("a new image that could not be judged", func(t *testing.T) {
		r := newRoundRig(t, "v0.4.0")
		r.offers(t, "v0.4.0")
		first := r.stored(t, "v0.4.0")
		r.source.SetDigest(AgentRepository, "v0.4.0", moved)
		r.source.Before(func(step string) error {
			if step == releasetest.StepBundle {
				return errors.New("something went wrong")
			}
			return nil
		})
		if out := r.run(t); out.Code != CodeUnexpectedAnswer {
			t.Fatalf("round: %+v", out)
		}
		if row := r.stored(t, "v0.4.0"); row != first {
			t.Errorf("a failed round changed the row: %+v", row)
		}
		if st := r.state(t); st.Offer != "v0.4.0" || st.Blocked != (BlockedRelease{}) {
			t.Errorf("state: %+v, want the offer kept", st)
		}
	})
}

// TestWithdrawnVersion: a successful round that no longer finds a version withdraws it (D-16), and
// one that finds what was missing offers it.
func TestWithdrawnVersion(t *testing.T) {
	t.Run("the tag is gone", func(t *testing.T) {
		r := newRoundRig(t, "v0.4.0")
		r.offers(t, "v0.4.0")
		r.source.SetTags("0.3.0")

		r.offers(t, "")
		// Later phases read the rows: none may go on saying that this one is verified.
		if row := r.stored(t, "v0.4.0"); row.Status != "incomplete" || row.VerifiedAt != 0 || row.ServerDigest != "" {
			t.Errorf("stored: %+v, want the row of the withdrawn release no longer verified", row)
		}
		if got := r.state(t).Blocked; got != (BlockedRelease{}) {
			t.Errorf("blocked: %+v, want nothing: the release is not there to be offered", got)
		}

		// Published again, it is verified again.
		before := r.verifier.Calls()
		r.source.SetTags("0.4.0")
		r.offers(t, "v0.4.0")
		if r.verifier.Calls()-before != len(Images) {
			t.Errorf("%d images were verified, want all four", r.verifier.Calls()-before)
		}
	})

	t.Run("the offer falls to the next version", func(t *testing.T) {
		r := newRoundRig(t, "v0.4.0", "v0.5.0")
		r.offers(t, "v0.5.0")
		r.source.SetTags("0.3.0", "0.4.0")
		r.offers(t, "v0.4.0")
		if got := statuses(t, r.store); !maps.Equal(got, map[string]string{"v0.4.0": "verified", "v0.5.0": "incomplete"}) {
			t.Errorf("statuses: %v", got)
		}
	})

	t.Run("an incomplete version that is complete at the next round", func(t *testing.T) {
		r := newRoundRig(t, "v0.4.0")
		r.source.Omit(AgentRepository, "v0.4.0")
		r.offers(t, "")
		if got, want := r.state(t).Blocked, (BlockedRelease{Version: "v0.4.0", Reason: "incomplete"}); got != want {
			t.Fatalf("blocked: %+v, want %+v", got, want)
		}
		r.source.Restore(AgentRepository, "v0.4.0")
		r.offers(t, "v0.4.0")
		if got := r.state(t).Blocked; got != (BlockedRelease{}) {
			t.Errorf("blocked: %+v, want nothing", got)
		}
	})
}

// TestBlockedFollowsTheRunningVersion: what is not offered is told only while it is newer than the
// running version, without a request.
func TestBlockedFollowsTheRunningVersion(t *testing.T) {
	r := newRoundRig(t, "v0.4.0")
	r.source.Omit(AgentRepository, "v0.4.0")
	r.offers(t, "")
	for running, want := range map[string]BlockedRelease{
		"v0.3.9": {Version: "v0.4.0", Reason: "incomplete"},
		"v0.4.0": {},
		"v0.5.0": {},
	} {
		s := New(Options{
			Store: r.store, Version: running, SourceURL: repositoryURL, Log: slog.New(slog.DiscardHandler),
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("a request: %s %s", req.Method, req.URL)
				return nil, errors.New("no network in this test")
			}),
		})
		st, err := s.State(testsupport.Context(t))
		if err != nil {
			t.Fatal(err)
		}
		if st.Blocked != want {
			t.Errorf("as %s: blocked %+v, want %+v", running, st.Blocked, want)
		}
	}
	if calls := r.source.Calls(); !slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, releasetest.StepTags) }) {
		t.Fatalf("the fake source was not used: %v", calls)
	}
}
