// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

const (
	// maxNotes is for how many releases, from the offered one down, the notes are kept and told
	// (D-27).
	maxNotes = 10
	// maxNotesBytes is how much of the notes of one release is kept (D-44).
	maxNotesBytes = 200 << 10
	// maxNotesResponse is the largest answer of GitHub that is read.
	maxNotesResponse = 1 << 20
)
