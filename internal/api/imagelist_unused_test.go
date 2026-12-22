// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Why each copy of the images list cannot be bulk-deleted (plan 48-09, CLEAN-02, D-04, D-05, D-11,
// D-13): the list says what a delete of scope unused would answer. Docker is a fake daemon behind the
// real monitor, snapshot cache, cluster reader and aggregator.

// blockedCopy is one node's copy of an image in the list.
type blockedCopy struct {
	NodeID     string `json:"nodeId"`
	Name       string `json:"name"`
	Containers int    `json:"containers"`
	Blocked    *struct {
		Code      string              `json:"code"`
		Users     []api.ImageUserBody `json:"users"`
		UserCount int                 `json:"userCount"`
		Source    string              `json:"source"`
		Until     string              `json:"until"`
	} `json:"blocked"`
}

type blockedList struct {
	Items []struct {
		ID    string        `json:"id"`
		Nodes []blockedCopy `json:"nodes"`
	} `json:"items"`
	NotReporting     []string `json:"notReporting"`
	ServicesUnread   bool     `json:"servicesUnread"`
	UnreadableStacks []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"unreadableStacks"`
}

func blockedListOf(t *testing.T, rec *envRec) blockedList {
	t.Helper()
	if rec.code != http.StatusOK {
		t.Fatalf("images: %d %s", rec.code, rec.body)
	}
	// Never null, so a client need not guard it.
	if !strings.Contains(string(rec.body), `"unreadableStacks":[`) {
		t.Fatalf("unreadableStacks is not a list: %s", rec.body)
	}
	return decode[blockedList](t, rec)
}

// verdict is what the list or the delete says of one copy, in one comparable line: "free" where nothing
// holds it.
func verdict(code string, users []api.ImageUserBody, userCount int, source, until string) string {
	var names []string
	for _, u := range users {
		names = append(names, u.Kind+":"+u.Name)
	}
	if code == "" {
		return "free"
	}
	return fmt.Sprintf("%s users=%v count=%d source=%q until=%q", code, names, userCount, source, until)
}

// of is the verdict of the list on the copy of the image on the node, which the list has to hold.
func (l blockedList) of(t *testing.T, nodeID, imageID string) string {
	t.Helper()
	for _, it := range l.Items {
		if it.ID != imageID {
			continue
		}
		for _, n := range it.Nodes {
			if n.NodeID != nodeID {
				continue
			}
			if b := n.Blocked; b != nil {
				return verdict(b.Code, b.Users, b.UserCount, b.Source, b.Until)
			}
			return "free"
		}
	}
	t.Fatalf("the list has no copy of %s on %s: %+v", imageID, nodeID, l.Items)
	return ""
}

func (r heldResult) verdict() string {
	return verdict(r.Code, r.Users, r.UserCount, r.Source, r.Until)
}

// scene is one state, built once, with both ways of asking about one copy of it.
type scene struct {
	nodeID, imageID string
	list            func(t *testing.T) blockedList
	remove          func(t *testing.T) heldResult
	writes          func() int
}

// host is a standalone host with one image, app:1 of unFree.
type host struct {
	// cfg changes the engine before the environment is made.
	cfg func(*dockertest.FakeConfig)
	// age is how long before the fixture's clock the image was tagged; zero is no tag time.
	age   time.Duration
	given func(t *testing.T, f *envFix, e envBody)
}

func (h host) build(t *testing.T) scene {
	t.Helper()
	cfg := oneImage("app:1")
	cfg.Images[0].RepoDigests = []string{unDigest}
	if h.cfg != nil {
		h.cfg(&cfg)
	}
	f, e := dashEnv(t, cfg)
	if h.age != 0 {
		f.fake.Reconfigure(tagged(f, cfg, h.age))
	}
	if h.given != nil {
		h.given(t, f, e)
	}
	post := f.imageDeleter(t, e, "ops", "operator")
	return scene{
		nodeID: e.ID, imageID: unFree,
		list: func(t *testing.T) blockedList { return blockedListOf(t, f.get(t, e, "images")) },
		remove: func(t *testing.T) heldResult {
			return heldResults(t, post("remove", removeUnusedJSON("", e.ID, unFree)).Body.Bytes())[0]
		},
		writes: func() int { return len(imageWrites(f.fake)) },
	}
}

// cluster is the swarm of two managers and a worker of unusedSwarm, asked about one node's copy.
type cluster struct {
	change func(host string, cfg *dockertest.FakeConfig)
	image  string
	// onWorker asks about the worker's copy rather than the first manager's.
	onWorker bool
	given    func(t *testing.T, s *swarmFix)
}

func (c cluster) build(t *testing.T) scene {
	t.Helper()
	s, _ := unusedSwarm(t, c.change)
	s.awaitNodesProbed(t)
	if c.given != nil {
		c.given(t, s)
	}
	node := s.m1.id
	if c.onWorker {
		node = s.w.id
	}
	return scene{
		nodeID: node, imageID: c.image,
		list: func(t *testing.T) blockedList { return blockedListOf(t, s.get(t, s.env.ID, "images")) },
		remove: func(t *testing.T) heldResult {
			return s.deleteUnused(t, [2]string{node, c.image})[0]
		},
		writes: func() int {
			n := 0
			for _, w := range s.imageDeletesOn() {
				n += len(w)
			}
			return n
		},
	}
}

// goodRevision takes a revision of the environment's one stack, pins it and marks it good.
func (f *authFixture) goodRevision(t *testing.T, envID string, pins map[string]string) {
	t.Helper()
	ctx := testsupport.Context(t)
	repo := stackops.Repo{Store: f.st, Vault: f.v}
	all, err := repo.Stacks(ctx, envID)
	if err != nil || len(all) != 1 {
		t.Fatalf("stacks = %v, %v", all, err)
	}
	rev, err := repo.NewRevision(ctx, all[0].ID, "ada", stackops.OriginDeploy)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SetPins(ctx, rev.ID, pins); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetOutcome(ctx, rev.ID, stackops.OutcomeGood, "", ""); err != nil {
		t.Fatal(err)
	}
}

// keepFromJanitor keeps the image as the Janitor page does.
func (f *authFixture) keepFromJanitor(t *testing.T, envID, nodeID, imageID string) {
	t.Helper()
	if _, err := f.st.Q.InsertJanitorKeep(testsupport.Context(t), sqlc.InsertJanitorKeepParams{
		EnvID: envID, Kind: "image", NodeID: nodeID, Ref: imageID, Name: "app:1", KeptBy: "id-admin", KeptAt: f.clk.now().UnixNano(),
	}); err != nil {
		t.Fatal(err)
	}
}

// inspectFails makes the engine answer 500 to the inspect of the image.
func inspectFails(imageID string) func(*dockertest.FakeConfig) {
	return func(c *dockertest.FakeConfig) {
		c.FailRead = func(path string) string {
			if strings.HasSuffix(path, imageID+"/json") {
				return "the inspect is down"
			}
			return ""
		}
	}
}

// withContainer gives the engine a stopped container made from the image.
func withContainer(imageID string) func(*dockertest.FakeConfig) {
	return func(c *dockertest.FakeConfig) {
		c.Containers = append(slices.Clone(c.Containers),
			dockertest.FakeContainer{ID: "c-held", Names: []string{"/holder"}, ImageID: imageID, State: "exited"})
	}
}

// The reason of the list and of the delete, for the same state, is the same one (D-11, D-13).
func TestListAndDeleteGiveTheSameReason(t *testing.T) {
	t.Parallel()
	const two = 2 * time.Hour
	// The grace's end for a time ten minutes before the fixture's clock.
	const inFiftyMinutes = `until="2026-01-01T00:50:00Z"`
	held := "image_in_use users=[container:holder] count=1 source=\"\" until=\"\""
	cannot := func(source string, users ...string) string {
		return fmt.Sprintf("cannot_tell users=%v count=%d source=%q until=\"\"", users, len(users), source)
	}
	noTime := func(*testing.T, *envFix, envBody) {}
	// Each source of D-05 that can go unread, one at a time. with adds a container on the copy, which
	// is then the reason whatever else could not be read.
	unread := []struct {
		name string
		make func(t *testing.T, with bool) scene
		want string
	}{
		{"no manager", func(t *testing.T, with bool) scene {
			return cluster{image: rmFree, onWorker: true, change: func(host string, cfg *dockertest.FakeConfig) {
				if with && host == "wrk-1" {
					withContainer(rmFree)(cfg)
				}
			}, given: func(t *testing.T, s *swarmFix) {
				s.disconnect(t, s.m1)
				s.disconnect(t, s.m2)
			}}.build(t)
		}, cannot("services")},
		{"a broken stack never deployed", func(t *testing.T, with bool) scene {
			h := host{age: two, given: func(t *testing.T, f *envFix, e envBody) { f.imageStack(t, e.ID, "shop", "services: [\n") }}
			if with {
				h.cfg = withContainer(unFree)
			}
			return h.build(t)
		}, cannot("stack", "stack:shop")},
		{"the stacks' read", func(t *testing.T, with bool) scene {
			h := host{age: two, given: func(t *testing.T, f *envFix, e envBody) { f.breakTable(t, "stacks") }}
			if with {
				h.cfg = withContainer(unFree)
			}
			return h.build(t)
		}, cannot("records")},
		{"the keep store", func(t *testing.T, with bool) scene {
			h := host{age: two, given: func(t *testing.T, f *envFix, e envBody) { f.breakTable(t, "janitor_keeps") }}
			if with {
				h.cfg = withContainer(unFree)
			}
			return h.build(t)
		}, cannot("records")},
		{"the first-seen store, with no tag time", func(t *testing.T, with bool) scene {
			h := host{given: func(t *testing.T, f *envFix, e envBody) { f.breakTable(t, "image_first_seen") }}
			if with {
				h.cfg = withContainer(unFree)
			}
			return h.build(t)
		}, cannot("records")},
		{"the inspect", func(t *testing.T, with bool) scene {
			h := host{age: two, cfg: func(c *dockertest.FakeConfig) {
				inspectFails(unFree)(c)
				if with {
					withContainer(unFree)(c)
				}
			}}
			return h.build(t)
		}, cannot("records")},
		{"the scan's export set", func(t *testing.T, with bool) scene {
			h := host{age: two, given: func(t *testing.T, f *envFix, e envBody) {
				f.imagesDeps = func(d *api.ImagesDeps) { d.Exporting = nil }
				f.h = f.build(t)
			}}
			if with {
				h.cfg = withContainer(unFree)
			}
			return h.build(t)
		}, cannot("records")},
	}

	rows := []struct {
		name  string
		scene func(t *testing.T) scene
		want  string
	}{
		{"a stopped container", func(t *testing.T) scene { return host{age: two, cfg: withContainer(unFree)}.build(t) }, held},
		{"an image being exported for a scan", func(t *testing.T) scene {
			return host{age: two, given: func(t *testing.T, f *envFix, e envBody) {
				f.exporting = exports{e.ID, e.ID, unFree}
				f.h = f.build(t)
			}}.build(t)
		}, `image_in_use users=[scan:] count=1 source="" until=""`},
		{"a service at zero replicas", func(t *testing.T) scene { return cluster{image: rmSvc}.build(t) },
			`image_in_use users=[service:proxy] count=1 source="" until=""`},
		{"a previous spec", func(t *testing.T) scene {
			return cluster{image: rmMulti, change: func(host string, cfg *dockertest.FakeConfig) {
				if strings.HasPrefix(host, "mgr-") {
					cfg.ServiceRows = append(slices.Clone(cfg.ServiceRows), dockertest.FakeService{
						ID: "svc-rolled", Name: "rolled", Mode: "replicated", Image: "app:9",
						PreviousSpec: &swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: "app:1"}}},
					})
				}
			}}.build(t)
		}, `image_in_use users=[previous_service:rolled] count=1 source="" until=""`},
		{"an image only a stack's draft names", func(t *testing.T) scene {
			return host{age: two, given: func(t *testing.T, f *envFix, e envBody) {
				f.imageStack(t, e.ID, "shop", "services:\n  web:\n    image: app:1\n")
			}}.build(t)
		}, `named_by_stack users=[stack:shop] count=1 source="" until=""`},
		{"an image only its good revision's pinned digest names", func(t *testing.T) scene {
			return host{age: two, given: func(t *testing.T, f *envFix, e envBody) {
				f.imageStack(t, e.ID, "shop", "services:\n  web:\n    image: other:9\n")
				f.goodRevision(t, e.ID, map[string]string{"shop_web": unDigest})
			}}.build(t)
		}, `named_by_stack users=[stack:shop] count=1 source="" until=""`},
		{"the keep label", func(t *testing.T) scene {
			return host{age: two, cfg: func(c *dockertest.FakeConfig) { c.Images[0].Labels = map[string]string{stacks.LabelKeep: "true"} }}.build(t)
		}, `kept users=[] count=0 source="label" until=""`},
		{"a keep from the Janitor page", func(t *testing.T) scene {
			return host{age: two, given: func(t *testing.T, f *envFix, e envBody) { f.keepFromJanitor(t, e.ID, e.ID, unFree) }}.build(t)
		}, `kept users=[] count=0 source="janitor" until=""`},
		{"the keep label with an unreadable keep store", func(t *testing.T) scene {
			return host{age: two,
				cfg:   func(c *dockertest.FakeConfig) { c.Images[0].Labels = map[string]string{stacks.LabelKeep: "true"} },
				given: func(t *testing.T, f *envFix, e envBody) { f.breakTable(t, "janitor_keeps") },
			}.build(t)
		}, `kept users=[] count=0 source="label" until=""`},
		{"a tag time of 10 minutes", func(t *testing.T) scene { return host{age: 10 * time.Minute, given: noTime}.build(t) },
			`recently_pulled users=[] count=0 source="" ` + inFiftyMinutes},
		{"first seen 10 minutes ago, with no tag time", func(t *testing.T) scene {
			return host{given: func(t *testing.T, f *envFix, e envBody) { f.firstSeen(t, e.ID, e.ID, unFree, 10*time.Minute) }}.build(t)
		}, `recently_pulled users=[] count=0 source="" ` + inFiftyMinutes},
		{"a copy nothing holds", func(t *testing.T) scene { return host{age: two}.build(t) }, "free"},
	}
	for _, u := range unread {
		rows = append(rows, struct {
			name  string
			scene func(t *testing.T) scene
			want  string
		}{"unread: " + u.name, func(t *testing.T) scene { return u.make(t, false) }, u.want})
		rows = append(rows, struct {
			name  string
			scene func(t *testing.T) scene
			want  string
		}{"unread: " + u.name + ", with a container", func(t *testing.T) scene { return u.make(t, true) }, held})
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			sc := row.scene(t)
			listed := sc.list(t).of(t, sc.nodeID, sc.imageID)
			if listed != row.want {
				t.Errorf("list   = %s\nwant     %s", listed, row.want)
			}
			r := sc.remove(t)
			if row.want == "free" {
				if r.Result != "done" || sc.writes() == 0 {
					t.Fatalf("delete = %+v with %d writes, want the image removed", r, sc.writes())
				}
				return
			}
			if r.Result != "skipped" || r.verdict() != listed {
				t.Errorf("delete = %s %s\nlist     %s", r.Result, r.verdict(), listed)
			}
			if n := sc.writes(); n != 0 {
				t.Errorf("writes = %d, want none", n)
			}
		})
	}
}

func TestListLeavesOutANodeWhoseContainersCannotBeListed(t *testing.T) {
	t.Parallel()
	s, cfgs := unusedSwarm(t, nil)
	s.awaitNodesProbed(t)
	broken := cfgs["wrk-1"]
	broken.FailRead = func(path string) string {
		if path == "/containers/json" {
			return "the list is down"
		}
		return ""
	}
	s.w.fake.Reconfigure(broken)

	got := blockedListOf(t, s.get(t, s.env.ID, "images"))
	if !slices.Equal(got.NotReporting, []string{"wrk-1"}) {
		t.Fatalf("notReporting = %v, want wrk-1", got.NotReporting)
	}
	for _, it := range got.Items {
		for _, n := range it.Nodes {
			if n.NodeID == s.w.id {
				t.Fatalf("the list has a copy of %s on the node whose containers are unread", it.ID)
			}
		}
	}
	if r := s.deleteUnused(t, [2]string{s.w.id, rmFree})[0]; r.Result == "done" {
		t.Fatalf("delete = %+v, want anything but done", r)
	}
	if w := imageWrites(s.w.fake); len(w) != 0 {
		t.Fatalf("writes = %v, want none", w)
	}
}

// Only the node that holds what holds it is blocked.
func TestImageListBlocksOnlyTheCopyAContainerHolds(t *testing.T) {
	t.Parallel()
	s, _ := unusedSwarm(t, nil)
	s.awaitNodesProbed(t)
	got := blockedListOf(t, s.get(t, s.env.ID, "images"))
	want := `image_in_use users=[container:old-cache] count=1 source="" until=""`
	if v := got.of(t, s.m1.id, rmUsed); v != want {
		t.Errorf("mgr-1 = %s, want %s", v, want)
	}
	for _, node := range []string{s.m2.id, s.w.id} {
		if v := got.of(t, node, rmUsed); v != "free" {
			t.Errorf("node %s = %s, want free", node, v)
		}
	}
	if got.ServicesUnread || len(got.UnreadableStacks) != 0 {
		t.Errorf("servicesUnread %v, unreadableStacks %v, want neither", got.ServicesUnread, got.UnreadableStacks)
	}
}

// everyCopy fails the test unless the list holds copies and each has the verdict.
func everyCopy(t *testing.T, l blockedList, want string) {
	t.Helper()
	n := 0
	for _, it := range l.Items {
		for _, c := range it.Nodes {
			n++
			if v := l.of(t, c.NodeID, it.ID); v != want && !strings.HasPrefix(v, "image_in_use") {
				t.Errorf("%s on %s = %s, want %s", it.ID, c.Name, v, want)
			}
		}
	}
	if n == 0 {
		t.Fatal("the list holds no copy")
	}
}

func TestImageListOnASwarmThatCannotReadItsServices(t *testing.T) {
	t.Parallel()
	const want = `cannot_tell users=[] count=0 source="services" until=""`
	t.Run("never read", func(t *testing.T) {
		t.Parallel()
		s, _ := unusedSwarm(t, nil)
		s.awaitNodesProbed(t)
		s.disconnect(t, s.m1)
		s.disconnect(t, s.m2)
		got := blockedListOf(t, s.get(t, s.env.ID, "images"))
		if !got.ServicesUnread {
			t.Error("servicesUnread = false, want true")
		}
		everyCopy(t, got, want)
	})
	t.Run("without a quorum", func(t *testing.T) {
		t.Parallel()
		s, cfgs := unusedSwarm(t, nil)
		s.awaitNodesProbed(t)
		for host, a := range map[string]*agentConn{"mgr-1": s.m1, "mgr-2": s.m2} {
			cfg := cfgs[host]
			cfg.QuorumLost = true
			a.fake.Reconfigure(cfg)
		}
		got := blockedListOf(t, s.get(t, s.env.ID, "images"))
		if !got.ServicesUnread {
			t.Error("servicesUnread = false, want true")
		}
		everyCopy(t, got, want)
	})
	// What an earlier read knew says nothing about what the services name now, and a delete, which reads
	// them live, would say so. The managers stay connected: only their services can no longer be read.
	t.Run("read before, and no more", func(t *testing.T) {
		t.Parallel()
		s, cfgs := unusedSwarm(t, nil)
		s.awaitNodesProbed(t)
		first := blockedListOf(t, s.get(t, s.env.ID, "images"))
		if v := first.of(t, s.w.id, rmFree); v != "free" || first.ServicesUnread {
			t.Fatalf("while a manager answers: %s, servicesUnread %v", v, first.ServicesUnread)
		}
		for host, a := range map[string]*agentConn{"mgr-1": s.m1, "mgr-2": s.m2} {
			cfg := cfgs[host]
			cfg.FailRead = func(path string) string {
				if path == "/services" {
					return "the services are down"
				}
				return ""
			}
			a.fake.Reconfigure(cfg)
		}
		s.tclk.Advance(10 * time.Second)
		// The read that fails, then a list inside the time that failure is served from.
		for _, when := range []string{"as the read fails", "after it failed"} {
			got := blockedListOf(t, s.get(t, s.env.ID, "images"))
			if !got.ServicesUnread {
				t.Errorf("%s: servicesUnread = false, want true", when)
			}
			everyCopy(t, got, want)
		}
		if r := s.deleteUnused(t, [2]string{s.w.id, rmFree})[0]; r.verdict() != want {
			t.Errorf("delete = %s, want %s", r.verdict(), want)
		}
	})
	// The reader of a real server notices on its own, between two pages: here in the same instant as the
	// read that worked, so only the lost quorum says the specs are old.
	t.Run("the quorum is lost after a read", func(t *testing.T) {
		t.Parallel()
		s, cfgs := unusedSwarm(t, nil)
		s.awaitNodesProbed(t)
		if v := blockedListOf(t, s.get(t, s.env.ID, "images")).of(t, s.w.id, rmFree); v != "free" {
			t.Fatalf("with a quorum: %s", v)
		}
		for host, a := range map[string]*agentConn{"mgr-1": s.m1, "mgr-2": s.m2} {
			cfg := cfgs[host]
			cfg.QuorumLost = true
			a.fake.Reconfigure(cfg)
		}
		if err := s.clusters.Refresh(testsupport.Context(t), s.env.ID); err == nil {
			t.Fatal("the read without a quorum worked")
		}
		got := blockedListOf(t, s.get(t, s.env.ID, "images"))
		if !got.ServicesUnread {
			t.Error("servicesUnread = false, want true")
		}
		everyCopy(t, got, want)
	})
	// A server with no cluster reader cannot know what the services name.
	t.Run("no reader of its services", func(t *testing.T) {
		t.Parallel()
		cfg := oneImage("app:1")
		cfg.SwarmState, cfg.SwarmControl, cfg.Nodes = "active", true, 1
		f, e := unusedEnv(t, cfg)
		awaitOnline(t, f.mon, e.ID)
		got := blockedListOf(t, f.get(t, e, "images"))
		if !got.ServicesUnread {
			t.Error("servicesUnread = false, want true")
		}
		everyCopy(t, got, want)
	})
	t.Run("a standalone host", func(t *testing.T) {
		t.Parallel()
		f, e := unusedEnv(t, oneImage("app:1"))
		awaitOnline(t, f.mon, e.ID)
		rec := f.get(t, e, "images")
		if got := blockedListOf(t, rec); got.ServicesUnread || got.of(t, e.ID, unFree) != "free" {
			t.Errorf("a standalone host = %s", rec.body)
		}
		if strings.Contains(string(rec.body), "servicesUnread") {
			t.Errorf("servicesUnread is sent although false: %s", rec.body)
		}
	})
}

func TestImageListNamesAStackThatCannotBeRead(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, unusedEngine())
	f.imageStack(t, e.ID, "shop", "services: [\n")
	awaitOnline(t, f.mon, e.ID)
	got := blockedListOf(t, f.get(t, e, "images"))
	if len(got.UnreadableStacks) != 1 || got.UnreadableStacks[0].Name != "shop" || got.UnreadableStacks[0].ID == "" {
		t.Fatalf("unreadableStacks = %+v, want shop with its ID", got.UnreadableStacks)
	}
	// The copy a container holds is told so; every other one, that the stack cannot be read.
	everyCopy(t, got, `cannot_tell users=[stack:shop] count=1 source="stack" until=""`)
	if v := got.of(t, e.ID, unUsed); !strings.HasPrefix(v, "image_in_use") {
		t.Errorf("the used image = %s", v)
	}
}

func TestImageListCannotTellOnlyForTheImageWhoseInspectFails(t *testing.T) {
	t.Parallel()
	engine := unusedEngine()
	inspectFails(unDangA)(&engine)
	f, e := unusedEnv(t, engine)
	awaitOnline(t, f.mon, e.ID)
	got := blockedListOf(t, f.get(t, e, "images"))
	if v := got.of(t, e.ID, unDangA); v != `cannot_tell users=[] count=0 source="records" until=""` {
		t.Errorf("the image that cannot be inspected = %s", v)
	}
	for _, id := range []string{unFree, unDangB} {
		if v := got.of(t, e.ID, id); v != "free" {
			t.Errorf("%s = %s, want free", id, v)
		}
	}
}

// Opening the page starts the clocks of everything, whatever it is narrowed to, and a poll that finds
// nothing new writes nothing (D-04).
func TestImageListStampsEveryImageWhateverTheFilter(t *testing.T) {
	t.Parallel()
	for name, query := range map[string]string{"node": "images?node=wrk-1", "search": "images?q=nothing-like-this", "chip": "images?dangling=1"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// No tag time, so TierPlan's own clock is what the list goes by.
			s, cfgs := unusedSwarm(t, nil)
			for host, a := range map[string]*agentConn{"mgr-1": s.m1, "mgr-2": s.m2, "wrk-1": s.w} {
				cfg := cfgs[host]
				cfg.Images = slices.Clone(cfg.Images)
				for i := range cfg.Images {
					cfg.Images[i].LastTagTime = time.Time{}
				}
				a.fake.Reconfigure(cfg)
			}
			s.awaitNodesProbed(t)
			if rec := s.get(t, s.env.ID, query); rec.code != http.StatusOK {
				t.Fatalf("%s: %d %s", query, rec.code, rec.body)
			}
			times := func() map[janitor.SeenImage]time.Time {
				seen, err := janitor.FirstSeenStore{St: s.st}.List(testsupport.Context(t), s.env.ID)
				if err != nil {
					t.Fatal(err)
				}
				return seen
			}
			first := times()
			if len(first) != 15 {
				t.Fatalf("%d images are stamped, want 5 on each of 3 nodes: %v", len(first), first)
			}
			// Any write from here on fails, and the list would then say it cannot tell.
			for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
				if _, err := s.st.Write.ExecContext(testsupport.Context(t),
					"CREATE TRIGGER no_"+op+" BEFORE "+op+" ON image_first_seen BEGIN SELECT RAISE(ABORT, 'written'); END"); err != nil {
					t.Fatal(err)
				}
			}
			s.clk.t = s.clk.t.Add(time.Minute)
			got := blockedListOf(t, s.get(t, s.env.ID, "images"))
			if v := got.of(t, s.w.id, rmFree); !strings.HasPrefix(v, "recently_pulled") {
				t.Errorf("a second open = %s, want recently_pulled from the first one's time", v)
			}
			if second := times(); !maps.Equal(first, second) {
				t.Errorf("times moved: %v, then %v", first, second)
			}
		})
	}
}

// A time goes with the image on a node that was read, and stays on one that was not (D-04).
func TestImageListForgetsOnlyWhatANodeItReadNoLongerHas(t *testing.T) {
	t.Parallel()
	s, cfgs := unusedSwarm(t, nil)
	s.awaitNodesProbed(t)
	blockedListOf(t, s.get(t, s.env.ID, "images"))
	// Both lose busybox:1; only the first manager can still be read.
	drop := func(cfg dockertest.FakeConfig) dockertest.FakeConfig {
		cfg.Images = slices.DeleteFunc(slices.Clone(cfg.Images), func(i dockertest.FakeImage) bool { return i.ID == rmFree })
		return cfg
	}
	s.m1.fake.Reconfigure(drop(cfgs["mgr-1"]))
	worker := drop(cfgs["wrk-1"])
	worker.FailRead = func(path string) string {
		if path == "/containers/json" {
			return "the list is down"
		}
		return ""
	}
	s.w.fake.Reconfigure(worker)
	// Past the snapshot cache, so the nodes are read again.
	s.tclk.Advance(10 * time.Second)
	if got := blockedListOf(t, s.get(t, s.env.ID, "images")); !slices.Equal(got.NotReporting, []string{"wrk-1"}) {
		t.Fatalf("notReporting = %v, want wrk-1", got.NotReporting)
	}
	seen, err := janitor.FirstSeenStore{St: s.st}.List(testsupport.Context(t), s.env.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := seen[janitor.SeenImage{NodeID: s.m1.id, ImageID: rmFree}]; ok {
		t.Error("the image gone from a node that was read kept its time")
	}
	for _, node := range []string{s.m2.id, s.w.id} {
		if _, ok := seen[janitor.SeenImage{NodeID: node, ImageID: rmFree}]; !ok {
			t.Errorf("node %s lost the time of %s", node, rmFree)
		}
	}
}

// inspects counts the inspects the engine served for the image, or for every image when id is empty.
func inspects(f *dockertest.Fake, id string) int {
	n := 0
	for _, path := range f.Requests() {
		if strings.Contains(path, "/images/sha256:") && strings.HasSuffix(path, id+"/json") {
			n++
		}
	}
	return n
}

func TestImageListInspectsEachImageOnce(t *testing.T) {
	t.Parallel()
	const free = 100
	used := hexID("9")
	cfg := dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Images:     []dockertest.FakeImage{{ID: used, RepoTags: []string{"used:1"}, Created: 5}},
		Containers: []dockertest.FakeContainer{{ID: "c-1", Names: []string{"/holder"}, ImageID: used, State: "exited"}},
	}
	for i := range free {
		cfg.Images = append(cfg.Images, dockertest.FakeImage{ID: fmt.Sprintf("sha256:%064x", 0x2000+i), RepoTags: []string{fmt.Sprintf("many:%d", i)}, Created: 10})
	}
	f, e := unusedEnv(t, cfg)
	awaitOnline(t, f.mon, e.ID)

	got := blockedListOf(t, f.get(t, e, "images"))
	if n := inspects(f.fake, ""); n != free {
		t.Fatalf("%d inspects on the first open, want %d", n, free)
	}
	if n := inspects(f.fake, used); n != 0 {
		t.Errorf("an image a container uses was inspected %d times", n)
	}
	if v := got.of(t, e.ID, fmt.Sprintf("sha256:%064x", 0x2000)); v != "free" {
		t.Errorf("an image tagged two hours ago = %s, want free", v)
	}
	f.clk.t = f.clk.t.Add(4 * time.Minute)
	blockedListOf(t, f.get(t, e, "images"))
	if n := inspects(f.fake, ""); n != free {
		t.Fatalf("%d inspects after a second open inside the cache's time, want %d", n, free)
	}
	f.clk.t = f.clk.t.Add(time.Minute)
	blockedListOf(t, f.get(t, e, "images"))
	if n := inspects(f.fake, ""); n != 2*free {
		t.Fatalf("%d inspects once the cache's time is over, want %d", n, 2*free)
	}
}

// A retag changes the key an answer is cached under, so its time is read again.
func TestImageListReadsTheTagTimeAgainWhenTheNamesChange(t *testing.T) {
	t.Parallel()
	cfg := oneImage("app:1")
	f, e := unusedEnv(t, cfg)
	awaitOnline(t, f.mon, e.ID)
	if v := blockedListOf(t, f.get(t, e, "images")).of(t, e.ID, unFree); v != "free" {
		t.Fatalf("before the retag = %s", v)
	}
	retagged := tagged(f, oneImage("app:1", "app:2"), 0)
	f.fake.Reconfigure(retagged)
	// Past the snapshot cache, so the new names are listed.
	f.clk.t = f.clk.t.Add(time.Minute)
	if v := blockedListOf(t, f.get(t, e, "images")).of(t, e.ID, unFree); !strings.HasPrefix(v, "recently_pulled") {
		t.Errorf("after the retag = %s, want recently_pulled", v)
	}
}

func TestImageListCutsTheUsersAtFive(t *testing.T) {
	t.Parallel()
	cfg := oneImage("app:1")
	for i := range 7 {
		cfg.Containers = append(cfg.Containers, dockertest.FakeContainer{ID: fmt.Sprintf("c-%d", i), Names: []string{fmt.Sprintf("/c%d", i+1)}, ImageID: unFree, State: "exited"})
	}
	f, e := unusedEnv(t, cfg)
	awaitOnline(t, f.mon, e.ID)
	v := blockedListOf(t, f.get(t, e, "images")).of(t, e.ID, unFree)
	want := `image_in_use users=[container:c1 container:c2 container:c3 container:c4 container:c5] count=7 source="" until=""`
	if v != want {
		t.Errorf("list = %s\nwant   %s", v, want)
	}
}

// Without a store there are no keeps to read, and without a clock the wall clock judges: the list
// answers all the same, and says it cannot tell.
func TestImageListWithoutAStoreOrAClock(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, oneImage("app:1"))
	f.imagesDeps = func(d *api.ImagesDeps) { d.Store, d.Now = nil, nil }
	f.h = f.build(t)
	awaitOnline(t, f.mon, e.ID)
	if v := blockedListOf(t, f.get(t, e, "images")).of(t, e.ID, unFree); v != `cannot_tell users=[] count=0 source="records" until=""` {
		t.Errorf("list = %s", v)
	}
}

// The reference a stack names can hold the value of a variable: the list never sends it.
func TestImageListNeverShowsAStacksReference(t *testing.T) {
	t.Parallel()
	const secret = "hunter2-registry"
	f, e := unusedEnv(t, oneImage(secret+".test/app:1"))
	f.imageStack(t, e.ID, "shop", "services:\n  web:\n    image: ${REG}/app:1\n", stacks.Var{Name: "REG", Value: secret + ".test", Secret: true})
	awaitOnline(t, f.mon, e.ID)
	rec := f.get(t, e, "images")
	got := blockedListOf(t, rec)
	if v := got.of(t, e.ID, unFree); !strings.HasPrefix(v, "named_by_stack") {
		t.Fatalf("list = %s", v)
	}
	var doc struct {
		Items []struct {
			Nodes []struct {
				Blocked json.RawMessage `json:"blocked"`
			} `json:"nodes"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.body, &doc); err != nil {
		t.Fatal(err)
	}
	if block := string(doc.Items[0].Nodes[0].Blocked); strings.Contains(block, secret) || strings.Contains(f.logs.String(), secret) {
		t.Errorf("the reference reached the block or the log: %s", block)
	}
}
