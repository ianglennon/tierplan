// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"context"
	"errors"

	"github.com/ianglennon/tierplan/internal/stacks"
)

// DeployedMasker is the masker of a stack's deployed revision: the secret variables and secret files
// of the newest revision that deployed well, which are what the stack's containers were given. The
// janitor uses it to hide those values in the last lines of the log of a crashed container before it
// saves them (D-06, RESEARCH F8).
//
// A stack that is unknown, has no revision that deployed well, or whose revision cannot be opened
// answers the masker that hides nothing: the clean-up of a crashed container is never blocked by a
// stack's record. A failure to read the record is the error, with the empty masker, so the caller can
// say the stack's values were not hidden.
func (r Repo) DeployedMasker(ctx context.Context, stackID string) (stacks.Masker, error) {
	good, found, err := r.LatestGoodRevision(ctx, stackID)
	if err != nil || !found {
		return stacks.Masker{}, err
	}
	return stacks.NewMasker(good.Copy.Vars, good.Copy.Files), nil
}

// DeployedMasker implements the janitor's stack masker: the deployed masker of a stack of the
// environment, over the same records the network check reads.
func (n NetFacts) DeployedMasker(ctx context.Context, stackID string) (stacks.Masker, error) {
	return n.Repo.DeployedMasker(ctx, stackID)
}

// secretReader reads the secrets of a stack's stored definition. Repo is the one implementation.
type secretReader interface {
	StoredSecrets(ctx context.Context, stackID string) (stacks.Masker, error)
}

// StoredSecrets is the masker of every secret a stack's stored definition holds that can be in what runs: those of its
// newest good revision, of its newest revision whatever became of it, and of its draft. A stop, a start and a removal
// hide them in what the engine says before they keep it. A part that cannot be read is the error.
func (r Repo) StoredSecrets(ctx context.Context, stackID string) (stacks.Masker, error) {
	revs, err := r.LatestRevisions(ctx, stackID)
	if err != nil {
		return stacks.Masker{}, err
	}
	copies := make([]stacks.WorkingCopy, 0, len(revs)+1)
	for _, rev := range revs {
		copies = append(copies, rev.Copy)
	}
	draft, err := r.Draft(ctx, stackID)
	switch {
	case err == nil:
		copies = append(copies, draft.Copy)
	case !errors.Is(err, ErrNoDraft):
		return stacks.Masker{}, err
	}
	var (
		vars  []stacks.Var
		files []stacks.File
	)
	for _, c := range copies {
		// Secret files are marked for each copy by its own compose files before the copies are put together.
		vars, files = append(vars, c.Vars...), append(files, stacks.MarkSecretFilesFor(c.Files, nil, c.ComposeFiles)...)
	}
	return stacks.NewMasker(vars, files), nil
}

// stackText builds how an operation on an existing stack keeps text from the engine: mask hides the stack's secrets and
// words are the engine's own words about an error. It is read before anything is changed, since a removal deletes the
// definition. When the definition cannot be read the operation goes on and words is empty for every error: what the
// engine said is then not stored. known says which it was, for the texts that do not pass through words, such as a task's error.
func (d Deps) stackText(ctx context.Context, store secretReader, st Stack) (mask func(string) string, words func(error) string, known bool) {
	err := errors.New("stackops: no store to read the stack's secrets from")
	if store != nil {
		var m stacks.Masker
		if m, err = store.StoredSecrets(ctx, st.ID); err == nil {
			return m.Mask, engineWords, true
		}
	}
	d.log().Warn("could not read a stack's secrets, so the engine's words are not kept", "environment", st.EnvID, "stack", st.Name, "error", err)
	return stacks.Masker{}.Mask, func(error) string { return "" }, false
}
