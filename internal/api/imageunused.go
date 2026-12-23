// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/janitor"
)

// The path of a remove of scope unused (CLEAN-02): what holds an image is read once for the request,
// and each copy is judged by janitor.JudgeUnused inside the call that would remove it, on the names,
// labels and containers its node has then (D-09).

// ImageUserBody is one thing that uses an image a remove of scope unused left alone (D-08).
type ImageUserBody struct {
	Kind string `json:"kind" enum:"container,service,previous_service,stack,scan" doc:"What uses the image. container: a container on the node, running or not. service: a swarm service's current spec. previous_service: the spec it would roll back to. stack: a TierPlan stack that names it, or with code cannot_tell a stack whose images could not be read. scan: a vulnerability scan that is reading it"`
	Name string `json:"name" doc:"The container's, service's or stack's name; empty for a scan"`
}

// unusedSources is what the two callers of the guards read differently (D-11): the delete reads both
// now, and the images list takes them from what it already holds. Everything else buildUnusedFacts
// reads itself, so the two cannot differ in it.
type unusedSources struct {
	// Services are the swarm's services; none on an environment that is no swarm. ServicesUnread says
	// they could not be read.
	Services       []dockerx.ServiceRef
	ServicesUnread bool
	// FirstSeen is when TierPlan first saw each image on each node; FirstSeenUnread that this could not
	// be read.
	FirstSeen       map[janitor.SeenImage]time.Time
	FirstSeenUnread bool
}

// unusedFacts are what a request of scope unused reads once (D-09).
type unusedFacts struct {
	envID           string
	exporting       janitor.ExportSet
	services        []janitor.ServiceImage
	servicesUnread  bool
	stacks          []janitor.StackImages
	stacksUnread    bool
	keeps           map[janitor.KeepKey]bool
	keepsUnread     bool
	heldDigests     map[string]bool
	firstSeen       map[janitor.SeenImage]time.Time
	firstSeenUnread bool
}

// swarmAggregate says whether the engine the aggregate was read through is part of a swarm, which
// has services to read.
func swarmAggregate(agg envs.Aggregate) bool {
	return agg.Target.Probe.Type == dockerx.TypeSwarmManager || agg.Target.Probe.Type == dockerx.TypeSwarmWorker
}

// servicesUnknown says that the environment may be a swarm although the engine read does not say so.
// No service was then read for it, so none of its images may be told to be unused (D-05). This is so
// when that engine has never said what it is, as a manager that connected and never answered has not
// while the workers report, or when the environment is a swarm and the engine says it left it.
func servicesUnknown(ctx context.Context, d ImagesDeps, envID string, agg envs.Aggregate) bool {
	if swarmAggregate(agg) {
		return false
	}
	if agg.Target.Probe.Type != dockerx.TypeStandalone {
		return true
	}
	if d.Clusters == nil {
		return false
	}
	swarm, err := d.Clusters.IsSwarm(ctx, envID)
	return swarm || err != nil
}

// buildUnusedFacts is the one maker of what the guards of scope unused judge by, for the delete and
// the images list alike (D-11). A source that is not wired or cannot be read is marked unread, which
// holds every image it could have held (D-05). Each is logged once, and never with a reference: a
// stack's can hold the value of a variable.
func buildUnusedFacts(ctx context.Context, d ImagesDeps, envID string, agg envs.Aggregate, src unusedSources) unusedFacts {
	f := unusedFacts{
		envID: envID, exporting: d.Exporting, heldDigests: map[string]bool{},
		servicesUnread: src.ServicesUnread || servicesUnknown(ctx, d, envID, agg),
		firstSeen:      src.FirstSeen, firstSeenUnread: src.FirstSeenUnread,
	}
	unread := func(source string, err error) {
		d.Log.Warn("a source could not be read before an image removal, so what it could hold is kept",
			"environment", envID, "source", source, "error", err)
	}
	if f.servicesUnread {
		unread(janitor.SourceServices, src.servicesError())
	}
	if f.exporting == nil {
		unread(janitor.SourceRecords, errNotWired)
	}

	for _, s := range src.Services {
		f.services = append(f.services, janitor.ServiceImage{Name: s.Name, Image: s.Image, Previous: s.PreviousImage})
	}

	if !d.StackImages.Configured() {
		f.stacksUnread = true
		unread(janitor.SourceStack, errNotWired)
	} else if list, err := d.StackImages.StackImages(ctx, envID); err != nil {
		f.stacksUnread = true
		unread(janitor.SourceStack, err)
	} else {
		for _, s := range list {
			f.stacks = append(f.stacks, janitor.StackImages(s))
		}
		if slices.ContainsFunc(f.stacks, func(s janitor.StackImages) bool { return s.Unreadable }) {
			unread(janitor.SourceStack, errStackUnreadable)
		}
	}

	if d.Store == nil {
		f.keepsUnread = true
		unread(janitor.SourceRecords, errNotWired)
	} else {
		var err error
		if f.keeps, err = (janitor.KeepStore{St: d.Store}).List(ctx, envID); err != nil {
			f.keepsUnread = true
			unread(janitor.SourceRecords, err)
		}
	}

	for _, img := range agg.Images {
		for _, name := range janitor.DigestNames(slices.Concat(img.RepoTags, img.RepoDigests)) {
			f.heldDigests[name] = true
		}
	}
	return f
}

// servicesError is why the services are unread, for the log.
func (s unusedSources) servicesError() error {
	if s.ServicesUnread {
		return errServicesUnread
	}
	return errSwarmUnknown
}

// Why a source of the guards is unread, where no read failed with an error of its own.
var (
	errNotWired        = errors.New("api: the source is not wired")
	errStackUnreadable = errors.New("api: the images of a stack cannot be worked out")
	errSwarmUnknown    = errors.New("api: the engine does not say whether it is in a swarm")
)

// readUnusedFacts reads the facts of a delete request, once, under the operation lock (D-09). The
// first-seen times are only listed here, never stamped (D-04): a delete that stamped them would start
// the clock of an image nobody had looked at, and asking again would then age it into being deletable.
func readUnusedFacts(ctx context.Context, d ImagesDeps, envID string, chk imageCheck) unusedFacts {
	src := unusedSources{Services: chk.specs, ServicesUnread: chk.svcErr != nil}
	var err error
	if src.FirstSeen, err = (janitor.FirstSeenStore{St: d.Store}).List(ctx, envID); err != nil {
		d.Log.Warn("a source could not be read before an image removal, so what it could hold is kept",
			"environment", envID, "source", janitor.SourceRecords, "error", err)
		src.FirstSeenUnread = true
	}
	return buildUnusedFacts(ctx, d, envID, chk.agg, src)
}

// holds is the judge's input for one copy: c with when TierPlan first saw it on its node, and
// everything that may hold it. containers are those of the node made from it, just read, and
// containersUnread says they could not be; tagTimeUnread says the engine did not say when it was
// tagged. The keep label is judged from c's own labels, and what a scan is exporting is asked now.
func (f unusedFacts) holds(c janitor.ImageCopy, containers []string, containersUnread, tagTimeUnread bool) (janitor.ImageCopy, janitor.ImageHolds) {
	c.FirstSeen = f.firstSeen[janitor.SeenImage{NodeID: c.NodeID, ImageID: c.ID}]
	return c, janitor.ImageHolds{
		Containers: containers, ContainersUnread: containersUnread,
		Exporting: f.exporting != nil && f.exporting.Exporting(f.envID, c.NodeID, c.ID), ExportingUnread: f.exporting == nil,
		Services: f.services, ServicesUnread: f.servicesUnread,
		Stacks: f.stacks, StacksUnread: f.stacksUnread,
		Kept: janitor.IsKept(f.keeps, janitor.KindImage, c.NodeID, c.ID), KeepsUnread: f.keepsUnread,
		FirstSeenUnread: f.firstSeenUnread, TagTimeUnread: tagTimeUnread,
		HeldDigests: f.heldDigests,
	}
}

// forgetImage drops when TierPlan first saw an image it has just removed from a node, so that the same
// image pulled again starts a new hour (D-04).
//
// Stamp drops the times of images that are gone, but only when a read falls between the removal and the
// next pull. The Images page reads its list again after a delete; a janitor run, an API client and a
// deploy do not, and on the classic image store nothing else shows that the same image arrived anew, so
// it would keep the old copy's age and could be deleted at once, which the hour is there to prevent.
//
// It is no part of deciding or removing (D-06): it runs once the outcome is fixed and changes a record
// that only the rule for unused images reads. So it answers nothing, a failure is only logged, and a
// client that has gone away does not stop it.
func forgetImage(ctx context.Context, d ImagesDeps, envID, nodeID, imageID string) {
	forgetCtx, cancel := doneActionAuditContext(ctx)
	defer cancel()
	if err := (janitor.FirstSeenStore{St: d.Store}).Forget(forgetCtx, envID, nodeID, imageID); err != nil {
		d.Log.Warn("could not forget when a removed image was first seen", "environment", envID, "node", nodeID, "error", err)
	}
}

// imageHeldError is what a closure of scope unused answers when a guard holds the image.
type imageHeldError struct{ block janitor.ImageBlock }

func (e *imageHeldError) Error() string { return "api: the image is held: " + e.block.Code }

// runUnusedOp removes one image copy for a request of scope unused, and like runImageOp never
// returns an error. Nothing is removed on the strength of the list the request read: inside the one
// call to the node the image's names and labels and the node's containers are read again, the copy is
// judged on those, and only the names it was judged on are taken off.
//
// The reads end with the request. Once the removal has begun it does not: names come off one call at a
// time, so a closed page would leave the image half untagged. It has a time limit of its own, as the
// container remove does. However it then fails, an image that lost names is answered and audited as
// untagged, with how many in namesRemoved.
func runUnusedOp(ctx context.Context, d ImagesDeps, envID string, chk imageCheck, op imageOp) imageOutcome {
	out := imageOutcome{ref: shortImageID(op.imageID), attempted: true, asRemove: true}
	var res dockerx.ImageNamesResult
	fail := func(code, detail string) imageOutcome {
		out.code, out.detail = code, detail
		// Names that came off an image that was not removed make the act an untag, however it ended.
		if n := len(res.Untagged); n > 0 {
			out.asRemove, out.namesRemoved = false, n
		}
		return out
	}
	n := slices.IndexFunc(chk.agg.Nodes, func(n envs.NodeRef) bool { return n.ID == op.nodeID })
	if n < 0 {
		return fail(codeNodeUnreachable, "The node is not connected to TierPlan.")
	}
	node := chk.agg.Nodes[n].Name
	i := slices.IndexFunc(chk.agg.Images, func(r envs.ImageRow) bool { return r.NodeID == op.nodeID && r.ID == op.imageID })
	if i < 0 {
		out.attempted = false
		return fail(codeNotFound, out.ref+" is already gone.")
	}
	row := chk.agg.Images[i]
	out.ref = imageRef(row.RepoTags, op.imageID)

	// inUse are the containers found when the engine refused the removal.
	var inUse []string
	// begun says that the removal was started, which a request that has ended no longer does.
	begun := false
	writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	err := d.Aggregator.WriteOnNode(writeCtx, envID, op.nodeID, func(c *dockerx.Client) error {
		copy := janitor.ImageCopy{NodeID: op.nodeID, ID: op.imageID}
		tagTimeUnread := false
		det, _, e := c.ImageDetail(writeCtx, op.imageID)
		switch {
		case e == nil:
			copy.Tags, copy.Digests, copy.Labels, copy.LastTagTime = det.RepoTags, det.RepoDigests, det.Labels, det.LastTagTime
		case dockerx.IsNotFound(e):
			return errImageGone
		case lostConnection(writeCtx, e):
			return e
		default:
			// The image cannot be looked at. It is judged on the row read for the request, with the time
			// it was tagged unread, which never comes out as unused: an earlier guard still gives its
			// reason, and nothing is sent (D-05).
			d.Log.Warn("could not inspect an image before its removal", "environment", envID, "node", op.nodeID, "error", e)
			copy.Tags, copy.Digests, copy.Labels, tagTimeUnread = row.RepoTags, row.RepoDigests, row.Labels, true
		}
		// The tag time is the node's clock and the hour is measured by the server's, so it counts only
		// when the two agree. An earlier guard still gives its own reason.
		if !copy.LastTagTime.IsZero() && !nodeClockAgrees(writeCtx, d, c, envID, op.nodeID) {
			tagTimeUnread = true
		}
		// The names the image has now, each once: the containerd image store lists a digest reference
		// as a tag too. The engine's placeholders for no name are not names.
		copy.Tags = slices.DeleteFunc(slices.Clone(copy.Tags), janitor.IsPlaceholder)
		copy.Digests = slices.DeleteFunc(slices.Clone(copy.Digests), janitor.IsPlaceholder)
		var names []string
		for _, name := range slices.Concat(copy.Tags, copy.Digests) {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		containers, e := c.ImageUsers(writeCtx, op.imageID)
		if e != nil {
			d.Log.Warn("could not read the containers before an image removal", "environment", envID, "node", op.nodeID, "error", e)
		}
		judged, holds := chk.facts.holds(copy, containers, e != nil, tagTimeUnread)
		if block, held := janitor.JudgeUnused(judged, holds, d.now()); held {
			return &imageHeldError{block: block}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		begun = true
		removeCtx, cancelRemove := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
		defer cancelRemove()
		res, e = c.ImageRemoveNames(removeCtx, op.imageID, names)
		if dockerx.IsConflict(e) {
			// One more read, to name what the engine found.
			users, usersErr := c.ImageUsers(removeCtx, op.imageID)
			if usersErr != nil {
				d.Log.Warn("could not read the containers after the engine refused an image removal", "environment", envID, "node", op.nodeID, "error", usersErr)
			}
			inUse = users
		}
		return e
	})

	// An image or a name is only reported as touched when something was taken off it.
	touched := len(res.Untagged) > 0
	// partly is said before the reason an image was left with fewer names.
	partly := func(detail string) string {
		if !touched {
			return detail
		}
		return clipDetail("Some of its names were already removed. " + detail)
	}
	var held *imageHeldError
	switch {
	case errors.As(err, &held):
		out.attempted, out.skipped, out.block = false, true, held.block
		return fail(held.block.Code, heldDetail(node, held.block))
	case err != nil && !begun && ctx.Err() != nil:
		out.attempted = false
		return fail(codeActionFailed, detailNotReached)
	case dockerx.IsConflict(err):
		// A container started, or something else came to use the image, after it was judged: the
		// engine refused the call.
		out.skipped = true
		if len(inUse) == 0 {
			return fail(codeImageInUse, partly("The engine still needs this image, for example because another image was built from it, so it was kept."))
		}
		out.block = janitor.ImageBlock{Code: janitor.UnusedInUse}
		for _, name := range slices.Sorted(slices.Values(inUse)) {
			out.block.Users = append(out.block.Users, janitor.ImageUser{Kind: janitor.UserContainer, Name: name})
		}
		return fail(codeImageInUse, partly(heldDetail(node, out.block)))
	case errors.Is(err, dockerx.ErrImageKeptUnnamed):
		// The image stays and has no name. What was taken off it, if anything, was an untag.
		out.attempted, out.asRemove = touched, false
		return fail(codeActionFailed, keptUnnamedDetail(out.ref, res.Moved))
	case err != nil:
		code, detail := imageRemoveError(out.ref, err)
		out.attempted = touched || code != codeNotFound
		return fail(code, partly(detail))
	case len(res.Left) > 0:
		// The image stays. What was taken off it, if anything, was an untag.
		out.attempted, out.skipped, out.asRemove = touched, true, false
		return fail(codeNameAdded, partly("It got a new name while being deleted, so it was kept."))
	}
	out.removed = true
	return out
}

// nodeClockAgrees says whether a time the node's engine wrote down can be measured by the server's
// clock: its own is read, and lies within janitor.ClockSkewTolerance of the server's wall clock. An
// engine that reports no time is taken to agree, as the janitor takes it. One whose clock cannot be
// read does not. The wall clock is read here and not ImagesDeps.Now, which judges how old an image is:
// the two are one in the server, and only a test moves the second, to age what is on an engine whose
// clock it cannot move.
//
// Only the delete asks. The images list does not, so it can show an image of such a node as unused
// that the delete then keeps. A clock that was out when the image was tagged and has been set since
// is not seen either.
func nodeClockAgrees(ctx context.Context, d ImagesDeps, c *dockerx.Client, envID, nodeID string) bool {
	at, err := c.SystemTime(ctx)
	switch {
	case err != nil:
		d.Log.Warn("could not read the clock of a node, so an image it says when it tagged is kept", "environment", envID, "node", nodeID, "error", err)
		return false
	case at.IsZero():
		return true
	}
	if skew := time.Until(at); skew.Abs() > janitor.ClockSkewTolerance {
		d.Log.Warn("the clock of a node differs from the server's, so an image it says when it tagged is kept",
			"environment", envID, "node", nodeID, "skew", skew.Round(time.Second))
		return false
	}
	return true
}

// lostConnection says that the node was not heard from, so nothing else of it can be read either.
func lostConnection(ctx context.Context, err error) bool {
	var network net.Error
	code, _ := actionError(err)
	return ctx.Err() != nil || code == codeNodeUnreachable || errors.As(err, &network) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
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

// blockBody is a block as the list and a result of the delete carry it, so the two cannot word one
// differently.
func blockBody(b janitor.ImageBlock) ImageBlockBody {
	return ImageBlockBody{Code: b.Code, Users: userBodies(b.Users), UserCount: len(b.Users), Source: b.Source, Until: rfc3339(b.Until)}
}

// userBodies is the users of a result, at most maxNamedUsers of them; userCount says how many there
// are.
func userBodies(users []janitor.ImageUser) []ImageUserBody {
	var out []ImageUserBody
	for _, u := range users[:min(len(users), maxNamedUsers)] {
		out = append(out, ImageUserBody{Kind: u.Kind, Name: u.Name})
	}
	return out
}

// heldDetail is the sentence of a target a guard held, on the node named node. It names containers,
// services and stacks, at most maxNamedUsers of them, and never an image reference, which one read
// from a stack can hold the value of a variable.
func heldDetail(node string, b janitor.ImageBlock) string {
	switch b.Code {
	case janitor.UnusedInUse, janitor.UnusedNamedByStack:
		return clipDetail(usedDetail(b.Users))
	case janitor.UnusedKept:
		switch b.Source {
		case janitor.SourceLabel:
			return "Kept by the label tierplan.keep=true. You can still remove it on its own."
		case janitor.SourceJanitor:
			return "Kept on the Janitor page. Choose Stop keeping there to free it."
		}
		return "It is kept for a rollback, so it was not deleted."
	case janitor.UnusedRecent:
		if b.Until.IsZero() {
			return "TierPlan has only just seen it. Try again in an hour."
		}
		return "Pulled, tagged or first seen under an hour ago. Deletable after " + rfc3339(b.Until) + "."
	}
	switch b.Source {
	case janitor.SourceContainers:
		return clipDetail("Can't tell: TierPlan couldn't read the containers on " + node + ". Try again when it's back.")
	case janitor.SourceServices:
		return "Can't tell which services use it, because no swarm manager has answered. Try again when one is connected."
	case janitor.SourceStack:
		var names []string
		for _, u := range b.Users {
			names = append(names, u.Name)
		}
		return clipDetail("Can't tell: the images of stack " + joinMore(names, maxNamedUsers) + " can't be worked out. Fix it, then try again.")
	}
	return "TierPlan couldn't check whether it can go, so it was kept. Try again."
}

// usedDetail is one sentence for each kind of user among the first maxNamedUsers, the last of them
// saying how many more there are.
func usedDetail(users []janitor.ImageUser) string {
	shown := users[:min(len(users), maxNamedUsers)]
	var sentences []string
	for first := 0; first < len(shown); {
		kind := shown[first].Kind
		var names []string
		for ; first < len(shown) && shown[first].Kind == kind; first++ {
			names = append(names, shown[first].Name)
		}
		named := strings.Join(names, ", ")
		several := len(names) > 1
		if more := len(users) - len(shown); more > 0 && first == len(shown) {
			named, several = named+" and "+strconv.Itoa(more)+" more", true
		}
		pick := func(one, many string) string {
			if several {
				return many
			}
			return one
		}
		switch kind {
		case janitor.UserContainer:
			sentences = append(sentences, "Used by container "+named+". "+pick("Remove the container first.", "Remove them first."))
		case janitor.UserService:
			sentences = append(sentences, "Used by service "+named+". "+pick("Change or remove the service first.", "Change or remove them first."))
		case janitor.UserPreviousService:
			sentences = append(sentences, pick(
				"Service "+named+" needs it to roll back. It's freed when the service is updated again.",
				"Services "+named+" need it to roll back. It's freed when they are updated again."))
		case janitor.UserStack:
			sentences = append(sentences, "Stack "+named+" "+pick(
				"names it. Take it out of the stack and deploy to free it.",
				"name it. Take it out of them and deploy to free it."))
		case janitor.UserScan:
			sentences = append(sentences, "A vulnerability scan is reading it. Try again when the scan finishes.")
		}
	}
	return strings.Join(sentences, " ")
}
