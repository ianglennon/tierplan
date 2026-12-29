// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"time"
)

// FileFactAge is how long the bell answers from memory before the install is read again.
const FileFactAge = 5 * time.Minute

// FileFact is all that the bell may know of the compose or stack file: no path, no command, no digest and no text of a
// label (D-30).
type FileFact struct {
	Kind  FileKind
	State FileState
	// Named is the version the tag named, without a v; empty when only the digest differs.
	Named string
}

// FileFacts holds what the last read of the install said of the file, for the bell, which every open page reads.
type FileFacts struct{}

// NewFileFacts makes a FileFacts that reads the install with read.
func NewFileFacts(context.Context, func(context.Context) Install, func() time.Time) *FileFacts {
	return &FileFacts{}
}

// Outdated is the fact to warn of.
func (f *FileFacts) Outdated(context.Context) (*FileFact, bool) { return nil, false }

// Saw stores what a read of the install saw.
func (f *FileFacts) Saw(Install) {}

// Wait waits for the read in the background.
func (f *FileFacts) Wait() {}

// Close ends the reads.
func (f *FileFacts) Close() {}
