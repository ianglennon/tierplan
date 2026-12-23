// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Bulk delete of unused images, scope unused (plans 48-01 and 48-08, CLEAN-02, D-04 to D-10). Docker is a fake
// daemon behind the real monitor, snapshot cache and aggregator; the router and policy are the real
// ones, and the grace is measured by the fixture's clock.

const unusedBulk = "0198f8d0-4c2a-7000-8000-000000000048"

var (
	// unFree is tagged and nothing uses it; unUsed is tagged and a stopped container was made from it.
	unFree = hexID("1")
	unUsed = hexID("2")
	// unDangA and unDangB have no name.
	unDangA = hexID("3")
	unDangB = hexID("4")
)

const unDigest = "app@sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

func unusedEngine() dockertest.FakeConfig {
	return dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Images: []dockertest.FakeImage{
			// The digest is listed beside the two tags: three names.
			{ID: unFree, RepoTags: []string{"app:1", "app:2"}, RepoDigests: []string{unDigest}, Created: 40},
			{ID: unUsed, RepoTags: []string{"redis:8"}, Created: 30},
			{ID: unDangA, Created: 20},
			{ID: unDangB, Created: 10},
		},
		Containers: []dockertest.FakeContainer{
			{ID: "c-old", Names: []string{"/old-cache"}, Image: "redis:8", ImageID: unUsed, State: "exited"},
		},
	}
}

// tagged gives every image of cfg the time age before the fixture's clock as its last tag time.
func tagged(f *envFix, cfg dockertest.FakeConfig, age time.Duration) dockertest.FakeConfig {
	cfg.Images = slices.Clone(cfg.Images)
	for i := range cfg.Images {
		cfg.Images[i].LastTagTime = f.clk.now().Add(-age)
	}
	return cfg
}

// unusedEnv is dashEnv over cfg with every image tagged two hours ago.
func unusedEnv(t *testing.T, cfg dockertest.FakeConfig) (*envFix, envBody) {
	t.Helper()
	f, e := dashEnv(t, cfg)
	f.fake.Reconfigure(tagged(f, cfg, 2*time.Hour))
	return f, e
}

func removeUnusedJSON(bulkID, nodeID string, imageIDs ...string) string {
	var ts []string
	for _, id := range imageIDs {
		ts = append(ts, fmt.Sprintf(`{"nodeId":%q,"imageId":%q}`, nodeID, id))
	}
	bulk := ""
	if bulkID != "" {
		bulk = fmt.Sprintf(`"bulkId":%q,`, bulkID)
	}
	return fmt.Sprintf(`{%s"scope":"unused","targets":[%s]}`, bulk, strings.Join(ts, ","))
}

func removedBody(t *testing.T, rec *httptest.ResponseRecorder, targets int) imagesRemoved {
	t.Helper()
	var got imagesRemoved
	if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != http.StatusOK || err != nil || len(got.Results) != targets {
		t.Fatalf("status = %d, body = %s (%v), want %d results", rec.Code, rec.Body, err, targets)
	}
	return got
}

// deletedNames are the names and IDs the engine was asked to delete, in order, without the query.
func deletedNames(f *dockertest.Fake) []string {
	var out []string
	for _, w := range imageWrites(f) {
		name, _, _ := strings.Cut(strings.TrimPrefix(w, "DELETE /images/"), "?")
		out = append(out, name)
	}
	return out
}

func forced(f *dockertest.Fake) bool {
	return slices.ContainsFunc(f.Writes(), func(w string) bool { return strings.Contains(w, "force") })
}

// exports is a scan service's set with one image being exported.
type exports struct{ env, node, image string }

func (x exports) Exporting(envID, nodeID, imageID string) bool {
	return x == exports{envID, nodeID, imageID}
}

func TestUnusedDeleteRemovesATaggedImageByItsNamesOnly(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, unusedEngine())
	post := f.imageDeleter(t, e, "ops", "operator")

	got := removedBody(t, post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree)), 1)
	if r := got.Results[0]; r.Result != "done" || r.Code != "" || got.BulkID != unusedBulk {
		t.Fatalf("result = %+v bulk %q, want done in the bulk sent", r, got.BulkID)
	}
	// The tags first, then the digest, and nothing by ID.
	if names, want := deletedNames(f.fake), []string{"app:1", "app:2", unDigest}; !slices.Equal(names, want) {
		t.Fatalf("deletes = %v, want %v", names, want)
	}
	if forced(f.fake) {
		t.Fatalf("force was sent: %v", f.fake.Writes())
	}
	rows := f.imageAudits(t)
	if len(rows) != 1 || rows[0].Action != audit.ActionImageRemoved || rows[0].Result != string(audit.ResultSuccess) ||
		rows[0].TargetID != unFree || rows[0].Details["bulk"] != unusedBulk || rows[0].Details["ref"] != "app:1" {
		t.Fatalf("audit rows = %+v, want one image.removed of the bulk", rows)
	}
}

// An image with no name is the only one deleted by its ID.
func TestUnusedDeleteRemovesAnImageWithNoNameByID(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, unusedEngine())
	post := f.imageDeleter(t, e, "ops", "operator")
	got := removedBody(t, post("remove", removeUnusedJSON("", e.ID, unDangA)), 1)
	if r := got.Results[0]; r.Result != "done" {
		t.Fatalf("result = %+v, want done", r)
	}
	if names := deletedNames(f.fake); !slices.Equal(names, []string{unDangA}) || forced(f.fake) {
		t.Fatalf("writes = %v, want one unforced delete by ID", f.fake.Writes())
	}
}

func TestUnusedDeleteSkipsWhatAGuardHolds(t *testing.T) {
	t.Parallel()
	// one is an engine with one tagged image; each case changes what holds it.
	one := func() dockertest.FakeConfig {
		return dockertest.FakeConfig{
			Hostname: "node-1", Version: "29.1.0",
			Images: []dockertest.FakeImage{{ID: unFree, RepoTags: []string{"app:1"}, Created: 40}},
		}
	}
	cases := []struct {
		name string
		// cfg changes the engine before the environment is made.
		cfg func(*dockertest.FakeConfig)
		// age is how long before the fixture's clock the image was tagged; zero is no tag time.
		age time.Duration
		// given sets the scene once the environment exists.
		given func(t *testing.T, f *envFix, e envBody)
		// code is empty for a target that is removed; detail is a part of its sentence.
		code, detail string
		// users, source and until are what the result says held it, users written kind:name.
		users         []string
		source, until string
	}{
		{name: "a stopped container", age: 2 * time.Hour, code: "image_in_use", detail: "Used by container old-cache. Remove the container first.", users: []string{"container:old-cache"},
			cfg: func(c *dockertest.FakeConfig) {
				c.Containers = []dockertest.FakeContainer{{ID: "c-old", Names: []string{"/old-cache"}, Image: "app:1", ImageID: unFree, State: "exited"}}
			}},
		{name: "a scan's export", age: 2 * time.Hour, code: "image_in_use", detail: "A vulnerability scan is reading it.", users: []string{"scan:"},
			given: func(t *testing.T, f *envFix, e envBody) {
				f.exporting = exports{e.ID, e.ID, unFree}
				f.h = f.build(t)
			}},
		{name: "an export on another node", age: 2 * time.Hour,
			given: func(t *testing.T, f *envFix, e envBody) {
				f.exporting = exports{e.ID, "another-node", unFree}
				f.h = f.build(t)
			}},
		{name: "a container list that fails inside the node call", age: 2 * time.Hour, code: "cannot_tell", detail: "couldn't read the containers on node-1", source: "containers",
			cfg: func(c *dockertest.FakeConfig) {
				// The list fails from the moment the image has been inspected, which is inside the call
				// that would remove it.
				var inspected atomic.Bool
				c.FailRead = func(path string) string {
					if strings.HasSuffix(path, unFree+"/json") {
						inspected.Store(true)
					}
					if path == "/containers/json" && inspected.Load() {
						return "the list is down"
					}
					return ""
				}
			}},
		{name: "the keep label", age: 2 * time.Hour, code: "kept", detail: "tierplan.keep", source: "label",
			cfg: func(c *dockertest.FakeConfig) { c.Images[0].Labels = map[string]string{"tierplan.keep": "true"} }},
		{name: "a keep of the Janitor page", age: 2 * time.Hour, code: "kept", detail: "Janitor page", source: "janitor",
			given: func(t *testing.T, f *envFix, e envBody) {
				if _, err := f.st.Q.InsertJanitorKeep(testsupport.Context(t), sqlc.InsertJanitorKeepParams{
					EnvID: e.ID, Kind: "image", NodeID: e.ID, Ref: unFree, Name: "app:1", KeptBy: "id-admin", KeptAt: f.clk.now().UnixNano(),
				}); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "tagged 59m59s ago", age: time.Hour - time.Second, code: "recently_pulled", detail: "Deletable after 2026-01-01T00:00:01Z.", until: "2026-01-01T00:00:01Z"},
		{name: "tagged exactly 1 hour ago", age: time.Hour},
		{name: "no tag time", code: "recently_pulled", detail: "TierPlan has only just seen it."},
		{name: "a stack that names it", age: 2 * time.Hour, code: "named_by_stack", detail: "Stack shop names it.", users: []string{"stack:shop"},
			given: func(t *testing.T, f *envFix, e envBody) {
				f.imageStack(t, e.ID, "shop", "services:\n  web:\n    image: app:1\n")
			}},
		{name: "a stack that names another image", age: 2 * time.Hour,
			given: func(t *testing.T, f *envFix, e envBody) {
				f.imageStack(t, e.ID, "shop", "services:\n  web:\n    image: nginx:1.27\n")
			}},
		{name: "a stack whose file is broken", age: 2 * time.Hour, code: "cannot_tell", detail: "the images of stack shop can't be worked out", source: "stack", users: []string{"stack:shop"},
			given: func(t *testing.T, f *envFix, e envBody) {
				f.imageStack(t, e.ID, "shop", "services: [\n")
			}},
		{name: "a list of stacks that fails", age: 2 * time.Hour, code: "cannot_tell", detail: "TierPlan couldn't check", source: "records",
			given: func(t *testing.T, f *envFix, e envBody) { f.breakTable(t, "stacks") }},
		{name: "stacks that are not wired", age: 2 * time.Hour, code: "cannot_tell", detail: "TierPlan couldn't check", source: "records",
			given: func(t *testing.T, f *envFix, e envBody) {
				f.imagesDeps = func(d *api.ImagesDeps) { d.StackImages = stackops.ImageFacts{} }
				f.h = f.build(t)
			}},
		{name: "a scan's export set that is not wired", age: 2 * time.Hour, code: "cannot_tell", detail: "TierPlan couldn't check", source: "records",
			given: func(t *testing.T, f *envFix, e envBody) {
				f.imagesDeps = func(d *api.ImagesDeps) { d.Exporting = nil }
				f.h = f.build(t)
			}},
		{name: "keeps that cannot be read", age: 2 * time.Hour, code: "cannot_tell", detail: "TierPlan couldn't check", source: "records",
			given: func(t *testing.T, f *envFix, e envBody) { f.breakTable(t, "janitor_keeps") }},
		{name: "no store", age: 2 * time.Hour, code: "cannot_tell", detail: "TierPlan couldn't check", source: "records",
			given: func(t *testing.T, f *envFix, e envBody) {
				f.imagesDeps = func(d *api.ImagesDeps) { d.Store = nil }
				f.h = f.build(t)
			}},
		{name: "first-seen times that cannot be read", code: "cannot_tell", detail: "TierPlan couldn't check", source: "records",
			given: func(t *testing.T, f *envFix, e envBody) { f.breakTable(t, "image_first_seen") }},
		// The engine's own time is enough where it has one.
		{name: "first-seen times that cannot be read, with a tag time", age: 2 * time.Hour,
			given: func(t *testing.T, f *envFix, e envBody) { f.breakTable(t, "image_first_seen") }},
		{name: "first seen 59 minutes ago", code: "recently_pulled", detail: "Deletable after 2026-01-01T00:01:00Z.", until: "2026-01-01T00:01:00Z",
			given: func(t *testing.T, f *envFix, e envBody) { f.firstSeen(t, e.ID, e.ID, unFree, 59*time.Minute) }},
		{name: "first seen exactly 60 minutes ago",
			given: func(t *testing.T, f *envFix, e envBody) { f.firstSeen(t, e.ID, e.ID, unFree, time.Hour) }},
		{name: "first seen on another node only", code: "recently_pulled", detail: "only just seen",
			given: func(t *testing.T, f *envFix, e envBody) { f.firstSeen(t, e.ID, "another-node", unFree, 2*time.Hour) }},
		{name: "a swarm with no reader of its services", age: 2 * time.Hour, code: "cannot_tell", detail: "no swarm manager has answered", source: "services",
			cfg: func(c *dockertest.FakeConfig) { c.SwarmState, c.SwarmControl, c.Nodes = "active", true, 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := one()
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			f, e := dashEnv(t, cfg)
			if tc.age != 0 {
				f.fake.Reconfigure(tagged(f, cfg, tc.age))
			}
			if tc.given != nil {
				tc.given(t, f, e)
			}
			post := f.imageDeleter(t, e, "ops", "operator")

			// One target and no bulk ID: the guards do not depend on how many are asked for.
			rec := post("remove", removeUnusedJSON("", e.ID, unFree))
			got := removedBody(t, rec, 1)
			r := got.Results[0]
			held := heldResults(t, rec.Body.Bytes())[0]
			if tc.code == "" {
				if r.Result != "done" || !slices.Equal(deletedNames(f.fake), []string{"app:1"}) {
					t.Fatalf("result = %+v, writes = %v, want it removed by its name", r, f.fake.Writes())
				}
				return
			}
			if r.Result != "skipped" || r.Code != tc.code || !strings.Contains(r.Detail, tc.detail) {
				t.Fatalf("result = %+v, want skipped %s with %q in its detail", r, tc.code, tc.detail)
			}
			if w := imageWrites(f.fake); len(w) != 0 {
				t.Fatalf("writes = %v, want none", w)
			}
			if rows := f.imageAudits(t); len(rows) != 0 {
				t.Fatalf("audit rows = %+v, want none for a skipped target", rows)
			}
			if users := held.users(); !slices.Equal(users, tc.users) || held.UserCount != len(tc.users) || held.Source != tc.source || held.Until != tc.until {
				t.Fatalf("result = %+v, want users %v, source %q and until %q", held, tc.users, tc.source, tc.until)
			}
			if tc.code != "recently_pulled" {
				return
			}
			// Asking again changes nothing: a delete starts no clock (D-04).
			again := heldResults(t, post("remove", removeUnusedJSON("", e.ID, unFree)).Body.Bytes())[0]
			if again.Code != held.Code || again.Until != held.Until || again.Detail != held.Detail {
				t.Fatalf("asked again = %+v, first %+v", again, held)
			}
		})
	}
}

// A name that appears between the check and the removal keeps the image, which is never then
// deleted by its ID.
func TestUnusedDeleteKeepsAnImageThatGainsAName(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, unusedEngine())
	cfg := tagged(f, unusedEngine(), 2*time.Hour)
	var once sync.Once
	cfg.OnWrite = func(string) {
		once.Do(func() {
			// From the first untag on, the engine reports a name nobody checked.
			late := cfg
			late.OnWrite = nil
			late.InspectImages = map[string]dockertest.FakeImage{unFree: {ID: unFree, RepoTags: []string{"late:1"}}}
			f.fake.Reconfigure(late)
		})
	}
	f.fake.Reconfigure(cfg)
	post := f.imageDeleter(t, e, "ops", "operator")

	rec := post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree))
	got := removedBody(t, rec, 1)
	if r := got.Results[0]; r.Result != "skipped" || r.Code != "name_added" {
		t.Fatalf("result = %+v, want skipped name_added", r)
	}
	if n := heldResults(t, rec.Body.Bytes())[0].NamesRemoved; n != 2 {
		t.Fatalf("namesRemoved = %d, want the two tags", n)
	}
	if names, want := deletedNames(f.fake), []string{"app:1", "app:2"}; !slices.Equal(names, want) {
		t.Fatalf("deletes = %v, want the two tags and nothing after the new name was seen", names)
	}
	rows := f.imageAudits(t)
	if len(rows) != 1 || rows[0].Action != audit.ActionImageUntagged || rows[0].Details["code"] != "name_added" {
		t.Fatalf("audit rows = %+v, want one image.untagged", rows)
	}
}

// An engine keeps an image another is built on once its names are gone. The answer says the names
// went and the image stayed, and the audit says untagged, not removed.
func TestUnusedDeleteOfAnImageTheEngineKeepsSaysTheNamesWent(t *testing.T) {
	t.Parallel()
	cfg := unusedEngine()
	cfg.Images = slices.Clone(cfg.Images)
	cfg.Images[0].KeepUnnamed = true
	f, e := unusedEnv(t, cfg)
	post := f.imageDeleter(t, e, "ops", "operator")

	rec := post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree))
	got := removedBody(t, rec, 1)
	if n := heldResults(t, rec.Body.Bytes())[0].NamesRemoved; n != 3 {
		t.Fatalf("namesRemoved = %d, want both tags and the digest", n)
	}
	r := got.Results[0]
	if r.Result != "failed" || r.Code != "action_failed" || r.Detail != "The names of app:1 were removed, but the engine kept the image, as it does when another image is built on it." {
		t.Fatalf("result = %+v", r)
	}
	rows := f.imageAudits(t)
	if len(rows) != 1 || rows[0].Action != audit.ActionImageUntagged || rows[0].Result != string(audit.ResultFailure) || rows[0].Details["code"] != "action_failed" {
		t.Fatalf("audit rows = %+v, want one failed image.untagged", rows)
	}
	for _, w := range imageWrites(f.fake) {
		if strings.Contains(w, unFree) {
			t.Errorf("the image was deleted by ID: %s", w)
		}
	}
}

// A name that moves to another image after the copy was judged is left there. When that leaves the
// judged image with no name it was not removed, and only what was taken off it is audited.
func TestUnusedDeleteLeavesANameThatMoved(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		tags   []string
		moved  string
		detail string
		writes []string
		rows   int
		// atFirstUntag moves the name as the first name is being taken off, not before it.
		atFirstUntag bool
	}{
		{
			name: "its only name", tags: []string{"app:1"}, moved: "app:1",
			detail: "app:1 moved to another image since it was checked, so it was left there. The image that had it was not removed and now has no name.",
		},
		{
			name: "its other name, as the first is taken off", tags: []string{"app:1", "app:2"}, moved: "app:2", atFirstUntag: true,
			detail: "app:2 moved to another image since it was checked, so it was left there. The image that had it was not removed and now has no name.",
			writes: []string{"app:1"}, rows: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := dockertest.FakeConfig{Hostname: "node-1", Version: "29.1.0", Images: []dockertest.FakeImage{
				{ID: unFree, RepoTags: tc.tags, Created: 40},
				{ID: unUsed, RepoTags: []string{"redis:8"}, Created: 30},
			}}
			f, e := unusedEnv(t, cfg)
			post := f.imageDeleter(t, e, "ops", "operator")
			cfg = tagged(f, cfg, 2*time.Hour)
			var read, done atomic.Bool
			move := func() {
				if !done.CompareAndSwap(false, true) {
					return
				}
				moved := cfg
				moved.FailRead, moved.OnWrite = nil, nil
				moved.Images = slices.Clone(cfg.Images)
				moved.Images[0].RepoTags = slices.DeleteFunc(slices.Clone(tc.tags), func(n string) bool { return n == tc.moved })
				moved.Images[1].RepoTags = []string{"redis:8", tc.moved}
				f.fake.Reconfigure(moved)
			}
			if tc.atFirstUntag {
				cfg.OnWrite = func(string) { move() }
			} else {
				// The containers read that follows the read of the image: after the names were read
				// and before the first of them is taken off.
				cfg.FailRead = func(path string) string {
					switch {
					case path == "/images/"+unFree+"/json":
						read.Store(true)
					case path == "/containers/json" && read.Load():
						move()
					}
					return ""
				}
			}
			f.fake.Reconfigure(cfg)

			rec := post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree))
			got := removedBody(t, rec, 1)
			if n := heldResults(t, rec.Body.Bytes())[0].NamesRemoved; n != len(tc.writes) {
				t.Fatalf("namesRemoved = %d, want %d", n, len(tc.writes))
			}
			if r := got.Results[0]; r.Result != "failed" || r.Code != "action_failed" || r.Detail != tc.detail {
				t.Fatalf("result = %+v, want %q", r, tc.detail)
			}
			if names := deletedNames(f.fake); !slices.Equal(names, tc.writes) {
				t.Fatalf("deletes = %v, want %v", names, tc.writes)
			}
			rows := f.imageAudits(t)
			if len(rows) != tc.rows || (tc.rows == 1 && rows[0].Action != audit.ActionImageUntagged) {
				t.Fatalf("audit rows = %+v, want %d image.untagged", rows, tc.rows)
			}
		})
	}
}

// A container that starts after the copy was judged makes the engine refuse.
func TestUnusedDeleteAnEngineRefusalIsInUse(t *testing.T) {
	t.Parallel()
	cfg := unusedEngine()
	cfg.BusyImages = []string{unDangA}
	f, e := unusedEnv(t, cfg)
	post := f.imageDeleter(t, e, "ops", "operator")
	got := removedBody(t, post("remove", removeUnusedJSON("", e.ID, unDangA)), 1)
	if r := got.Results[0]; r.Result != "skipped" || r.Code != "image_in_use" || !strings.Contains(r.Detail, "The engine still needs this image") {
		t.Fatalf("result = %+v, want skipped image_in_use", r)
	}
	if w := imageWrites(f.fake); len(w) != 1 || forced(f.fake) {
		t.Fatalf("writes = %v, want the one delete the engine refused, never forced", w)
	}
	if rows := f.imageAudits(t); len(rows) != 1 || rows[0].Details["code"] != "image_in_use" {
		t.Fatalf("audit rows = %+v, want one for the attempt", rows)
	}
}

// A step that fails after a name came off leaves the image with fewer names. The answer says so and
// the audit says untagged, not removed, whatever the step failed with.
func TestUnusedDeleteThatStopsPartWaySaysNamesWent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// then is how the engine behaves from the first untag on.
		then                 func(*dockertest.FakeConfig)
		result, code, detail string
	}{
		{
			name: "a container starts from the second name",
			then: func(c *dockertest.FakeConfig) {
				c.Containers = []dockertest.FakeContainer{{ID: "c-new", Names: []string{"/late-web"}, Image: "app:2", ImageID: unFree, State: "running"}}
			},
			result: "skipped", code: "image_in_use",
			detail: "Some of its names were already removed. Used by container late-web. Remove the container first.",
		},
		{
			name:   "the engine refuses and no container explains it",
			then:   func(c *dockertest.FakeConfig) { c.BusyImages = []string{unFree} },
			result: "skipped", code: "image_in_use",
			detail: "Some of its names were already removed. ",
		},
		{
			name:   "the connection is lost",
			then:   func(c *dockertest.FakeConfig) { c.DropWrites = true },
			result: "failed", code: "action_failed",
			detail: "Some of its names were already removed. ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := oneImage("app:1", "app:2")
			f, e := unusedEnv(t, cfg)
			post := f.imageDeleter(t, e, "ops", "operator")
			cfg = tagged(f, cfg, 2*time.Hour)
			var once sync.Once
			cfg.OnWrite = func(string) {
				once.Do(func() {
					after := cfg
					after.OnWrite = nil
					tc.then(&after)
					f.fake.Reconfigure(after)
				})
			}
			f.fake.Reconfigure(cfg)

			r := heldResults(t, post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree)).Body.Bytes())[0]
			if r.Result != tc.result || r.Code != tc.code || !strings.HasPrefix(r.Detail, tc.detail) || r.NamesRemoved != 1 {
				t.Fatalf("result = %+v, want %s %s with one name removed and a detail starting %q", r, tc.result, tc.code, tc.detail)
			}
			if names, want := deletedNames(f.fake), []string{"app:1", "app:2"}; !slices.Equal(names, want) || forced(f.fake) {
				t.Fatalf("writes = %v, want the two tags, unforced", f.fake.Writes())
			}
			rows := f.imageAudits(t)
			if len(rows) != 1 || rows[0].Action != audit.ActionImageUntagged || rows[0].Result != string(audit.ResultFailure) || rows[0].Details["code"] != tc.code {
				t.Fatalf("audit rows = %+v, want one failed image.untagged with code %s", rows, tc.code)
			}
		})
	}
}

// A page that closes while an image is being removed does not leave it half untagged.
func TestUnusedDeleteBegunIsSeenThroughWhenThePageCloses(t *testing.T) {
	t.Parallel()
	cfg := oneImage("app:1", "app:2")
	f, e := unusedEnv(t, cfg)
	cookie, csrf := f.signInAs(t, e, "ops", "operator")
	ctx, closePage := context.WithCancel(testsupport.Context(t))
	defer closePage()
	cfg = tagged(f, cfg, 2*time.Hour)
	cfg.OnWrite = func(string) { closePage() }
	f.fake.Reconfigure(cfg)

	f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + e.ID + "/images/remove", body: removeUnusedJSON(unusedBulk, e.ID, unFree),
		cookie: cookie, csrf: csrf, ctx: ctx})
	if names, want := deletedNames(f.fake), []string{"app:1", "app:2"}; !slices.Equal(names, want) {
		t.Fatalf("deletes = %v, want both names", names)
	}
	rows := f.imageAudits(t)
	if len(rows) != 1 || rows[0].Action != audit.ActionImageRemoved || rows[0].Result != string(audit.ResultSuccess) {
		t.Fatalf("audit rows = %+v, want one image.removed", rows)
	}
}

// A request that ends before an image's removal has begun does not start it.
func TestUnusedDeleteNotBegunIsNotStartedWhenThePageCloses(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, oneImage("app:1", "app:2"))
	ctx, closePage := context.WithCancel(testsupport.Context(t))
	defer closePage()
	// The judge asks whether a scan is reading the image after every read of it has been answered and
	// before the removal, so the page closes exactly between the two.
	f.imagesDeps = func(d *api.ImagesDeps) { d.Exporting = askedExports(closePage) }
	f.h = f.build(t)
	cookie, csrf := f.signInAs(t, e, "ops", "operator")

	f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + e.ID + "/images/remove", body: removeUnusedJSON(unusedBulk, e.ID, unFree),
		cookie: cookie, csrf: csrf, ctx: ctx})
	if ctx.Err() == nil {
		t.Fatal("the image was never judged")
	}
	if w := imageWrites(f.fake); len(w) != 0 {
		t.Fatalf("writes = %v, want none", w)
	}
	if rows := f.imageAudits(t); len(rows) != 0 {
		t.Fatalf("audit rows = %+v, want none", rows)
	}
}

// askedExports is a scan service that is exporting nothing and runs itself when it is asked.
type askedExports func()

func (a askedExports) Exporting(string, string, string) bool {
	a()
	return false
}

// The time an image was tagged is the node's clock, and the hour is measured by the server's. A node
// whose clock is out, or cannot be read, keeps the image: a clock that runs behind would otherwise
// shorten the hour or remove it.
func TestUnusedDeleteDoubtsANodeClockThatIsOut(t *testing.T) {
	t.Parallel()
	offset := func(d time.Duration) *time.Duration { return &d }
	for _, tc := range []struct {
		name string
		// clock is how far the node's clock is from the server's; nil for an engine that reports none.
		clock *time.Duration
		// unreadable fails the read of the clock, untagged leaves the image with no tag time, and used
		// gives it a container.
		unreadable, untagged, used bool
		result, code, source       string
	}{
		{name: "behind", clock: offset(-70 * time.Minute), result: "skipped", code: "cannot_tell", source: "records"},
		{name: "ahead", clock: offset(6 * time.Minute), result: "skipped", code: "cannot_tell", source: "records"},
		{name: "in step", clock: offset(-4 * time.Minute), result: "done"},
		{name: "no time reported", result: "done"},
		{name: "unreadable", unreadable: true, result: "skipped", code: "cannot_tell", source: "records"},
		{name: "behind, and a container uses it", clock: offset(-70 * time.Minute), used: true, result: "skipped", code: "image_in_use"},
		// The hour of an image with no tag time is measured from when TierPlan first saw it, by the
		// server's clock alone.
		{name: "behind, with no tag time", clock: offset(-70 * time.Minute), untagged: true, result: "done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := oneImage("app:1")
			if tc.used {
				cfg.Containers = []dockertest.FakeContainer{{ID: "c-old", Names: []string{"/old-cache"}, Image: "app:1", ImageID: unFree, State: "exited"}}
			}
			f, e := unusedEnv(t, cfg)
			post := f.imageDeleter(t, e, "ops", "operator")
			f.firstSeen(t, e.ID, e.ID, unFree, 3*time.Hour)
			cfg = tagged(f, cfg, 2*time.Hour)
			if tc.untagged {
				cfg.Images[0].LastTagTime = time.Time{}
			}
			// The offset is from the wall clock when the engine is asked, which is what the server
			// compares a node's clock with.
			cfg.SystemTimeOffset = tc.clock
			if tc.unreadable {
				// Only the delete's own read of it: the environment has been probed before this.
				var inspected atomic.Bool
				cfg.FailRead = func(path string) string {
					if path == "/images/"+unFree+"/json" {
						inspected.Store(true)
					}
					if path == "/info" && inspected.Load() {
						return "the info is down"
					}
					return ""
				}
			}
			f.fake.Reconfigure(cfg)

			r := heldResults(t, post("remove", removeUnusedJSON("", e.ID, unFree)).Body.Bytes())[0]
			if r.Result != tc.result || r.Code != tc.code || r.Source != tc.source {
				t.Fatalf("result = %+v, want %s %q from %q", r, tc.result, tc.code, tc.source)
			}
			if w := imageWrites(f.fake); (tc.result == "done") != (len(w) == 1) {
				t.Fatalf("writes = %v, want one only when the image is removed", w)
			}
		})
	}
}

// An image a container mounts is used, though the container was not made from it: the list says so
// and the delete keeps it. The engine would remove it by ID.
func TestUnusedDeleteKeepsAnImageAContainerMounts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mount string
		tags        []string
		// listOnly is for a mount the fake engine cannot resolve: a real one takes the start of an ID.
		listOnly bool
	}{
		{name: "by a tag", mount: "app:1", tags: []string{"app:1", "app:2"}},
		{name: "by its ID, with no name", mount: unFree},
		{name: "by the start of its ID", mount: strings.TrimPrefix(unFree, "sha256:")[:12], tags: []string{"app:1"}, listOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, e := unusedEnv(t, dockertest.FakeConfig{
				Hostname: "node-1", Version: "29.1.0",
				Images: []dockertest.FakeImage{{ID: unFree, RepoTags: tc.tags, Created: 40}, {ID: unUsed, RepoTags: []string{"redis:8"}, Created: 30}},
				Containers: []dockertest.FakeContainer{
					{ID: "c-mnt", Names: []string{"/mounter"}, Image: "redis:8", ImageID: unUsed, State: "exited", ImageMounts: []string{tc.mount}},
				},
			})
			post := f.imageDeleter(t, e, "ops", "operator")

			want := `image_in_use users=[container:mounter] count=1 source="" until=""`
			if got := blockedListOf(t, f.get(t, e, "images")).of(t, e.ID, unFree); got != want {
				t.Fatalf("the list says %s, want %s", got, want)
			}
			if tc.listOnly {
				return
			}
			r := heldResults(t, post("remove", removeUnusedJSON("", e.ID, unFree)).Body.Bytes())[0]
			if r.Result != "skipped" || r.verdict() != want {
				t.Fatalf("result = %+v, want skipped, %s", r, want)
			}
			if w := imageWrites(f.fake); len(w) != 0 {
				t.Fatalf("writes = %v, want none", w)
			}
		})
	}
}

func TestUnusedDeleteTakesTheLock(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, unusedEngine())
	post := f.imageDeleter(t, e, "ops", "operator")

	release, _, ok := f.stackLocks.TryAcquire(e.ID, stackops.Holder{StackID: "stk-1", StackName: "shop", Kind: "deploy", By: "ada", Started: f.clk.now()})
	if !ok {
		t.Fatal("the lock is not free")
	}
	before := len(f.fake.Requests())
	rec := post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree))
	if rec.Code != http.StatusConflict || problemType(t, rec) != "operation_locked" {
		t.Fatalf("status = %d: %s, want 409 operation_locked", rec.Code, rec.Body)
	}
	if read := slices.DeleteFunc(f.fake.Requests()[before:], func(p string) bool {
		return !strings.Contains(p, "/images/") && !strings.Contains(p, "/containers/")
	}); len(read) != 0 {
		t.Fatalf("the refused request read from the node: %v", read)
	}
	if w, rows := imageWrites(f.fake), f.imageAudits(t); len(w) != 0 || len(rows) != 0 {
		t.Fatalf("writes = %v, audit rows = %+v, want none", w, rows)
	}
	// Scope dangling, named or by default, never looks at the lock.
	for id, scope := range map[string]string{unDangA: ``, unDangB: `"scope":"dangling",`} {
		body := fmt.Sprintf(`{%s"targets":[{"nodeId":%q,"imageId":%q}]}`, scope, e.ID, id)
		if r := removedBody(t, post("remove", body), 1).Results[0]; r.Result != "done" {
			t.Fatalf("scope %q while the lock is held: %+v, want done", scope, r)
		}
	}
	release()

	// Seen during the delete itself, the lock is held by the delete.
	cfg := tagged(f, unusedEngine(), 2*time.Hour)
	var mu sync.Mutex
	var seen []stackops.Holder
	cfg.OnWrite = func(string) {
		h, held := f.stackLocks.Held(e.ID)
		mu.Lock()
		defer mu.Unlock()
		if held {
			seen = append(seen, h)
		} else {
			seen = append(seen, stackops.Holder{Kind: "not held"})
		}
	}
	f.fake.Reconfigure(cfg)
	if r := removedBody(t, post("remove", removeUnusedJSON("", e.ID, unFree)), 1).Results[0]; r.Result != "done" {
		t.Fatalf("result = %+v, want done", r)
	}
	mu.Lock()
	defer mu.Unlock()
	want := stackops.Holder{Kind: stackops.HolderKindImageDelete, By: "ops", Started: f.clk.now()}
	if len(seen) == 0 {
		t.Fatal("no write was seen")
	}
	for _, h := range seen {
		if h != want {
			t.Fatalf("holder during the delete = %+v, want %+v", h, want)
		}
	}
	if h, held := f.stackLocks.Held(e.ID); held {
		t.Fatalf("the lock is still held afterwards: %+v", h)
	}
}

func TestUnusedDeleteOfTheSameCopyTwice(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, unusedEngine())
	post := f.imageDeleter(t, e, "ops", "operator")
	if r := removedBody(t, post("remove", removeUnusedJSON("", e.ID, unFree)), 1).Results[0]; r.Result != "done" {
		t.Fatalf("first = %+v, want done", r)
	}
	writes := len(f.fake.Writes())
	if r := removedBody(t, post("remove", removeUnusedJSON("", e.ID, unFree)), 1).Results[0]; r.Result != "failed" || r.Code != "not_found" {
		t.Fatalf("second = %+v, want failed not_found", r)
	}
	if got := f.fake.Writes(); len(got) != writes {
		t.Fatalf("the second delete wrote: %v", got[writes:])
	}
	if rows := f.imageAudits(t); len(rows) != 1 {
		t.Fatalf("audit rows = %+v, want the first delete's only", rows)
	}
}

func TestUnusedDeleteKeepsRequestOrder(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, unusedEngine())
	post := f.imageDeleter(t, e, "ops", "operator")
	ids := []string{unUsed, unFree, hexID("f"), unDangA}
	got := removedBody(t, post("remove", removeUnusedJSON("", e.ID, ids...)), len(ids))
	want := [][2]string{{"skipped", "image_in_use"}, {"done", ""}, {"failed", "not_found"}, {"done", ""}}
	for i, r := range got.Results {
		if r.ImageID != ids[i] || r.Result != want[i][0] || r.Code != want[i][1] {
			t.Errorf("result %d = %+v, want %s %v", i, r, ids[i], want[i])
		}
	}
	// The server made a bulk ID for more than one target; only the two attempts have rows.
	rows := f.imageAudits(t)
	if got.BulkID == "" || len(rows) != 2 || rows[0].TargetID != unFree || rows[1].TargetID != unDangA ||
		rows[0].Details["bulk"] != got.BulkID || rows[1].Details["bulk"] != got.BulkID {
		t.Fatalf("bulk %q, audit rows = %+v, want one per attempt, in order", got.BulkID, rows)
	}
}

func TestUnusedDeleteRefusesAnUnknownScope(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, unusedEngine())
	post := f.imageDeleter(t, e, "ops", "operator")
	before := len(f.fake.Requests())
	for name, body := range map[string]string{
		"an unknown scope": fmt.Sprintf(`{"scope":"all","targets":[{"nodeId":%q,"imageId":%q}]}`, e.ID, unFree),
		"no targets":       `{"scope":"unused","targets":[]}`,
	} {
		if rec := post("remove", body); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status = %d: %s, want 422", name, rec.Code, rec.Body)
		}
	}
	if read := slices.DeleteFunc(f.fake.Requests()[before:], func(p string) bool {
		return !strings.Contains(p, "/images/") && !strings.Contains(p, "/containers/")
	}); len(read) != 0 {
		t.Fatalf("a refused request reached the engine: %v", read)
	}
	if w := imageWrites(f.fake); len(w) != 0 {
		t.Fatalf("writes = %v, want none", w)
	}
}

// heldResult is a result with the fields that say what held its image.
type heldResult struct {
	NodeID    string              `json:"nodeId"`
	ImageID   string              `json:"imageId"`
	Result    string              `json:"result"`
	Code      string              `json:"code"`
	Detail    string              `json:"detail"`
	Users     []api.ImageUserBody `json:"users"`
	UserCount int                 `json:"userCount"`
	Source    string              `json:"source"`
	Until     string              `json:"until"`
	// NamesRemoved is how many names came off an image that was not removed.
	NamesRemoved int `json:"namesRemoved"`
}

// users writes each user as kind:name.
func (r heldResult) users() []string {
	var out []string
	for _, u := range r.Users {
		out = append(out, u.Kind+":"+u.Name)
	}
	return out
}

func heldResults(t *testing.T, body []byte) []heldResult {
	t.Helper()
	var got struct {
		Results []heldResult `json:"results"`
	}
	if err := json.Unmarshal(body, &got); err != nil || len(got.Results) == 0 {
		t.Fatalf("body = %s (%v)", body, err)
	}
	return got.Results
}

// imageStack saves a stack of one compose file, with the real vault, as the stack routes do.
func (f *authFixture) imageStack(t *testing.T, envID, name, compose string, vars ...stacks.Var) {
	t.Helper()
	_, _, err := stackops.Repo{Store: f.st, Vault: f.v}.CreateStack(testsupport.Context(t), envID, name, stacks.TargetStandalone, "ada",
		stacks.WorkingCopy{Files: []stacks.File{{Path: stacks.ComposeFile, Content: []byte(compose)}}, Vars: vars})
	if err != nil {
		t.Error(err)
	}
}

// breakTable takes a table away, so that reading it fails.
func (f *authFixture) breakTable(t *testing.T, table string) {
	t.Helper()
	if _, err := f.st.Write.ExecContext(testsupport.Context(t), "ALTER TABLE "+table+" RENAME TO "+table+"_gone"); err != nil {
		t.Fatal(err)
	}
}

// firstSeen records that TierPlan first saw the image on the node ago before the fixture's clock.
func (f *authFixture) firstSeen(t *testing.T, envID, nodeID, imageID string, ago time.Duration) {
	t.Helper()
	_, err := janitor.FirstSeenStore{St: f.st}.Stamp(testsupport.Context(t), envID, []janitor.SeenImage{{NodeID: nodeID, ImageID: imageID}}, nil, f.clk.now().Add(-ago))
	if err != nil {
		t.Fatal(err)
	}
}

// oneImage is an engine with one tagged image.
func oneImage(tags ...string) dockertest.FakeConfig {
	return dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Images: []dockertest.FakeImage{{ID: unFree, RepoTags: tags, Created: 40}},
	}
}

func TestUnusedDeleteKeepsEveryNameOfAnImageAStackNames(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, oneImage("app:1", "app:2"))
	f.imageStack(t, e.ID, "shop", "services:\n  web:\n    image: app:2\n")
	post := f.imageDeleter(t, e, "ops", "operator")
	rec := post("remove", removeUnusedJSON("", e.ID, unFree))
	if r := heldResults(t, rec.Body.Bytes())[0]; r.Result != "skipped" || r.Code != "named_by_stack" {
		t.Fatalf("result = %+v, want skipped named_by_stack", r)
	}
	if w := imageWrites(f.fake); len(w) != 0 {
		t.Fatalf("writes = %v, want neither name taken off", w)
	}
}

// A reference with a tag and a digest names the image that holds the digest, and another by its tag
// only when no image holds it, so the digests of every image are looked at.
func TestUnusedDeleteByTagOnlyWhereNoImageHoldsTheDigest(t *testing.T) {
	t.Parallel()
	cfg := dockertest.FakeConfig{Hostname: "node-1", Version: "29.1.0", Images: []dockertest.FakeImage{
		{ID: unFree, RepoTags: []string{"app:1"}, Created: 40},
		{ID: unUsed, RepoTags: []string{"other:1"}, RepoDigests: []string{unDigest}, Created: 30},
	}}
	f, e := unusedEnv(t, cfg)
	f.imageStack(t, e.ID, "shop", "services:\n  web:\n    image: app:1@"+strings.TrimPrefix(unDigest, "app@")+"\n")
	post := f.imageDeleter(t, e, "ops", "operator")
	got := heldResults(t, post("remove", removeUnusedJSON("", e.ID, unFree, unUsed)).Body.Bytes())
	if got[0].Result != "done" || got[1].Code != "named_by_stack" {
		t.Fatalf("results = %+v, want the tagged copy deleted and the one with the digest kept", got)
	}
}

func TestUnusedDeleteCutsTheUsersAtFive(t *testing.T) {
	t.Parallel()
	cfg := oneImage("app:1")
	for _, name := range []string{"c6", "c2", "c4", "c1", "c5", "c3"} {
		cfg.Containers = append(cfg.Containers, dockertest.FakeContainer{ID: name, Names: []string{"/" + name}, Image: "app:1", ImageID: unFree, State: "exited"})
	}
	f, e := unusedEnv(t, cfg)
	post := f.imageDeleter(t, e, "ops", "operator")
	r := heldResults(t, post("remove", removeUnusedJSON("", e.ID, unFree)).Body.Bytes())[0]
	want := []string{"container:c1", "container:c2", "container:c3", "container:c4", "container:c5"}
	if !slices.Equal(r.users(), want) || r.UserCount != 6 {
		t.Fatalf("result = %+v, want five users of six", r)
	}
	if r.Detail != "Used by container c1, c2, c3, c4, c5 and 1 more. Remove them first." {
		t.Fatalf("detail = %q", r.Detail)
	}
}

// A name the image gains between the list and the call is checked against the stacks too.
func TestUnusedDeleteJudgesANameGainedSinceTheList(t *testing.T) {
	t.Parallel()
	f, e := unusedEnv(t, oneImage("app:1"))
	f.imageStack(t, e.ID, "shop", "services:\n  web:\n    image: nginx:1.27\n")
	cfg := tagged(f, oneImage("app:1"), 2*time.Hour)
	later := cfg.Images[0]
	later.RepoTags = []string{"app:1", "nginx:1.27"}
	cfg.InspectImages = map[string]dockertest.FakeImage{unFree: later}
	f.fake.Reconfigure(cfg)
	post := f.imageDeleter(t, e, "ops", "operator")
	if r := heldResults(t, post("remove", removeUnusedJSON("", e.ID, unFree)).Body.Bytes())[0]; r.Code != "named_by_stack" {
		t.Fatalf("result = %+v, want skipped named_by_stack", r)
	}
	if w := imageWrites(f.fake); len(w) != 0 {
		t.Fatalf("writes = %v, want none", w)
	}
}

// An image that cannot be inspected is kept: the first guard that holds without the inspect gives
// its reason, and otherwise nobody can tell.
func TestUnusedDeleteWithAnInspectThatFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		cfg          func(*dockertest.FakeConfig)
		code, source string
	}{
		{name: "nothing holds it", code: "cannot_tell", source: "records"},
		{name: "a container uses it", code: "image_in_use", cfg: func(c *dockertest.FakeConfig) {
			c.Containers = []dockertest.FakeContainer{{ID: "c-old", Names: []string{"/old-cache"}, Image: "app:1", ImageID: unFree, State: "exited"}}
		}},
		{name: "the row carries the keep label", code: "kept", source: "label", cfg: func(c *dockertest.FakeConfig) {
			c.Images[0].Labels = map[string]string{"tierplan.keep": "true"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := oneImage("app:1")
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			cfg.FailRead = func(path string) string {
				if path == "/images/"+unFree+"/json" {
					return "the inspect is down"
				}
				return ""
			}
			f, e := unusedEnv(t, cfg)
			post := f.imageDeleter(t, e, "ops", "operator")
			r := heldResults(t, post("remove", removeUnusedJSON("", e.ID, unFree)).Body.Bytes())[0]
			if r.Result != "skipped" || r.Code != tc.code || r.Source != tc.source {
				t.Fatalf("result = %+v, want skipped %s from %q", r, tc.code, tc.source)
			}
			if w := imageWrites(f.fake); len(w) != 0 {
				t.Fatalf("writes = %v, want none", w)
			}
		})
	}
}

// The engine refuses because a container started: it is read again and named.
func TestUnusedDeleteNamesTheContainerTheEngineRefusedFor(t *testing.T) {
	t.Parallel()
	cfg := oneImage("app:1")
	cfg.BusyImages = []string{unFree}
	f, e := unusedEnv(t, cfg)
	post := f.imageDeleter(t, e, "ops", "operator")
	cfg = tagged(f, cfg, 2*time.Hour)
	var once sync.Once
	cfg.OnWrite = func(string) {
		once.Do(func() {
			started := cfg
			started.OnWrite = nil
			started.Containers = []dockertest.FakeContainer{{ID: "c-new", Names: []string{"/late-web"}, Image: "app:1", ImageID: unFree, State: "running"}}
			f.fake.Reconfigure(started)
		})
	}
	f.fake.Reconfigure(cfg)
	r := heldResults(t, post("remove", removeUnusedJSON("", e.ID, unFree)).Body.Bytes())[0]
	if r.Result != "skipped" || r.Code != "image_in_use" || !slices.Equal(r.users(), []string{"container:late-web"}) || r.UserCount != 1 ||
		r.Detail != "Used by container late-web. Remove the container first." {
		t.Fatalf("result = %+v", r)
	}
	if rows := f.imageAudits(t); len(rows) != 1 || rows[0].Details["code"] != "image_in_use" {
		t.Fatalf("audit rows = %+v, want one for the attempt", rows)
	}
}

// A stack's reference can hold the value of a variable. It reaches no answer, audit row or log line.
func TestUnusedDeleteNeverShowsAStacksReference(t *testing.T) {
	t.Parallel()
	const marker = "tierplan-marker-7f3a"
	cfg := dockertest.FakeConfig{Hostname: "node-1", Version: "29.1.0", Images: []dockertest.FakeImage{
		{ID: unFree, RepoTags: []string{"registry.example/" + marker + "/app:1"}, Created: 40},
		{ID: unUsed, RepoTags: []string{"redis:8"}, Created: 30},
	}}
	f, e := unusedEnv(t, cfg)
	f.imageStack(t, e.ID, "shop", "services:\n  web:\n    image: registry.example/${PART}/app:1\n", stacks.Var{Name: "PART", Value: marker, Secret: true})
	post := f.imageDeleter(t, e, "ops", "operator")

	check := func(want ...string) {
		t.Helper()
		rec := post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree, unUsed))
		got := heldResults(t, rec.Body.Bytes())
		for i, r := range got {
			if r.Code != want[i] {
				t.Fatalf("result %d = %+v, want code %q", i, r, want[i])
			}
		}
		if strings.Contains(rec.Body.String(), marker) {
			t.Fatalf("the answer shows the value: %s", rec.Body)
		}
		for _, row := range f.imageAudits(t) {
			if strings.Contains(fmt.Sprint(row), marker) {
				t.Fatalf("an audit row shows the value: %+v", row)
			}
		}
		if strings.Contains(f.logs.String(), marker) {
			t.Fatalf("the log shows the value: %s", f.logs.String())
		}
	}
	check("named_by_stack", "")
	// A reference that does not parse makes its stack unreadable, and every image with it.
	f.imageStack(t, e.ID, "broken", "services:\n  web:\n    image: ${PART}:1\n", stacks.Var{Name: "PART", Value: "NOT A NAME " + marker, Secret: true})
	check("named_by_stack", "not_found")
}

// removalEngine has an image for each way TierPlan removes one, and one a stopped container uses.
func removalEngine() dockertest.FakeConfig {
	return dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Images: []dockertest.FakeImage{
			{ID: unFree, RepoTags: []string{"app:1"}, Created: 40},
			{ID: unUsed, RepoTags: []string{"redis:8"}, Created: 30},
			{ID: unDangA, Created: 20},
			{ID: unDangB, Created: 10},
		},
		Containers: []dockertest.FakeContainer{
			{ID: "c-old", Names: []string{"/old-cache"}, Image: "redis:8", ImageID: unUsed, State: "exited"},
		},
	}
}

// removal is one way of removing an image, and what it answers as text.
type removal struct {
	name, image string
	// janitor says it is the janitor's, which has no route.
	janitor bool
	run     func(t *testing.T, f *envFix, e envBody, post func(route, body string) *httptest.ResponseRecorder, image string, log *slog.Logger) string
}

func removals() []removal {
	route := func(route string, body func(e envBody, image string) string) func(*testing.T, *envFix, envBody, func(string, string) *httptest.ResponseRecorder, string, *slog.Logger) string {
		return func(t *testing.T, _ *envFix, e envBody, post func(string, string) *httptest.ResponseRecorder, image string, _ *slog.Logger) string {
			rec := post(route, body(e, image))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", route, rec.Code, rec.Body)
			}
			return rec.Body.String()
		}
	}
	names := map[string]string{unFree: "app:1", unUsed: "redis:8"}
	return []removal{
		{name: "a delete of unused images", image: unFree, run: route("remove", func(e envBody, image string) string {
			return removeUnusedJSON("", e.ID, image)
		})},
		{name: "a single remove", image: unFree, run: route("remove", func(e envBody, image string) string {
			return removeImagesJSON([2]string{e.ID, image})
		})},
		{name: "a delete of dangling images", image: unDangA, run: route("remove", func(e envBody, image string) string {
			return fmt.Sprintf(`{"bulkId":%q,"targets":[{"nodeId":%q,"imageId":%q}]}`, unusedBulk, e.ID, image)
		})},
		{name: "an untag of the last name", image: unFree, run: route("untag", func(e envBody, image string) string {
			return untagJSON(image, names[image], e.ID)
		})},
		{name: "the janitor's removal", image: unDangA, janitor: true, run: func(t *testing.T, f *envFix, e envBody, _ func(string, string) *httptest.ResponseRecorder, image string, log *slog.Logger) string {
			eng := api.NewJanitorEngine(f.agg, f.clusters, nil, janitor.KeepStore{St: f.st}, log)
			return fmt.Sprint(eng.RemoveImage(testsupport.Context(t), e.ID, e.ID, image))
		}},
	}
}

// firstSeenNodes are the nodes that have a first-seen time of the image.
func (f *envFix) firstSeenNodes(t *testing.T, envID, imageID string) []string {
	t.Helper()
	seen, err := (janitor.FirstSeenStore{St: f.st}).List(testsupport.Context(t), envID)
	if err != nil {
		t.Fatal(err)
	}
	var nodes []string
	for img := range seen {
		if img.ImageID == imageID {
			nodes = append(nodes, img.NodeID)
		}
	}
	slices.Sort(nodes)
	return nodes
}

func TestOwnRemovalsForgetFirstSeen(t *testing.T) {
	t.Parallel()
	const other = "other-node"
	for _, r := range removals() {
		// used says the container is moved to the image being removed, so that it is refused.
		for _, used := range []bool{false, true} {
			name := r.name
			if used {
				name += " that is refused"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				cfg := removalEngine()
				image := r.image
				if used {
					cfg.Containers[0].ImageID = image
				}
				f, e := unusedEnv(t, cfg)
				post := f.imageDeleter(t, e, "ops", "operator")
				f.firstSeen(t, e.ID, e.ID, image, 3*time.Hour)
				f.firstSeen(t, e.ID, other, image, 3*time.Hour)
				answer := r.run(t, f, e, post, image, slog.New(slog.DiscardHandler))
				want := []string{other}
				if used {
					want = []string{e.ID, other}
					slices.Sort(want)
				}
				if got := f.firstSeenNodes(t, e.ID, image); !slices.Equal(got, want) {
					t.Fatalf("first seen on %v, want %v (answered %s)", got, want, answer)
				}
				if gone := len(imageWrites(f.fake)) != 0; gone == used {
					t.Fatalf("writes = %v, answered %s", f.fake.Writes(), answer)
				}
			})
		}
	}
	t.Run("an untag that leaves the image there", func(t *testing.T) {
		t.Parallel()
		f, e := unusedEnv(t, oneImage("app:1", "app:2"))
		post := f.imageDeleter(t, e, "ops", "operator")
		f.firstSeen(t, e.ID, e.ID, unFree, 3*time.Hour)
		if rec := post("untag", untagJSON(unFree, "app:2", e.ID)); rec.Code != http.StatusOK || len(imageWrites(f.fake)) != 1 {
			t.Fatalf("untag: %d %s", rec.Code, rec.Body)
		}
		if got := f.firstSeenNodes(t, e.ID, unFree); !slices.Equal(got, []string{e.ID}) {
			t.Fatalf("first seen on %v, want it kept", got)
		}
	})
}

// An image TierPlan removed and pulled again waits its hour, also when nothing read the environment in
// between. The engine here has no time of its own for it, as the classic store has none after a pull.
func TestUnusedDeleteAfterARepull(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, oneImage("app:1"))
	post := f.imageDeleter(t, e, "ops", "operator")
	f.previewJanitor(t, e)
	f.clk.t = f.clk.t.Add(2 * time.Hour)
	if r := removedBody(t, post("remove", removeUnusedJSON("", e.ID, unFree)), 1).Results[0]; r.Result != "done" {
		t.Fatalf("an image the janitor saw two hours ago = %+v, want done", r)
	}
	f.fake.Restore(unFree)
	f.clk.t = f.clk.t.Add(time.Minute)
	if r := removedBody(t, post("remove", removeUnusedJSON("", e.ID, unFree)), 1).Results[0]; r.Code != "recently_pulled" {
		t.Fatalf("the same image pulled again = %+v, want skipped recently_pulled", r)
	}
}

// Forgetting a removed image's time is bookkeeping: whether it works, fails or has no store, each
// removal answers, audits and writes to the engine the same.
func TestForgetNeverChangesAnOutcome(t *testing.T) {
	t.Parallel()
	for _, r := range removals() {
		if r.name == "a delete of unused images" {
			// Without a store it removes nothing at all, which is its own guard.
			continue
		}
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			run := func(store string) (outcome, log string) {
				f, e := unusedEnv(t, removalEngine())
				if store == "none" {
					f.imagesDeps = func(d *api.ImagesDeps) { d.Store = nil }
					f.h = f.build(t)
				}
				post := f.imageDeleter(t, e, "ops", "operator")
				f.firstSeen(t, e.ID, e.ID, r.image, 3*time.Hour)
				if store == "broken" {
					f.breakTable(t, "image_first_seen")
				}
				var engineLog syncBuffer
				answer := r.run(t, f, e, post, r.image, slog.New(slog.NewTextHandler(&engineLog, nil)))
				outcome = fmt.Sprintf("answer %s\naudit %v\nwrites %v", answer, f.imageAudits(t), imageWrites(f.fake))
				return strings.ReplaceAll(outcome, e.ID, "ENV"), f.logs.String() + engineLog.String()
			}
			working, log := run("working")
			if !strings.Contains(working, "DELETE /images/") || strings.Contains(log, "could not forget") {
				t.Fatalf("with a working store: %s\nlog %s", working, log)
			}
			broken, log := run("broken")
			if broken != working || !strings.Contains(log, "could not forget") {
				t.Fatalf("with a broken store:\n%s\nwith a working one:\n%s\nlog %s", broken, working, log)
			}
			if r.janitor {
				// The janitor's engine always has its store.
				return
			}
			if none, _ := run("none"); none != working {
				t.Fatalf("with no store:\n%s\nwith a working one:\n%s", none, working)
			}
		})
	}
}
