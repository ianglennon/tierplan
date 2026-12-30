// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"

	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/container"
	"golang.org/x/mod/semver"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate"
)

// A compose file that names the floating X.Y tag of the running minor still means the old image on this host after the
// update: the next docker compose up would start the old version on the new database. So once the update is final, that
// one local tag is moved to the new image, as docker compose pull would move it (D-25). A swarm needs no such thing,
// since a deploy resolves the tag in the registry.

// moveFileTag moves the local tag that the compose file named, which FileImageLabel on the new container says, to the
// new image: only a tag X.Y of the new version's minor, and only one that still is a name of the old image. What it
// cannot do is a warning, and changes nothing about the update. The errors it returns are those of tidy.
func (r *run) moveFileTag(ctx context.Context) error {
	ref := ""
	err := r.tidy(ctx, "the update worked, but the new server's container could not be read; a local tag of a compose file stays as it is",
		func(ctx context.Context) error {
			made, err := r.peek(ctx, r.plan.Server.Name)
			switch {
			case dockerx.IsNotFound(err):
				return nil
			case err != nil:
				return err
			}
			ref = r.fileTag(made)
			return nil
		})
	if err != nil || ref == "" {
		return err
	}
	const failed = "the update worked, but the local tag of the compose file could not be moved to the new image; " +
		"docker compose pull moves it"
	return r.tidy(ctx, failed, func(ctx context.Context) error {
		var behind dockerx.ImageDetail
		err := r.wait(ctx, callTimeout, func(ctx context.Context) (err error) {
			behind, _, err = r.Engine.ImageDetail(ctx, ref)
			return err
		})
		switch {
		case dockerx.IsNotFound(err):
			return nil
		case err != nil:
			return err
		// Another image has been given the name since the file was applied, or the tag has been moved already.
		case behind.ID != r.plan.From.ImageID:
			return nil
		}
		if err := r.change(ctx, callTimeout, func(ctx context.Context) error {
			return r.Engine.ImageTag(ctx, r.plan.To.ImageID, ref)
		}); err != nil {
			return err
		}
		r.Log.Info("moved the local tag of the compose file to the new image", "reference", ref)
		return nil
	}, "reference", ref)
}

// fileTag is the reference that made, the new server's container, carries in FileImageLabel, when it is the floating tag
// of the new version's minor, and "" otherwise. Whoever may set the labels of a container chooses the text, so it is
// read as a reference before it is used for anything.
func (r *run) fileTag(made container.InspectResponse) string {
	if made.Image != r.plan.To.ImageID || made.Config == nil {
		return ""
	}
	ref := made.Config.Labels[selfupdate.FileImageLabel]
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ""
	}
	if _, digested := named.(reference.Digested); digested {
		return ""
	}
	tagged, ok := named.(reference.Tagged)
	if !ok || "v"+tagged.Tag() != semver.MajorMinor(r.plan.To.Version) {
		return ""
	}
	return ref
}
