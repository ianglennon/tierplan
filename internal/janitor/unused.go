// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package janitor

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// This file says whether one image copy on one node may be bulk-deleted as unused. It may only when
// none of D-01's five rules holds. They are judged in this order, and the first that matches wins,
// so it is the reason shown:
//
//  1. a container on that node, in any state, was made from it, or a vulnerability scan is exporting
//     it;
//  2. a swarm service spec anywhere in the cluster names it, the current or the previous spec, by
//     tag, by digest or by ID;
//  3. a stack of the environment names it;
//  4. it is labelled tierplan.keep=true, was kept from the Janitor page, or is held for a rollback;
//  5. it was tagged, or first seen on its node, less than UnusedGrace ago, or nobody can say when it was.
//
// Something that could not be read holds the image too: it is never taken for unused (D-05).
//
// Nothing here does any I/O: the caller reads and this judges. The Images page's list, the delete
// and, later, the cleanup of TierPlan's own superseded images (Phase 55) all ask it (D-11), so they
// cannot disagree about an image.

// UnusedGrace is how long an image is left alone after its engine last tagged it, or, where the engine
// does not say, after TierPlan first saw it on the node (D-04). It is fixed, not a setting. On the
// classic image store a pull of an image the node already has moves neither time, so the grace does not
// cover such a pull; on the containerd image store it moves the tag time.
const UnusedGrace = time.Hour

// The codes of a block: why an image copy is not deleted.
const (
	// UnusedInUse: a container, a swarm service or a scan uses it.
	UnusedInUse = "image_in_use"
	// UnusedNamedByStack: a stack of the environment names it.
	UnusedNamedByStack = "named_by_stack"
	// UnusedKept: a label or a person says to keep it.
	UnusedKept = "kept"
	// UnusedRecent: it was pulled or tagged too recently.
	UnusedRecent = "recently_pulled"
	// UnusedCannotTell: something that would say whether it is used could not be read.
	UnusedCannotTell = "cannot_tell"
)

// The kinds of a user of an image.
const (
	UserContainer       = "container"
	UserService         = "service"
	UserPreviousService = "previous_service"
	UserStack           = "stack"
	UserScan            = "scan"
)

// The sources of a block that has no user to name, or that says who said to keep the image or what
// could not be read.
const (
	SourceLabel      = "label"
	SourceJanitor    = "janitor"
	SourceStack      = "stack"
	SourceServices   = "services"
	SourceContainers = "containers"
	SourceRecords    = "records"
)

// ImageCopy is one image on one node, with the names and labels it has when it is judged.
type ImageCopy struct {
	NodeID, ID    string
	Tags, Digests []string
	Labels        map[string]string
	// LastTagTime is the engine's own record of when the image was last given a name, FirstSeen when
	// TierPlan first saw it on the node. Either is zero when not known.
	LastTagTime, FirstSeen time.Time
}

// ServiceImage is what one swarm service's specs name: the current one and the one before it.
type ServiceImage struct {
	Name, Image, Previous string
}

// StackImages is what one stack names. Unreadable says its images could not be read.
type StackImages struct {
	ID, Name   string
	Images     []string
	Unreadable bool
}

// ImageHolds is everything that may hold one image copy, as the caller read it. Each Unread flag
// says that source was not read, which holds the image.
type ImageHolds struct {
	// Containers are the names of the containers on the copy's node that were made from it.
	Containers       []string
	ContainersUnread bool
	// Exporting says a vulnerability scan is reading the image out on that node, ExportingUnread that
	// nobody can say whether one is.
	Exporting       bool
	ExportingUnread bool
	Services        []ServiceImage
	ServicesUnread  bool
	Stacks          []StackImages
	StacksUnread    bool
	// Kept says a person kept the image from the Janitor page.
	Kept, KeepsUnread bool
	FirstSeenUnread   bool
	TagTimeUnread     bool
	// HeldDigests are the repository@digest names any image of any node carries (DigestNames), which
	// decides whether a reference with a tag and a digest is matched by the tag as well.
	HeldDigests map[string]bool
	// Held are references to the rollback images Phases 52 to 55 will protect, matched as a spec's
	// are. It is empty until then.
	Held []string
}

// ImageUser is one thing that uses an image.
type ImageUser struct {
	Kind, Name string
}

// ImageBlock is why an image copy is not deleted. It names containers, services and stacks only,
// never an image reference: a stack's can hold an interpolated value.
type ImageBlock struct {
	Code  string
	Users []ImageUser
	// Source is where a block without a user comes from: who said to keep it, or what could not be
	// read.
	Source string
	// Until is when a recently pulled image becomes deletable; zero when nobody can say.
	Until time.Time
}

// JudgeUnused says what holds the image copy c at now, by the rules above, and whether anything
// does. A false answer is the only one that lets the copy be deleted.
//
// At one rule, something found wins over something unread, and an unread source answers there: no
// later rule answers in its place. References are matched by NamesImage. The block carries every user
// of the rule that answered, by name within a kind and each once; a caller that shows fewer cuts the
// list itself.
func JudgeUnused(c ImageCopy, h ImageHolds, now time.Time) (ImageBlock, bool) {
	names := func(ref string) bool { return NamesImage(ref, c, h.HeldDigests) }

	// 1. A container on the node, or a scan.
	users := usersOf(UserContainer, h.Containers)
	if h.Exporting {
		users = append(users, ImageUser{Kind: UserScan})
	}
	if len(users) > 0 {
		return ImageBlock{Code: UnusedInUse, Users: users}, true
	}
	if h.ContainersUnread {
		return ImageBlock{Code: UnusedCannotTell, Source: SourceContainers}, true
	}
	if h.ExportingUnread {
		return ImageBlock{Code: UnusedCannotTell, Source: SourceRecords}, true
	}

	// 2. A swarm service: the current specs, then the previous ones.
	var current, previous []string
	for _, s := range h.Services {
		switch {
		case names(s.Image):
			current = append(current, s.Name)
		case names(s.Previous):
			previous = append(previous, s.Name)
		}
	}
	previous = slices.DeleteFunc(previous, func(name string) bool { return slices.Contains(current, name) })
	if users = append(usersOf(UserService, current), usersOf(UserPreviousService, previous)...); len(users) > 0 {
		return ImageBlock{Code: UnusedInUse, Users: users}, true
	}
	if h.ServicesUnread {
		return ImageBlock{Code: UnusedCannotTell, Source: SourceServices}, true
	}

	// 3. A stack.
	var naming, unreadable []string
	for _, s := range h.Stacks {
		if slices.ContainsFunc(s.Images, names) {
			naming = append(naming, s.Name)
		}
		if s.Unreadable {
			unreadable = append(unreadable, s.Name)
		}
	}
	switch {
	case len(naming) > 0:
		return ImageBlock{Code: UnusedNamedByStack, Users: usersOf(UserStack, naming)}, true
	case len(unreadable) > 0:
		return ImageBlock{Code: UnusedCannotTell, Source: SourceStack, Users: usersOf(UserStack, unreadable)}, true
	case h.StacksUnread:
		return ImageBlock{Code: UnusedCannotTell, Source: SourceRecords}, true
	}

	// 4. Kept.
	switch {
	case c.Labels[stacks.LabelKeep] == "true":
		return ImageBlock{Code: UnusedKept, Source: SourceLabel}, true
	case h.Kept:
		return ImageBlock{Code: UnusedKept, Source: SourceJanitor}, true
	case slices.ContainsFunc(h.Held, names):
		return ImageBlock{Code: UnusedKept, Source: SourceRecords}, true
	case h.KeepsUnread:
		return ImageBlock{Code: UnusedCannotTell, Source: SourceRecords}, true
	}

	// 5. The grace. The engine's own record of the last tag is the better one; without it, when
	// TierPlan first saw the image. Never when it was built, which says nothing about this host.
	if h.TagTimeUnread || (c.LastTagTime.IsZero() && h.FirstSeenUnread) {
		return ImageBlock{Code: UnusedCannotTell, Source: SourceRecords}, true
	}
	since := c.LastTagTime
	if since.IsZero() {
		since = c.FirstSeen
	}
	if since.IsZero() {
		return ImageBlock{Code: UnusedRecent}, true
	}
	if now.Sub(since) < UnusedGrace {
		return ImageBlock{Code: UnusedRecent, Until: since.Add(UnusedGrace)}, true
	}
	return ImageBlock{}, false
}

// usersOf is the users of one kind, by name and each once; nil for none.
func usersOf(kind string, names []string) []ImageUser {
	var users []ImageUser
	for _, name := range slices.Compact(slices.Sorted(slices.Values(names))) {
		users = append(users, ImageUser{Kind: kind, Name: name})
	}
	return users
}

// shortImageRef is an image named by the start of its ID, as the engine takes it: at least the twelve
// characters Docker shows. A full ID is ImageNamedBySpec's.
var shortImageRef = regexp.MustCompile(`^(?:sha256:)?([0-9a-f]{12,63})$`)

// DigestNames returns the normalised repository@digest of every name among names that carries a
// digest, each once. names are an image's RepoTags and RepoDigests alike: the containerd image store
// lists a digest name among the tags too. A caller builds ImageHolds.HeldDigests from the names of
// every image of every node.
func DigestNames(names []string) []string {
	var out []string
	for _, name := range names {
		ref, err := registry.ParseRef(name)
		if err != nil || ref.Digest == "" {
			continue
		}
		if key := ref.Repo() + "@" + ref.Digest; !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}

// NamesImage reports whether ref, as a swarm service spec or a stack writes an image, names the copy
// c:
//
//   - by the image's ID, in any form: the whole ID with or without sha256:, its first twelve
//     characters or more, or any repository at that digest;
//   - by repository and digest, when the copy carries that name;
//   - by repository and tag, when ref has no digest, or when it has one that no copy anywhere holds.
//
// The last two are the digest-then-tag rule of the Images page's used-by counts, which are worked out
// on their own and are not changed by this (D-02). heldDigests is DigestNames over every image of
// every node. A nil one means no copy is known to hold the digest, so the tag counts, which protects
// more.
//
// Names are compared as registry.ParseRef normalises them, so nginx and docker.io/library/nginx:latest
// are one. A ref that does not parse names a copy only by an ID or by exactly the same text.
func NamesImage(ref string, c ImageCopy, heldDigests map[string]bool) bool {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false
	}
	if c.ID != "" {
		short := shortImageRef.FindStringSubmatch(ref)
		if ImageNamedBySpec([]string{ref}, c.ID) || (short != nil && strings.HasPrefix(strings.TrimPrefix(c.ID, "sha256:"), short[1])) {
			return true
		}
	}
	names := slices.Concat(c.Tags, c.Digests)
	spec, err := registry.ParseRef(ref)
	if err != nil {
		return !IsPlaceholder(ref) && slices.Contains(names, ref)
	}
	byTag := spec.Tag != ""
	if spec.Digest != "" {
		key := spec.Repo() + "@" + spec.Digest
		if slices.Contains(DigestNames(names), key) {
			return true
		}
		byTag = byTag && !heldDigests[key]
	}
	return byTag && slices.ContainsFunc(names, func(name string) bool {
		have, err := registry.ParseRef(name)
		return err == nil && have.Repo() == spec.Repo() && have.Tag == spec.Tag
	})
}
