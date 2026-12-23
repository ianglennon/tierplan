// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// StackImageRefs is what one stack names as images, or that this cannot be told.
//
// Images are references for matching and nothing else. They are interpolated with the stack's variables, so one can
// hold a secret value: they must never be shown, sent or logged.
type StackImageRefs struct {
	ID, Name string
	// Images are the references as the stack writes them after interpolation, and its pins, sorted and each once.
	Images []string
	// Unreadable is true when what the stack names cannot be told. Images is then empty, which does not mean that
	// the stack names none: any image may be one of its own.
	Unreadable bool
}

// ImageFacts is what TierPlan's stacks say about the images they need, so that an image of a stopped stack, which no
// container or task holds, is not taken for unused. It reads through the loader and the memo NetFacts and JanitorFacts
// use, so an unchanged draft and an unchanged revision are each parsed once whatever the number of reads.
type ImageFacts struct {
	Repo Repo
	// Check parses a stack; nil means stacks.Check. Tests count its calls.
	Check func(context.Context, stacks.CheckInput) stacks.CheckResult
	// Log records the stacks that could not be read; nil records nothing.
	Log *slog.Logger
}

// Configured reports whether the facts can be read: an ImageFacts with no store reads nothing.
func (i ImageFacts) Configured() bool { return i.Repo.Store != nil }

// StackImages answers, for every stack of the environment in the order of Repo.Stacks, the images it names (D-03): those
// of its draft, those of its latest good revision and every pin of that revision. Older revisions add none: a roll back
// to one pulls its images again. A draft that cannot be read, does not load or has a reference that cannot be worked
// out leaves the good revision to answer alone.
//
// A stack is Unreadable when it has neither a usable draft nor a good revision, and also when it has a good revision
// that cannot be read or loaded, or whose pins cannot be read, even though its draft loads. The second is stricter than
// D-03's words and follows D-05: what a stopped stack runs is then unknown, and unknown never means unused.
//
// A read of the list of stacks that fails, or one cut short by ctx, is an error and not a shorter list.
func (i ImageFacts) StackImages(ctx context.Context, envID string) ([]StackImageRefs, error) {
	all, err := i.Repo.Stacks(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("read the stacks of the environment: %w", err)
	}
	out := make([]StackImageRefs, 0, len(all))
	for _, s := range all {
		images, ok := i.imagesOf(ctx, s)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		refs := StackImageRefs{ID: s.ID, Name: s.Name, Images: images, Unreadable: !ok}
		if !ok && i.Log != nil {
			// The ID and the environment only: the cause can quote a reference, and a reference a secret.
			i.Log.DebugContext(ctx, "the images a stack names could not be read", "stack", s.ID, "env", envID)
		}
		out = append(out, refs)
	}
	return out, nil
}

// imagesOf is what one stack names, and false when that cannot be told.
func (i ImageFacts) imagesOf(ctx context.Context, s Stack) ([]string, bool) {
	draft, draftErr := i.Repo.Draft(ctx, s.ID)
	if draftErr == nil && !draft.IsDraft && draft.ID != "" {
		// The stack has no draft and Draft answered its latest good revision. It is read as that revision, once, and
		// under the same memo entry as the other readers of the stack give it.
		return i.revisionImages(ctx, s, draft)
	}
	var images []string
	usable := false
	if draftErr == nil {
		images, usable = i.snapshotImages(ctx, s, draft)
	}
	rev, found, err := i.Repo.LatestGoodRevision(ctx, s.ID)
	switch {
	case err != nil:
		return nil, false
	case !found:
		return images, usable
	}
	ran, ok := i.revisionImages(ctx, s, rev)
	if !ok {
		return nil, false
	}
	return sortedOnce(images, ran), true
}

// revisionImages is what a good revision names, its pins included, and false when either cannot be read.
func (i ImageFacts) revisionImages(ctx context.Context, s Stack, rev Snapshot) ([]string, bool) {
	images, ok := i.snapshotImages(ctx, s, rev)
	if !ok {
		return nil, false
	}
	pins, err := i.Repo.RevisionPins(ctx, rev.ID)
	if err != nil {
		return nil, false
	}
	pinned := make([]string, 0, len(pins))
	for _, ref := range pins {
		// A pin is kept as it was stored: it can be a bare image ID.
		if ref != "" {
			pinned = append(pinned, ref)
		}
	}
	return sortedOnce(images, pinned), true
}

// snapshotImages is what one snapshot names, and false when it does not load or a reference of it cannot be worked out
// or does not parse.
func (i ImageFacts) snapshotImages(ctx context.Context, s Stack, snap Snapshot) ([]string, bool) {
	res, ok := loadFacts(ctx, i.Check, s, snap)
	if !ok || !res.imagesCertain {
		return nil, false
	}
	for _, ref := range res.images {
		if _, err := registry.ParseRef(ref); err != nil {
			return nil, false
		}
	}
	return slices.Clone(res.images), true
}

// sortedOnce is the two lists as one, sorted and each reference once.
func sortedOnce(a, b []string) []string {
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}
