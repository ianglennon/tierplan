// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/stacks/rebuild"
)

// ErrNoDeployedRevision is a stack with no revision that deployed, which has nothing to take as the base of a
// rebuild, and nothing to restore.
var ErrNoDeployedRevision = errors.New("stackops: the stack has no deployed revision")

// ErrStackStopped is a stack a person stopped. Its replicated services run no replicas and its global and job
// services are gone from the engine, so a rebuild from what runs would write replicas 0 and drop them; a stopped
// stack is not drift (D-21), and there is nothing running to keep.
var ErrStackStopped = errors.New("stackops: the stack is stopped")

// ErrGitStack is a stack that deploys from a git repository, or one whose draft is about to point at one. Its files are
// the repository's, which are read-only (D-11), so a definition rebuilt from what runs has no file to go in: the
// change belongs in the repository.
var ErrGitStack = errors.New("stackops: the stack deploys from git")

// AcceptLiveInput says which stack's draft is rebuilt from what runs. DraftVersion is the version of the draft the
// person saw (0 for a stack that has none), so a draft that moved since is not overwritten unseen.
type AcceptLiveInput struct {
	EnvID        string
	Stack        Stack
	DraftVersion int64
	Caller       Caller
}

// AcceptLiveResult is the draft an accept saved, the number of the revision it starts from and how many services it
// was rebuilt from.
type AcceptLiveResult struct {
	Draft    Snapshot
	Revision int64
	Services int
}

// AcceptLive turns what runs into the stack's next draft (D-23). The draft becomes the deployed revision's files and
// variables with a compose.yaml rebuilt from the engine by the adoption rebuilder (D-12), made on top of that
// revision (D-54): the stack's own secrets and configs stay the files they were, an image keeps the text it was
// written with while it is the image that runs, and a value that is or holds a secret variable's is written
// with ${NAME} (rebuild.Base), so the secret variables' values are not copied into the file. Where that cannot be done
// for certain the accept is refused. The person reviews the draft and deploys it, which records a revision.
//
// Nothing is written to any engine: the rebuild only reads. A rebuild that fails, or whose file does not pass the
// check every stack passes against the revision's own variables and files, leaves the draft as it was. A draft that
// has moved since DraftVersion is a *DraftConflictError. A stack that is stopped is refused with ErrStackStopped
// before anything is read. A stack that deploys from git, or whose draft carries a repository commit (a pending
// conversion to one), is refused with ErrGitStack: the draft's repository files are read-only.
func (d Deps) AcceptLive(ctx context.Context, repo Repo, in AcceptLiveInput) (AcceptLiveResult, error) {
	if in.Stack.Source.Kind == stacks.SourceGit {
		return AcceptLiveResult{}, ErrGitStack
	}
	if in.Stack.Stopped {
		return AcceptLiveResult{}, ErrStackStopped
	}
	current, err := repo.Draft(ctx, in.Stack.ID)
	if err != nil {
		return AcceptLiveResult{}, err
	}
	if current.IsDraft && current.Git.Commit != "" {
		return AcceptLiveResult{}, ErrGitStack
	}
	deployed, ok, err := repo.LatestGoodRevision(ctx, in.Stack.ID)
	if err != nil {
		return AcceptLiveResult{}, err
	}
	if !ok {
		return AcceptLiveResult{}, ErrNoDeployedRevision
	}
	if files := deployed.Copy.ComposeFiles; len(files) > 1 || len(files) == 1 && files[0] != stacks.ComposeFile {
		// The rebuilt file is all of them merged, and the draft would merge them into it once more.
		return AcceptLiveResult{}, &RebuildError{Reason: "the stack is made of several compose files, and what runs can't be written back into them. Change the files in the editor instead"}
	}
	base, err := baseOf(ctx, in.Stack, deployed.Copy)
	if err != nil {
		return AcceptLiveResult{}, err
	}
	if base.Others, err = otherSecrets(ctx, repo, in.Stack.ID, deployed); err != nil {
		return AcceptLiveResult{}, err
	}
	res, err := d.RebuildLive(ctx, in.EnvID, in.Stack, RebuildOptions{Reveal: true, Base: base, Beside: deployed.Copy})
	if err != nil {
		return AcceptLiveResult{}, err
	}

	// The revision's files keep their order, with compose.yaml replaced where it was. RebuildLive has already
	// checked the file beside them and the revision's variables, as a deploy would load it.
	// The rebuilt file is the whole definition, merged, so the result is a stack of the one compose.yaml.
	next := stacks.WorkingCopy{Files: slices.Clone(deployed.Copy.Files), Vars: slices.Clone(deployed.Copy.Vars)}
	if i := slices.IndexFunc(next.Files, func(f stacks.File) bool { return f.Path == stacks.ComposeFile }); i >= 0 {
		next.Files[i].Content = res.YAML
	} else {
		next.Files = append([]stacks.File{{Path: stacks.ComposeFile, Content: res.YAML}}, next.Files...)
	}

	saved, _, err := repo.SaveDraft(ctx, in.Stack.ID, in.DraftVersion, in.Caller.Actor, next)
	if err != nil {
		return AcceptLiveResult{}, err
	}
	if err := repo.RebaseDraft(ctx, in.Stack.ID, deployed.Seq); err != nil {
		return AcceptLiveResult{}, err
	}
	saved.BaseSeq = deployed.Seq
	return AcceptLiveResult{Draft: saved, Revision: deployed.Seq, Services: len(res.Project.Services)}, nil
}

// baseOf is the base a rebuild is made on: the revision's compose file loaded as every deploy loads it, with the
// values of its secret variables and the text of its images.
func baseOf(ctx context.Context, st Stack, copy stacks.WorkingCopy) (*rebuild.Base, error) {
	// ingress: unattached, accepting live state compares without TierPlan's attachment (D-20)
	loaded, err := stacks.Deployable(ctx, stacks.CheckInput{Name: st.Name, Target: st.Target, Copy: copy})
	if err != nil {
		var refused *stacks.NotDeployableError
		if errors.As(err, &refused) && len(refused.Problems) > 0 {
			return nil, &RebuildError{Reason: "the deployed revision can't be read: " + refused.Problems[0].Message}
		}
		return nil, fmt.Errorf("stackops: load the deployed revision: %w", err)
	}
	base := &rebuild.Base{
		Project: loaded.Project, SecretValues: map[string]string{},
		ImageText: imageTextOf(copy), FileEnv: secretFileEnv(copy),
	}
	// Two secret variables with one value are written as the one whose name sorts first, so the same input gives
	// the same file.
	vars := slices.Clone(copy.Vars)
	slices.SortFunc(vars, func(x, y stacks.Var) int { return cmp.Compare(x.Name, y.Name) })
	for _, v := range vars {
		if !v.Secret || v.Value == "" {
			continue
		}
		if _, taken := base.SecretValues[v.Value]; !taken {
			base.SecretValues[v.Value] = v.Name
		}
	}
	if base.Marked, base.Marks, err = markSecrets(ctx, st, copy); err != nil {
		return nil, err
	}
	return base, nil
}

// imageTextOf is the image of each service as the working copy's compose files wrote it: the image a later
// compose file gives a service replaces an earlier one's, as in the merge.
func imageTextOf(copy stacks.WorkingCopy) map[string]string {
	contents := copy.ComposeContents()
	composes := make([][]byte, len(contents))
	for i, c := range contents {
		composes[i] = c.Content
	}
	return rebuild.ImageTextOfFiles(composes...)
}
