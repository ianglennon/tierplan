// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/selfid"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// No image update of what TierPlan runs in is offered or started (SELF-06, D-55). The applier refuses it (53-04); these tests are
// about what every answer of the API says of it. The server's identity is scripted; the rest is the rig of the other update tests.

const ownUpdateSentence = "TierPlan runs in this service or in its stack, so it isn't updated from here. To update TierPlan, open Settings > About. Nothing was changed."

// captureUpdates keeps the update service the fixture builds next, which every route shares. Its applier waits on a clock that
// answers at once.
func captureUpdates(f *envFix, svc **updates.Service) {
	tune := f.updateApplier
	f.updateApplier = func(a *updates.Applier) {
		if tune != nil {
			tune(a)
		}
		*svc = a.Service
	}
}

// runsIn gives the server the identity an engine would have answered of its own container.
func runsIn(t *testing.T, f *envFix, svc *updates.Service, id selfid.Identity) {
	t.Helper()
	svc.Self = selfid.NewSource(testsupport.Context(t), func(context.Context) (selfid.Identity, error) { return id, nil }, f.clk.now)
}

// ownUpdateInfo is the update object as far as these tests read it.
type ownUpdateInfo struct {
	State   string `json:"state"`
	Refusal string `json:"refusal"`
}

type ownRows struct {
	Items []struct {
		ID         string         `json:"id"`
		Name       string         `json:"name"`
		Selectable bool           `json:"selectable"`
		Update     *ownUpdateInfo `json:"update"`
	} `json:"items"`
}

// of is the ID and update object of the row of that name, a container's name without its slash.
func (r ownRows) of(t *testing.T, name string) (string, ownUpdateInfo) {
	t.Helper()
	for _, it := range r.Items {
		if strings.TrimPrefix(it.Name, "/") != name {
			continue
		}
		if it.Update == nil {
			t.Fatalf("%q has no update object", name)
		}
		return it.ID, *it.Update
	}
	t.Fatalf("no row %q in %+v", name, r)
	return "", ownUpdateInfo{}
}

// says asserts the refusal of each row named, and that what is known about its image stays.
func (r ownRows) says(t *testing.T, where, refusal string, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, u := r.of(t, name); u.Refusal != refusal || u.State != "update_available" {
			t.Errorf("%s: %s = %+v, want update_available with refusal %q", where, name, u, refusal)
		}
	}
}

type ownDetail struct {
	Update *ownUpdateInfo `json:"update"`
}

// detailSays asserts the refusal on a service's page.
func (f *envFix) detailSays(t *testing.T, e envBody, id, refusal string) {
	t.Helper()
	d := decode[ownDetail](t, f.get(t, e, "services/"+id))
	if d.Update == nil || d.Update.Refusal != refusal || d.Update.State != "update_available" {
		t.Errorf("service page of %s = %+v, want update_available with refusal %q", id, d.Update, refusal)
	}
}

// fleetRows are the workloads of the fleet's Updates tab, registered over the update service svc.
func (f *envFix) fleetRows(t *testing.T, svc *updates.Service) ownRows {
	t.Helper()
	f.fleet = &api.FleetDeps{Aggregator: f.agg, Clusters: f.clusters, Updates: svc, Store: f.st}
	f.h = f.build(t)
	rec := f.req(t, http.MethodGet, "/api/fleet/updates", "")
	if rec.code != http.StatusOK {
		t.Fatalf("fleet updates: %d %s", rec.code, rec.body)
	}
	var out ownRows
	for _, g := range decode[struct {
		Groups []ownRows `json:"groups"`
	}](t, rec).Groups {
		out.Items = append(out.Items, g.Items...)
	}
	return out
}

// selectable asserts that the fleet's tab offers to tick the rows of the names, or offers not to.
func (r ownRows) selectable(t *testing.T, want bool, names ...string) {
	t.Helper()
	for _, it := range r.Items {
		if slices.Contains(names, strings.TrimPrefix(it.Name, "/")) && it.Selectable != want {
			t.Errorf("fleet: %s selectable = %v, want %v", it.Name, it.Selectable, want)
		}
	}
}

// ownShop is a swarm stack named shop that TierPlan manages, with an update for web and api, and the server running in shop_web.
func ownShop(t *testing.T) (*shopFix, *updates.Service) {
	t.Helper()
	var svc *updates.Service
	s := newShopWith(t, func(f *envFix) { captureUpdates(f, &svc) }, "web", "api")
	s.move(t, "web", 'b')
	s.move(t, "api", 'b')
	id, _ := decode[ownRows](t, s.f.get(t, s.e, "services")).of(t, "shop_web")
	runsIn(t, s.f, svc, selfid.Identity{ServiceID: id, ServiceName: "shop_web", StackNamespace: "shop"})
	return s, svc
}

// ownSolo is a standalone host with the Compose project solo that TierPlan manages, and the server running in the container of its
// service tierplanserver.
func ownSolo(t *testing.T) (*shopFix, *updates.Service, selfid.Identity) {
	t.Helper()
	s, _ := newStandaloneShop(t, "tierplanserver", "web")
	s.move(t, "tierplanserver", 'b')
	s.move(t, "web", 'b')
	var svc *updates.Service
	captureUpdates(s.f, &svc)
	s.f.h = s.f.build(t)
	id := selfid.Identity{ContainerID: "c-tierplanserver", ComposeProject: "solo", ComposeService: "tierplanserver"}
	runsIn(t, s.f, svc, id)
	return s, svc, id
}

// inNamespace is a service of the swarm stack namespace that TierPlan does not manage.
func inNamespace(s dockertest.FakeService, namespace string) dockertest.FakeService {
	s.Labels = map[string]string{"com.docker.stack.namespace": namespace}
	s.Spec.Labels = s.Labels
	return s
}

func TestOwnServiceUpdateInfo(t *testing.T) {
	t.Parallel()

	t.Run("a stack that is managed", func(t *testing.T) {
		t.Parallel()
		s, svc := ownShop(t)

		list := decode[ownRows](t, s.f.get(t, s.e, "services"))
		list.says(t, "service list", "own_service", "shop_web", "shop_api")
		// The list judges only the rows it shows, and the neighbour is refused when the own service is not one of them.
		decode[ownRows](t, s.f.get(t, s.e, "services?q=shop_api")).says(t, "filtered list", "own_service", "shop_api")
		for _, name := range []string{"shop_web", "shop_api"} {
			id, _ := list.of(t, name)
			s.f.detailSays(t, s.e, id, "own_service")
		}
		decode[ownRows](t, s.f.get(t, s.e, "stacks/"+s.st.ID+"/services")).says(t, "stack page", "own_service", "shop_web", "shop_api")

		fleet := s.f.fleetRows(t, svc)
		fleet.says(t, "fleet page", "own_service", "shop_web", "shop_api")
		fleet.selectable(t, false, "shop_web", "shop_api")
	})

	t.Run("a stack that is not managed", func(t *testing.T) {
		t.Parallel()
		var svc *updates.Service
		heads := newScriptedHeads(map[string]headAnswer{
			"team/legacy_web": {digest: updDigest('b')}, "team/legacy_db": {digest: updDigest('b')}, "team/lone": {digest: updDigest('b')},
		})
		f, e := updatesEnvTuned(t, heads, swarmManagerEngine(
			inNamespace(plainService("legacy_web", 'a'), "legacy"), inNamespace(plainService("legacy_db", 'a'), "legacy"), plainService("lone", 'a'),
		), func(f *envFix) { captureUpdates(f, &svc) })
		if rec := f.checkNow(t, e); rec.code != http.StatusOK {
			t.Fatalf("check now: %d %s", rec.code, rec.body)
		}
		runsIn(t, f, svc, selfid.Identity{ServiceID: "svc-legacy_web", ServiceName: "legacy_web", StackNamespace: "legacy"})

		list := decode[ownRows](t, f.get(t, e, "services"))
		list.says(t, "service list", "own_service", "legacy_web")
		list.says(t, "service list", "", "legacy_db", "lone")
		f.detailSays(t, e, "svc-legacy_web", "own_service")
		f.detailSays(t, e, "svc-legacy_db", "")

		fleet := f.fleetRows(t, svc)
		fleet.says(t, "fleet page", "own_service", "legacy_web")
		fleet.says(t, "fleet page", "", "legacy_db", "lone")
		fleet.selectable(t, false, "legacy_web")
		fleet.selectable(t, true, "legacy_db", "lone")
	})

	t.Run("a managed project on a standalone host", func(t *testing.T) {
		t.Parallel()
		s, svc, _ := ownSolo(t)

		decode[ownRows](t, s.f.get(t, s.e, "containers")).says(t, "container list", "own_service", "solo-tierplanserver-1", "solo-web-1")
		decode[ownRows](t, s.f.get(t, s.e, "stacks/"+s.st.ID+"/services")).says(t, "stack page", "own_service", "tierplanserver", "web")

		fleet := s.f.fleetRows(t, svc)
		fleet.says(t, "fleet page", "own_service", "solo-tierplanserver-1", "solo-web-1")
		fleet.selectable(t, false, "solo-tierplanserver-1", "solo-web-1")
	})

	t.Run("the own container of docker run keeps what it has", func(t *testing.T) {
		t.Parallel()
		var svc *updates.Service
		heads := newScriptedHeads(map[string]headAnswer{"team/app": {digest: updDigest('b')}})
		own := appContainer("tierplan", "registry.test/team/app:1", updImage('1'), nil)
		own.ID = strings.Repeat("f", 64)
		f, e := hostWithContainers(t, heads, nil, []dockertest.FakeContainer{own},
			[]dockertest.FakeImage{{ID: updImage('1'), RepoTags: []string{"registry.test/team/app:1"}, RepoDigests: []string{"registry.test/team/app@" + updDigest('a')}}})
		captureUpdates(f, &svc)
		f.h = f.build(t)
		if rec := f.checkNow(t, e); rec.code != http.StatusOK {
			t.Fatalf("check now: %d %s", rec.code, rec.body)
		}
		runsIn(t, f, svc, selfid.Identity{ContainerID: own.ID})

		decode[ownRows](t, f.get(t, e, "containers")).says(t, "container list", "", "tierplan")
	})
}

// ownRefusal asserts a 409 not_updatable with the code own_service and the sentence that says where TierPlan is updated.
func ownRefusal(t *testing.T, what string, code int, body []byte) {
	t.Helper()
	p := decode[updateProblem](t, &envRec{code: code, body: body})
	if code != http.StatusConflict || p.Type != "not_updatable" || len(p.Errors) != 1 || p.Errors[0].Message != "own_service" || p.Detail != ownUpdateSentence {
		t.Errorf("%s = %d %s, want 409 not_updatable own_service with the sentence", what, code, body)
	}
}

// previewRefuses asserts that the preview offers nothing and says why.
func (f *envFix) previewRefuses(t *testing.T, e envBody, kind, name string) {
	t.Helper()
	rec := f.get(t, e, "updates/preview?kind="+kind+"&name="+name)
	p := decode[stackPreviewAnswer](t, rec)
	if rec.code != http.StatusOK || p.Offered || p.Refusal != "own_service" || len(p.Items) != 0 {
		t.Errorf("preview of %s %s = %d %s, want offered false with own_service", kind, name, rec.code, rec.body)
	}
}

// ownSkipped is what a bulk update says of an item it left out because TierPlan runs in it.
func ownSkipped(envID, kind, name string) bulkSkipped {
	return bulkSkipped{EnvID: envID, Kind: kind, Name: name, Reason: "not_updatable", Code: "own_service"}
}

func TestOwnServiceUpdateRoutes(t *testing.T) {
	t.Parallel()

	t.Run("a service", func(t *testing.T) {
		t.Parallel()
		var svc *updates.Service
		heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
		f, e := updateEnvTuned(t, heads, func(f *envFix) { captureUpdates(f, &svc) }, nil, plainService("web", 'a'))
		if rec := f.checkNow(t, e); rec.code != http.StatusOK {
			t.Fatalf("check now: %d %s", rec.code, rec.body)
		}
		runsIn(t, f, svc, selfid.Identity{ServiceID: "svc-web", ServiceName: "web"})

		f.previewRefuses(t, e, "service", "web")
		rec := f.runUpdate(t, e, "web", map[string]string{"web": updDigest('b')})
		ownRefusal(t, "update of web", rec.code, rec.body)
		f.noRunsNoWrites(t, e)
	})

	t.Run("a managed stack", func(t *testing.T) {
		t.Parallel()
		s, _ := ownShop(t)
		writes := len(s.f.fake.ServiceUpdates())

		s.f.previewRefuses(t, s.e, "service", "shop_web")
		s.f.previewRefuses(t, s.e, "service", "shop_api")
		s.f.previewRefuses(t, s.e, "stack", "shop")
		for _, what := range [][2]string{{"service", "shop_web"}, {"service", "shop_api"}, {"stack", "shop"}} {
			rec := s.operator.do(http.MethodPost, "updates/run", stackRunBody(what[0], what[1], nil))
			ownRefusal(t, "update of "+what[1], rec.Code, rec.Body.Bytes())
		}
		s.noNewRevision(t, 1)
		if n := len(s.f.fake.ServiceUpdates()); n != writes {
			t.Errorf("service updates = %d after the refusals, want the %d of the deploy", n, writes)
		}
	})

	t.Run("a managed project on a standalone host", func(t *testing.T) {
		t.Parallel()
		s, _, _ := ownSolo(t)

		s.f.previewRefuses(t, s.e, "container", "solo-web-1")
		s.f.previewRefuses(t, s.e, "stack", "solo")
		for _, what := range [][2]string{{"container", "solo-web-1"}, {"container", "solo-tierplanserver-1"}, {"stack", "solo"}} {
			rec := s.operator.do(http.MethodPost, "updates/run", stackRunBody(what[0], what[1], nil))
			ownRefusal(t, "update of "+what[1], rec.Code, rec.Body.Bytes())
		}
		s.noNewRevision(t, 1)
	})

	t.Run("bulk of one environment", func(t *testing.T) {
		t.Parallel()
		var svc *updates.Service
		heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}, "team/api": {digest: updDigest('b')}})
		f, e := bulkSwarmTuned(t, heads, func(f *envFix) { captureUpdates(f, &svc) }, nil, plainService("web", 'a'), plainService("api", 'a'))
		runsIn(t, f, svc, selfid.Identity{ServiceID: "svc-web", ServiceName: "web"})

		rec := f.bulkRun(t, bulkItem(e.ID, "service", "web", nil), bulkItem(e.ID, "service", "api", nil))
		if rec.code != http.StatusAccepted {
			t.Fatalf("bulk update: %d %s", rec.code, rec.body)
		}
		ans := decode[bulkAnswer](t, rec)
		if want := []bulkSkipped{ownSkipped(e.ID, "service", "web")}; !slices.Equal(ans.Skipped, want) {
			t.Errorf("skipped = %+v, want %+v", ans.Skipped, want)
		}
		if job := f.awaitUpdate(t, ans.jobOf(t, e.ID)); job.State != jobs.JobDone {
			t.Errorf("job = %s %+v, want done", job.State, job.Items)
		}
		if sent := f.fake.ServiceUpdates(); len(sent) != 1 || sent[0].Spec.Name != "api" {
			t.Errorf("service updates = %+v, want api alone", sent)
		}
	})

	t.Run("bulk of the fleet", func(t *testing.T) {
		t.Parallel()
		heads := newScriptedHeads(map[string]headAnswer{
			"team/web": {digest: updDigest('b')}, "team/api": {digest: updDigest('b')}, "team/app": {digest: updDigest('b')},
		})
		f, local, swarm := bulkFleet(t, heads)
		var svc *updates.Service
		captureUpdates(f.envFix, &svc)
		f.h = f.build(t)
		runsIn(t, f.envFix, svc, selfid.Identity{ServiceID: "svc-web", ServiceName: "web"})

		rec := f.bulkRun(t,
			bulkItem(swarm.ID, "service", "web", nil),
			bulkItem(local.ID, "container", "app", nil),
			bulkItem(swarm.ID, "service", "api", nil),
		)
		if rec.code != http.StatusAccepted {
			t.Fatalf("bulk update: %d %s", rec.code, rec.body)
		}
		ans := decode[bulkAnswer](t, rec)
		if want := []bulkSkipped{ownSkipped(swarm.ID, "service", "web")}; len(ans.Jobs) != 2 || !slices.Equal(ans.Skipped, want) {
			t.Fatalf("answer = %+v, want two jobs and web skipped", ans)
		}
		for _, id := range []string{swarm.ID, local.ID} {
			if job := f.awaitUpdate(t, ans.jobOf(t, id)); job.State != jobs.JobDone {
				t.Errorf("job = %s %+v, want done", job.State, job.Items)
			}
		}
		for _, run := range f.runsOfBulk(t, ans.BulkID) {
			if run.Workload == "web" {
				t.Errorf("the own service has a run: %+v", run)
			}
		}
	})
}
