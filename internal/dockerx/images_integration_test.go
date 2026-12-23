// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package dockerx_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// TestImageRemoveAndUntag proves against the engine TIERPLAN_TEST_ENGINE names (29, whose
// image store is containerd's, and 24, the classic one) that an image with several names is
// removed without force by untagging each name and then deleting it, that untagging one name
// keeps the image under the others, and that an image a container uses, started or not, is
// refused with a conflict and keeps all its names (plan 05-16, RES-09, D-28, D-29,
// RESEARCH Pitfall 4 and 5).
func TestImageRemoveAndUntag(t *testing.T) {
	host := dockertest.DockerHost(t)
	cli, err := dockerx.New(dockertest.TCPTransportFor(host))
	if err != nil {
		t.Fatalf("dockerx.New: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	raw := dockertest.RawClient(t, host)
	pullImage(t, ctx, raw, "busybox:1")

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	repo := "tp-rm-" + suffix + "/app"
	tags := []string{repo + ":1", repo + ":2", repo + ":3"}
	// An image of the test's own, made by committing a container, so that removing every
	// name of it never touches busybox:1, which an engine that is not the test's may keep.
	seed := "tp-imgseed-" + suffix
	if _, err := raw.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: seed, Config: &container.Config{Image: "busybox:1", Cmd: []string{"true"}},
	}); err != nil {
		t.Fatalf("create %s: %v", seed, err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = raw.ContainerRemove(c, seed, client.ContainerRemoveOptions{Force: true})
	})
	if _, err := raw.ContainerCommit(ctx, seed, client.ContainerCommitOptions{Reference: tags[0], Comment: "tierplan test " + suffix}); err != nil {
		t.Fatalf("commit %s: %v", seed, err)
	}
	if _, err := raw.ContainerRemove(ctx, seed, client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatalf("remove %s: %v", seed, err)
	}
	for _, tag := range tags[1:] {
		if _, err := raw.ImageTag(ctx, client.ImageTagOptions{Source: tags[0], Target: tag}); err != nil {
			t.Fatalf("tag %s: %v", tag, err)
		}
	}
	first, _, err := cli.ImageDetail(ctx, tags[0])
	if err != nil {
		t.Fatalf("ImageDetail: %v", err)
	}
	id := first.ID
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, tag := range tags {
			_, _ = raw.ImageRemove(c, tag, client.ImageRemoveOptions{})
		}
	})

	// The premise: by its ID an image with several names is refused, and force is not an
	// option TierPlan has.
	if _, err := raw.ImageRemove(ctx, id, client.ImageRemoveOptions{}); !dockerx.IsConflict(err) {
		t.Fatalf("a delete by ID of an image with several names = %v, want a conflict (must be forced)", err)
	}

	// Untagging one name keeps the image under the rest.
	removed, err := cli.ImageUntag(ctx, tags[2])
	if err != nil || removed {
		t.Fatalf("ImageUntag(%s) = %v, %v, want the image kept", tags[2], removed, err)
	}
	d, _, err := cli.ImageDetail(ctx, id)
	if err != nil || slices.Contains(d.RepoTags, tags[2]) || !slices.Contains(d.RepoTags, tags[0]) {
		t.Fatalf("after the untag the image has %v (%v), want it without %s", d.RepoTags, err, tags[2])
	}
	// A name it no longer has is not found.
	if _, err := cli.ImageUntag(ctx, tags[2]); !dockerx.IsNotFound(err) {
		t.Fatalf("a second untag = %v, want not found", err)
	}

	// A container that was created and never started still uses the image: the remove is
	// refused as a conflict and the image keeps every name.
	ctr := "tp-imguser-" + suffix
	if _, err := raw.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: ctr, Config: &container.Config{Image: tags[0], Cmd: []string{"true"}},
	}); err != nil {
		t.Fatalf("create %s: %v", ctr, err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = raw.ContainerRemove(c, ctr, client.ContainerRemoveOptions{Force: true})
	})
	users, err := cli.ImageUsers(ctx, id)
	if err != nil || len(users) != 1 || users[0] != ctr {
		t.Fatalf("ImageUsers = %v, %v, want just %s", users, err, ctr)
	}
	all := func() []string {
		d, _, err := cli.ImageDetail(ctx, id)
		if err != nil {
			t.Fatalf("ImageDetail: %v", err)
		}
		return append(slices.Clone(d.RepoTags), d.RepoDigests...)
	}
	before := all()
	if err := cli.ImageRemove(ctx, id, before); !dockerx.IsConflict(err) {
		t.Fatalf("ImageRemove of an image a container uses = %v, want a conflict", err)
	}
	if after := all(); !slices.Equal(before, after) {
		t.Fatalf("a refused remove changed the names: %v, now %v", before, after)
	}

	// With the container gone every name is taken off and the image is deleted.
	if _, err := raw.ContainerRemove(ctx, ctr, client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatalf("remove %s: %v", ctr, err)
	}
	if err := cli.ImageRemove(ctx, id, all()); err != nil {
		t.Fatalf("ImageRemove: %v", err)
	}
	if _, _, err := cli.ImageDetail(ctx, id); !dockerx.IsNotFound(err) {
		t.Fatalf("ImageDetail after the remove = %v, want not found", err)
	}
	if err := cli.ImageRemove(ctx, id, nil); !dockerx.IsNotFound(err) {
		t.Fatalf("a second ImageRemove = %v, want not found", err)
	}
}

// ownImage makes an image of the test's own on the node by committing a container of busybox, which
// gives it the name ref, or no name when ref is empty, and answers its ID. mark keeps every image
// apart from the others.
func ownImage(t *testing.T, ctx context.Context, raw *client.Client, mark, ref string) string {
	t.Helper()
	seed, err := raw.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: dockertest.ServiceTestImage, Cmd: []string{"true"}},
	})
	if err != nil {
		t.Fatalf("create the seed container: %v", err)
	}
	res, err := raw.ContainerCommit(ctx, seed.ID, client.ContainerCommitOptions{Reference: ref, Comment: "tierplan test " + mark})
	if err != nil {
		t.Fatalf("commit %q: %v", ref, err)
	}
	if _, err := raw.ContainerRemove(ctx, seed.ID, client.ContainerRemoveOptions{}); err != nil {
		t.Fatalf("remove the seed container: %v", err)
	}
	return res.ID
}

// tagImage gives the image source the name target, moving it when another image has it.
func tagImage(t *testing.T, ctx context.Context, raw *client.Client, source, target string) {
	t.Helper()
	if _, err := raw.ImageTag(ctx, client.ImageTagOptions{Source: source, Target: target}); err != nil {
		t.Fatalf("tag %s as %s: %v", source, target, err)
	}
}

// detailOf reads an image the test expects to be there.
func detailOf(t *testing.T, ctx context.Context, cli *dockerx.Client, ref string) dockerx.ImageDetail {
	t.Helper()
	d, _, err := cli.ImageDetail(ctx, ref)
	if err != nil {
		t.Fatalf("ImageDetail(%s): %v", ref, err)
	}
	return d
}

// namesOf are the names of an image as a caller of ImageRemoveNames gives them: its tags and digest
// references, each once (the containerd image store lists a digest reference as a tag too).
func namesOf(d dockerx.ImageDetail) []string {
	var names []string
	for _, n := range append(slices.Clone(d.RepoTags), d.RepoDigests...) {
		if !strings.Contains(n, "<none>") && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names
}

// wantNoImage fails unless the engine has nothing under ref.
func wantNoImage(t *testing.T, ctx context.Context, cli *dockerx.Client, ref string) {
	t.Helper()
	if d, _, err := cli.ImageDetail(ctx, ref); !dockerx.IsNotFound(err) {
		t.Errorf("ImageDetail(%s) = tags %v digests %v, %v, want not found", ref, d.RepoTags, d.RepoDigests, err)
	}
}

// TestImageRemoveNamesOnly proves against the engine TIERPLAN_TEST_ENGINE names what removing an image
// by its names does on that engine's image store (29 is containerd's, 24 the classic one; plan 48-17,
// D-06): an image goes with its last name and with no delete by ID, a name the caller did not give
// stays with its image, and an image a container uses keeps every name. It also records what the
// engine says of an image pulled by digest and of the time it was last tagged (D-04). It runs on a
// node of its own, because it needs a registry the engine trusts.
func TestImageRemoveNamesOnly(t *testing.T) {
	node := dockertest.StartHost(t, "")
	dockertest.LoadImage(t, dockertest.ServiceTestImage, node)
	cli, err := dockerx.New(dockertest.TCPTransportFor(node.Host()))
	if err != nil {
		t.Fatalf("dockerx.New: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	registry := dockertest.StartRegistry(t, node, dockertest.RegistryOptions{})
	// bounded-context: the pushes and pulls inside go to the registry beside the engine and are a few MB.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	raw := node.Client(t)
	sh := func(t *testing.T, line string) string {
		t.Helper()
		out, err := node.Sh(ctx, line)
		if err != nil {
			t.Fatalf("%s: %v\n%s", line, err, out)
		}
		return strings.TrimSpace(out)
	}
	t.Logf("engine and image store: %s", sh(t, "docker info --format '{{.ServerVersion}} {{.Driver}} {{json .DriverStatus}}'"))
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)

	// gone removes the image by the names it has and expects it to be gone, with no name left.
	gone := func(t *testing.T, id string, names []string) dockerx.ImageNamesResult {
		t.Helper()
		res, err := cli.ImageRemoveNames(ctx, id, names)
		t.Logf("ImageRemoveNames(%v) = %+v, %v", names, res, err)
		if err != nil || !res.Gone || len(res.Left) != 0 {
			t.Fatalf("ImageRemoveNames = %+v, %v, want the image gone", res, err)
		}
		wantNoImage(t, ctx, cli, id)
		for _, name := range names {
			wantNoImage(t, ctx, cli, name)
		}
		return res
	}

	t.Run("two repositories and three tags", func(t *testing.T) {
		tags := []string{"tp-rmn-" + suffix + "/one:1", "tp-rmn-" + suffix + "/one:2", "tp-rmn-" + suffix + "/two:1"}
		id := ownImage(t, ctx, raw, "multi "+suffix, tags[0])
		for _, tag := range tags[1:] {
			tagImage(t, ctx, raw, tags[0], tag)
		}
		res := gone(t, id, namesOf(detailOf(t, ctx, cli, id)))
		for _, tag := range tags {
			if !slices.Contains(res.Untagged, tag) {
				t.Errorf("Untagged = %v, want %s in it", res.Untagged, tag)
			}
		}
	})

	t.Run("a digest-only image", func(t *testing.T) {
		pinned := registry + "/pinned-" + suffix + ":1"
		ownImage(t, ctx, raw, "pinned "+suffix, pinned)
		sh(t, "docker push -q "+pinned)
		digestRef := sh(t, "docker inspect -f '{{index .RepoDigests 0}}' "+pinned)
		sh(t, "docker rmi "+pinned)
		// What a pull leaves as the time of the last tag is recorded, not asserted: the two stores differ.
		sh(t, "docker pull -q "+pinned)
		byTag := detailOf(t, ctx, cli, pinned)
		t.Logf("after a pull by tag: LastTagTime %v", byTag.LastTagTime)
		sh(t, "docker rmi "+pinned)
		sh(t, "docker pull -q "+digestRef)
		d := detailOf(t, ctx, cli, digestRef)
		t.Logf("after a pull by digest: tags %q digests %q LastTagTime %v", d.RepoTags, d.RepoDigests, d.LastTagTime)
		res := gone(t, d.ID, namesOf(d))
		if !slices.Equal(res.Untagged, []string{digestRef}) {
			t.Errorf("Untagged = %v, want just %s", res.Untagged, digestRef)
		}
	})

	t.Run("a name added since the names were read", func(t *testing.T) {
		repo := "tp-late-" + suffix + "/app"
		id := ownImage(t, ctx, raw, "late "+suffix, repo+":1")
		read := namesOf(detailOf(t, ctx, cli, id))
		tagImage(t, ctx, raw, repo+":1", repo+":2")
		res, err := cli.ImageRemoveNames(ctx, id, read)
		t.Logf("ImageRemoveNames(%v) = %+v, %v", read, res, err)
		if d, _, derr := cli.ImageDetail(ctx, repo+":2"); derr != nil || d.ID != id {
			t.Fatalf("the late name was removed: ImageDetail(%s:2) = %s, %v, want %s", repo, d.ID, derr, id)
		}
		if err != nil || res.Gone || !slices.Contains(res.Left, repo+":2") {
			t.Errorf("ImageRemoveNames = %+v, %v, want the image kept with %s:2 left", res, err, repo)
		}
		if slices.Contains(res.Untagged, repo+":2") {
			t.Errorf("Untagged = %v, want the late name not in it", res.Untagged)
		}
	})

	// A docker pull or build on the host takes no lock of TierPlan's, so a name can come to name
	// another image after the names were read. It was that image's only name, so untagging it would
	// delete the new image.
	t.Run("a name moved to another image before the untag", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			// kept is a second name of the judged image, which does not move.
			kept bool
		}{
			{name: "the only name"},
			{name: "one of two names", kept: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mark := suffix
				if tc.kept {
					mark += "two"
				}
				moved := "tp-moved-" + mark + "/app:1"
				judged := ownImage(t, ctx, raw, "judged "+mark, moved)
				if tc.kept {
					tagImage(t, ctx, raw, moved, "tp-stays-"+mark+"/app:1")
				}
				read := namesOf(detailOf(t, ctx, cli, judged))
				newer := ownImage(t, ctx, raw, "newer "+mark, "")
				tagImage(t, ctx, raw, newer, moved)

				res, err := cli.ImageRemoveNames(ctx, judged, read)
				t.Logf("ImageRemoveNames(%v) = %+v, %v", read, res, err)
				if d, _, derr := cli.ImageDetail(ctx, moved); derr != nil || d.ID != newer {
					t.Fatalf("the moved name was taken off the new image: ImageDetail(%s) = %q, %v, want %s", moved, d.ID, derr, newer)
				}
				if slices.Contains(res.Untagged, moved) || !slices.Contains(res.Moved, moved) {
					t.Errorf("result = %+v, want %s moved and not untagged", res, moved)
				}
				if tc.kept {
					if err != nil || !res.Gone {
						t.Errorf("ImageRemoveNames = %+v, %v, want the judged image gone with its other name", res, err)
					}
					wantNoImage(t, ctx, cli, judged)
					return
				}
				// The judged image has no name left and was not removed; it is never deleted by ID.
				if !errors.Is(err, dockerx.ErrImageKeptUnnamed) || res.Gone {
					t.Errorf("ImageRemoveNames = %+v, %v, want an error for the image left with no name", res, err)
				}
				if d := detailOf(t, ctx, cli, judged); len(namesOf(d)) != 0 {
					t.Errorf("the judged image has %v, want no name", namesOf(d))
				}
			})
		}
	})

	// An engine does not delete an image another one is built on: the names go and the image stays.
	// That has to be said as it is, and never finished off with a delete by ID.
	t.Run("an image another is built on", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			// pushed gives the image a digest name from a registry beside its tag.
			pushed bool
		}{
			{name: "committed"},
			{name: "pushed", pushed: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo := "tp-base-" + suffix
				if tc.pushed {
					repo = registry + "/" + repo
				}
				id := ownImage(t, ctx, raw, "base "+tc.name+suffix, repo+":1")
				if tc.pushed {
					sh(t, "docker push -q "+repo+":1")
				}
				seed, err := raw.ContainerCreate(ctx, client.ContainerCreateOptions{
					Config: &container.Config{Image: repo + ":1", Cmd: []string{"true"}},
				})
				if err != nil {
					t.Fatalf("create from the base: %v", err)
				}
				child := "tp-child-" + tc.name + suffix + ":1"
				built, err := raw.ContainerCommit(ctx, seed.ID, client.ContainerCommitOptions{Reference: child, Comment: "tierplan child " + suffix})
				if err != nil {
					t.Fatalf("commit the child: %v", err)
				}
				if _, err := raw.ContainerRemove(ctx, seed.ID, client.ContainerRemoveOptions{}); err != nil {
					t.Fatalf("remove the seed container: %v", err)
				}

				read := namesOf(detailOf(t, ctx, cli, id))
				res, err := cli.ImageRemoveNames(ctx, id, read)
				t.Logf("ImageRemoveNames(%v) = %+v, %v", read, res, err)
				if !errors.Is(err, dockerx.ErrImageKeptUnnamed) || res.Gone || !slices.Contains(res.Untagged, repo+":1") {
					t.Errorf("ImageRemoveNames = %+v, %v, want the names taken off and the image kept", res, err)
				}
				if d := detailOf(t, ctx, cli, id); len(namesOf(d)) != 0 {
					t.Errorf("the base image has %v, want no name", namesOf(d))
				}
				if d := detailOf(t, ctx, cli, child); d.ID != built.ID {
					t.Errorf("the child is %s, want %s", d.ID, built.ID)
				}
				// The engine's own list, without all, is the Images page's.
				list, err := raw.ImageList(ctx, client.ImageListOptions{})
				if err != nil {
					t.Fatalf("list images: %v", err)
				}
				t.Logf("the kept image is still in the engine's image list: %v", slices.ContainsFunc(list.Items, func(s image.Summary) bool { return s.ID == id }))
			})
		}
	})

	t.Run("an image with no name", func(t *testing.T) {
		id := ownImage(t, ctx, raw, "nameless "+suffix, "")
		if names := namesOf(detailOf(t, ctx, cli, id)); len(names) != 0 {
			t.Fatalf("a commit with no name has %v", names)
		}
		gone(t, id, nil)
	})

	t.Run("an image a created container uses", func(t *testing.T) {
		repo := "tp-used-" + suffix + "/app"
		id := ownImage(t, ctx, raw, "used "+suffix, repo+":1")
		tagImage(t, ctx, raw, repo+":1", repo+":2")
		if _, err := raw.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config: &container.Config{Image: repo + ":1", Cmd: []string{"true"}},
		}); err != nil {
			t.Fatalf("create the container: %v", err)
		}
		before := namesOf(detailOf(t, ctx, cli, id))
		res, err := cli.ImageRemoveNames(ctx, id, before)
		if !dockerx.IsConflict(err) || res.Gone || len(res.Untagged) != 0 {
			t.Fatalf("ImageRemoveNames = %+v, %v, want a conflict with nothing taken off", res, err)
		}
		if after := namesOf(detailOf(t, ctx, cli, id)); !slices.Equal(before, after) {
			t.Errorf("a refused remove changed the names: %v, now %v", before, after)
		}
	})

	t.Run("the time of the last tag", func(t *testing.T) {
		id := ownImage(t, ctx, raw, "tagtime "+suffix, "")
		t.Logf("after a commit with no name: LastTagTime %v", detailOf(t, ctx, cli, id).LastTagTime)
		tagImage(t, ctx, raw, id, "tp-time-"+suffix+"/app:1")
		d := detailOf(t, ctx, cli, id)
		t.Logf("after docker tag: LastTagTime %v", d.LastTagTime)
		if d.LastTagTime.IsZero() {
			t.Error("LastTagTime is zero after docker tag")
		}
	})
}

// TestImageRemoveRefusesAMountedImage proves against a real engine that an image a container mounts
// (--mount type=image) is one of its users, however the mount is written, so that neither way of
// removing it sends anything. The engine itself would remove it by ID, which is shown last: the
// reason TierPlan has to count it. Engines before 28 have no image mounts.
func TestImageRemoveRefusesAMountedImage(t *testing.T) {
	if major, err := strconv.Atoi(strings.Split(dockertest.EngineFromEnv(), ".")[0]); err == nil && major < 28 {
		t.Skipf("engine %d has no image mounts", major)
	}
	node := dockertest.StartHost(t, "")
	dockertest.LoadImage(t, dockertest.ServiceTestImage, node)
	cli, err := dockerx.New(dockertest.TCPTransportFor(node.Host()))
	if err != nil {
		t.Fatalf("dockerx.New: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	// bounded-context: nothing here goes to a registry.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	raw := node.Client(t)
	sh := func(line string) string {
		t.Helper()
		out, err := node.Sh(ctx, line)
		if err != nil {
			t.Fatalf("%s: %v\n%s", line, err, out)
		}
		return strings.TrimSpace(out)
	}
	t.Logf("engine and image store: %s", sh("docker info --format '{{.ServerVersion}} {{.Driver}} {{json .DriverStatus}}'"))

	byName := ownImage(t, ctx, raw, "mounted by name", "tp-mnt/byname:1")
	byID := ownImage(t, ctx, raw, "mounted by id", "tp-mnt/byid:1")
	sh("docker create --name by-name --mount type=image,source=tp-mnt/byname:1,target=/img " + dockertest.NodeImage(dockertest.ServiceTestImage))
	sh("docker create --name by-id --mount type=image,source=" + byID + ",target=/img " + dockertest.NodeImage(dockertest.ServiceTestImage))

	for id, want := range map[string]string{byName: "by-name", byID: "by-id"} {
		if users, err := cli.ImageUsers(ctx, id); err != nil || !slices.Equal(users, []string{want}) {
			t.Fatalf("ImageUsers(%s) = %v, %v, want %s", id, users, err, want)
		}
		names := namesOf(detailOf(t, ctx, cli, id))
		if err := cli.ImageRemove(ctx, id, names); !dockerx.IsConflict(err) {
			t.Errorf("ImageRemove of the image %s mounts = %v, want a conflict", want, err)
		}
		if res, err := cli.ImageRemoveNames(ctx, id, names); !dockerx.IsConflict(err) || len(res.Untagged) != 0 {
			t.Errorf("ImageRemoveNames of the image %s mounts = %+v, %v, want a conflict and nothing untagged", want, res, err)
		}
		if got := namesOf(detailOf(t, ctx, cli, id)); !slices.Equal(got, names) {
			t.Errorf("names = %v, want %v kept", got, names)
		}
	}

	// What the engine does by itself. Were this to start failing, the engine would have begun to
	// protect a mounted image and the count above would be a second guard, not the only one.
	sh("docker rmi " + byName)
	wantNoImage(t, ctx, cli, byName)
}
