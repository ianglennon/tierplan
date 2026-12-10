// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package gitsync

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/ianglennon/tierplan/internal/stackops"
)

// Deployed is told that a revision of a stack ended good. For a revision made from a repository it makes the stack's
// settings follow what was deployed (the repository, ref, folder and compose files of the revision's source) and sets
// the sync state's deployed commit and tree from the revision, then works out the status against the head the state
// holds: the stack is in sync when that head is the revision's commit or has its tree, and behind otherwise. A revision
// that is not from a repository changes nothing. A failure is logged and never fails the deploy that is over.
//
// The head the state holds is the last one a check or a pull saw. A state in error, or one that holds no head, takes the
// revision as its head: the next check looks at the repository again and corrects it.
func (s *Service) Deployed(ctx context.Context, stackID string, rev stackops.Snapshot) {
	if rev.Git.Commit == "" {
		return
	}
	sg, err := s.repo.StackGit(ctx, stackID)
	if errors.Is(err, stackops.ErrNoGit) {
		// An inline or adopted stack whose convert draft just ended good becomes a git stack here (D-24): its history stays,
		// and the sync state starts from this deploy like that of any new git stack.
		done, ferr := s.repo.FinalizeConvert(ctx, stackID)
		if ferr != nil {
			s.log.Warn("could not make a converted stack a git stack after its deploy", "stack", stackID, "error", ferr)
			return
		}
		if !done {
			return
		}
		sg, err = s.repo.StackGit(ctx, stackID)
	}
	if err != nil {
		s.log.Warn("could not read the git settings after a deploy", "stack", stackID, "error", err)
		return
	}
	src := rev.Git.Source
	rolledBack := rev.Origin == stackops.OriginRollback
	// A source the person changed through review (D-11) becomes the stack's when the deploy of it ends good.
	newSource := !rolledBack && (sourceChanged(sg, rev.Git) || !slices.Equal(sg.ComposeFiles, src.ComposeFiles))
	if newSource {
		if err := s.repo.SetAppliedSource(ctx, stackID, src); err != nil {
			s.log.Warn("could not make the git settings follow the deployed revision", "stack", stackID, "error", err)
		}
	}

	defer s.lockState(stackID)()
	prev, err := s.repo.GitState(ctx, stackID)
	if err != nil {
		s.log.Warn("could not read the git state after a deploy", "stack", stackID, "error", err)
		return
	}
	now := s.now().UTC()
	next := prev
	next.CheckedAt = &now
	next.DeployedCommit, next.DeployedTree = rev.Git.Commit, rev.Git.Tree
	next.ReasonCode, next.ReasonDetail = "", ""
	// A good deploy ends whatever a held back commit was waiting for (D-19).
	next.PendingCommit = ""
	switch {
	case rolledBack && sourceChanged(sg, rev.Git):
		// The restored revision came from another folder, ref or repository than the stack follows, so the two trees
		// are not comparable and no commits are counted; the head waits for review.
		next.Status, next.Behind = stackops.GitStatusBehind, 1
		next.ReasonCode, next.ReasonDetail = string(ReasonSourceChanged), detailOf(ReasonSourceChanged, nil)
	case newSource:
		// The head the state holds was read from the source the stack followed before, so it says nothing about the new
		// one. The commit just deployed is the best head known, and the next check looks at the repository again.
		next.HeadCommit, next.HeadTree = rev.Git.Commit, rev.Git.Tree
		next.Status, next.Behind = stackops.GitStatusInSync, 0
	case prev.HeadCommit == "" || prev.Status == stackops.GitStatusError || prev.HeadCommit == rev.Git.Commit || prev.HeadTree == rev.Git.Tree:
		next.HeadCommit, next.HeadTree = rev.Git.Commit, rev.Git.Tree
		next.Status, next.Behind = stackops.GitStatusInSync, 0
	default:
		next.Status, next.Behind = stackops.GitStatusBehind, max(prev.Behind, 1)
	}
	if err := s.writeState(ctx, stackops.Stack{ID: stackID}, prev, next, systemActor); err != nil {
		s.log.Warn("could not store the git state after a deploy", "stack", stackID, "error", err)
		return
	}
	// A deploy ends the notice of a held back commit, and the notice of what an older automatic deploy put back (the
	// event's detail is the number of the revision that did it, which this one may be).
	if prev.EventKind == stackops.GitEventSkipped ||
		(prev.EventKind == stackops.GitEventReverted && prev.EventDetail != strconv.FormatInt(rev.Seq, 10)) {
		s.setEvent(ctx, stackID, "", "")
	}
}

// autoDeployFailedDetail is the detail stored with an auto_deploy_failed state. The stack page puts it after "The
// automatic deploy of <sha> failed:" and the bell after "The automatic deploy failed:", each after trimming one final
// full stop, so it is only what follows the colon: it does not say the subject again, and it ends in one full stop. A
// failure with neither a refusal nor a service has no detail, and the wrapper's own sentence stands alone.
func autoDeployFailedDetail(failure stackops.DeployFailure) string {
	switch {
	case failure.Code == stackops.CodeVulnBlocked || failure.Code == stackops.CodeVulnUnverified:
		detail := "Refused by the vulnerability check."
		if msg := strings.TrimRight(strings.TrimSpace(failure.Message), "."); msg != "" {
			detail += " " + msg + "."
		}
		return detail
	case failure.Service != "":
		return "The service " + failure.Service + " failed."
	}
	return ""
}

// DeployFailed is told that the deploy of a revision ended failed. For a revision an automatic deploy made it puts the
// stack in error auto_deploy_failed naming the service that failed (or, for a refusal by the vulnerability check, the
// refusal and what it found), and records the commit as pending so a commit that
// failed is not deployed again in a loop; the last good version keeps running and nothing is rolled back (P7 D-14). The
// next commit that changes the folder is tried as usual. A revision a person deployed, or one that is not from a
// repository, changes nothing. A failure is logged and never fails the deploy that is over.
func (s *Service) DeployFailed(ctx context.Context, st stackops.Stack, rev stackops.Snapshot, failure stackops.DeployFailure) {
	if rev.Git.Commit == "" || rev.SyncTrigger == "" {
		return
	}
	defer s.lockState(st.ID)()
	prev, err := s.repo.GitState(ctx, st.ID)
	if err != nil {
		s.log.Warn("could not read the git state after a failed deploy", "stack", st.ID, "error", err)
		return
	}
	now := s.now().UTC()
	next := prev
	next.CheckedAt = &now
	next.Status, next.ReasonCode, next.ReasonDetail = stackops.GitStatusError, string(ReasonAutoDeployFailed), clipProblem(autoDeployFailedDetail(failure))
	next.PendingCommit = rev.Git.Commit
	if prev.HeadCommit == "" {
		next.HeadCommit, next.HeadTree = rev.Git.Commit, rev.Git.Tree
	}
	if err := s.writeState(ctx, st, prev, next, systemActor); err != nil {
		s.log.Warn("could not store the git state after a failed deploy", "stack", st.ID, "error", err)
	}
}
