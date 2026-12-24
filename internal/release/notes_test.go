// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// releasePath is the path GitHub is asked for the notes of a release at, before its version.
const releasePath = "/repos/ianglennon/tierplan/releases/tags/"

// notesOnly is the transport of a rig that sends nothing but requests for release notes: github
// answers those, and any other request fails the test.
func notesOnly(t *testing.T, github roundTripFunc) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == notesHost {
			return github(req)
		}
		t.Errorf("a request left the fakes: %s %s", req.Method, req.URL)
		return nil, errors.New("no network in this test")
	}
}

// notesAsked are the versions whose notes GitHub was asked for since the first skip requests, in the
// order they were asked.
func (r *roundRig) notesAsked(t *testing.T, skip int) []string {
	t.Helper()
	var out []string
	for _, req := range r.notes.Requests()[skip:] {
		version, ok := strings.CutPrefix(req.Path, releasePath)
		if req.Host != notesHost || req.Method != http.MethodGet || !ok {
			t.Errorf("GitHub was asked %s %s%s", req.Method, req.Host, req.Path)
		}
		out = append(out, version)
	}
	return out
}

// checkNow is a round a person asked for, a minute after the last.
func (r *roundRig) checkNow(t *testing.T) Outcome {
	t.Helper()
	r.clock.advance(time.Minute)
	if result, _, err := r.CheckNow(testsupport.Context(t)); err != nil || result != CheckStarted {
		t.Fatalf("CheckNow: %v, %v", result, err)
	}
	return r.run(t)
}

// notesOf is what is stored of the notes of version: the text, and whether it was cut and fetched.
func (r *roundRig) notesOf(t *testing.T, version string) (text string, truncated, fetched bool) {
	t.Helper()
	row := r.stored(t, version)
	return row.Notes, row.NotesTruncated != 0, row.NotesFetchedAt != 0
}

// TestNotesFetchedOnce: the notes of every release above the running one up to the offer are read in
// the check that found the offer, once. Check now reads the offered one again (D-28).
func TestNotesFetchedOnce(t *testing.T) {
	versions := []string{"v0.3.1", "v0.3.2", "v0.4.0"}
	noted := func(t *testing.T) *roundRig {
		t.Helper()
		r := newRoundRig(t, versions...)
		for _, v := range versions {
			r.notes.Notes(v, http.StatusOK, "notes of "+v)
		}
		return r
	}

	r := noted(t)
	r.offers(t, "v0.4.0")
	if got, want := r.notesAsked(t, 0), []string{"v0.4.0", "v0.3.2", "v0.3.1"}; !slices.Equal(got, want) {
		t.Fatalf("asked for the notes of %v, want %v", got, want)
	}
	for _, v := range versions {
		text, truncated, fetched := r.notesOf(t, v)
		if text != "notes of "+v || truncated || !fetched {
			t.Errorf("%s: stored %q, truncated %v, fetched %v", v, text, truncated, fetched)
		}
		if at := r.stored(t, v).NotesFetchedAt; at != r.clock.Now().UnixNano() {
			t.Errorf("%s: fetched at %d, want the time of the round", v, at)
		}
	}
	// Storing the notes touches neither what was said of a version nor its digests.
	if got := statuses(t, r.store); !maps.Equal(got, map[string]string{"v0.3.1": "seen", "v0.3.2": "seen", "v0.4.0": "verified"}) {
		t.Errorf("statuses: %v", got)
	}
	r.ownDigests(t, "v0.4.0")

	sent := len(r.notes.Requests())
	r.clock.advance(6 * time.Hour)
	r.offers(t, "v0.4.0")
	if got := r.notesAsked(t, sent); len(got) != 0 {
		t.Errorf("a second check asked for the notes of %v again", got)
	}

	r.notes.Notes("v0.4.0", http.StatusOK, "corrected")
	r.notes.Notes("v0.3.2", http.StatusOK, "also changed")
	if out := r.checkNow(t); out.Offer != "v0.4.0" || out.Err != nil {
		t.Fatalf("round: %+v", out)
	}
	if got := r.notesAsked(t, sent); !slices.Equal(got, []string{"v0.4.0"}) {
		t.Errorf("Check now asked for the notes of %v, want v0.4.0 alone", got)
	}
	if text, _, _ := r.notesOf(t, "v0.4.0"); text != "corrected" {
		t.Errorf("stored %q, want the corrected text", text)
	}
	if text, _, _ := r.notesOf(t, "v0.3.2"); text != "notes of v0.3.2" {
		t.Errorf("stored %q for v0.3.2, want the text read before", text)
	}
	// The round after it was asked for by nobody.
	sent = len(r.notes.Requests())
	r.offers(t, "v0.4.0")
	if got := r.notesAsked(t, sent); len(got) != 0 {
		t.Errorf("the round after Check now asked for the notes of %v", got)
	}

	// A version that was seen is judged later, and one that was judged is not taken for seen.
	r.source.SetTags("0.3.1", "0.3.2", "0.4.0", "0.5.0")
	r.offers(t, "v0.5.0")
	if got := statuses(t, r.store); !maps.Equal(got, map[string]string{"v0.3.1": "seen", "v0.3.2": "seen", "v0.4.0": "verified", "v0.5.0": "verified"}) {
		t.Errorf("statuses: %v", got)
	}
	r.ownDigests(t, "v0.4.0")

	// Who joins a round before it reads the notes is served by it: before it has begun, and while it
	// is under way.
	joins := map[string]func(t *testing.T, r *roundRig){
		"a round that has not begun": func(t *testing.T, r *roundRig) {
			r.clock.advance(time.Minute)
			r.SwitchChanged(true) // the round is asked for, and not by Check now
			if result, _, err := r.CheckNow(testsupport.Context(t)); err != nil || result != CheckJoined {
				t.Fatalf("CheckNow: %v, %v", result, err)
			}
		},
		"a round under way": func(t *testing.T, r *roundRig) {
			r.source.Before(func(step string) error {
				if step != releasetest.StepTags {
					return nil
				}
				if result, _, err := r.CheckNow(testsupport.Context(t)); err != nil || result != CheckJoined {
					t.Errorf("CheckNow during the round: %v, %v", result, err)
				}
				return nil
			})
		},
	}
	for name, join := range joins {
		t.Run(name, func(t *testing.T) {
			r := noted(t)
			r.offers(t, "v0.4.0")
			sent := len(r.notes.Requests())
			join(t, r)
			r.offers(t, "v0.4.0")
			if got := r.notesAsked(t, sent); !slices.Equal(got, []string{"v0.4.0"}) {
				t.Errorf("asked for the notes of %v, want v0.4.0 again", got)
			}
		})
	}
}

// TestNotesNeverFailACheck: whatever GitHub does, the check succeeds and the offer stands; what was
// not had is asked for again by a later check (D-28). Nothing of a text reaches the log.
func TestNotesNeverFailACheck(t *testing.T) {
	const marker = "MARKER-of-the-notes"
	said := func(status int, body string) roundTripFunc {
		return func(req *http.Request) (*http.Response, error) {
			res := answer(req, status, nil)
			res.Body = io.NopCloser(strings.NewReader(body))
			return res, nil
		}
	}
	fails := func(err error) roundTripFunc {
		return func(*http.Request) (*http.Response, error) { return nil, err }
	}
	for _, tc := range []struct {
		name string
		// does is what GitHub does in place of answering for v0.4.0.
		does roundTripFunc
		// stops says that no further version is asked for in this check.
		stops bool
	}{
		{"404", said(http.StatusNotFound, marker), false},
		{"500", said(http.StatusInternalServerError, marker), false},
		{"a body that is not JSON", said(http.StatusOK, marker), false},
		{"JSON cut short", said(http.StatusOK, `{"body":"`+marker), false},
		{"a body that is not text", said(http.StatusOK, `{"body":["`+marker+`"]}`), false},
		{"over 1 MiB", said(http.StatusOK, `{"body":"`+marker+strings.Repeat("x", 1<<20)+`"}`), false},
		{"403 with no request left", func(req *http.Request) (*http.Response, error) {
			return answer(req, http.StatusForbidden, http.Header{"X-Ratelimit-Remaining": {"0"}}), nil
		}, true},
		{"429", said(http.StatusTooManyRequests, marker), true},
		{"a timeout", fails(&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}), true},
		{"a refused connection", fails(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}), true},
		{"a body that stops coming", func(req *http.Request) (*http.Response, error) {
			res := answer(req, http.StatusOK, nil)
			res.Body = io.NopCloser(io.MultiReader(strings.NewReader(`{"body":"`+marker), failingReader{io.ErrUnexpectedEOF}))
			return res, nil
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRoundRig(t, "v0.3.1", "v0.4.0")
			var log bytes.Buffer
			r.Service.log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
			r.notes.Notes("v0.3.1", http.StatusOK, marker+" of the one before")
			r.notes.Notes("v0.4.0", http.StatusOK, marker)
			var asked []string
			broken := true
			r.github = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				asked = append(asked, strings.TrimPrefix(req.URL.Path, releasePath))
				if broken && strings.HasSuffix(req.URL.Path, "/v0.4.0") {
					return tc.does(req)
				}
				return r.notes.RoundTrip(req)
			})

			r.offers(t, "v0.4.0")
			row := checkState(t, r.store)
			if row.LastErrorCode != "" || row.LastOkAt != r.clock.Now().UnixNano() || row.OfferedVersion != "v0.4.0" {
				t.Errorf("stored: %+v, want a successful check with the offer", row)
			}
			if _, _, fetched := r.notesOf(t, "v0.4.0"); fetched {
				t.Error("notes that were not had are stored as fetched")
			}
			want := []string{"v0.4.0", "v0.3.1"}
			if tc.stops {
				want = want[:1]
			}
			if !slices.Equal(asked, want) {
				t.Errorf("asked for %v, want %v", asked, want)
			}
			if !strings.Contains(log.String(), "v0.4.0") {
				t.Errorf("the log does not name the version whose notes were not had:\n%s", log.String())
			}

			// A later check asks again: after a 403 or a 429 only once the block is over.
			broken = false
			blocked := strings.HasPrefix(tc.name, "4") && tc.stops
			asked = nil
			r.clock.advance(time.Hour - time.Nanosecond)
			r.offers(t, "v0.4.0")
			if blocked && len(asked) != 0 {
				t.Errorf("asked for %v while the block lasts", asked)
			}
			r.clock.advance(time.Nanosecond)
			r.offers(t, "v0.4.0")
			for _, v := range []string{"v0.3.1", "v0.4.0"} {
				if _, _, fetched := r.notesOf(t, v); !fetched {
					t.Errorf("the notes of %s were not had by a later check", v)
				}
			}
			if strings.Contains(log.String(), marker) {
				t.Errorf("text of the notes is in the log:\n%s", log.String())
			}
		})
	}

	// The switch and the server's stop before the offer is committed: nothing of the round is stored.
	// After it, the offer is a finished result, and only the notes are cut off (D-20).
	turnOff := func(r *roundRig) {
		r.off = true
		r.SwitchChanged(false)
	}
	t.Run("turned off before the offer is committed", func(t *testing.T) {
		r := newRoundRig(t, "v0.3.1", "v0.4.0")
		before := tables(t, r.store)
		r.source.Before(func(step string) error {
			if step == releasetest.StepBundle {
				turnOff(r)
			}
			return nil
		})
		if out := r.run(t); !out.Cancelled || out.Code != "" {
			t.Fatalf("round: %+v, want it cancelled", out)
		}
		if after := tables(t, r.store); after != before || len(r.notes.Requests()) != 0 {
			t.Errorf("%d requests for notes, and the round wrote:\n%s", len(r.notes.Requests()), after)
		}
	})
	for _, tc := range []struct {
		name string
		// cut is what happens while the request for the notes is under way, and answered says that
		// GitHub's answer arrives all the same.
		cut      func(r *roundRig, stop context.CancelFunc)
		answered bool
	}{
		{"turned off while the request is held", func(r *roundRig, _ context.CancelFunc) { turnOff(r) }, false},
		{"turned off as the answer arrives", func(r *roundRig, _ context.CancelFunc) { turnOff(r) }, true},
		{"the server stops while the request is held", func(_ *roundRig, stop context.CancelFunc) { stop() }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRoundRig(t, "v0.3.1", "v0.4.0")
			for _, v := range []string{"v0.3.1", "v0.4.0"} {
				r.notes.Notes(v, http.StatusOK, "notes of "+v)
			}
			ctx, stop := context.WithCancel(testsupport.Context(t))
			defer stop()
			asked := 0
			r.github = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				asked++
				tc.cut(r, stop)
				if tc.answered {
					return r.notes.RoundTrip(req)
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			})
			r.outcome = Outcome{}
			r.round(ctx)
			if r.outcome.Cancelled || r.outcome.Err != nil || r.outcome.Code != "" || r.outcome.Offer != "v0.4.0" {
				t.Fatalf("round: %+v, want the offer and no error", r.outcome)
			}
			if asked != 1 {
				t.Errorf("%d requests for notes, want the one that was under way", asked)
			}
			if row := checkState(t, r.store); row.OfferedVersion != "v0.4.0" || row.LastErrorCode != "" {
				t.Errorf("stored: %+v, want the offer kept and no code", row)
			}
			for _, v := range []string{"v0.3.1", "v0.4.0"} {
				if _, _, fetched := r.notesOf(t, v); fetched {
					t.Errorf("notes of %s were stored", v)
				}
			}
		})
	}
}

// failingReader is a body that ends in an error.
type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// TestNotesCaps: the ten newest releases only, an answer over 1 MiB as none, and a text over 200 KiB
// cut at a line and marked (D-27, D-44).
func TestNotesCaps(t *testing.T) {
	t.Run("ten releases at most", func(t *testing.T) {
		var versions, newest []string
		for minor := 4; minor <= 15; minor++ {
			versions = append(versions, fmt.Sprintf("v0.%d.0", minor))
		}
		for minor := 15; minor > 5; minor-- {
			newest = append(newest, fmt.Sprintf("v0.%d.0", minor))
		}
		r := newRoundRig(t, versions...)
		for _, v := range versions {
			r.notes.Notes(v, http.StatusOK, "notes of "+v)
		}
		r.offers(t, "v0.15.0")
		// By number: v0.10.0 comes before v0.9.0.
		if got := r.notesAsked(t, 0); !slices.Equal(got, newest) {
			t.Errorf("asked for %v, want %v", got, newest)
		}
		r.offers(t, "v0.15.0")
		if n := len(r.notes.Requests()); n != maxNotes {
			t.Errorf("%d requests after two checks, want %d: the older releases are not shown", n, maxNotes)
		}
		// All of them are known to exist, the two whose notes are not read included.
		if got := statuses(t, r.store); len(got) != len(versions) || got["v0.4.0"] != "seen" {
			t.Errorf("statuses: %v", got)
		}
	})

	// Lines of 100 bytes, so that the last line end below 200 KiB is at a known place.
	line := strings.Repeat("é", 49) + "x\n"
	long := func(n int) string {
		return strings.Repeat(line, n/len(line)) + strings.Repeat("y", n%len(line))
	}
	whole := long(200 << 10)
	for _, tc := range []struct {
		name, text, want string
		truncated        bool
	}{
		{"201 KiB", long(201 << 10), strings.Repeat(line, (200<<10)/len(line)), true},
		{"exactly 200 KiB", whole, whole, false},
		{"one line of 201 KiB", strings.Repeat("é", 201<<9), strings.Repeat("é", 100<<10), true},
		{"Windows and old line ends", "a\r\nb\rc\n", "a\nb\nc\n", false},
		{"empty", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRoundRig(t, "v0.4.0")
			r.notes.Notes("v0.4.0", http.StatusOK, tc.text)
			r.offers(t, "v0.4.0")
			text, truncated, fetched := r.notesOf(t, "v0.4.0")
			if text != tc.want || truncated != tc.truncated || !fetched {
				t.Errorf("stored %d bytes, truncated %v, fetched %v; want %d bytes and truncated %v",
					len(text), truncated, fetched, len(tc.want), tc.truncated)
			}
			if !utf8.ValidString(text) || len(text) > maxNotesBytes {
				t.Errorf("%d bytes are stored, valid UTF-8 %v", len(text), utf8.ValidString(text))
			}
		})
	}

	// A release with no body at all is stored as empty, so it is not asked for again.
	for _, body := range []string{`{"body":null}`, `{}`} {
		t.Run(body, func(t *testing.T) {
			r := newRoundRig(t, "v0.4.0")
			asked := 0
			r.github = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				asked++
				res := answer(req, http.StatusOK, nil)
				res.Body = io.NopCloser(strings.NewReader(body))
				return res, nil
			})
			r.offers(t, "v0.4.0")
			r.offers(t, "v0.4.0")
			if text, _, fetched := r.notesOf(t, "v0.4.0"); text != "" || !fetched || asked != 1 {
				t.Errorf("stored %q, fetched %v, after %d requests", text, fetched, asked)
			}
		})
	}
}

// TestNotesTimeLimit: the notes have what is left of the round's 2 minutes. The offer is committed
// before the first of them is asked for, the check goes on being one that is running until they are
// done, and one that runs out of time there has succeeded.
func TestNotesTimeLimit(t *testing.T) {
	r := newSchedRig(t, "v0.3.0")
	arrived := make(chan struct{})
	r.s.guard.base = notesOnly(t, func(req *http.Request) (*http.Response, error) {
		close(arrived)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	r.serve()
	if result, _, err := r.s.CheckNow(testsupport.Context(t)); err != nil || result != CheckStarted {
		t.Fatalf("CheckNow: %v, %v", result, err)
	}
	testsupport.Await(t, "the request for the notes", arrived)
	if st := r.state(); st.Offer != "v0.4.0" || !st.Checking {
		t.Errorf("state while the notes are asked for: %+v, want the offer and checking", st)
	}
	r.clock.advance(roundLimit)
	if out := r.awaitRound(); out.Cancelled || out.Code != "" || out.Err != nil || out.Offer != "v0.4.0" {
		t.Fatalf("round: %+v, want it successful", out)
	}
	if st := r.state(); st.LastErrorCode != "" || st.Offer != "v0.4.0" || st.Checking {
		t.Errorf("state: %+v", st)
	}
}
