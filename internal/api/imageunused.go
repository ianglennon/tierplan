// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"slices"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// The path of a remove of scope unused (CLEAN-02): what holds an image is read once for the request,
// and each copy is judged by janitor.JudgeUnused inside the call that would remove it, on the names,
// labels and containers its node has then (D-09).

// unusedFacts are what a request of scope unused reads once.
type unusedFacts struct {
	envID     string
	exporting janitor.ExportSet
	// servicesUnread is set on every swarm: the services are not yet matched against an image's names,
	// so none of a swarm's images can be told to be unused (D-05).
	servicesUnread bool
	// stacks are the environment's stacks. Their images are not yet read, so each is Unreadable.
	stacks       []janitor.StackImages
	stacksUnread bool
	keeps        map[janitor.KeepKey]bool
	keepsUnread  bool
}

// readUnusedFacts reads the facts of a request. A source that cannot be read is marked unread, which
// holds every image (D-05).
func readUnusedFacts(ctx context.Context, d ImagesDeps, envID string, chk imageCheck) unusedFacts {
	f := unusedFacts{envID: envID, exporting: d.Exporting, servicesUnread: chk.swarm}
	if d.Store == nil {
		f.stacksUnread, f.keepsUnread = true, true
		return f
	}
	list, err := stackops.Repo{Store: d.Store}.Stacks(ctx, envID)
	if err != nil {
		d.Log.Warn("could not read the stacks before an image removal", "environment", envID, "error", err)
		f.stacksUnread = true
	}
	for _, s := range list {
		f.stacks = append(f.stacks, janitor.StackImages{ID: s.ID, Name: s.Name, Unreadable: true})
	}
	if f.keeps, err = (janitor.KeepStore{St: d.Store}).List(ctx, envID); err != nil {
		d.Log.Warn("could not read the keeps before an image removal", "environment", envID, "error", err)
		f.keepsUnread = true
	}
	return f
}

// holds is everything that may hold the copy of the image imageID on the node nodeID, whose
// containers were just read; unread says they could not be.
func (f unusedFacts) holds(nodeID, imageID string, containers []string, unread bool) janitor.ImageHolds {
	return janitor.ImageHolds{
		Containers: containers, ContainersUnread: unread,
		Exporting:      f.exporting != nil && f.exporting.Exporting(f.envID, nodeID, imageID),
		ServicesUnread: f.servicesUnread,
		Stacks:         f.stacks, StacksUnread: f.stacksUnread,
		Kept: janitor.IsKept(f.keeps, janitor.KindImage, nodeID, imageID), KeepsUnread: f.keepsUnread,
	}
}

// imageHeldError is what a closure of scope unused answers when a guard holds the image.
type imageHeldError struct{ block janitor.ImageBlock }

func (e *imageHeldError) Error() string { return "api: the image is held: " + e.block.Code }

// runUnusedOp removes one image copy for a request of scope unused, and like runImageOp never
// returns an error. Nothing is removed on the strength of the list the request read: inside the one
// call to the node the image's names and labels and the node's containers are read again, the copy is
// judged on those, and only the names it was judged on are taken off.
func runUnusedOp(ctx context.Context, d ImagesDeps, envID string, chk imageCheck, op imageOp) imageOutcome {
	out := imageOutcome{ref: shortImageID(op.imageID), attempted: true, asRemove: true}
	fail := func(code, detail string) imageOutcome {
		out.code, out.detail = code, detail
		return out
	}
	if !slices.ContainsFunc(chk.agg.Nodes, func(n envs.NodeRef) bool { return n.ID == op.nodeID }) {
		return fail(codeNodeUnreachable, "The node is not connected to TierPlan.")
	}
	i := slices.IndexFunc(chk.agg.Images, func(r envs.ImageRow) bool { return r.NodeID == op.nodeID && r.ID == op.imageID })
	if i < 0 {
		out.attempted = false
		return fail(codeNotFound, out.ref+" is already gone.")
	}
	out.ref = imageRef(chk.agg.Images[i].RepoTags, op.imageID)

	var res dockerx.ImageNamesResult
	writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	err := d.Aggregator.WriteOnNode(writeCtx, envID, op.nodeID, func(c *dockerx.Client) error {
		det, _, e := c.ImageDetail(writeCtx, op.imageID)
		if e != nil {
			if dockerx.IsNotFound(e) {
				return errImageGone
			}
			return e
		}
		// The names the image has now, each once: the containerd image store lists a digest reference
		// as a tag too. The engine's placeholders for no name are not names.
		tags := slices.DeleteFunc(slices.Clone(det.RepoTags), janitor.IsPlaceholder)
		digests := slices.DeleteFunc(slices.Clone(det.RepoDigests), janitor.IsPlaceholder)
		var names []string
		for _, name := range append(slices.Clone(tags), digests...) {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		containers, e := c.ImageUsers(writeCtx, op.imageID)
		if e != nil {
			d.Log.Warn("could not read the containers before an image removal", "environment", envID, "node", op.nodeID, "error", e)
		}
		block, held := janitor.JudgeUnused(janitor.ImageCopy{
			NodeID: op.nodeID, ID: op.imageID, Tags: tags, Digests: digests, Labels: det.Labels, LastTagTime: det.LastTagTime,
		}, chk.facts.holds(op.nodeID, op.imageID, containers, e != nil), d.now())
		if held {
			return &imageHeldError{block: block}
		}
		res, e = c.ImageRemoveNames(writeCtx, op.imageID, names)
		return e
	})

	// An image or a name is only reported as touched when something was taken off it.
	touched := len(res.Untagged) > 0
	var held *imageHeldError
	switch {
	case errors.As(err, &held):
		out.attempted, out.skipped = false, true
		return fail(held.block.Code, heldDetail(out.ref, held.block))
	case dockerx.IsConflict(err):
		// A container started, or something else came to use the image, after it was judged: the
		// engine refused the call.
		out.skipped = true
		return fail(codeImageInUse, out.ref+" is still in use, so it was not deleted.")
	case errors.Is(err, dockerx.ErrImageKeptUnnamed):
		// The image stays and has no name. What was taken off it, if anything, was an untag.
		out.attempted, out.asRemove = touched, false
		return fail(codeActionFailed, keptUnnamedDetail(out.ref, res.Moved))
	case err != nil:
		code, detail := imageRemoveError(out.ref, err)
		out.attempted = touched || code != codeNotFound
		return fail(code, detail)
	case len(res.Left) > 0:
		// The image stays. What was taken off it, if anything, was an untag.
		out.attempted, out.skipped, out.asRemove = touched, true, false
		return fail(codeNameAdded, out.ref+" was given another name since it was checked, so it was kept.")
	}
	out.removed = true
	return out
}

// keptUnnamedDetail is the sentence of an image that has no name left and was not removed: a name
// moved to another image before it could be taken off, or else the engine kept the image, which
// both image stores do when another image is built on it.
func keptUnnamedDetail(ref string, moved []string) string {
	if len(moved) > 0 {
		return clipDetail(joinMore(moved, maxNamedUsers) + " moved to another image since it was checked, so it was left there. The image that had it was not removed and now has no name.")
	}
	return clipDetail("The names of " + ref + " were removed, but the engine kept the image, as it does when another image is built on it.")
}

// heldDetail is the sentence of a target a guard held. It names containers, services and stacks, at
// most maxNamedUsers of them, and never an image reference read from a stack, which can hold the
// value of a variable.
func heldDetail(ref string, b janitor.ImageBlock) string {
	var users []string
	for _, u := range b.Users {
		switch u.Kind {
		case janitor.UserContainer:
			users = append(users, "container "+u.Name)
		case janitor.UserService:
			users = append(users, "service "+u.Name)
		case janitor.UserPreviousService:
			users = append(users, "the previous version of service "+u.Name)
		case janitor.UserStack:
			users = append(users, "stack "+u.Name)
		case janitor.UserScan:
			users = append(users, "a vulnerability scan")
		}
	}
	named := joinMore(users, maxNamedUsers)
	switch b.Code {
	case janitor.UnusedInUse:
		return ref + " is in use by " + named + ", so it was not deleted."
	case janitor.UnusedNamedByStack:
		return ref + " is named by " + named + ", so it was kept."
	case janitor.UnusedKept:
		switch b.Source {
		case janitor.SourceLabel:
			return ref + " is labelled tierplan.keep=true, so it was kept."
		case janitor.SourceJanitor:
			return ref + " was kept from the Janitor page, so it was kept."
		}
		return ref + " is kept, so it was not deleted."
	case janitor.UnusedRecent:
		if b.Until.IsZero() {
			return "Nobody can say when " + ref + " was pulled or tagged, so it was kept."
		}
		return ref + " was pulled or tagged less than an hour ago. It can be deleted from " + rfc3339(b.Until) + "."
	}
	what := "TierPlan's records could not be read"
	switch b.Source {
	case janitor.SourceContainers:
		what = "the node's containers could not be read"
	case janitor.SourceServices:
		what = "the swarm's services could not be checked"
	case janitor.SourceStack:
		what = "the images of " + named + " could not be read"
	}
	return "Can't tell whether " + ref + " is in use: " + what + ". It was kept."
}
