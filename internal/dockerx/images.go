// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Codes PullFailure answers. A code is a stable word the API maps to its own copy; the
// engine's own text is never sent on.
const (
	PullCodeDenied              = "pull_denied"
	PullCodeUnauthorized        = "pull_unauthorized"
	PullCodeNotFound            = "image_not_found"
	PullCodeInvalidReference    = "invalid_reference"
	PullCodeRateLimited         = "rate_limited"
	PullCodeRegistryUnreachable = "registry_unreachable"
	PullCodeRegistryTLS         = "registry_tls"
	PullCodeRegistryHTTP        = "registry_http"
	// PullCodeRegistryHTTPFallback is the engine's answer "Client sent an HTTP request to an
	// HTTPS server". The engine retried over plain HTTP, because the registry is in
	// insecure-registries or its name resolves to a loopback address, and the registry spoke TLS.
	// The plain-HTTP answer hides the HTTPS one, so a missing tag, a refused sign-in and a missing
	// repository all read the same; the real cause is not known.
	PullCodeRegistryHTTPFallback = "registry_http_fallback"
	PullCodeCancelled            = "cancelled"
	PullCodeFailed               = "pull_failed"
)

// PullOptions are what a pull is sent with.
type PullOptions struct {
	// EncodedAuth is the base64url X-Registry-Auth value for the registry the image comes
	// from; empty pulls anonymously. It is a credential: it is sent to the engine and
	// goes nowhere else, and no error built here includes it.
	EncodedAuth string
	// Platform is os/arch[/variant]; empty takes the engine's own.
	Platform string
}

// PullEvent is one line of the engine's progress for a pull.
type PullEvent struct {
	// Layer is the layer the line is about, empty for a line about the image as a whole.
	Layer  string
	Status string
	// Current and Total count Bytes of the layer when Bytes is true. Other units (the
	// seconds an extraction reports) are not carried: they are not a size.
	Current, Total int64
	Bytes          bool
}

// PullResult is how a pull ended.
type PullResult struct {
	// Digest is the digest the reference resolved to, empty when the engine did not say.
	Digest string
	// UpToDate is true when the engine already had that image.
	UpToDate bool
}

// pullError carries the engine's answer to a pull. Its text names the reference and the
// node as every error of this package does, and PullFailure classifies the answer alone,
// so a reference that happens to contain a word like "denied" is not mistaken for one.
type pullError struct {
	ref, where string
	err        error
}

func (e *pullError) Error() string { return fmt.Sprintf("pull %s on %s: %v", e.ref, e.where, e.err) }
func (e *pullError) Unwrap() error { return e.err }

// ImagePull pulls ref on this node and reports the engine's progress to on (which may be
// nil) as it streams. It returns when the engine has finished, an error ends the stream,
// or ctx ends. It never retries: a pull that failed is retried by the person who started
// it. ref is a full reference as registry.ParseRef writes it.
func (c *Client) ImagePull(ctx context.Context, ref string, o PullOptions, on func(PullEvent)) (PullResult, error) {
	opts := client.ImagePullOptions{RegistryAuth: o.EncodedAuth}
	if o.Platform != "" {
		p, err := parsePlatform(o.Platform)
		if err != nil {
			return PullResult{}, &pullError{ref: ref, where: c.t.Describe(), err: cerrdefs.ErrInvalidArgument.WithMessage(err.Error())}
		}
		opts.Platforms = []ocispec.Platform{p}
	}
	resp, err := c.cur().ImagePull(ctx, ref, opts)
	if err != nil {
		return PullResult{}, &pullError{ref: ref, where: c.t.Describe(), err: err}
	}
	var res PullResult
	for msg, err := range resp.JSONMessages(ctx) {
		if err != nil {
			return res, &pullError{ref: ref, where: c.t.Describe(), err: err}
		}
		if msg.Error != nil {
			return res, &pullError{ref: ref, where: c.t.Describe(), err: errors.New(msg.Error.Message)}
		}
		if d, ok := strings.CutPrefix(msg.Status, "Digest: "); ok {
			res.Digest = strings.TrimSpace(d)
			continue
		}
		if strings.Contains(msg.Status, "Image is up to date") {
			res.UpToDate = true
			continue
		}
		if strings.HasPrefix(msg.Status, "Status: ") || on == nil {
			continue
		}
		ev := PullEvent{Layer: msg.ID, Status: msg.Status}
		if strings.HasPrefix(msg.Status, "Pulling from ") {
			// The line about the image: its ID is the tag.
			ev.Layer = ""
		}
		if p := msg.Progress; p != nil && !p.HideCounts && (p.Units == "" || p.Units == "bytes") && (p.Total > 0 || p.Current > 0) {
			ev.Current, ev.Total, ev.Bytes = p.Current, p.Total, true
		}
		on(ev)
	}
	if err := ctx.Err(); err != nil {
		return res, &pullError{ref: ref, where: c.t.Describe(), err: err}
	}
	return res, nil
}

// DistributionResult is what the engine learned from a registry about a reference.
type DistributionResult struct {
	// Digest is the digest of the manifest, or of the index of a multi-platform image.
	Digest string
	// Platforms are os/arch[/variant] for each platform the image is built for. The
	// unknown/unknown entries BuildKit attestations appear as are dropped.
	Platforms []string
}

// DistributionInspect asks the engine to read the manifest of ref from its registry, with
// the credential in encodedAuth (empty is anonymous), and so says whether this node can
// pull it. The engine answers with a HEAD of the manifest, which Docker Hub does not count
// as a pull. Like ImagePull it never retries, and an error is classified by PullFailure.
// encodedAuth is a credential: it goes to the engine and nowhere else.
func (c *Client) DistributionInspect(ctx context.Context, ref, encodedAuth string) (DistributionResult, error) {
	res, err := c.cur().DistributionInspect(ctx, ref, client.DistributionInspectOptions{EncodedRegistryAuth: encodedAuth})
	if err != nil {
		return DistributionResult{}, &pullError{ref: ref, where: c.t.Describe(), err: err}
	}
	out := DistributionResult{Digest: res.Descriptor.Digest.String()}
	for _, p := range res.Platforms {
		if p.OS == "" || p.Architecture == "" || p.OS == "unknown" || p.Architecture == "unknown" {
			continue
		}
		s := p.OS + "/" + p.Architecture
		if p.Variant != "" {
			s += "/" + p.Variant
		}
		if !slices.Contains(out.Platforms, s) {
			out.Platforms = append(out.Platforms, s)
		}
	}
	return out, nil
}

// parsePlatform reads os/arch[/variant].
func parsePlatform(s string) (ocispec.Platform, error) {
	parts := strings.Split(s, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return ocispec.Platform{}, fmt.Errorf("platform %q is not os/arch[/variant]", s)
	}
	p := ocispec.Platform{OS: parts[0], Architecture: parts[1]}
	if len(parts) == 3 {
		p.Variant = parts[2]
	}
	return p, nil
}

// PullFailure classifies the error of ImagePull as one of the PullCode words: by the
// status the engine answered first, then by what its message says. Anything else is
// PullCodeFailed.
func PullFailure(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return PullCodeCancelled
	case cerrdefs.IsUnauthorized(err):
		return PullCodeUnauthorized
	case cerrdefs.IsPermissionDenied(err):
		return PullCodeDenied
	case cerrdefs.IsNotFound(err):
		return PullCodeNotFound
	case cerrdefs.IsInvalidArgument(err):
		return PullCodeInvalidReference
	}
	text := err.Error()
	var pe *pullError
	if errors.As(err, &pe) {
		text = pe.err.Error()
	}
	text = strings.ToLower(text)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(text, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("denied"):
		return PullCodeDenied
	case has("unauthorized", "authentication required"):
		return PullCodeUnauthorized
	case has("toomanyrequests", "too many requests"):
		return PullCodeRateLimited
	case has("no such host", "connection refused", "i/o timeout"):
		return PullCodeRegistryUnreachable
	case has("x509:", "certificate"):
		return PullCodeRegistryTLS
	case has("server gave http response to https client"):
		return PullCodeRegistryHTTP
	case has("client sent an http request to an https server"):
		return PullCodeRegistryHTTPFallback
	}
	return PullCodeFailed
}

// ImageDetail is one image as its page shows it. The labels and the names are what the
// engine reports; the image's configuration, which can hold secrets, is only in the raw
// document ImageDetail returns beside it, and a caller sends that to a browser only
// through the redaction package.
type ImageDetail struct {
	// ID is the image ID, sha256: and 64 hexadecimal characters.
	ID string
	// RepoTags are the names the image has on this node, RepoDigests the repo@sha256 names.
	// Both are never nil.
	RepoTags, RepoDigests []string
	Size                  int64
	// Created is zero when the engine does not say.
	Created time.Time
	// LastTagTime is when the engine last gave the image a name, by its own record of this host.
	// It is zero when the engine does not say. The classic image store says nothing after a pull
	// and after a load, only after a build and a tag, so zero does not mean the image is old. Nor
	// does a pull there move a time it already has.
	LastTagTime               time.Time
	OS, Architecture, Variant string
	// Labels are never nil.
	Labels map[string]string
}

// ImageDetail reads one image by ID with the engine's own raw inspect document, which is
// the Inspect tab's. TierPlan asks for no manifests and no platform: the image the engine
// holds for the ID is the one answered. An image the engine does not have is an error
// IsNotFound reports.
func (c *Client) ImageDetail(ctx context.Context, id string) (ImageDetail, []byte, error) {
	var raw bytes.Buffer
	res, err := c.cur().ImageInspect(ctx, id, client.ImageInspectWithRawResponse(&raw))
	if err != nil {
		return ImageDetail{}, nil, fmt.Errorf("inspect image on %s: %w", c.t.Describe(), err)
	}
	d := ImageDetail{
		ID: res.ID, RepoTags: slices.Clone(res.RepoTags), RepoDigests: slices.Clone(res.RepoDigests),
		Size: res.Size, OS: res.Os, Architecture: res.Architecture, Variant: res.Variant,
		Labels: map[string]string{},
	}
	if d.RepoTags == nil {
		d.RepoTags = []string{}
	}
	if d.RepoDigests == nil {
		d.RepoDigests = []string{}
	}
	if res.Config != nil {
		maps.Copy(d.Labels, res.Config.Labels)
	}
	if t, err := time.Parse(time.RFC3339Nano, res.Created); err == nil && t.Year() > 1 {
		d.Created = t
	}
	if t := res.Metadata.LastTagTime; !t.IsZero() && t.Year() > 1 {
		d.LastTagTime = t
	}
	return d, raw.Bytes(), nil
}

// ImageIdentity is what the planner's hint reads of one held image (D-04, D-05).
type ImageIdentity struct {
	// ID is the image ID the engine answers for the inspect.
	ID string
	// OS, Architecture and Variant are the inspect's own.
	OS, Architecture, Variant string
	// Platform is os/arch[/variant] from the inspect's own fields, which is the export's
	// platform string: it names the platform from the same image config verbatim.
	Platform string
	// Layers are the RootFS layer digests in the engine's order. Never nil.
	Layers []string
}

// ImageIdentity reads one image's ID, platform and RootFS layers by ID, from the engine's
// inspect. Platform is os/arch[/variant] as the inspect states them, so it is the string the
// export carries (arm with variant v7 gives linux/arm/v7, arm with none gives linux/arm). An image the engine does not have is an error IsNotFound reports; an image with
// no layers gives an empty, non-nil Layers and no error.
func (c *Client) ImageIdentity(ctx context.Context, id string) (ImageIdentity, error) {
	res, err := c.cur().ImageInspect(ctx, id)
	if err != nil {
		return ImageIdentity{}, fmt.Errorf("inspect image on %s: %w", c.t.Describe(), err)
	}
	// An inspect reports the image config's own OCI architecture and variant, and the
	// export names the platform from that same config verbatim, so this does too:
	// OCIArch is for the engine's uname names and would turn an arm image with no
	// variant into arm/v7 (WR-05).
	platform := res.Os + "/" + res.Architecture
	if res.Variant != "" {
		platform += "/" + res.Variant
	}
	layers := slices.Clone(res.RootFS.Layers)
	if layers == nil {
		layers = []string{}
	}
	return ImageIdentity{
		ID: res.ID, OS: res.Os, Architecture: res.Architecture, Variant: res.Variant,
		Platform: platform, Layers: layers,
	}, nil
}

// HistoryRow is one layer of an image's history, as the engine reports it. CreatedBy is the
// command that made the layer, which a build can have a secret in; it is shown as the
// engine says it.
type HistoryRow struct {
	// ID is the layer's image ID, or "<missing>" for a layer of a pulled image; empty when
	// the engine gives none.
	ID, CreatedBy, Comment string
	Size                   int64
	// Created is zero when the engine does not say.
	Created time.Time
}

// ImageHistory reads the layers of one image by ID, in the order the engine answers: the
// newest layer first. An image the engine does not have is an error IsNotFound reports.
func (c *Client) ImageHistory(ctx context.Context, id string) ([]HistoryRow, error) {
	res, err := c.cur().ImageHistory(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("image history on %s: %w", c.t.Describe(), err)
	}
	out := make([]HistoryRow, 0, len(res.Items))
	for _, h := range res.Items {
		row := HistoryRow{ID: h.ID, CreatedBy: h.CreatedBy, Comment: h.Comment, Size: h.Size}
		if h.Created > 0 {
			row.Created = time.Unix(h.Created, 0).UTC()
		}
		out = append(out, row)
	}
	return out, nil
}

// ImageTag gives the image imageID the name ref, a repository with a tag, as docker tag does: an image that had the name
// loses it and keeps its other names. An image the engine does not have is IsNotFound. It is for the floating tag of the
// compose file, which the update helper moves to the new image (D-25), and, with names that cannot exist, for asking
// whether this write would be let through (D-56).
//
// The ID goes into the request's path and ref may come from a file of the person's, so anything that is not an image ID,
// or not a repository with a tag, is refused before anything is sent.
func (c *Client) ImageTag(ctx context.Context, imageID, ref string) error {
	hex, ok := strings.CutPrefix(imageID, "sha256:")
	if !ok || len(hex) != 64 || !isHex(hex) {
		return fmt.Errorf("tag an image on %s: the image is not given by its ID", c.t.Describe())
	}
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return fmt.Errorf("tag an image on %s: the name is not a reference: %w", c.t.Describe(), err)
	}
	_, tagged := named.(reference.Tagged)
	_, digested := named.(reference.Digested)
	// An engine refuses a repository named like the digest algorithm: it reads like an image ID.
	if !tagged || digested || reference.FamiliarName(named) == "sha256" {
		return fmt.Errorf("tag an image on %s: the name is not a repository with a tag", c.t.Describe())
	}
	if _, err := c.cur().ImageTag(ctx, client.ImageTagOptions{Source: imageID, Target: named.String()}); err != nil {
		return fmt.Errorf("tag an image on %s: %w", c.t.Describe(), err)
	}
	return nil
}

// ImageUntag removes one name (repository:tag or repository@digest) of an image on this
// node. The engine keeps the image while another name of it remains, and deletes it when
// that was the last one, so removed says which happened. It never sends force: an image
// that a container still uses is refused with a conflict IsConflict reports, and a name
// the node does not have is an error IsNotFound reports.
func (c *Client) ImageUntag(ctx context.Context, name string) (removed bool, err error) {
	res, err := c.cur().ImageRemove(ctx, name, client.ImageRemoveOptions{PruneChildren: true})
	if err != nil {
		return false, fmt.Errorf("untag image on %s: %w", c.t.Describe(), err)
	}
	for _, it := range res.Items {
		if it.Deleted != "" {
			removed = true
		}
	}
	return removed, nil
}

// ImageRemove removes the image id and every one of its names on this node, without force.
// An engine refuses to delete by ID an image that has several names (it "must be forced"),
// so each name in names is untagged first and the image is deleted by ID only if it is
// still there afterwards. A name the engine no longer has is skipped: someone else removed
// it. An image that a container uses is refused with a conflict IsConflict reports, and an
// image that is not there at all is an error IsNotFound reports.
func (c *Client) ImageRemove(ctx context.Context, id string, names []string) error {
	// An image a container uses is refused before any name is taken off it, so a refusal
	// never leaves it half untagged.
	users, err := c.ImageUsers(ctx, id)
	if err != nil {
		return err
	}
	if len(users) > 0 {
		return fmt.Errorf("remove image on %s: %w", c.t.Describe(),
			cerrdefs.ErrConflict.WithMessage("image is being used by container "+users[0]))
	}
	untagged := false
	for _, name := range names {
		_, err := c.ImageUntag(ctx, name)
		switch {
		case err == nil:
			untagged = true
		case !IsNotFound(err):
			return err
		}
	}
	if _, err := c.cur().ImageInspect(ctx, id); err != nil {
		if IsNotFound(err) && untagged {
			// The untag of its last name deleted it.
			return nil
		}
		return fmt.Errorf("inspect image on %s: %w", c.t.Describe(), err)
	}
	if _, err := c.cur().ImageRemove(ctx, id, client.ImageRemoveOptions{PruneChildren: true}); err != nil {
		return fmt.Errorf("remove image on %s: %w", c.t.Describe(), err)
	}
	return nil
}

// ImageNamesResult is what ImageRemoveNames did with one image.
type ImageNamesResult struct {
	// Gone says the engine no longer has the image.
	Gone bool
	// Untagged are the names taken off, in the order they were taken off.
	Untagged []string
	// Moved are names the caller gave that had come to name another image by the time they were
	// about to be taken off. They were left where they are.
	Moved []string
	// Left are the names of an image that was not removed, as the engine reported them last.
	Left []string
}

// ErrImageKeptUnnamed is wrapped by the error of ImageRemoveNames when the image has no name left
// and the engine still has it, so it was not removed. Both image stores keep an image this way when
// another image is built on it (measured on engines 24 and 29), and a name that moved away before
// its untag leaves one too.
var ErrImageKeptUnnamed = errors.New("the image has no name left and the engine still has it")

// noneMarker is what every one of the engine's words for no name contains: <none>, <none>:<none>
// and <none>@<none>.
const noneMarker = "<none>"

// realNames are the names of an image that are names: not empty and not the engine's words for none.
func realNames(tags, digests []string) []string {
	var out []string
	for _, n := range append(slices.Clone(tags), digests...) {
		if n != "" && !strings.Contains(n, noneMarker) && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// ImageRemoveNames removes the image id by the names the caller has checked, without force, and
// never takes off a name the caller did not give. An image that a container uses is refused with a
// conflict IsConflict reports before anything is sent, as ImageRemove refuses it.
//
// With names, every name that is not a digest reference is untagged first, in the order given, and
// then the digest references: on the containerd image store the removal of a digest reference takes
// the repository's tags with it. A name the engine no longer has is skipped, and so is one that has
// come to name another image since the caller looked, which is answered in Moved: untagging it would
// take it off that image, and delete that image when it was its only name. After the tags, and
// again at the end, the image is read: gone is Gone, and a name that is not in names, added since
// the caller looked, stops the removal and is answered in Left. An image that was given names is
// never deleted by ID, not even when no name is left, because a delete by ID also removes a name
// added a moment earlier; an engine that keeps such an image is an error that wraps
// ErrImageKeptUnnamed.
//
// With no names, the image is deleted by ID only when the engine still reports no name for it;
// otherwise the names it has now are answered in Left and nothing is sent.
//
// The result says what was taken off even when an error is answered.
func (c *Client) ImageRemoveNames(ctx context.Context, id string, names []string) (ImageNamesResult, error) {
	var res ImageNamesResult
	users, err := c.ImageUsers(ctx, id)
	if err != nil {
		return res, err
	}
	if len(users) > 0 {
		return res, fmt.Errorf("remove image on %s: %w", c.t.Describe(),
			cerrdefs.ErrConflict.WithMessage("image is being used by container "+users[0]))
	}
	// look reads the image again: gone, or the names it has now.
	look := func() (gone bool, has []string, err error) {
		now, err := c.cur().ImageInspect(ctx, id)
		if err != nil {
			if IsNotFound(err) {
				return true, nil, nil
			}
			return false, nil, fmt.Errorf("inspect image on %s: %w", c.t.Describe(), err)
		}
		return false, realNames(now.RepoTags, now.RepoDigests), nil
	}

	if len(names) == 0 {
		gone, has, err := look()
		switch {
		case err != nil:
			return res, err
		case gone:
			res.Gone = true
		case len(has) > 0:
			res.Left = has
		default:
			if _, err := c.cur().ImageRemove(ctx, id, client.ImageRemoveOptions{PruneChildren: true}); err != nil {
				return res, fmt.Errorf("remove image on %s: %w", c.t.Describe(), err)
			}
			res.Gone = true
		}
		return res, nil
	}

	untag := func(digests bool) error {
		for _, name := range names {
			if strings.Contains(name, "@") != digests {
				continue
			}
			// The name is looked up right before it is taken off, because a docker pull or build on
			// the host takes no lock of TierPlan's and can move it at any time. The engine has no
			// conditional untag, so a name that moves between this look and the untag is not seen:
			// that window is one request long and cannot be closed from here.
			now, err := c.cur().ImageInspect(ctx, name)
			switch {
			case IsNotFound(err):
				continue
			case err != nil:
				return fmt.Errorf("inspect image on %s: %w", c.t.Describe(), err)
			case now.ID != id:
				res.Moved = append(res.Moved, name)
				continue
			}
			_, err = c.ImageUntag(ctx, name)
			switch {
			case err == nil:
				res.Untagged = append(res.Untagged, name)
			case !IsNotFound(err):
				return err
			}
		}
		return nil
	}

	if err := untag(false); err != nil {
		return res, err
	}
	gone, has, err := look()
	switch {
	case err != nil:
		return res, err
	case gone:
		res.Gone = true
		return res, nil
	case slices.ContainsFunc(has, func(n string) bool { return !slices.Contains(names, n) }):
		res.Left = has
		return res, nil
	}
	if err := untag(true); err != nil {
		return res, err
	}
	gone, has, err = look()
	switch {
	case err != nil:
		return res, err
	case gone:
		res.Gone = true
	case len(has) > 0:
		res.Left = has
	case len(res.Moved) > 0:
		return res, fmt.Errorf("remove image on %s: a name moved to another image: %w", c.t.Describe(), ErrImageKeptUnnamed)
	default:
		return res, fmt.Errorf("remove image on %s: %w", c.t.Describe(), ErrImageKeptUnnamed)
	}
	return res, nil
}

// ImageUsers names the containers on this node that use the image id, running or not: those created
// from it and those that mount it, from the engine's own list of every container, read now.
//
// A mount counts because the engine does not protect it. It refuses to untag the last name of a
// mounted image, but removes the image by ID without force, and after an engine restart the mount
// is empty (measured on engine 29, both image stores). The list gives a mount only as it was
// written, so each is asked of the engine. One written as a name that has since been taken off the
// image, or moved to another, can no longer be traced to it and does not count.
func (c *Client) ImageUsers(ctx context.Context, id string) ([]string, error) {
	cs, err := c.cur().ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("list containers on %s: %w", c.t.Describe(), err)
	}
	users := []string{}
	// mounted is the ID each mounted reference names now, asked once; empty for one that names none.
	mounted := map[string]string{}
	for _, row := range containerRows(cs.Items) {
		uses := row.ImageID == id
		for _, ref := range row.ImageMounts() {
			if uses {
				break
			}
			have, asked := mounted[ref]
			if !asked {
				now, err := c.cur().ImageInspect(ctx, ref)
				switch {
				case err == nil:
					have = now.ID
				case !IsNotFound(err):
					return nil, fmt.Errorf("inspect a mounted image on %s: %w", c.t.Describe(), err)
				}
				mounted[ref] = have
			}
			uses = have == id
		}
		if uses {
			users = append(users, row.Name)
		}
	}
	return users, nil
}
