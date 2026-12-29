// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"sync"
	"time"
)

// FileFactAge is how long the bell answers from memory before the install is read again. What a read saw is answered
// for twice as long at most, so that reads that fail keep no old warning.
const FileFactAge = 5 * time.Minute

// FileFact is all that the bell may know of the compose or stack file: no path, no command, no digest and no text of a
// label (D-30).
type FileFact struct {
	Kind  FileKind
	State FileState
	// Named is the version the tag named, without a v; empty when only the digest differs.
	Named string
}

// FileFacts holds what the last read of the install said of the file, for the bell. Every open page reads the bell, so
// it asks nothing itself: the install is read in the background, once per FileFactAge and one read at a time.
type FileFacts struct {
	read func(context.Context) Install
	now  func() time.Time
	// ctx is the server's life: it bounds the reads, and stop ends it.
	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu sync.Mutex
	// fact is what there is to warn of, nil for nothing, and seenAt when it was seen.
	fact   *FileFact
	seenAt time.Time
	// askedAt is when the install was last read or a read of it was started.
	askedAt time.Time
	reading bool
	// saw counts what Saw stored, so that a read that began before does not write over it.
	saw uint64
}

// NewFileFacts makes a FileFacts that reads the install with read, which is Service.Install and so within that
// service's own limit. No read runs on after ctx or Close. It asks nothing until it is asked.
func NewFileFacts(ctx context.Context, read func(context.Context) Install, now func() time.Time) *FileFacts {
	ctx, stop := context.WithCancel(ctx)
	return &FileFacts{read: read, now: now, ctx: ctx, stop: stop}
}

// Outdated is the fact to warn of, from memory: a file that named an older or another image. It never waits: the read
// it may start is answered to a later question.
func (f *FileFacts) Outdated(context.Context) (*FileFact, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	if !f.reading && f.ctx.Err() == nil && (f.askedAt.IsZero() || now.Sub(f.askedAt) >= FileFactAge) {
		f.reading, f.askedAt = true, now
		saw := f.saw
		f.wg.Go(func() { f.refresh(saw) })
	}
	if f.fact == nil || now.Sub(f.seenAt) >= 2*FileFactAge {
		return nil, false
	}
	fact := *f.fact
	return &fact, true
}

func (f *FileFacts) refresh(saw uint64) {
	fact, told := factOf(f.read(f.ctx))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reading = false
	if told && f.saw == saw {
		f.fact, f.seenAt = fact, f.now()
	}
}

// Saw stores at once what a read of the install saw, so that the bell agrees with the page that shows it. It does
// nothing on a nil FileFacts.
func (f *FileFacts) Saw(in Install) {
	if f == nil {
		return
	}
	fact, told := factOf(in)
	if !told {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	f.fact, f.seenAt, f.askedAt = fact, now, now
	f.saw++
}

// factOf is what there is to warn of in in, and whether in says anything of it: a read that failed does not. A stack on
// a worker is no failed read: that node cannot read it (D-32).
func factOf(in Install) (*FileFact, bool) {
	file := in.FileImage
	switch {
	case in.Shape == Unreadable:
		return nil, false
	case file == nil:
		return nil, true
	case file.State == FileUnreadable:
		return nil, file.Reason == FileWorker
	case file.State != FileOlder && file.State != FileOtherImage:
		return nil, true
	}
	return &FileFact{Kind: file.Kind, State: file.State, Named: file.Named}, true
}

// Wait waits for the read in the background, if one runs.
func (f *FileFacts) Wait() { f.wg.Wait() }

// Close ends the read in the background, waits for it and starts no other.
func (f *FileFacts) Close() {
	f.mu.Lock()
	f.stop()
	f.mu.Unlock()
	f.wg.Wait()
}
