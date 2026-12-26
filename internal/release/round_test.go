// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/regclient/regclient/types/errs"
	"github.com/sigstore/sigstore-go/pkg/root"

	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// trustFunc is a Trust written as a function.
type trustFunc func(context.Context) (root.TrustedMaterial, error)

func (f trustFunc) Load(ctx context.Context) (root.TrustedMaterial, error) { return f(ctx) }

func (f trustFunc) LoadLocal(ctx context.Context) (root.TrustedMaterial, error) { return f(ctx) }

// roundRig is a v0.3.0 service over a fake source, a fake verifier and a database of its own. What
// it sends is for the release notes only, and goes to github.
type roundRig struct {
	*Service
	source   *releasetest.Source
	verifier *releasetest.Verifier
	// notes answers for GitHub, through github, which a test may put something else in front of.
	notes   *releasetest.Registry
	github  http.RoundTripper
	clock   *testClock
	outcome Outcome
	// off is the check's switch, turned off.
	off bool
	// loads is how often the trusted root was asked for, and load, when set, answers instead.
	loads int
	load  func() error
}

func newRoundRig(t *testing.T, versions ...string) *roundRig {
	t.Helper()
	r := &roundRig{
		source:   releasetest.NewSource(ErrNoTag, versions...),
		verifier: releasetest.NewVerifier(ErrUnverified),
		clock:    newTestClock(),
		notes:    releasetest.NewRegistry(),
	}
	r.github = r.notes
	r.Service = New(Options{
		Store: newTestStore(t), Version: "v0.3.0", SourceURL: repositoryURL, Clock: r.clock,
		Enabled:   func() bool { return !r.off },
		Transport: notesOnly(t, func(req *http.Request) (*http.Response, error) { return r.github.RoundTrip(req) }),
		Log:       slog.New(slog.DiscardHandler),
		Ended:     func(o Outcome) { r.outcome = o },
	})
	r.Service.source = func(context.Context) Source { return r.source }
	r.Service.verifier = r.verifier
	r.trust = trustFunc(func(context.Context) (root.TrustedMaterial, error) {
		r.loads++
		if r.load != nil {
			return nil, r.load()
		}
		return nil, nil
	})
	return r
}

func (r *roundRig) run(t *testing.T) Outcome {
	t.Helper()
	r.outcome = Outcome{}
	r.round(testsupport.Context(t))
	return r.outcome
}

func checkState(t *testing.T, st *store.Store) sqlc.GetReleaseCheckStateRow {
	t.Helper()
	row, err := st.Q.GetReleaseCheckState(testsupport.Context(t))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return row
}

// statuses is the stored status of every version there is a row of.
func statuses(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.Read.QueryContext(testsupport.Context(t), `SELECT version, status FROM release_versions`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var version, status string
		if err := rows.Scan(&version, &status); err != nil {
			t.Fatal(err)
		}
		out[version] = status
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// tables is both tables of the release check as text, so that two readings are equal only when
// nothing was written between them.
func tables(t *testing.T, st *store.Store) string {
	t.Helper()
	out := fmt.Sprintf("%+v\n", checkState(t, st))
	for _, version := range slices.Sorted(maps.Keys(statuses(t, st))) {
		row, err := st.Q.GetReleaseVersion(testsupport.Context(t), version)
		if err != nil {
			t.Fatal(err)
		}
		out += fmt.Sprintf("%+v\n", row)
	}
	return out
}

// seedOffer stores what an earlier round that offered v0.3.5 left. That version is in no source of
// these tests, so a round that succeeds withdraws it and a round that fails keeps it.
func seedOffer(t *testing.T, st *store.Store, at time.Time) {
	t.Helper()
	ctx := testsupport.Context(t)
	if err := st.Q.SaveReleaseVersion(ctx, sqlc.SaveReleaseVersionParams{
		Version: "v0.3.5", Status: statusVerified, VerifiedAt: at.UnixNano(),
		ServerDigest: "sha256:aa", AgentDigest: "sha256:bb", IngressDigest: "sha256:cc", KeepalivedDigest: "sha256:dd",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Q.SaveReleaseCheck(ctx, sqlc.SaveReleaseCheckParams{CheckedAt: at.UnixNano(), OfferedVersion: "v0.3.5"}); err != nil {
		t.Fatal(err)
	}
}

// TestRoundChoosesTheVersion is which version a round offers and which it names as not offered
// (D-10, D-11, D-24).
func TestRoundChoosesTheVersion(t *testing.T) {
	type rig = *roundRig
	type row struct {
		name     string
		versions []string
		setup    func(rig)
		offer    string
		blocked  string
		reason   string
		statuses map[string]string
	}
	rows := []row{
		{
			name: "the newest is good", versions: []string{"v0.4.0", "v0.5.0"},
			offer: "v0.5.0", statuses: map[string]string{"v0.5.0": "verified", "v0.4.0": "seen"},
		},
		{
			name: "the newest is incomplete", versions: []string{"v0.4.0", "v0.5.0"},
			setup: func(r rig) { r.source.Omit(AgentRepository, "v0.5.0") },
			offer: "v0.4.0", blocked: "v0.5.0", reason: "incomplete",
			statuses: map[string]string{"v0.4.0": "verified", "v0.5.0": "incomplete"},
		},
		{
			name: "the newest does not verify", versions: []string{"v0.4.0", "v0.5.0"},
			setup: func(r rig) { r.verifier.Refuse("v0.5.0") },
			offer: "v0.4.0", blocked: "v0.5.0", reason: "unverified",
			statuses: map[string]string{"v0.4.0": "verified", "v0.5.0": "unverified"},
		},
		{
			name: "two bad and the third good", versions: []string{"v0.4.0", "v0.5.0", "v0.6.0"},
			setup: func(r rig) {
				r.verifier.Refuse("v0.6.0")
				r.source.Omit(IngressRepository, "v0.5.0")
			},
			offer: "v0.4.0", blocked: "v0.6.0", reason: "unverified",
			statuses: map[string]string{"v0.4.0": "verified", "v0.5.0": "incomplete", "v0.6.0": "unverified"},
		},
		{
			name: "three bad and a fourth good", versions: []string{"v0.4.0", "v0.5.0", "v0.6.0", "v0.7.0"},
			setup: func(r rig) {
				for _, v := range []string{"v0.5.0", "v0.6.0", "v0.7.0"} {
					r.verifier.Refuse(v)
				}
			},
			blocked: "v0.7.0", reason: "unverified",
			statuses: map[string]string{"v0.5.0": "unverified", "v0.6.0": "unverified", "v0.7.0": "unverified"},
		},
		{
			name: "the only newer one is a pre-release", versions: []string{"v0.3.0", "v0.4.0-rc.1"},
			statuses: map[string]string{},
		},
		{
			name: "the only plain tag is the running version", versions: []string{"v0.3.0"},
			statuses: map[string]string{},
		},
		{
			// REL-03: by number, not by letter.
			name: "0.9.0 verified and 0.10.0 incomplete", versions: []string{"v0.9.0", "v0.10.0"},
			setup: func(r rig) { r.source.Omit(KeepalivedRepository, "v0.10.0") },
			offer: "v0.9.0", blocked: "v0.10.0", reason: "incomplete",
			statuses: map[string]string{"v0.9.0": "verified", "v0.10.0": "incomplete"},
		},
	}
	for _, image := range Images {
		rows = append(rows, row{
			name: "no " + image.Component + " image", versions: []string{"v0.4.0"},
			setup:   func(r rig) { r.source.Omit(image.Repository, "v0.4.0") },
			blocked: "v0.4.0", reason: "incomplete",
			statuses: map[string]string{"v0.4.0": "incomplete"},
		})
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			r := newRoundRig(t, tc.versions...)
			seedOffer(t, r.store, r.clock.Now().Add(-time.Hour))
			if tc.setup != nil {
				tc.setup(r)
			}
			out := r.run(t)
			if out.Err != nil || out.Cancelled || out.Code != "" || out.Offer != tc.offer {
				t.Fatalf("round: %+v, want the offer %q", out, tc.offer)
			}
			row := checkState(t, r.store)
			now := r.clock.Now().UnixNano()
			if row.OfferedVersion != tc.offer || row.BlockedVersion != tc.blocked || row.BlockedReason != tc.reason ||
				row.LastCheckAt != now || row.LastOkAt != now || row.LastErrorCode != "" {
				t.Errorf("stored: %+v, want offer %q, blocked %q (%s), both times %d and no code",
					row, tc.offer, tc.blocked, tc.reason, now)
			}
			got := statuses(t, r.store)
			delete(got, "v0.3.5")
			if !maps.Equal(got, tc.statuses) {
				t.Errorf("statuses: %v, want %v", got, tc.statuses)
			}
			for version, status := range tc.statuses {
				stored, err := r.store.Q.GetReleaseVersion(testsupport.Context(t), version)
				if err != nil {
					t.Fatal(err)
				}
				if status != statusVerified {
					if stored.VerifiedAt != 0 {
						t.Errorf("%s is %s and has a time of verification", version, status)
					}
					continue
				}
				for i, digest := range []string{stored.ServerDigest, stored.AgentDigest, stored.IngressDigest, stored.KeepalivedDigest} {
					if want := r.source.DigestOf(Images[i].Repository, version); digest != want {
						t.Errorf("the stored %s digest of %s is %q, want %q", Images[i].Component, version, digest, want)
					}
				}
			}
			// A version below the cap, or below the offer, is not looked at.
			for _, call := range r.source.Calls() {
				_, tag, _ := strings.Cut(call, ":")
				status, judged := tc.statuses["v"+tag]
				if strings.HasPrefix(call, releasetest.StepDigest+" ") && (!judged || status == "seen") {
					t.Errorf("a version that was not to be tried was asked for: %s", call)
				}
			}
			if r.loads > 1 {
				t.Errorf("the trusted root was loaded %d times in one round", r.loads)
			}
		})
	}
}

// TestRoundKeepsTheOfferBelowTheCap is a round that finds as many versions above the offered one as it
// tries, none of them a release: the offer stays while it is published and verifies (T-50-46).
func TestRoundKeepsTheOfferBelowTheCap(t *testing.T) {
	above := []string{"v97.0.0", "v98.0.0", "v99.0.0"}
	setup := func(t *testing.T) *roundRig {
		r := newRoundRig(t, append([]string{"v0.4.0", "v0.5.0"}, above...)...)
		for _, version := range above {
			r.source.Omit(AgentRepository, version)
		}
		if err := r.store.Q.SaveReleaseCheck(testsupport.Context(t), sqlc.SaveReleaseCheckParams{
			CheckedAt: r.clock.Now().Add(-time.Hour).UnixNano(), OfferedVersion: "v0.4.0",
		}); err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, tc := range []struct {
		name, offer string
		change      func(*roundRig)
	}{
		{name: "it still verifies", offer: "v0.4.0", change: func(*roundRig) {}},
		{name: "it no longer verifies", change: func(r *roundRig) { r.verifier.Refuse("v0.4.0") }},
		{name: "it is installed", change: func(r *roundRig) { r.build.Version = "v0.4.0" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := setup(t)
			tc.change(r)
			if out := r.run(t); out.Err != nil || out.Code != "" || out.Offer != tc.offer {
				t.Fatalf("round: %+v, want the offer %q", out, tc.offer)
			}
			row := checkState(t, r.store)
			if row.OfferedVersion != tc.offer || row.BlockedVersion != "v99.0.0" || row.BlockedReason != statusIncomplete {
				t.Errorf("stored: %+v, want the offer %q and v99.0.0 blocked as incomplete", row, tc.offer)
			}
		})
	}
}

// fault is one way a request can fail on the way, and the reason a round that met it has to give.
type fault struct {
	name string
	code string
	do   func(http.RoundTripper, *http.Request) (*http.Response, error)
}

func failWith(err error) func(http.RoundTripper, *http.Request) (*http.Response, error) {
	return func(_ http.RoundTripper, _ *http.Request) (*http.Response, error) { return nil, err }
}

func answerWith(status int) func(http.RoundTripper, *http.Request) (*http.Response, error) {
	return func(_ http.RoundTripper, req *http.Request) (*http.Response, error) {
		return answer(req, status, nil), nil
	}
}

// garbage is a 200 with a page where a manifest, a list or a token was asked for.
func garbage(_ http.RoundTripper, req *http.Request) (*http.Response, error) {
	const page = "<html>sign in to the network</html>"
	res := answer(req, http.StatusOK, http.Header{"Content-Type": {"text/html"}, "Content-Length": {fmt.Sprint(len(page))}})
	res.ContentLength = int64(len(page))
	if req.Method != http.MethodHead {
		res.Body = io.NopCloser(strings.NewReader(page))
	}
	return res, nil
}

// cutShort is the real answer with the second half of its body missing.
func cutShort(base http.RoundTripper, req *http.Request) (*http.Response, error) {
	res, err := base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	res.Body = io.NopCloser(bytes.NewReader(body[:len(body)/2]))
	return res, nil
}

var faults = []fault{
	{"a timeout", CodeTimedOut, failWith(&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded})},
	{"a refused connection", CodeRegistryUnreachable, failWith(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)})},
	{"a name that does not resolve", CodeRegistryUnreachable, failWith(&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "ghcr.io", IsNotFound: true}})},
	{"500", CodeRegistryUnreachable, answerWith(http.StatusInternalServerError)},
	{"403", CodeRegistryRefused, answerWith(http.StatusForbidden)},
	{"429", CodeRateLimited, answerWith(http.StatusTooManyRequests)},
	{"a body that is not a manifest", CodeUnexpectedAnswer, garbage},
}

// TestRoundTransient is every way of failing on the way, at every step of a round: the round fails
// with its reason, no version gets a new status and the offer stays (D-16, D-23). None of them is
// ever a verdict on a release. The requests go through the guard and regclient as they do on a
// server, since regclient reports some of them as something else.
func TestRoundTransient(t *testing.T) {
	signed := func(req *http.Request) bool { return req.Header.Get("Authorization") != "" }
	steps := []struct {
		name string
		at   func(*http.Request) bool
	}{
		{"the tags", func(req *http.Request) bool { return signed(req) && strings.HasSuffix(req.URL.Path, "/tags/list") }},
		{"the token", func(req *http.Request) bool { return req.URL.Path == "/token" }},
		{"a digest", func(req *http.Request) bool {
			return signed(req) && req.Method == http.MethodHead && strings.Contains(req.URL.Path, "/manifests/")
		}},
		{"the referrers", func(req *http.Request) bool {
			return signed(req) && strings.Contains(req.URL.Path, "/manifests/sha256-")
		}},
		{"a bundle", func(req *http.Request) bool { return req.URL.Host == blobHost }},
		// The loader goes on to the built-in root when the mirror fails; here that one is unusable.
		{"the trust root", func(req *http.Request) bool { return req.URL.Host == trustRootHost }},
	}
	for _, step := range steps {
		cut := fault{"a body cut short", CodeUnexpectedAnswer, cutShort}
		for _, f := range append(slices.Clone(faults), cut) {
			trustStep := step.name == "the trust root"
			// A HEAD has no body to cut, and the registry has no mirror metadata to cut either.
			if f.name == cut.name && (step.name == "a digest" || trustStep) {
				continue
			}
			want := f.code
			if trustStep {
				want = CodeTrustRootUnavailable
			}
			t.Run(f.name+" at "+step.name, func(t *testing.T) {
				t.Parallel()
				registry := releasetest.NewRegistry()
				clock := newTestClock()
				met := 0
				var outcome Outcome
				embedded := releasetest.TrustedRoot()
				if trustStep {
					embedded = []byte("no trusted root")
				}
				s := New(Options{
					Store: newTestStore(t), Version: "v0.3.0", SourceURL: repositoryURL, Clock: clock,
					EmbeddedRoot: embedded, Log: slog.New(slog.DiscardHandler),
					Ended: func(o Outcome) { outcome = o },
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						if step.at(req) {
							met++
							return f.do(registry, req)
						}
						return registry.RoundTrip(req)
					}),
				})
				before := clock.Now().Add(-time.Hour)
				seedOffer(t, s.store, before)
				versions := tables(t, s.store)

				s.round(testsupport.Context(t))

				if met == 0 {
					t.Fatal("the round did not come to the step")
				}
				if outcome.Cancelled || outcome.Code != want || outcome.Offer != "" || outcome.Err == nil {
					t.Fatalf("round: %+v, want it failed with %s", outcome, want)
				}
				row := checkState(t, s.store)
				if row.LastErrorCode != want || row.LastCheckAt != clock.Now().UnixNano() || row.LastOkAt != before.UnixNano() ||
					row.OfferedVersion != "v0.3.5" || row.BlockedVersion != "" {
					t.Errorf("stored: %+v, want the code %s, the new check time and the offer of v0.3.5 kept", row, want)
				}
				_, was, _ := strings.Cut(versions, "\n")
				_, is, _ := strings.Cut(tables(t, s.store), "\n")
				if was != is {
					t.Errorf("a version was written by a failed round:\n%s", is)
				}
			})
		}
	}

	t.Run("no usable trust root", func(t *testing.T) {
		r := newRoundRig(t, "v0.4.0")
		r.load = func() error { return ErrNoTrustRoot }
		seedOffer(t, r.store, r.clock.Now().Add(-time.Hour))
		if out := r.run(t); out.Code != CodeTrustRootUnavailable {
			t.Fatalf("round: %+v", out)
		}
		if got := statuses(t, r.store); !maps.Equal(got, map[string]string{"v0.3.5": "verified"}) {
			t.Errorf("statuses: %v", got)
		}
	})

	// A newest version that could not be judged does not give way to the next one.
	for _, step := range []string{releasetest.StepDigest, releasetest.StepReferrers, releasetest.StepBundle, releasetest.StepVerify} {
		t.Run("the newest fails at "+step, func(t *testing.T) {
			r := newRoundRig(t, "v0.4.0", "v0.5.0")
			seedOffer(t, r.store, r.clock.Now().Add(-time.Hour))
			failed := false
			once := func(at string) error {
				if at != step || failed {
					return nil
				}
				failed = true
				return errors.New("something went wrong")
			}
			r.source.Before(once)
			r.verifier.Before(once)
			if out := r.run(t); out.Code != CodeUnexpectedAnswer || out.Offer != "" {
				t.Fatalf("round: %+v", out)
			}
			for _, call := range r.source.Calls() {
				if strings.HasSuffix(call, ":0.4.0") {
					t.Errorf("the next version was tried: %s", call)
				}
			}
			if got := statuses(t, r.store); !maps.Equal(got, map[string]string{"v0.3.5": "verified"}) {
				t.Errorf("statuses: %v", got)
			}
		})
	}
}

// TestRoundListThatCannotBeRight: TierPlan's versions are never deleted, so a list without one
// plain version, or one that was cut off, says nothing and withdraws nothing (REL-03).
func TestRoundListThatCannotBeRight(t *testing.T) {
	cut := make([]string, tagLimit)
	for i := range cut {
		cut[i] = fmt.Sprintf("0.%d.0", i+4)
	}
	for name, tags := range map[string][]string{
		"no tag at all":        {},
		"no plain version tag": {"edge", "0.4", "0.4.0-rc.1", "sha256-abc"},
		"cut at the tag limit": cut,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRoundRig(t)
			r.source.SetTags(tags...)
			before := r.clock.Now().Add(-time.Hour)
			seedOffer(t, r.store, before)
			if out := r.run(t); out.Code != CodeUnexpectedAnswer {
				t.Fatalf("round: %+v, want %s", out, CodeUnexpectedAnswer)
			}
			if row := checkState(t, r.store); row.OfferedVersion != "v0.3.5" || row.LastOkAt != before.UnixNano() {
				t.Errorf("stored: %+v, want the offer and the last success kept", row)
			}
			if calls := r.source.Calls(); len(calls) != 1 {
				t.Errorf("%d calls, want the tag list alone: %v", len(calls), calls[:min(len(calls), 5)])
			}
		})
	}
}

// TestRoundCancelled: a round that is cancelled from outside before it commits stores nothing.
func TestRoundCancelled(t *testing.T) {
	r := newRoundRig(t, "v0.4.0")
	seedOffer(t, r.store, r.clock.Now().Add(-time.Hour))
	before := tables(t, r.store)
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	r.source.Before(func(step string) error {
		if step == releasetest.StepBundle {
			cancel()
		}
		return nil
	})
	r.round(ctx)
	if !r.outcome.Cancelled || r.outcome.Code != "" {
		t.Fatalf("round: %+v, want it cancelled", r.outcome)
	}
	if after := tables(t, r.store); after != before {
		t.Errorf("a cancelled round wrote:\n%s", after)
	}
}

// TestRoundTurnedOff: a round during which the check is turned off has no reason and stores
// nothing, whatever the library made of the refusal (D-20).
func TestRoundTurnedOff(t *testing.T) {
	const trustStep = "trust root"
	for _, step := range []string{releasetest.StepTags, releasetest.StepDigest, releasetest.StepReferrers, releasetest.StepBundle, trustStep} {
		for name, refusal := range map[string]error{
			"the refusal itself":  fmt.Errorf("ask: %w", ErrOff),
			"an error of its own": errs.ErrRetryLimitExceeded,
		} {
			t.Run(step+", "+name, func(t *testing.T) {
				r := newRoundRig(t, "v0.4.0")
				seedOffer(t, r.store, r.clock.Now().Add(-time.Hour))
				before := tables(t, r.store)
				turnOff := func(at string) error {
					if at != step {
						return nil
					}
					r.off = true
					return refusal
				}
				r.source.Before(turnOff)
				r.load = nil
				if step == trustStep {
					r.load = func() error { return turnOff(trustStep) }
				}
				out := r.run(t)
				if !out.Cancelled || out.Code != "" || out.Offer != "" {
					t.Fatalf("round: %+v, want it cancelled", out)
				}
				if after := tables(t, r.store); after != before {
					t.Errorf("a round that was turned off wrote:\n%s", after)
				}
			})
		}
	}
}

// hookedClock is a testClock that calls hook when the time is asked for the n-th time.
type hookedClock struct {
	*testClock
	n    int
	hook func()
}

func (c *hookedClock) Now() time.Time {
	c.n--
	if c.n == 0 {
		c.hook()
	}
	return c.testClock.Now()
}

// TestRoundTurnedOffAtTheCommit: the switch goes off while a round has the write connection and has not
// committed, which is where the two meet, since the switch's own route holds that connection first. The
// round asks for the time only there: first for what it found, then for the notes. Nothing of the open
// transaction is stored, also when the check is on again before the commit (D-20).
func TestRoundTurnedOffAtTheCommit(t *testing.T) {
	off := func(r *roundRig) {
		r.off = true
		r.SwitchChanged(false)
	}
	for name, change := range map[string]func(*roundRig){
		"off": off,
		"off and on again": func(r *roundRig) {
			off(r)
			r.off = false
			r.SwitchChanged(true)
		},
	} {
		for _, fails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a check that fails %v", name, fails), func(t *testing.T) {
				r := newRoundRig(t, "v0.4.0")
				seedOffer(t, r.store, r.clock.Now().Add(-time.Hour))
				before := tables(t, r.store)
				if fails {
					r.source.Before(func(string) error { return errors.New("something went wrong") })
				}
				r.Service.clock = &hookedClock{testClock: r.clock, n: 1, hook: func() { change(r) }}
				if out := r.run(t); !out.Cancelled || out.Code != "" || out.Offer != "" || !errors.Is(out.Err, ErrOff) {
					t.Fatalf("round: %+v, want it cancelled", out)
				}
				if after := tables(t, r.store); after != before {
					t.Errorf("a round that was turned off wrote:\n%s", after)
				}
			})
		}
		t.Run(name+", at the notes", func(t *testing.T) {
			r := newRoundRig(t, "v0.4.0")
			r.notes.Notes("v0.4.0", http.StatusOK, "notes of v0.4.0")
			r.Service.clock = &hookedClock{testClock: r.clock, n: 2, hook: func() { change(r) }}
			// The offer was committed before.
			if out := r.run(t); out.Cancelled || out.Err != nil || out.Offer != "v0.4.0" {
				t.Fatalf("round: %+v, want the offer", out)
			}
			if len(r.notes.Requests()) != 1 {
				t.Errorf("%d requests for notes, want 1", len(r.notes.Requests()))
			}
			if text, _, fetched := r.notesOf(t, "v0.4.0"); fetched || text != "" {
				t.Errorf("the notes %q were stored after the check was turned off", text)
			}
		})
	}
}

// TestRoundRealNegatives is D-33 over the real signatures of v0.4.0: one image not published, one
// not signed and one tag that points at another image each give no offer.
func TestRoundRealNegatives(t *testing.T) {
	index := func(repository string) string { return releasetest.Refs()[repository]["0.4.0"] }
	for name, tc := range map[string]struct {
		setup  func(*releasetest.Registry)
		status string
	}{
		"the agent image is not there": {
			func(r *releasetest.Registry) { r.Omit(AgentRepository, "v0.4.0") }, "incomplete",
		},
		"the keepalived image has no referrers": {
			func(r *releasetest.Registry) {
				r.Omit(KeepalivedRepository, strings.Replace(index(KeepalivedRepository), ":", "-", 1))
			}, "unverified",
		},
		"the ingress tag points at the agent's index": {
			func(r *releasetest.Registry) { r.Point(IngressRepository, "0.4.0", index(AgentRepository)) }, "unverified",
		},
	} {
		t.Run(name, func(t *testing.T) {
			registry := releasetest.NewRegistry()
			tc.setup(registry)
			s, outcome := rounds(t, newTestClock(), registry)
			s.round(testsupport.Context(t))
			if outcome.Err != nil || outcome.Offer != "" {
				t.Fatalf("round: %+v, want no offer and no failure", *outcome)
			}
			row := checkState(t, s.store)
			if row.OfferedVersion != "" || row.BlockedVersion != "v0.4.0" || row.BlockedReason != tc.status {
				t.Errorf("stored: %+v, want v0.4.0 blocked as %s", row, tc.status)
			}
			if got := statuses(t, s.store); !maps.Equal(got, map[string]string{"v0.4.0": tc.status}) {
				t.Errorf("statuses: %v", got)
			}
		})
	}
}

// TestRoundReferrerThatIsGone: each image of v0.4.0 has two signatures, and one of them that the list
// names and the registry no longer has does not hide the other. With both gone the image is not signed,
// and any other fault on the way still says nothing of the release.
func TestRoundReferrerThatIsGone(t *testing.T) {
	manifest := func(req *http.Request) bool {
		return strings.HasPrefix(req.URL.Path, "/v2/ianglennon/tierplan/manifests/sha256:")
	}
	// The server image is judged first, so its two are the first that are asked for.
	bundle := func(req *http.Request) bool { return req.URL.Host == blobHost }
	for _, tc := range []struct {
		name   string
		at     func(*http.Request) bool
		gone   []int
		status int
		// code is why the round fails; verdict is what is stored of v0.4.0 when it does not.
		code, verdict string
	}{
		{"the first manifest", manifest, []int{0}, http.StatusNotFound, "", statusVerified},
		{"the second manifest", manifest, []int{1}, http.StatusNotFound, "", statusVerified},
		{"the first bundle", bundle, []int{0}, http.StatusNotFound, "", statusVerified},
		{"the second bundle", bundle, []int{1}, http.StatusNotFound, "", statusVerified},
		{"both manifests", manifest, []int{0, 1}, http.StatusNotFound, "", statusUnverified},
		{"both bundles", bundle, []int{0, 1}, http.StatusNotFound, "", statusUnverified},
		{"a manifest that cannot be served now", manifest, []int{0}, http.StatusInternalServerError, CodeRegistryUnreachable, ""},
		{"a bundle that may not be read", bundle, []int{0}, http.StatusForbidden, CodeRegistryRefused, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := releasetest.NewRegistry()
			var seen []string
			s, outcome := rounds(t, newTestClock(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if tc.at(req) {
					if !slices.Contains(seen, req.URL.Path) {
						seen = append(seen, req.URL.Path)
					}
					if slices.Contains(tc.gone, slices.Index(seen, req.URL.Path)) {
						return answer(req, tc.status, nil), nil
					}
				}
				return registry.RoundTrip(req)
			}))
			var log bytes.Buffer
			s.log = slog.New(slog.NewTextHandler(&log, nil))
			s.round(testsupport.Context(t))
			if outcome.Code != tc.code || (tc.code == "") != (outcome.Err == nil) || (outcome.Offer != "") != (tc.verdict == statusVerified) {
				t.Fatalf("round: %+v, want the code %q and %q", *outcome, tc.code, tc.verdict)
			}
			if got := statuses(t, s.store)["v0.4.0"]; got != tc.verdict {
				t.Errorf("v0.4.0 is stored as %q, want %q", got, tc.verdict)
			}
			passed := 0
			if tc.status == http.StatusNotFound {
				passed = len(tc.gone)
			}
			if n := strings.Count(log.String(), "a referrer of an image is not there"); n != passed {
				t.Errorf("%d referrers are logged as passed over, want %d:\n%s", n, passed, log.String())
			}
		})
	}
}

// TestRoundSameDigestTwice: the ingress repository serves the agent's genuine index under its own
// tag. With the agent's genuine signatures beside it every signature check would pass, since a
// signature names a digest and no repository. The four digests have to be four.
func TestRoundSameDigestTwice(t *testing.T) {
	agent := releasetest.Refs()[AgentRepository]["0.4.0"]
	fallback := strings.Replace(agent, ":", "-", 1)
	for name, withSignatures := range map[string]bool{"without its signatures": false, "with its signatures": true} {
		t.Run(name, func(t *testing.T) {
			registry := releasetest.NewRegistry()
			registry.Point(IngressRepository, "0.4.0", agent)
			if withSignatures {
				registry.Point(IngressRepository, fallback, releasetest.Refs()[AgentRepository][fallback])
			}
			s, outcome := rounds(t, newTestClock(), registry)
			s.round(testsupport.Context(t))
			if outcome.Err != nil || outcome.Offer != "" {
				t.Fatalf("round: %+v, want no offer and no failure", *outcome)
			}
			if got := statuses(t, s.store); !maps.Equal(got, map[string]string{"v0.4.0": "unverified"}) {
				t.Errorf("statuses: %v, want v0.4.0 unverified", got)
			}
			for _, req := range registry.Requests() {
				if strings.Contains(req.Path, "sha256") || strings.Contains(req.Path, "/referrers/") {
					t.Errorf("a signature was asked for: %s%s", req.Host, req.Path)
				}
			}
		})
	}
}

// TestReasonOf is what reasonOf says of the errors that no request of these tests raises.
func TestReasonOf(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nothing", nil, ""},
		{"the check is off", fmt.Errorf("ask: %w", ErrOff), ""},
		{"cancelled", fmt.Errorf("ask: %w", context.Canceled), ""},
		{"cancelled in regclient's wait", errs.ErrCanceled, ""},
		{"the round's time is up", fmt.Errorf("ask: %w", context.DeadlineExceeded), CodeTimedOut},
		{"a host that is blocked", fmt.Errorf("ask: %w", ErrRateLimited), CodeRateLimited},
		{"a request that may not be made", fmt.Errorf("ask: %w", ErrRefused), CodeUnexpectedAnswer},
		{"no trusted root", fmt.Errorf("load: %w", ErrNoTrustRoot), CodeTrustRootUnavailable},
		{"nobody knows", errors.New("something went wrong"), CodeUnexpectedAnswer},
	} {
		if got := reasonOf(tc.err); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestLogOfAFailedCheck: what an answer holds does not reach the log at length, nor the signature in the
// address of a download, whatever the library that met it put in its error.
func TestLogOfAFailedCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   func(*http.Request) bool
		do   func(*http.Request) (*http.Response, error)
		says string
		code string
	}{
		{
			"a page in place of the tags",
			func(req *http.Request) bool { return strings.HasSuffix(req.URL.Path, "/tags/list") },
			func(req *http.Request) (*http.Response, error) {
				res := answer(req, http.StatusBadGateway, nil)
				res.Body = io.NopCloser(strings.NewReader(strings.Repeat("<p>no\nway</p>\n", 1<<16)))
				return res, nil
			}, "Bad Gateway", CodeRegistryUnreachable,
		},
		{
			"a blob host that is not reached",
			func(req *http.Request) bool { return req.URL.Host == blobHost },
			func(*http.Request) (*http.Response, error) {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
			}, blobHost, CodeRegistryUnreachable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := releasetest.NewRegistry()
			s, outcome := rounds(t, newTestClock(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if tc.at(req) {
					return tc.do(req)
				}
				return registry.RoundTrip(req)
			}))
			var log bytes.Buffer
			s.log = slog.New(slog.NewTextHandler(&log, nil))
			s.round(testsupport.Context(t))
			if outcome.Code != tc.code {
				t.Fatalf("round: code %q, want %q", outcome.Code, tc.code)
			}
			said := ""
			for line := range strings.Lines(log.String()) {
				if strings.Contains(line, "the check failed") {
					said = line
				}
			}
			if !strings.Contains(said, tc.says) || len(said) > 2*maxLogText {
				t.Errorf("the log of the check is %d bytes, want %q in at most %d: %.600s", len(said), tc.says, 2*maxLogText, said)
			}
			if strings.Contains(log.String(), "sig=") {
				t.Errorf("the log holds the signature of a download: %.2000s", log.String())
			}
		})
	}
}

func TestLogText(t *testing.T) {
	long := logText(errors.New(strings.Repeat("é", maxLogText)))
	if want := strings.Repeat("é", maxLogText/2) + "…"; long != want {
		t.Errorf("a long text gives %q", long)
	}
	for in, want := range map[string]string{
		"nothing to hide": "nothing to hide",
		`Get "https://pkg.example/a?se=1&sig=x\"y": refused`:    `Get "https://pkg.example/a?…": refused`,
		"to https://someone@ghcr.io/v2/?page=2 and not further": "to https://ghcr.io/v2/?… and not further",
		"one\nline\r\nof\u2028many\x1b[31m":                     "one line  of many [31m",
	} {
		if got := logText(errors.New(in)); got != want {
			t.Errorf("logText(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestReasonsMatchTheTable holds the codes to the list the column accepts, both ways: a code that
// is missing there would make a failed round store nothing.
func TestReasonsMatchTheTable(t *testing.T) {
	st := newTestStore(t)
	var schema string
	if err := st.Read.QueryRowContext(testsupport.Context(t),
		`SELECT sql FROM sqlite_master WHERE name = 'release_check_state'`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	list := regexp.MustCompile(`CHECK \(last_error_code IN\s*\(([^)]*)\)`).FindStringSubmatch(schema)
	if list == nil {
		t.Fatalf("no list of codes in the table: %s", schema)
	}
	var checked []string
	for _, quoted := range regexp.MustCompile(`'([^']*)'`).FindAllStringSubmatch(list[1], -1) {
		if quoted[1] != "" { // no failure
			checked = append(checked, quoted[1])
		}
	}
	slices.Sort(checked)
	if codes := slices.Sorted(slices.Values(reasonCodes)); !slices.Equal(codes, checked) {
		t.Errorf("reasons.go has %v, the table accepts %v", codes, checked)
	}
}
