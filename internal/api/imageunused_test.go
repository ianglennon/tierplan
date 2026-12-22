// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Bulk delete of unused images, scope unused (plan 48-01, CLEAN-02, D-04 to D-10). Docker is a fake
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
	}{
		{name: "a stopped container", age: 2 * time.Hour, code: "image_in_use", detail: "container old-cache",
			cfg: func(c *dockertest.FakeConfig) {
				c.Containers = []dockertest.FakeContainer{{ID: "c-old", Names: []string{"/old-cache"}, Image: "app:1", ImageID: unFree, State: "exited"}}
			}},
		{name: "a scan's export", age: 2 * time.Hour, code: "image_in_use", detail: "a vulnerability scan",
			given: func(t *testing.T, f *envFix, e envBody) {
				f.exporting = exports{e.ID, e.ID, unFree}
				f.h = f.build(t)
			}},
		{name: "an export on another node", age: 2 * time.Hour,
			given: func(t *testing.T, f *envFix, e envBody) {
				f.exporting = exports{e.ID, "another-node", unFree}
				f.h = f.build(t)
			}},
		{name: "a container list that fails inside the node call", age: 2 * time.Hour, code: "cannot_tell", detail: "containers",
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
		{name: "the keep label", age: 2 * time.Hour, code: "kept", detail: "tierplan.keep",
			cfg: func(c *dockertest.FakeConfig) { c.Images[0].Labels = map[string]string{"tierplan.keep": "true"} }},
		{name: "a keep of the Janitor page", age: 2 * time.Hour, code: "kept", detail: "Janitor page",
			given: func(t *testing.T, f *envFix, e envBody) {
				if _, err := f.st.Q.InsertJanitorKeep(testsupport.Context(t), sqlc.InsertJanitorKeepParams{
					EnvID: e.ID, Kind: "image", NodeID: e.ID, Ref: unFree, Name: "app:1", KeptBy: "id-admin", KeptAt: f.clk.now().UnixNano(),
				}); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "tagged 59m59s ago", age: time.Hour - time.Second, code: "recently_pulled", detail: "2026-01-01T00:00:01Z"},
		{name: "tagged exactly 1 hour ago", age: time.Hour},
		{name: "no tag time", code: "recently_pulled", detail: "Nobody can say"},
		{name: "a stack in the environment", age: 2 * time.Hour, code: "cannot_tell", detail: "stack shop",
			given: func(t *testing.T, f *envFix, e envBody) {
				_, _, err := stackops.Repo{Store: f.st, Vault: f.v}.CreateStack(testsupport.Context(t), e.ID, "shop", stacks.TargetStandalone, "ada",
					stacks.WorkingCopy{Files: []stacks.File{{Path: stacks.ComposeFile, Content: []byte("services:\n  web:\n    image: nginx:1.27\n")}}})
				if err != nil {
					t.Fatal(err)
				}
			}},
		{name: "a swarm", age: 2 * time.Hour, code: "cannot_tell", detail: "services",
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
			got := removedBody(t, post("remove", removeUnusedJSON("", e.ID, unFree)), 1)
			r := got.Results[0]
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

	got := removedBody(t, post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree)), 1)
	if r := got.Results[0]; r.Result != "skipped" || r.Code != "name_added" {
		t.Fatalf("result = %+v, want skipped name_added", r)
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

	got := removedBody(t, post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree)), 1)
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

			got := removedBody(t, post("remove", removeUnusedJSON(unusedBulk, e.ID, unFree)), 1)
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
	if r := got.Results[0]; r.Result != "skipped" || r.Code != "image_in_use" {
		t.Fatalf("result = %+v, want skipped image_in_use", r)
	}
	if w := imageWrites(f.fake); len(w) != 1 || forced(f.fake) {
		t.Fatalf("writes = %v, want the one delete the engine refused, never forced", w)
	}
	if rows := f.imageAudits(t); len(rows) != 1 || rows[0].Details["code"] != "image_in_use" {
		t.Fatalf("audit rows = %+v, want one for the attempt", rows)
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
