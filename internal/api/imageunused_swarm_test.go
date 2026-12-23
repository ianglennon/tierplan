// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Bulk delete of unused images on a swarm (plan 48-08): what a service names, now or before its last
// update, is kept on every node, and nothing is removed while nobody can say what the services name.

// unusedSwarm is removeSwarm with every image tagged two hours ago, and each node's configuration by
// hostname. change may alter a node's before it takes effect.
func unusedSwarm(t *testing.T, change func(host string, cfg *dockertest.FakeConfig)) (*swarmFix, map[string]dockertest.FakeConfig) {
	t.Helper()
	s, cfgs := removeSwarmCfgs(t)
	for host, a := range map[string]*agentConn{"mgr-1": s.m1, "mgr-2": s.m2, "wrk-1": s.w} {
		cfg := cfgs[host]
		cfg.Images = slices.Clone(cfg.Images)
		for i := range cfg.Images {
			cfg.Images[i].LastTagTime = s.clk.now().Add(-2 * time.Hour)
		}
		if change != nil {
			change(host, &cfg)
		}
		cfgs[host] = cfg
		a.fake.Reconfigure(cfg)
	}
	return s, cfgs
}

// onEveryNode is one target for the image on each of the three nodes.
func (s *swarmFix) onEveryNode(imageID string) [][2]string {
	return [][2]string{{s.m1.id, imageID}, {s.m2.id, imageID}, {s.w.id, imageID}}
}

// deleteUnused asks for a delete of scope unused of the targets, each a node ID and an image ID.
func (s *swarmFix) deleteUnused(t *testing.T, targets ...[2]string) []heldResult {
	t.Helper()
	body := strings.Replace(removeImagesJSON(targets...), "{", `{"scope":"unused",`, 1)
	rec := s.req(t, http.MethodPost, "/api/env/"+s.env.ID+"/images/remove", body)
	if rec.code != http.StatusOK {
		t.Fatalf("remove: %d %s", rec.code, rec.body)
	}
	got := heldResults(t, rec.body)
	if len(got) != len(targets) {
		t.Fatalf("results = %+v, want %d", got, len(targets))
	}
	return got
}

// noImageWrites fails the test when a delete reached any engine.
func (s *swarmFix) noImageWrites(t *testing.T) {
	t.Helper()
	if d := s.imageDeletesOn(); len(d["m1"])+len(d["m2"])+len(d["w"]) != 0 {
		t.Fatalf("a delete reached an engine: %v", d)
	}
}

// disconnect takes an agent away and waits until the server has seen it go.
func (s *swarmFix) disconnect(t *testing.T, a *agentConn) {
	t.Helper()
	s.srv.Hub.Kick(a.id, tunnel.DisconnectClosed)
	if _, err := s.srv.Hub.AwaitSession(testsupport.Context(t), a.id, func(sess *tunnel.Session) bool { return sess == nil }); err != nil {
		t.Fatalf("the session never went: %v", err)
	}
}

func TestUnusedDeleteOnASwarmKeepsWhatAServiceNames(t *testing.T) {
	t.Parallel()
	s, _ := unusedSwarm(t, func(host string, cfg *dockertest.FakeConfig) {
		if !strings.HasPrefix(host, "mgr-") {
			return
		}
		// Updated from app:1 to app:9, and scaled to zero: no task holds either image. The proxy
		// service, which names nginx:1.27, has no task either.
		cfg.ServiceRows = append(slices.Clone(cfg.ServiceRows), dockertest.FakeService{
			ID: "svc-rolled", Name: "rolled", Mode: "replicated", Image: "app:9",
			PreviousSpec: &swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: "app:1"}}},
		})
	})
	for _, tc := range []struct{ image, user string }{
		{rmSvc, "service:proxy"},
		{rmMulti, "previous_service:rolled"},
	} {
		for i, r := range s.deleteUnused(t, s.onEveryNode(tc.image)...) {
			if r.Result != "skipped" || r.Code != "image_in_use" || !slices.Equal(r.users(), []string{tc.user}) || r.UserCount != 1 {
				t.Errorf("%s on node %d = %+v, want skipped image_in_use by %s", tc.image, i, r, tc.user)
			}
		}
	}
	s.noImageWrites(t)
	if rows := s.imageAudits(t); len(rows) != 0 {
		t.Fatalf("audit rows = %+v, want none for skipped targets", rows)
	}
	// What no service names goes, from every node.
	for i, r := range s.deleteUnused(t, s.onEveryNode(rmFree)...) {
		if r.Result != "done" {
			t.Errorf("the free image on node %d = %+v, want done", i, r)
		}
	}
}

func TestUnusedDeleteOnASwarmWithNoManagerAnswering(t *testing.T) {
	t.Parallel()
	s, cfgs := unusedSwarm(t, nil)
	for host, a := range map[string]*agentConn{"mgr-1": s.m1, "mgr-2": s.m2} {
		cfg := cfgs[host]
		cfg.QuorumLost = true
		a.fake.Reconfigure(cfg)
	}
	targets := append(s.onEveryNode(rmFree), [2]string{s.w.id, rmSvc})
	for i, r := range s.deleteUnused(t, targets...) {
		if r.Result != "skipped" || r.Code != "cannot_tell" || r.Source != "services" || len(r.Users) != 0 {
			t.Errorf("target %d = %+v, want skipped cannot_tell from services", i, r)
		}
	}
	s.noImageWrites(t)
	if rows := s.imageAudits(t); len(rows) != 0 {
		t.Fatalf("audit rows = %+v, want none for skipped targets", rows)
	}
}

// A node that left the swarm answers as a single host. With no manager connected it is all there is to
// ask, and the environment is still a swarm whose services nobody can name.
func TestUnusedDeleteOnASwarmWhoseEngineSaysItLeft(t *testing.T) {
	t.Parallel()
	s := newSwarmFixWith(t, func(host string, cfg *dockertest.FakeConfig) {
		cfg.Images = []dockertest.FakeImage{{ID: rmFree, RepoTags: []string{"busybox:1"}, Created: 30}}
		if host == "wrk-1" {
			cfg.SwarmState = "inactive"
		}
	})
	s.disconnect(t, s.m1)
	s.disconnect(t, s.m2)
	s.w.fake.Reconfigure(dockertest.FakeConfig{Hostname: "wrk-1", Images: []dockertest.FakeImage{
		{ID: rmFree, RepoTags: []string{"busybox:1"}, Created: 30, LastTagTime: s.clk.now().Add(-2 * time.Hour)},
	}})
	if r := s.deleteUnused(t, [2]string{s.w.id, rmFree})[0]; r.Result != "skipped" || r.Code != "cannot_tell" || r.Source != "services" {
		t.Fatalf("result = %+v, want skipped cannot_tell from services", r)
	}
	if w := imageWrites(s.w.fake); len(w) != 0 {
		t.Fatalf("writes = %v, want none", w)
	}
}

func TestUnusedDeleteOnASwarmKeepsWhatAStackNames(t *testing.T) {
	t.Parallel()
	s, _ := unusedSwarm(t, nil)
	_, _, err := stackops.Repo{Store: s.st, Vault: s.v}.CreateStack(testsupport.Context(t), s.env.ID, "shop", stacks.TargetSwarm, "ada",
		stacks.WorkingCopy{Files: []stacks.File{{Path: stacks.ComposeFile, Content: []byte("services:\n  web:\n    image: busybox:1\n")}}})
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range s.deleteUnused(t, s.onEveryNode(rmFree)...) {
		if r.Result != "skipped" || r.Code != "named_by_stack" || !slices.Equal(r.users(), []string{"stack:shop"}) {
			t.Errorf("node %d = %+v, want skipped named_by_stack by shop", i, r)
		}
	}
	s.noImageWrites(t)
}

// The services and the stacks are read once for a request, whatever the number of its targets.
func TestUnusedDeleteReadsOncePerRequest(t *testing.T) {
	t.Parallel()
	const targets = 25
	id := func(i int) string { return fmt.Sprintf("sha256:%064x", 0x1000+i) }
	var names []string
	s, cfgs := unusedSwarm(t, func(_ string, cfg *dockertest.FakeConfig) {
		for i := range targets + 1 {
			cfg.Images = append(cfg.Images, dockertest.FakeImage{
				ID: id(i), RepoTags: []string{fmt.Sprintf("many:%d", i)}, Created: 10,
				LastTagTime: cfg.Images[0].LastTagTime,
			})
		}
	})
	compose := "services:\n"
	for i := range targets {
		names = append(names, id(i))
		compose += fmt.Sprintf("  s%d:\n    image: many:%d\n", i, i)
	}
	serviceReads := func() int {
		n := 0
		for _, a := range []*agentConn{s.m1, s.m2} {
			for _, path := range a.fake.Requests() {
				if strings.Contains(path, "/services") {
					n++
				}
			}
		}
		return n
	}

	before := serviceReads()
	if r := s.deleteUnused(t, [2]string{s.w.id, id(targets)})[0]; r.Result != "done" {
		t.Fatalf("one target = %+v, want done", r)
	}
	one := serviceReads() - before

	// From the first write on there is a stack that names every other image. A request that read the
	// stacks again for a later target would keep that one.
	var once sync.Once
	cfg := cfgs["wrk-1"]
	cfg.OnWrite = func(string) {
		once.Do(func() { s.imageStack(t, s.env.ID, "late", compose) })
	}
	s.w.fake.Reconfigure(cfg)
	var all [][2]string
	for _, image := range names {
		all = append(all, [2]string{s.w.id, image})
	}
	before = serviceReads()
	for i, r := range s.deleteUnused(t, all...) {
		if r.Result != "done" {
			t.Fatalf("target %d = %+v, want done: the stacks were read before the first write", i, r)
		}
	}
	if many := serviceReads() - before; one == 0 || many != one {
		t.Fatalf("service reads: %d for one target and %d for %d, want the same number", one, many, targets)
	}
}

// A node whose connection is lost while the image is looked at was not heard from: the target fails as
// any call to it would, and is not judged as an image that could not be read.
func TestUnusedDeleteOnASwarmLosesANodeAtTheInspect(t *testing.T) {
	t.Parallel()
	s, cfgs := unusedSwarm(t, nil)
	cfg := cfgs["wrk-1"]
	var once sync.Once
	gone := make(chan struct{})
	cfg.FailRead = func(path string) string {
		if path != "/images/"+rmFree+"/json" {
			return ""
		}
		once.Do(func() {
			defer close(gone)
			// Gone before the answer can be sent.
			s.srv.Hub.Kick(s.w.id, tunnel.DisconnectClosed)
			if _, err := s.srv.Hub.AwaitSession(testsupport.Context(t), s.w.id, func(sess *tunnel.Session) bool { return sess == nil }); err != nil {
				t.Errorf("the session never went: %v", err)
			}
		})
		return "not delivered"
	}
	s.w.fake.Reconfigure(cfg)
	r := s.deleteUnused(t, [2]string{s.w.id, rmFree})[0]
	// The request fails as soon as the connection is cut, which can be before the hub has removed the session: the hook is
	// still waiting for that then, on this test's context, so the test must not end first.
	testsupport.Await(t, "the session to go", gone)
	if r.Result != "failed" || r.Code == "cannot_tell" {
		t.Fatalf("result = %+v, want a failed call", r)
	}
	if w := imageWrites(s.w.fake); len(w) != 0 {
		t.Fatalf("writes = %v, want none", w)
	}
}
