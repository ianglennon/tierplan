// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

// factReads stands for the reads of the install: a clock the test moves, an answer it sets and a gate that holds the
// reads until it lets them go.
type factReads struct {
	mu      sync.Mutex
	at      time.Time
	answer  Install
	gate    chan struct{}
	started int
}

func newFactReads(t *testing.T, answer Install) (*factReads, *FileFacts) {
	t.Helper()
	r := &factReads{at: time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC), answer: answer}
	f := NewFileFacts(t.Context(), r.read, r.now)
	t.Cleanup(f.Close)
	return r, f
}

func (r *factReads) read(ctx context.Context) Install {
	r.mu.Lock()
	r.started++
	gate := r.gate
	r.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return Install{Shape: Unreadable}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.answer
}

func (r *factReads) now() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.at
}

func (r *factReads) pass(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.at = r.at.Add(d)
}

func (r *factReads) says(in Install) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answer = in
}

// hold holds every read that starts from now on until the returned func is called.
func (r *factReads) hold() (letGo func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	gate := make(chan struct{})
	r.gate = gate
	return func() {
		r.mu.Lock()
		r.gate = nil
		r.mu.Unlock()
		close(gate)
	}
}

func (r *factReads) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.started
}

// composeInstall is a read that found a compose file in state.
func composeInstall(state FileState, named string) Install {
	return Install{Shape: Compose, FileImage: &FileImage{
		Kind: ComposeFile, FileVersion: FileVersion{State: state, Named: named, Image: "ghcr.io/ianglennon/tierplan:x"},
		Paths: []string{"/srv/compose.yaml"},
	}}
}

// wantFact asks for the fact and compares it; nil is that there is nothing to warn of.
func wantFact(t *testing.T, f *FileFacts, when string, want *FileFact) {
	t.Helper()
	got, ok := f.Outdated(t.Context())
	if ok != (want != nil) || !reflect.DeepEqual(got, want) {
		t.Errorf("%s: the fact is %+v (%v), want %+v", when, got, ok, want)
	}
}

func (r *factReads) wantCount(t *testing.T, when string, want int) {
	t.Helper()
	if got := r.count(); got != want {
		t.Errorf("%s: %d reads of the install were started, want %d", when, got, want)
	}
}

// The bell is read by every open page, so the install is read apart from the request, rarely and one read at a time
// (T-53-54).
func TestFileFact(t *testing.T) {
	t.Parallel()
	four := &FileFact{Kind: ComposeFile, State: FileOlder, Named: "0.4"}
	three := &FileFact{Kind: ComposeFile, State: FileOlder, Named: "0.3"}
	older4, older3 := composeInstall(FileOlder, "0.4"), composeInstall(FileOlder, "0.3")
	unreadable := Install{Shape: Unreadable, Reason: EngineUnreachable}

	// known is a FileFacts that has read older4 once.
	known := func(t *testing.T) (*factReads, *FileFacts) {
		t.Helper()
		r, f := newFactReads(t, older4)
		f.Outdated(t.Context())
		f.Wait()
		return r, f
	}

	t.Run("the first question starts one read and answers nothing yet", func(t *testing.T) {
		t.Parallel()
		r, f := newFactReads(t, older4)
		letGo := r.hold()
		wantFact(t, f, "the first question", nil)
		wantFact(t, f, "while the read runs", nil)
		letGo()
		f.Wait()
		r.wantCount(t, "after two questions", 1)
		wantFact(t, f, "after the read", four)
		wantFact(t, f, "again", four)
		r.wantCount(t, "answered from memory", 1)
	})

	t.Run("after its age one more read is started, never two at once", func(t *testing.T) {
		t.Parallel()
		r, f := known(t)
		r.says(older3)
		r.pass(FileFactAge - time.Nanosecond)
		wantFact(t, f, "just before its age", four)
		f.Wait()
		r.wantCount(t, "just before its age", 1)

		r.pass(time.Nanosecond)
		letGo := r.hold()
		wantFact(t, f, "at its age", four)
		wantFact(t, f, "while the read runs", four)
		r.pass(FileFactAge)
		// The next read would be due, and what was seen is two ages old: nothing is answered, and no second read starts.
		wantFact(t, f, "when the next read would be due", nil)
		letGo()
		f.Wait()
		r.wantCount(t, "with a read in flight", 2)
		wantFact(t, f, "after the second read", three)
	})

	t.Run("a failed read keeps no old warning for longer than two ages", func(t *testing.T) {
		t.Parallel()
		r, f := known(t)
		r.says(unreadable)
		r.pass(FileFactAge)
		wantFact(t, f, "at its age", four)
		f.Wait()
		r.wantCount(t, "at its age", 2)
		wantFact(t, f, "after one failed read", four)
		r.pass(FileFactAge - time.Nanosecond)
		wantFact(t, f, "just before two ages", four)
		f.Wait()
		r.pass(time.Nanosecond)
		wantFact(t, f, "at two ages", nil)
		f.Wait()
		wantFact(t, f, "after the next failed read", nil)
	})

	t.Run("a read that does not come back keeps no old warning either", func(t *testing.T) {
		t.Parallel()
		r, f := known(t)
		letGo := r.hold()
		defer letGo()
		r.pass(2 * FileFactAge)
		wantFact(t, f, "at two ages", nil)
	})

	t.Run("a read of the install stores what it saw at once", func(t *testing.T) {
		t.Parallel()
		r, f := newFactReads(t, older4)
		f.Saw(older3)
		wantFact(t, f, "after it saw an older file", three)
		f.Saw(composeInstall(FileMatches, "0.5"))
		wantFact(t, f, "after it saw a file that matches", nil)
		r.pass(FileFactAge - time.Nanosecond)
		wantFact(t, f, "within its age", nil)
		f.Wait()
		r.wantCount(t, "after what a read of the install saw", 0)
	})

	t.Run("a read that began before does not write over what was seen since", func(t *testing.T) {
		t.Parallel()
		r, f := newFactReads(t, older4)
		letGo := r.hold()
		wantFact(t, f, "the first question", nil)
		f.Saw(composeInstall(FileMatches, "0.5"))
		letGo()
		f.Wait()
		wantFact(t, f, "after both", nil)
		r.wantCount(t, "after both", 1)
	})

	node := func(state FileState, reason FileReason) Install {
		return Install{Shape: SwarmStack, FileImage: &FileImage{
			Kind: StackFile, FileVersion: FileVersion{State: state}, Reason: reason,
		}}
	}
	for name, tc := range map[string]struct {
		saw Install
		// want is the fact after older4 and then saw.
		want *FileFact
	}{
		"older":            {older3, three},
		"another image":    {composeInstall(FileOtherImage, ""), &FileFact{Kind: ComposeFile, State: FileOtherImage}},
		"matches":          {composeInstall(FileMatches, "0.5"), nil},
		"newer":            {composeInstall(FileNewer, "0.6"), nil},
		"unknown":          {composeInstall(FileUnknown, ""), nil},
		"no file":          {Install{Shape: DockerRun}, nil},
		"unmanaged":        {Install{Shape: Unmanaged, Reason: NoSocket}, nil},
		"on a worker":      {node(FileUnreadable, FileWorker), nil},
		"service not read": {node(FileUnreadable, FileNotRead), four},
		"unreadable":       {unreadable, four},
	} {
		t.Run("what counts: "+name, func(t *testing.T) {
			t.Parallel()
			_, f := newFactReads(t, older4)
			f.Saw(older4)
			f.Saw(tc.saw)
			wantFact(t, f, name, tc.want)
		})
	}

	t.Run("closing ends the read in flight and starts no other", func(t *testing.T) {
		t.Parallel()
		r, f := newFactReads(t, older4)
		r.hold() // never let go: only the end of the server's life ends it
		wantFact(t, f, "the first question", nil)
		f.Close()
		r.pass(FileFactAge)
		wantFact(t, f, "after closing", nil)
		f.Wait()
		r.wantCount(t, "after closing", 1)
	})

	t.Run("a server without it", func(t *testing.T) {
		t.Parallel()
		var f *FileFacts
		f.Saw(older4)
	})
}
