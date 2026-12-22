// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package dockerx_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The races of a bulk delete on a real engine (plan 48-14, D-28): a container that starts between
// TierPlan's check and its delete. Nothing is timed. A test does TierPlan's reads, starts the
// container, and then makes TierPlan's write with what the reads said, which is the order the race
// has. TIERPLAN_TEST_ENGINE names the engine and with it the image store (24 the classic one, 29
// containerd's).

// raceNode is a throwaway engine for one of these tests, with busybox on it and a client of TierPlan's
// and one of the test's own. It also logs which engine and image store answered.
func raceNode(t *testing.T) (*dockertest.Node, *dockerx.Client, *client.Client) {
	t.Helper()
	node := dockertest.StartHost(t, "")
	dockertest.LoadImage(t, dockertest.ServiceTestImage, node)
	cli, err := dockerx.New(dockertest.TCPTransportFor(node.Host()))
	if err != nil {
		t.Fatalf("dockerx.New: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	raw := node.Client(t)
	v, err := raw.Info(testsupport.Context(t), client.InfoOptions{})
	if err != nil {
		t.Fatalf("docker info: %v", err)
	}
	t.Logf("engine %s, storage %s %v", v.Info.ServerVersion, v.Info.Driver, v.Info.DriverStatus)
	return node, cli, raw
}

// engineWrites is what an engine answered to the deletes sent to it through a hooked transport.
type engineWrites struct {
	mu      sync.Mutex
	hooked  bool
	hookErr error
	deletes []string
	refused int
}

// afterContainerList is a transport to the engine at host through which run is called once: after the
// engine has answered the first list of containers and before the caller has that answer. It puts a
// change between TierPlan's look for users of an image and its first write, without any timing.
func afterContainerList(t *testing.T, host string, run func() error) (dockertest.TCPTransport, *engineWrites) {
	t.Helper()
	target := &url.URL{Scheme: "http", Host: strings.TrimPrefix(host, "tcp://")}
	seen := &engineWrites{}
	proxy := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) },
		ModifyResponse: func(res *http.Response) error {
			seen.mu.Lock()
			defer seen.mu.Unlock()
			if !seen.hooked && strings.HasSuffix(res.Request.URL.Path, "/containers/json") {
				seen.hooked, seen.hookErr = true, run()
			}
			if res.Request.Method == http.MethodDelete {
				seen.deletes = append(seen.deletes, res.Request.URL.Path+" "+strconv.Itoa(res.StatusCode))
				if res.StatusCode == http.StatusConflict {
					seen.refused++
				}
			}
			return nil
		},
	})
	t.Cleanup(proxy.Close)
	return dockertest.TCPTransportFor(strings.Replace(proxy.URL, "http://", "tcp://", 1)), seen
}

// sleeper creates a container from image that stays up until it is stopped, and stops at once.
func sleeper(t *testing.T, ctx context.Context, raw *client.Client, name, image string) string {
	t.Helper()
	res, err := raw.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: name, Config: &container.Config{Image: image, Cmd: []string{"sleep", "3600"}, StopSignal: "SIGKILL"},
	})
	if err != nil {
		t.Fatalf("create %s from %s: %v", name, image, err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = raw.ContainerRemove(c, res.ID, client.ContainerRemoveOptions{Force: true})
	})
	return res.ID
}

// wantRunning fails the test unless the engine says the container is up.
func wantRunning(t *testing.T, ctx context.Context, raw *client.Client, id, when string) {
	t.Helper()
	res, err := raw.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("%s the container cannot be read: %v", when, err)
	}
	if res.Container.State == nil || !res.Container.State.Running {
		t.Fatalf("%s the container is not running: %+v", when, res.Container.State)
	}
}

// removeImages takes the names and then the image off an engine that a test leaves behind.
func removeImages(t *testing.T, raw *client.Client, refs ...string) {
	t.Helper()
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, ref := range refs {
			_, _ = raw.ImageRemove(c, ref, client.ImageRemoveOptions{})
		}
	})
}

// TestImageRemoveRacesAStart: a container made from an image after TierPlan read the image keeps it and
// itself (D-28). It is run for an image with one name, with two names in two repositories and with none,
// and for where the container can get in: started before TierPlan's write looks for users again, where
// TierPlan itself writes nothing; made and started after that look, where only the engine can refuse;
// and made after that look but not started until the delete has been answered, which only a delete
// without force leaves whole. With two names an engine may take one off before it refuses the last;
// which it takes is recorded. The image stays, a name stays with it, and the container runs and can be
// started again.
func TestImageRemoveRacesAStart(t *testing.T) {
	node, cli, raw := raceNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)

	n := 0
	for _, tc := range []struct {
		name  string
		repos []string
	}{
		{name: "one name", repos: []string{"one"}},
		{name: "two names", repos: []string{"one", "two"}},
		{name: "no name"},
	} {
		for _, order := range []struct {
			name string
			// afterLook makes the container after TierPlan's write looked for users; late starts it
			// only once the write is over.
			afterLook, late bool
		}{
			{name: "started before the write"},
			{name: "started after the write looked for users", afterLook: true},
			{name: "made after that look and started after the delete", afterLook: true, late: true},
		} {
			n++
			mark := suffix + "-" + strconv.Itoa(n)
			t.Run(tc.name+", "+order.name, func(t *testing.T) {
				var refs []string
				for _, r := range tc.repos {
					refs = append(refs, "tp-race-"+r+"-"+mark+"/app:1")
				}
				first := ""
				if len(refs) > 0 {
					first = refs[0]
				}
				id := ownImage(t, ctx, raw, "race "+mark, first)
				for _, ref := range refs[min(1, len(refs)):] {
					tagImage(t, ctx, raw, first, ref)
				}
				removeImages(t, raw, append(slices.Clone(refs), id)...)
				read := namesOf(detailOf(t, ctx, cli, id))
				from := id
				if first != "" {
					from = first
				}

				var ctr string
				start := func() error {
					_, err := raw.ContainerStart(ctx, ctr, client.ContainerStartOptions{})
					return err
				}
				remover, seen := cli, (*engineWrites)(nil)
				if order.afterLook {
					// The container does not exist yet when the write looks for users: it is made as that
					// answer is on its way back.
					tr, writes := afterContainerList(t, node.Host(), func() error {
						res, err := raw.ContainerCreate(ctx, client.ContainerCreateOptions{
							Name: "tp-racer-" + mark, Config: &container.Config{Image: from, Cmd: []string{"sleep", "3600"}, StopSignal: "SIGKILL"},
						})
						if err != nil {
							return err
						}
						ctr = res.ID
						if order.late {
							return nil
						}
						return start()
					})
					hooked, err := dockerx.New(tr)
					if err != nil {
						t.Fatalf("dockerx.New: %v", err)
					}
					t.Cleanup(func() { _ = hooked.Close() })
					remover, seen = hooked, writes
					t.Cleanup(func() {
						c, cancel := context.WithTimeout(context.Background(), time.Minute)
						defer cancel()
						_, _ = raw.ContainerRemove(c, "tp-racer-"+mark, client.ContainerRemoveOptions{Force: true})
					})
				} else {
					ctr = sleeper(t, ctx, raw, "tp-racer-"+mark, from)
					if err := start(); err != nil {
						t.Fatalf("start: %v", err)
					}
				}

				res, err := remover.ImageRemoveNames(ctx, id, read)
				t.Logf("ImageRemoveNames(%v) = %+v, %v", read, res, err)
				if seen != nil {
					seen.mu.Lock()
					hooked, hookErr, deletes, refused := seen.hooked, seen.hookErr, slices.Clone(seen.deletes), seen.refused
					seen.mu.Unlock()
					t.Logf("the engine answered the deletes: %v", deletes)
					if !hooked || hookErr != nil {
						t.Fatalf("the container did not get in between: hooked %v, %v", hooked, hookErr)
					}
					// The write saw no user, so it is the engine that has to refuse.
					if refused == 0 {
						t.Errorf("the engine refused none of the deletes: %v", deletes)
					}
				} else if len(res.Untagged) != 0 {
					t.Errorf("a name was taken off an image a container already used: %v", res.Untagged)
				}
				if res.Gone || (!dockerx.IsConflict(err) && (err != nil || len(res.Left) == 0)) {
					t.Errorf("ImageRemoveNames = %+v, %v, want a conflict or the last name left", res, err)
				}

				d, _, derr := cli.ImageDetail(ctx, id)
				if derr != nil || d.ID != id {
					t.Fatalf("the image is gone from under a running container: %v", derr)
				}
				if len(refs) > 0 && len(namesOf(d)) == 0 {
					t.Errorf("the image has no name left, though a container uses it")
				}
				t.Logf("the image keeps %v", namesOf(d))
				if order.late {
					if err := start(); err != nil {
						t.Fatalf("the container cannot be started after the delete: %v", err)
					}
				}
				wantRunning(t, ctx, raw, ctr, "after the delete")
				if _, err := raw.ContainerStop(ctx, ctr, client.ContainerStopOptions{}); err != nil {
					t.Fatalf("stop: %v", err)
				}
				if err := start(); err != nil {
					t.Fatalf("the container cannot be started again: %v", err)
				}
				wantRunning(t, ctx, raw, ctr, "after a start")
			})
		}
	}
}

// TestContainerRemoveRacesAStart: a container read as not running and started before TierPlan's remove
// is refused by the engine, because TierPlan sends no force, and it still runs (D-19, D-28).
func TestContainerRemoveRacesAStart(t *testing.T) {
	_, cli, raw := raceNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)

	for i, tc := range []struct {
		name string
		opts dockerx.RemoveOptions
	}{
		{name: "volumes kept"},
		{name: "anonymous volumes too", opts: dockerx.RemoveOptions{Volumes: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := sleeper(t, ctx, raw, "tp-ctrrace-"+suffix+"-"+strconv.Itoa(i), dockertest.ServiceTestImage)
			own, err := cli.ContainerOwnership(ctx, id)
			if err != nil || own.Running {
				t.Fatalf("ContainerOwnership = running %v, %v, want a container that is not running", own.Running, err)
			}
			if _, err := raw.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
				t.Fatalf("start: %v", err)
			}
			err = cli.ContainerRemove(ctx, id, tc.opts)
			t.Logf("ContainerRemove = %v", err)
			if !dockerx.IsConflict(err) {
				t.Errorf("ContainerRemove of a container that started = %v, want a conflict", err)
			}
			wantRunning(t, ctx, raw, id, "after the remove")
		})
	}
}

// TestImageRemoveKeepsANamedParent settles assumption A1 of the research: an image deleted with its
// untagged parents (which TierPlan asks of the engine) never takes a parent that has a digest name.
// The parent is pulled by its digest only and the child is committed from it, once with a name, which
// TierPlan removes by its names, and once with none, which TierPlan deletes by ID. What an engine does
// with a parent that has no name at all is recorded beside it, so that the log shows whether this
// engine prunes parents.
func TestImageRemoveKeepsANamedParent(t *testing.T) {
	node, cli, raw := raceNode(t)
	registry := dockertest.StartRegistry(t, node, dockertest.RegistryOptions{})
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)

	sh := func(t *testing.T, line string) string {
		t.Helper()
		out, err := node.Sh(testsupport.Context(t), line)
		if err != nil {
			t.Fatalf("%s: %v\n%s", line, err, out)
		}
		return strings.TrimSpace(out)
	}
	// childOf commits an image from a container of from.
	childOf := func(t *testing.T, ctx context.Context, from, ref, mark string) string {
		t.Helper()
		seed, err := raw.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config: &container.Config{Image: from, Cmd: []string{"true"}},
		})
		if err != nil {
			t.Fatalf("create from %s: %v", from, err)
		}
		built, err := raw.ContainerCommit(ctx, seed.ID, client.ContainerCommitOptions{Reference: ref, Comment: "tierplan child " + mark})
		if err != nil {
			t.Fatalf("commit a child of %s: %v", from, err)
		}
		if _, err := raw.ContainerRemove(ctx, seed.ID, client.ContainerRemoveOptions{}); err != nil {
			t.Fatalf("remove the seed container: %v", err)
		}
		return built.ID
	}
	// removeChild removes the child the way a bulk delete of unused images does.
	removeChild := func(t *testing.T, ctx context.Context, id string) {
		t.Helper()
		// The client's types no longer carry the parent, so it is read from the engine's own answer.
		var body bytes.Buffer
		if _, err := raw.ImageInspect(ctx, id, client.ImageInspectWithRawResponse(&body)); err != nil {
			t.Fatalf("inspect the child: %v", err)
		}
		var in struct{ Parent string }
		if err := json.Unmarshal(body.Bytes(), &in); err != nil {
			t.Fatalf("decode the child: %v", err)
		}
		names := namesOf(detailOf(t, ctx, cli, id))
		t.Logf("the child %s has parent %q and names %v", id, in.Parent, names)
		res, err := cli.ImageRemoveNames(ctx, id, names)
		t.Logf("ImageRemoveNames(%v) = %+v, %v", names, res, err)
		if err != nil || !res.Gone {
			t.Fatalf("ImageRemoveNames of the child = %+v, %v, want it gone", res, err)
		}
		wantNoImage(t, ctx, cli, id)
	}

	for _, tc := range []struct {
		name  string
		named bool
	}{
		{name: "a child with a name", named: true},
		{name: "a child with no name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mark := suffix + "-" + strconv.FormatBool(tc.named)
			pushed := registry + "/parent-" + mark + ":1"
			ownImage(t, testsupport.Context(t), raw, "parent "+mark, pushed)
			sh(t, "docker push -q "+pushed)
			digestRef := sh(t, "docker inspect -f '{{index .RepoDigests 0}}' "+pushed)
			sh(t, "docker rmi "+pushed)
			sh(t, "docker pull -q "+digestRef)
			ctx := testsupport.Context(t)
			parent := detailOf(t, ctx, cli, digestRef)
			t.Logf("the parent %s has tags %q digests %q", parent.ID, parent.RepoTags, parent.RepoDigests)

			ref := ""
			if tc.named {
				ref = "tp-named-child-" + mark + ":1"
			}
			child := childOf(t, ctx, digestRef, ref, mark)
			removeImages(t, raw, child, digestRef)
			removeChild(t, ctx, child)

			d, _, err := cli.ImageDetail(ctx, parent.ID)
			if err != nil || !slices.Contains(namesOf(d), digestRef) {
				t.Fatalf("the parent did not survive its child: names %v, %v, want %s", namesOf(d), err, digestRef)
			}
		})
	}

	t.Run("a parent with no name", func(t *testing.T) {
		ctx := testsupport.Context(t)
		parent := ownImage(t, ctx, raw, "bare parent "+suffix, "")
		child := childOf(t, ctx, parent, "tp-bare-child-"+suffix+":1", suffix)
		removeImages(t, raw, child, parent)
		removeChild(t, ctx, child)
		_, _, err := cli.ImageDetail(ctx, parent)
		if err != nil && !dockerx.IsNotFound(err) {
			t.Fatalf("ImageDetail(%s): %v", parent, err)
		}
		t.Logf("a parent with no name went with its child: %v", dockerx.IsNotFound(err))
	})
}
