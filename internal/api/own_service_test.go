// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/selfid"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// No page and no request of the service routes changes the service TierPlan runs in (SELF-06, D-55). The server's identity is
// scripted; the engine is the fake swarm manager, and the router, policy, CSRF guard and audit writer are the real ones.

const ownServiceSentence = "This is the service TierPlan itself runs in, so it isn't changed from here. To update TierPlan, open Settings > About. Nothing was changed."

// runsAs gives the routes the identity an engine would have answered of the server's own container.
func (f *envFix) runsAs(t *testing.T, id selfid.Identity) {
	t.Helper()
	f.self = selfid.NewSource(testsupport.Context(t), func(context.Context) (selfid.Identity, error) { return id, nil }, f.clk.now)
	f.h = f.build(t)
}

// selfService is a service that was updated once, so that every write of the service routes is a valid one for it.
func selfService(id, name string, labels map[string]string) dockertest.FakeService {
	spec := func(image string) *swarm.ServiceSpec {
		replicas := uint64(1)
		return &swarm.ServiceSpec{
			Annotations:  swarm.Annotations{Name: name, Labels: labels},
			TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: image}},
			Mode:         swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}},
		}
	}
	return dockertest.FakeService{
		ID: id, Name: name, Mode: "replicated", Running: 1, Desired: 1, Version: 9, Labels: labels, Image: "localhost:5000/private/web:2",
		Spec: spec("localhost:5000/private/web:2"), PreviousSpec: spec("localhost:5000/private/web:1"),
	}
}

// ownStackLabels put a service in the swarm stack tp, which TierPlan does not manage.
var ownStackLabels = map[string]string{"com.docker.stack.namespace": "tp"}

// ownWrite is one way the service routes change one service: the request, its audit action and what it answers when it is let
// through.
type ownWrite struct {
	name, action string
	allowed      int
	call         func(f *envFix, t *testing.T, e envBody, id string) *envRec
}

var ownWrites = []ownWrite{
	{"force update", audit.ActionServiceForceUpdated, http.StatusOK, func(f *envFix, t *testing.T, e envBody, id string) *envRec {
		return f.forceUpdate(t, e, id, `{}`)
	}},
	{"roll back", audit.ActionServiceRolledBack, http.StatusAccepted, func(f *envFix, t *testing.T, e envBody, id string) *envRec {
		return f.rollback(t, e, id, `{"version":9}`)
	}},
	{"remove", audit.ActionServiceRemoved, http.StatusNoContent, func(f *envFix, t *testing.T, e envBody, id string) *envRec {
		return f.removeService(t, e, id, "")
	}},
	{"remove with confirm", audit.ActionServiceRemoved, http.StatusNoContent, func(f *envFix, t *testing.T, e envBody, id string) *envRec {
		return f.removeService(t, e, id, "confirm=tierplan")
	}},
}

// wantOwnRefused asserts the 409 own_service with its sentence.
func wantOwnRefused(t *testing.T, what string, rec *envRec) {
	t.Helper()
	if rec.code != http.StatusConflict || rec.ptyp != "own_service" {
		t.Errorf("%s = %d %s (%s), want 409 own_service", what, rec.code, rec.body, rec.ptyp)
		return
	}
	if p := decode[actionProblem](t, rec); p.Detail != ownServiceSentence {
		t.Errorf("%s detail = %q, want %q", what, p.Detail, ownServiceSentence)
	}
}

// wantNoServiceWrite asserts that the engine got no write at all.
func wantNoServiceWrite(t *testing.T, what string, f *envFix) {
	t.Helper()
	if w := f.fake.Writes(); len(w) != 0 {
		t.Errorf("%s: writes = %v, want none", what, w)
	}
	if ups := f.fake.ServiceUpdates(); len(ups) != 0 {
		t.Errorf("%s: service updates = %+v, want none", what, ups)
	}
}

// ownEdit sends the spec of svc with three replicas to the editor's review or apply route; extra is more of the body.
func (f *envFix) ownEdit(t *testing.T, e envBody, id, route string, svc dockertest.FakeService, extra string) *envRec {
	t.Helper()
	spec := *svc.Spec
	replicas := uint64(3)
	spec.Mode = swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	return f.req(t, http.MethodPost, "/api/env/"+e.ID+"/services/"+id+"/"+route, `{"version":9,"spec":`+string(raw)+extra+`}`)
}

// ownScale scales one service to count and answers its result.
func (f *envFix) ownScale(t *testing.T, e envBody, targets string) map[string]scaleResult {
	t.Helper()
	rec := f.scale(t, e, `{"targets":[`+targets+`]}`)
	if rec.code != http.StatusOK {
		t.Fatalf("scale = %d %s", rec.code, rec.body)
	}
	out := map[string]scaleResult{}
	for _, r := range decode[scaleAnswer](t, rec).Results {
		out[r.ServiceID] = r
	}
	return out
}

func wantOwnSkipped(t *testing.T, r scaleResult) {
	t.Helper()
	if r.Result != "skipped" || r.Code != "own_service" || r.Detail != ownServiceSentence || r.Changed {
		t.Errorf("own result = %+v, want skipped with own_service", r)
	}
}

func TestOwnServiceWritesRefused(t *testing.T) {
	t.Parallel()
	own := selfid.Identity{ServiceID: "svc-own", ServiceName: "tierplan"}

	// In a stack the answer is still the own one: it is the one that says where TierPlan is updated.
	for placement, labels := range map[string]map[string]string{"alone": nil, "in a stack": ownStackLabels} {
		for _, w := range ownWrites {
			t.Run(w.name+" "+placement, func(t *testing.T) {
				t.Parallel()
				f, e := actionsEnv(t, nil, selfService("svc-own", "tierplan", labels))
				f.runsAs(t, own)

				wantOwnRefused(t, w.name, w.call(f, t, e, "svc-own"))
				// By its name too: what counts is the service that answers, not what the request wrote.
				wantOwnRefused(t, w.name+" by name", w.call(f, t, e, "tierplan"))

				wantNoServiceWrite(t, w.name, f)
				rows := f.serviceAudits(t)
				if len(rows) != 2 || rows[0].Action != w.action || rows[0].Result != string(audit.ResultFailure) || rows[0].Reason != "own_service" || rows[0].TargetID != "svc-own" {
					t.Errorf("audit rows = %+v, want two %s failures own_service", rows, w.action)
				}
			})
		}
	}

	for placement, labels := range map[string]map[string]string{"alone": nil, "in a stack": ownStackLabels} {
		t.Run("scale "+placement, func(t *testing.T) {
			t.Parallel()
			f, e := actionsEnv(t, nil, selfService("svc-own", "tierplan", labels))
			f.runsAs(t, own)

			wantOwnSkipped(t, f.ownScale(t, e, `{"serviceId":"svc-own","replicas":0}`)["svc-own"])
			wantNoServiceWrite(t, "scale", f)
			rows := f.serviceAudits(t)
			if len(rows) != 1 || rows[0].Action != audit.ActionServiceScaled || rows[0].Result != string(audit.ResultFailure) || rows[0].Reason != "own_service" {
				t.Errorf("audit rows = %+v, want a service.scaled failure own_service", rows)
			}
		})
	}

	t.Run("scale among others", func(t *testing.T) {
		t.Parallel()
		f, e := actionsEnv(t, nil, selfService("svc-own", "tierplan", nil), selfService("svc-lone", "lone", nil))
		f.runsAs(t, own)

		got := f.ownScale(t, e, `{"serviceId":"svc-own","replicas":0},{"serviceId":"svc-lone","replicas":3}`)
		wantOwnSkipped(t, got["svc-own"])
		if r := got["svc-lone"]; r.Result != "done" || !r.Changed || r.Replicas != 3 {
			t.Errorf("other result = %+v, want scaled to 3", r)
		}
		if ups := f.fake.ServiceUpdates(); len(ups) != 1 || ups[0].ServiceID != "svc-lone" {
			t.Errorf("service updates = %+v, want svc-lone alone", ups)
		}
		for _, w := range f.fake.Writes() {
			if strings.Contains(w, "svc-own") {
				t.Errorf("write %q reached the own service", w)
			}
		}
	})

	// A global service has no replica count, which is not the reason that helps here.
	t.Run("scale a global own service", func(t *testing.T) {
		t.Parallel()
		f, e := actionsEnv(t, nil, dockertest.FakeService{ID: "svc-own", Name: "tierplan", Mode: "global", Running: 1, Desired: 1, Image: "tierplan:1"})
		f.runsAs(t, own)

		wantOwnSkipped(t, f.ownScale(t, e, `{"serviceId":"svc-own","replicas":0}`)["svc-own"])
		wantNoServiceWrite(t, "scale", f)
	})

	// Only the ID counts: another service can carry the same name and every label.
	t.Run("same labels", func(t *testing.T) {
		t.Parallel()
		labels := map[string]string{"com.docker.swarm.service.id": "svc-own", "com.docker.swarm.service.name": "tierplan"}
		for _, w := range ownWrites {
			t.Run(w.name, func(t *testing.T) {
				t.Parallel()
				f, e := actionsEnv(t, nil, selfService("svc-twin", "tierplan", labels))
				f.runsAs(t, own)

				if rec := w.call(f, t, e, "svc-twin"); rec.code != w.allowed {
					t.Errorf("%s of another service = %d %s, want %d", w.name, rec.code, rec.body, w.allowed)
				}
				if len(f.fake.Writes()) == 0 {
					t.Error("writes = none, want the other service changed")
				}
			})
		}
		t.Run("scale", func(t *testing.T) {
			t.Parallel()
			f, e := actionsEnv(t, nil, selfService("svc-twin", "tierplan", labels))
			f.runsAs(t, own)
			if r := f.ownScale(t, e, `{"serviceId":"svc-twin","replicas":3}`)["svc-twin"]; r.Result != "done" || !r.Changed {
				t.Errorf("scale of another service = %+v, want done", r)
			}
		})
	})

	// The editor: a review answers no spec to apply, and an apply makes no object for a change it then refuses.
	for placement, labels := range map[string]map[string]string{"alone": nil, "in a stack": ownStackLabels} {
		t.Run("review "+placement, func(t *testing.T) {
			t.Parallel()
			svc := selfService("svc-own", "tierplan", labels)
			f, e := actionsEnv(t, nil, svc)
			f.runsAs(t, own)

			wantOwnRefused(t, "review", f.ownEdit(t, e, "svc-own", "review", svc, ""))
			wantOwnRefused(t, "review by name", f.ownEdit(t, e, "tierplan", "review", svc, ""))
			wantNoServiceWrite(t, "review", f)
		})
		t.Run("apply "+placement, func(t *testing.T) {
			t.Parallel()
			svc := selfService("svc-own", "tierplan", labels)
			f, e := actionsEnv(t, nil, svc)
			f.runsAs(t, own)

			wantOwnRefused(t, "apply", f.ownEdit(t, e, "svc-own", "apply", svc, ""))
			wantOwnRefused(t, "apply with a new secret", f.ownEdit(t, e, "svc-own", "apply", svc,
				`,"objects":[{"kind":"secret","name":"extra","data":"`+b64("value")+`"}]`))
			wantNoServiceWrite(t, "apply", f)
			if made := f.fake.SecretCreates(); len(made) != 0 {
				t.Errorf("secret creates = %+v, want none", made)
			}
			rows := f.serviceAudits(t)
			if len(rows) != 2 || rows[0].Action != audit.ActionServiceUpdated || rows[0].Result != string(audit.ResultFailure) || rows[0].Reason != "own_service" || rows[0].TargetID != "svc-own" {
				t.Errorf("audit rows = %+v, want two service.updated failures own_service", rows)
			}
		})
	}
	t.Run("edit of another service with the same labels", func(t *testing.T) {
		t.Parallel()
		svc := selfService("svc-twin", "tierplan", nil)
		f, e := actionsEnv(t, nil, svc)
		f.runsAs(t, own)

		if rec := f.ownEdit(t, e, "svc-twin", "review", svc, ""); rec.code != http.StatusOK {
			t.Errorf("review of another service = %d %s, want 200", rec.code, rec.body)
		}
		if rec := f.ownEdit(t, e, "svc-twin", "apply", svc, ""); rec.code != http.StatusAccepted {
			t.Errorf("apply to another service = %d %s, want 202", rec.code, rec.body)
		}
		if ups := f.fake.ServiceUpdates(); len(ups) != 1 || ups[0].ServiceID != "svc-twin" {
			t.Errorf("service updates = %+v, want one of svc-twin", ups)
		}
	})

	// Where the server's own container is not known, nothing is refused.
	t.Run("unknown identity", func(t *testing.T) {
		t.Parallel()
		for _, w := range ownWrites {
			t.Run(w.name, func(t *testing.T) {
				t.Parallel()
				f, e := actionsEnv(t, nil, selfService("svc-own", "tierplan", nil))
				f.self = selfid.NewSource(testsupport.Context(t), func(context.Context) (selfid.Identity, error) {
					return selfid.Identity{}, errors.New("no engine")
				}, f.clk.now)
				f.h = f.build(t)

				if rec := w.call(f, t, e, "svc-own"); rec.code != w.allowed {
					t.Errorf("%s = %d %s, want %d", w.name, rec.code, rec.body, w.allowed)
				}
			})
		}
	})
}

// ownFlag is the field that says a service is the server's own.
type ownFlag struct {
	ID  string `json:"id"`
	Own bool   `json:"own"`
}

func TestOwnServiceReadsAllowed(t *testing.T) {
	t.Parallel()
	cfg := swConfig(swTasks(0))
	cfg.ServiceLogs = map[string][]dockertest.FakeServiceLogLine{"svc-web": {svcLine("w1", "node-1", 10, "GET /health 200")}}
	f := newEnvFix(t, cfg)
	f.clusters = envs.NewClusters(f.svc, f.snaps, envs.ClusterOptions{Now: f.clk.now})
	f.svc.WithClusters(f.clusters)
	ticks := newManualTicks()
	f.statsHub = api.NewStatsHub(f.agg, api.StatsHubOptions{NewTicker: ticks.newTicker, Log: slog.New(slog.DiscardHandler)})
	t.Cleanup(f.statsHub.Close)
	f.h = f.build(t)
	e := f.add(t)
	awaitOnline(t, f.mon, e.ID)
	f.runsAs(t, selfid.Identity{ServiceID: "svc-web", ServiceName: "web"})

	list := decode[struct {
		Items []ownFlag `json:"items"`
	}](t, f.get(t, e, "services"))
	own := map[string]bool{}
	for _, it := range list.Items {
		own[it.ID] = it.Own
	}
	if len(own) != 2 || !own["svc-web"] || own["svc-db"] {
		t.Errorf("list own = %v, want true for svc-web and false for svc-db", own)
	}
	for _, path := range []string{"services/svc-web", "services/svc-web/spec"} {
		rec := f.get(t, e, path)
		var body map[string]any
		if err := json.Unmarshal(rec.body, &body); err != nil || rec.code != http.StatusOK || body["own"] != true {
			t.Errorf("GET %s = %d %s, want 200 with own true", path, rec.code, rec.body)
		}
	}
	for _, path := range []string{"services/svc-db", "services/svc-db/spec"} {
		rec := f.get(t, e, path)
		var body map[string]any
		if err := json.Unmarshal(rec.body, &body); err != nil || rec.code != http.StatusOK || body["own"] != false {
			t.Errorf("GET %s = %d %s, want 200 with own false", path, rec.code, rec.body)
		}
	}
	for _, path := range []string{
		"services/svc-web/inspect", "services/svc-web/tasks",
		"services/svc-web/logs?sid=" + sidA + "&tail=50&until=" + svcT0.Add(time.Minute).Format(time.RFC3339Nano),
	} {
		if rec := f.get(t, e, path); rec.code != http.StatusOK {
			t.Errorf("GET %s = %d %s, want 200", path, rec.code, rec.body)
		}
	}
	stats := openSSE(t, f.authFixture, "/api/env/"+e.ID+"/services/svc-web/stats/stream", f.cookie, "")
	if stats.status0() != http.StatusOK {
		t.Errorf("stats stream = %d %s, want 200", stats.status0(), stats.bodyString())
	}
}

// ownRotateUser and ownRotateService are a user of a rotated object in the preview and in the answer, as far as these tests read
// them.
type ownRotateUser struct {
	ServiceID string         `json:"serviceId"`
	Stack     string         `json:"stack"`
	Skipped   bool           `json:"skipped"`
	Code      string         `json:"code"`
	Current   map[string]any `json:"current"`
	Next      map[string]any `json:"next"`
}

type ownRotateService struct {
	ServiceID string `json:"serviceId"`
	Stack     string `json:"stack"`
	State     string `json:"state"`
	Code      string `json:"code"`
}

// A rotation of a secret or a config leaves the service TierPlan runs in on the old object, as it leaves a stack's.
func TestRotateSkipsTheOwnService(t *testing.T) {
	t.Parallel()
	for _, obj := range []struct{ kind, id string }{{"secrets", "sec-db"}, {"configs", "cfg-app"}} {
		// svc-worker is a service made by hand; svc-shop is a stack's, and is skipped either way.
		for placement, c := range map[string]struct {
			own     string
			skipped int
			moved   []string
		}{
			"made by hand": {own: "svc-worker", skipped: 2, moved: []string{"svc-api"}},
			"in a stack":   {own: "svc-shop", skipped: 1, moved: []string{"svc-api", "svc-worker"}},
		} {
			t.Run(obj.kind+" "+placement, func(t *testing.T) {
				t.Parallel()
				f, e := rotateEnv(t, rotateServices()...)
				f.runsAs(t, selfid.Identity{ServiceID: c.own})

				rec := f.rotateCall(t, e, obj.kind, obj.id, "rotate/preview", `{}`)
				if rec.code != http.StatusOK {
					t.Fatalf("preview = %d %s", rec.code, rec.body)
				}
				preview := decode[struct {
					Users   []ownRotateUser `json:"users"`
					Skipped int             `json:"skipped"`
				}](t, rec)
				if preview.Skipped != c.skipped || len(preview.Users) != 3 {
					t.Errorf("preview = %+v, want 3 users and %d skipped", preview, c.skipped)
				}
				for _, u := range preview.Users {
					if u.ServiceID != c.own {
						if u.Code != "" {
							t.Errorf("preview user %+v, want no code", u)
						}
						continue
					}
					if !u.Skipped || u.Code != "own_service" || u.Stack != "" || u.Current != nil || u.Next != nil {
						t.Errorf("preview of the own service = %+v, want skipped with own_service and no stack or spec", u)
					}
				}

				rec = f.rotateCall(t, e, obj.kind, obj.id, "rotate", rotateBody("another value", `,"removeOld":true`))
				if rec.code != http.StatusOK {
					t.Fatalf("rotate = %d %s", rec.code, rec.body)
				}
				done := decode[struct {
					Services   []ownRotateService `json:"services"`
					Skipped    int                `json:"skipped"`
					Updated    int                `json:"updated"`
					OldRemoved bool               `json:"oldRemoved"`
					RemoveCode string             `json:"removeCode"`
				}](t, rec)
				if done.Skipped != c.skipped || done.Updated != len(c.moved) || done.OldRemoved || done.RemoveCode != "object_in_use" {
					t.Errorf("rotate = %+v, want %d updated, %d skipped and the old object in use", done, len(c.moved), c.skipped)
				}
				for _, s := range done.Services {
					if s.ServiceID == c.own && (s.State != "skipped" || s.Code != "own_service" || s.Stack != "") {
						t.Errorf("own service = %+v, want skipped with own_service", s)
					}
				}
				var moved []string
				for _, u := range f.fake.ServiceUpdates() {
					moved = append(moved, u.ServiceID)
				}
				slices.Sort(moved)
				if !slices.Equal(moved, c.moved) {
					t.Errorf("updated services = %v, want %v", moved, c.moved)
				}
			})
		}
	}
}
