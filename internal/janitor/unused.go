// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package janitor

import (
	"time"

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
//  4. it is labelled tierplan.keep=true, or was kept from the Janitor page;
//  5. it was pulled or tagged less than UnusedGrace ago, or nobody can say when it was.
//
// Something that could not be read holds the image too: it is never taken for unused (D-05).
//
// Nothing here does any I/O: the caller reads and this judges. The Images page's list, the delete
// and, later, the cleanup of TierPlan's own superseded images (Phase 55) all ask it (D-11), so they
// cannot disagree about an image.

// UnusedGrace is how long after an image was pulled or tagged it is still left alone (D-04). It is
// fixed, not a setting.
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
	// Exporting says a vulnerability scan is reading the image out on that node.
	Exporting      bool
	Services       []ServiceImage
	ServicesUnread bool
	Stacks         []StackImages
	StacksUnread   bool
	// Kept says a person kept the image from the Janitor page.
	Kept, KeepsUnread bool
	FirstSeenUnread   bool
	TagTimeUnread     bool
	// HeldDigests are the repository@digest names any image of any node carries, which decides
	// whether a reference with a tag and a digest is matched by the tag as well.
	HeldDigests map[string]bool
	// Held are the rollback images Phases 52 to 55 will protect. It is empty until then.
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
// At one rule, something found wins over something unread. Services and stacks are not yet matched
// against the copy's names: a caller says they are unread, or gives each stack as Unreadable.
func JudgeUnused(c ImageCopy, h ImageHolds, now time.Time) (ImageBlock, bool) {
	// 1. A container on the node, or a scan.
	var users []ImageUser
	for _, name := range h.Containers {
		users = append(users, ImageUser{Kind: UserContainer, Name: name})
	}
	if h.Exporting {
		users = append(users, ImageUser{Kind: UserScan})
	}
	if len(users) > 0 {
		return ImageBlock{Code: UnusedInUse, Users: users}, true
	}
	if h.ContainersUnread {
		return ImageBlock{Code: UnusedCannotTell, Source: SourceContainers}, true
	}
	// 2. A swarm service.
	if h.ServicesUnread {
		return ImageBlock{Code: UnusedCannotTell, Source: SourceServices}, true
	}
	// 3. A stack.
	if h.StacksUnread {
		return ImageBlock{Code: UnusedCannotTell, Source: SourceRecords}, true
	}
	for _, s := range h.Stacks {
		if s.Unreadable {
			return ImageBlock{Code: UnusedCannotTell, Source: SourceStack, Users: []ImageUser{{Kind: UserStack, Name: s.Name}}}, true
		}
	}
	// 4. Kept.
	switch {
	case c.Labels[stacks.LabelKeep] == "true":
		return ImageBlock{Code: UnusedKept, Source: SourceLabel}, true
	case h.Kept:
		return ImageBlock{Code: UnusedKept, Source: SourceJanitor}, true
	case h.KeepsUnread:
		return ImageBlock{Code: UnusedCannotTell, Source: SourceRecords}, true
	}
	// 5. The grace. The engine's own record of the last tag is the better one; without it, when
	// TierPlan first saw the image. Never when it was built, which says nothing about this host.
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
