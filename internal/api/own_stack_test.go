// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/selfid"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// No page and no token deploys, rolls back, starts, stops or removes the swarm stack or the Compose project TierPlan runs in
// (SELF-06, D-55). The server is one that was deployed from TierPlan: the stack is one it manages. The identity is scripted;
// the engine is a fake, and the router, policy, CSRF guard, store and locks are the real ones.

const (
	ownStackSentence   = "This is the stack TierPlan itself runs in, so it isn't changed from here. To update TierPlan, open Settings > About. Nothing was changed."
	ownProjectSentence = "This is the compose project TierPlan itself runs in, so it isn't changed from here. To update TierPlan, open Settings > About. Nothing was changed."
	ownStackName       = "tierplan"
)

// ownContainerID is the ID of the server's own container.
var ownContainerID = strings.Repeat("ab", 32)

// ownStackFix is a server that runs in the stack named tierplan, which was deployed well twice, so every operation of the
// stack routes is a valid one for it.
type ownStackFix struct {
	f               *envFix
	e               envBody
	admin, operator *roleCaller
	st              stackAnswer
	id              selfid.Identity
	sentence        string
	// sdk counts what the Compose SDK's stand-ins were asked to do on a standalone host; on a swarm it is empty.
	sdk func() string
}

// ownSwarmStack is a swarm whose stack tierplan holds the server.
func ownSwarmStack(t *testing.T) *ownStackFix {
	t.Helper()
	f, e := stackEnv(t, nil)
	o := &ownStackFix{f: f, e: e, sentence: ownStackSentence, sdk: func() string { return "" }}
	o.admin, o.operator = f.caller(t, e, "envadmin-1", "admin"), f.caller(t, e, "operator-1", "operator")
	o.st = newStack(t, o.admin, ownStackName)
	f.deployGood(t, o.operator, o.st.ID, composeWeb128)
	f.deployGood(t, o.operator, o.st.ID, composeWeb129)
	o.id = selfid.Identity{ContainerID: ownContainerID, ServiceID: f.serviceID(t, e, ownStackName+"_web"), ServiceName: ownStackName + "_web", StackNamespace: ownStackName}
	return o
}

// serviceID is the ID of the service of that name on the engine.
func (f *envFix) serviceID(t *testing.T, e envBody, name string) string {
	t.Helper()
	for _, it := range decode[ownRows](t, f.get(t, e, "services")).Items {
		if it.Name == name {
			return it.ID
		}
	}
	t.Fatalf("no service %q", name)
	return ""
}

// ownComposeStack is a standalone host whose Compose project tierplan holds the server.
func ownComposeStack(t *testing.T) *ownStackFix {
	t.Helper()
	f, e, up := standaloneEnv(t, nil)
	calls, down := &hostCalls{}, &downCalls{}
	f.stackStop, f.stackStart, f.stackDown = calls.record("stop"), calls.record("start"), down.run
	f.h = f.build(t)
	o := &ownStackFix{f: f, e: e, sentence: ownProjectSentence}
	o.sdk = func() string {
		_, ups := up.lastProject()
		return fmt.Sprintf("up %d, %v, down %v", ups, calls.seen(), down.seen())
	}
	o.admin, o.operator = f.caller(t, e, "envadmin-1", "admin"), f.caller(t, e, "operator-1", "operator")
	o.st = newStack(t, o.admin, ownStackName)
	f.deployGood(t, o.operator, o.st.ID, composeWeb128)
	f.deployGood(t, o.operator, o.st.ID, composeWeb129)
	f.fake.Reconfigure(ownComposeEngine(ownStackName, o.st.ID))
	o.id = selfid.Identity{ContainerID: ownContainerID, ComposeProject: ownStackName, ComposeService: "web"}
	return o
}

// ownComposeEngine holds the containers of the Compose project, the server's own among them.
func ownComposeEngine(project, stackID string) dockertest.FakeConfig {
	cfg := swarmManagerEngine()
	cfg.SwarmState, cfg.SwarmControl, cfg.NodeRows = "", false, nil
	cfg.Containers = []dockertest.FakeContainer{{
		ID: ownContainerID, Names: []string{"/" + project + "-web-1"}, Image: "nginx", State: "running",
		Labels: map[string]string{
			"com.docker.compose.project": project, "com.docker.compose.service": "web",
			"com.docker.compose.oneoff": "False", "tierplan.stack.id": stackID,
		},
	}}
	return cfg
}

var ownStackTargets = map[string]func(*testing.T) *ownStackFix{"swarm": ownSwarmStack, "standalone": ownComposeStack}

// ownStackOp is one operation of the stack routes: what it needs before it can be asked for, and the request.
type ownStackOp struct {
	name string
	// prepare brings the stack to where the operation is a valid one, before the server knows that it runs there.
	prepare func(t *testing.T, o *ownStackFix)
	// request is the path under the environment and the body. It saves what a person may save first.
	request func(t *testing.T, o *ownStackFix) (path, body string)
}

var ownStackOps = []ownStackOp{
	{name: "deploy", request: func(t *testing.T, o *ownStackFix) (string, string) {
		v := saveCompose(t, o.operator, o.st.ID, "services:\n  web:\n    image: nginx:1.30-alpine\n", `[]`)
		return "stacks/" + o.st.ID + "/deploys", `{"draftVersion":` + itoaT(v) + `}`
	}},
	{name: "roll back", request: func(_ *testing.T, o *ownStackFix) (string, string) { return rollbackPath(o.st.ID), "" }},
	{name: "stop", request: func(_ *testing.T, o *ownStackFix) (string, string) { return stopPath(o.st.ID), "" }},
	{
		name: "start",
		prepare: func(t *testing.T, o *ownStackFix) {
			if _, job := o.f.lifecycle(t, o.operator, stopPath(o.st.ID)); job.State != "done" {
				t.Fatalf("stop before the start = %+v", job)
			}
		},
		request: func(_ *testing.T, o *ownStackFix) (string, string) { return startPath(o.st.ID), "" },
	},
	{name: "remove", request: func(_ *testing.T, o *ownStackFix) (string, string) {
		return removePath(o.st.ID), removeBody(ownStackName, false)
	}},
}

// send asks for the operation as the Admin, who may do all of them.
func (o *ownStackFix) send(path, body string) *httptest.ResponseRecorder {
	return o.admin.do(http.MethodPost, path, body)
}

// state is all that a refused operation must leave as it was: the stack's rows, the jobs, the lock and what was written.
func (o *ownStackFix) state(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT 'stack ' || name || ' stopped ' || stopped FROM stacks ORDER BY name`,
		`SELECT kind || ' seq ' || seq || ' base ' || base_seq || ' version ' || version || ' ' || outcome FROM stack_snapshots ORDER BY kind, seq, id`,
		`SELECT 'deploy ' || id || ' ' || state FROM stack_deploys ORDER BY id`,
	} {
		rows, err := o.f.st.Read.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			b.WriteString(line + "\n")
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	holder, held := o.f.stackLocks.Held(o.e.ID)
	fmt.Fprintf(&b, "jobs %d\nlock held %v %s\nwrites %v\nsdk %s\n",
		len(o.f.jobHub.List(func(jobs.Job) bool { return true })), held, holder.Kind, o.f.fake.Writes(), o.sdk())
	return b.String()
}

// wantOwnStackRefused asserts the 409 own_stack with its sentence, and that nothing is other than before.
func (o *ownStackFix) wantOwnStackRefused(t *testing.T, what string, rec *httptest.ResponseRecorder, before string) {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Errorf("%s = %d %s, want 409 own_stack", what, rec.Code, rec.Body)
	} else if p := problemOf(t, rec); p.Type != "own_stack" || p.Detail != o.sentence {
		t.Errorf("%s = %q %q, want own_stack %q", what, p.Type, p.Detail, o.sentence)
	}
	if after := o.state(t); after != before {
		t.Errorf("%s changed something.\nbefore:\n%s\nafter:\n%s", what, before, after)
	}
}

func TestOwnStackRefused(t *testing.T) {
	t.Parallel()
	for target, fix := range ownStackTargets {
		for _, op := range ownStackOps {
			t.Run(op.name+" "+target, func(t *testing.T) {
				t.Parallel()
				o := fix(t)
				if op.prepare != nil {
					op.prepare(t, o)
				}
				o.f.runsAs(t, o.id)
				path, body := op.request(t, o)
				before := o.state(t)

				o.wantOwnStackRefused(t, op.name, o.send(path, body), before)
			})

			// The engine first did not answer what the server's own container is, and does by the time the lock is taken: the
			// place every deploy, stop, start and removal passes asks again, and takes back what was made for it.
			t.Run(op.name+" "+target+", refused where every operation passes", func(t *testing.T) {
				t.Parallel()
				o := fix(t)
				if op.prepare != nil {
					op.prepare(t, o)
				}
				answers, now := false, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
				o.f.self = selfid.NewSource(testsupport.Context(t), func(context.Context) (selfid.Identity, error) {
					if !answers {
						return selfid.Identity{}, errors.New("the engine did not answer")
					}
					return o.id, nil
				}, func() time.Time { return now })
				taken := false
				o.f.stackBeforeLock = func(string) { answers, taken, now = true, true, now.Add(selfid.RetryAfter) }
				o.f.h = o.f.build(t)
				path, body := op.request(t, o)
				before := o.state(t)

				o.wantOwnStackRefused(t, op.name, o.send(path, body), before)
				if !taken {
					t.Errorf("%s was refused before the lock: this case is about the last question", op.name)
				}
			})
		}

		// A stack a user made and gave TierPlan's own name, before anything of that name ran: refused at its deploy.
		t.Run("a new stack of the own name "+target, func(t *testing.T) {
			t.Parallel()
			o := fix(t)
			const name = "server"
			o.st = newStack(t, o.admin, name)
			if target == "swarm" {
				// The server's own service, under that stack's label as a docker stack deploy makes it.
				cfg := swarmManagerEngine(selfService("svc-own", name+"_tierplan", map[string]string{"com.docker.stack.namespace": name}))
				cfg.TasksFollowWrites = true
				o.f.fake.Reconfigure(cfg)
				o.id.ServiceID, o.id.StackNamespace = "svc-own", name
			} else {
				o.f.fake.Reconfigure(ownComposeEngine(name, ""))
				o.id.ComposeProject = name
			}
			o.f.runsAs(t, o.id)
			before := o.state(t)

			o.wantOwnStackRefused(t, "deploy of a new stack", o.send("stacks/"+o.st.ID+"/deploys", `{"draftVersion":1}`), before)
		})

		// A server that runs elsewhere refuses nothing of a stack that only has the name, and one in a stack of another name
		// refuses nothing of this one.
		for name, elsewhere := range map[string]func(selfid.Identity) selfid.Identity{
			"in a stack of the same name elsewhere": func(id selfid.Identity) selfid.Identity {
				if id.ServiceID != "" {
					id.ServiceID = "svc-of-another-swarm"
				}
				id.ContainerID = strings.Repeat("cd", 32)
				return id
			},
			"in another stack": func(id selfid.Identity) selfid.Identity {
				if id.StackNamespace != "" {
					id.StackNamespace = "other"
				}
				if id.ComposeProject != "" {
					id.ComposeProject = "other"
				}
				return id
			},
		} {
			t.Run("not refused for a server "+name+" "+target, func(t *testing.T) {
				t.Parallel()
				o := fix(t)
				o.f.runsAs(t, elsewhere(o.id))
				if _, job := o.f.lifecycle(t, o.operator, stopPath(o.st.ID)); job.State != "done" {
					t.Errorf("stop = %+v, want it done", job)
				}
			})
		}
	}
}

// A read that does not answer never lets the change through: the answer is the one an engine that does not answer gets, and
// nothing is written. On a swarm only the question reads the own service, so the operation would go through if the question
// took no answer for "not mine"; on a host other reads of the same list fail with it.
func TestOwnStackUnreadable(t *testing.T) {
	t.Parallel()
	for target, fix := range ownStackTargets {
		for _, op := range ownStackOps {
			t.Run(op.name+" "+target, func(t *testing.T) {
				t.Parallel()
				o := fix(t)
				if op.prepare != nil {
					op.prepare(t, o)
				}
				o.f.runsAs(t, o.id)
				path, body := op.request(t, o)
				// The one read the question makes: the own service on a swarm, the project's containers on a host.
				asked := "/services/" + o.id.ServiceID
				cfg := ownComposeEngine(ownStackName, o.st.ID)
				if target == "swarm" {
					cfg = swarmManagerEngine()
					cfg.TasksFollowWrites = true
				} else {
					asked = "/containers/json"
				}
				cfg.FailRead = func(p string) string {
					if p == asked {
						return "the engine does not answer"
					}
					return ""
				}
				// What the deploys made on the fake stays: only how it answers changes.
				o.f.fake.Reconfigure(cfg)
				before := o.state(t)

				rec := o.send(path, body)

				if rec.Code != http.StatusServiceUnavailable || problemOf(t, rec).Type != "environment_offline" {
					t.Errorf("%s = %d %s, want 503 environment_offline", op.name, rec.Code, rec.Body)
				}
				if after := o.state(t); after != before {
					t.Errorf("%s changed something.\nbefore:\n%s\nafter:\n%s", op.name, before, after)
				}
			})
		}
	}
}

// Reads of the own stack stay open (D-55).
func TestOwnStackReadsAllowed(t *testing.T) {
	t.Parallel()
	for target, fix := range ownStackTargets {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			o := fix(t)
			o.f.runsAs(t, o.id)
			saveCompose(t, o.operator, o.st.ID, composeWeb128, `[]`)
			stack := "stacks/" + o.st.ID
			working := `{"files":[{"path":"compose.yaml","content":"services:\n  web:\n    image: nginx:1.28-alpine\n","secret":false}],"vars":[]}`

			for name, ask := range map[string]func() *httptest.ResponseRecorder{
				"detail":  func() *httptest.ResponseRecorder { return o.admin.do(http.MethodGet, stack, "") },
				"draft":   func() *httptest.ResponseRecorder { return o.admin.do(http.MethodGet, stack+"/draft", "") },
				"history": func() *httptest.ResponseRecorder { return o.admin.do(http.MethodGet, stack+"/revisions", "") },
				"review":  func() *httptest.ResponseRecorder { return o.admin.do(http.MethodPost, stack+"/review", `{}`) },
				"render":  func() *httptest.ResponseRecorder { return o.admin.do(http.MethodPost, stack+"/render", working) },
				"drift":   func() *httptest.ResponseRecorder { return o.admin.do(http.MethodGet, stack+"/drift", "") },
				"logs":    func() *httptest.ResponseRecorder { return o.admin.do(http.MethodGet, stack+"/logs/download", "") },
				"removal preview": func() *httptest.ResponseRecorder {
					return o.admin.do(http.MethodGet, removalPreviewPath(o.st.ID), "")
				},
			} {
				rec := ask()
				if rec.Code != http.StatusOK {
					t.Errorf("%s = %d %s, want 200", name, rec.Code, rec.Body)
				}
			}
		})
	}
}

// An image update of the own stack is refused before a revision is made, as own_service (53-04), and not by the last stop of
// a stack's job. A stack that was only found on the engine says so too, in the preview and in the run alike.
func TestOwnStackUpdateRefused(t *testing.T) {
	t.Parallel()

	t.Run("a stack TierPlan manages", func(t *testing.T) {
		t.Parallel()
		s := newShop(t, "web", "api")
		s.move(t, "web", 'b')
		s.move(t, "api", 'b')
		// Both the update service and the stack routes have the identity, so either could refuse.
		s.f.runsAs(t, selfid.Identity{ServiceID: s.f.serviceID(t, s.e, "shop_web"), ServiceName: "shop_web", StackNamespace: "shop"})

		rec := s.operator.do(http.MethodPost, "updates/run", stackRunBody("stack", "shop", nil))

		ownRefusal(t, "update of the own stack", rec.Code, rec.Body.Bytes())
		s.noNewRevision(t, 1)
		if ups := s.f.fake.ServiceUpdates(); len(ups) != 0 {
			t.Errorf("service updates = %+v, want none", ups)
		}
		s.f.previewRefuses(t, s.e, "stack", "shop")
	})

	t.Run("a stack found on the engine", func(t *testing.T) {
		t.Parallel()
		heads := newScriptedHeads(map[string]headAnswer{"team/tp_web": {digest: updDigest('b')}, "team/other_web": {digest: updDigest('b')}})
		stackOf := func(name, stack string) dockertest.FakeService {
			s := plainService(name, 'a')
			s.Labels = map[string]string{"com.docker.stack.namespace": stack}
			s.Spec.Labels = s.Labels
			return s
		}
		f, e := updateEnvOf(t, heads, nil, stackOf("tp_web", "tp"), stackOf("other_web", "other"))
		if rec := f.checkNow(t, e); rec.code != http.StatusOK {
			t.Fatalf("check now: %d %s", rec.code, rec.body)
		}
		f.runsAs(t, selfid.Identity{ServiceID: "svc-tp_web", ServiceName: "tp_web", StackNamespace: "tp"})
		// A caller is made after runsAs, which builds the router again.
		operator := f.caller(t, e, "operator-1", "operator")

		rec := operator.do(http.MethodPost, "updates/run", stackRunBody("stack", "tp", nil))
		ownRefusal(t, "update of the own, unmanaged stack", rec.Code, rec.Body.Bytes())
		f.previewRefuses(t, e, "stack", "tp")

		// Another stack that TierPlan does not manage is adopted first, as before.
		rec = operator.do(http.MethodPost, "updates/run", stackRunBody("stack", "other", nil))
		if rec.Code != http.StatusConflict || problemOf(t, rec).Type != "adopt_first" {
			t.Errorf("update of another stack = %d %s, want 409 adopt_first", rec.Code, rec.Body)
		}
		pre := answerOf[stackPreviewAnswer](t, operator.do(http.MethodGet, "updates/preview?kind=stack&name=other", ""))
		if pre.Offered || pre.Refusal != "adopt_first" {
			t.Errorf("preview of another stack = %+v, want adopt_first", pre)
		}
		if ups := f.fake.ServiceUpdates(); len(ups) != 0 {
			t.Errorf("service updates = %+v, want none", ups)
		}
	})
}

// ownFlagItem is a stack of a list or a page as far as the flag test reads it.
type ownFlagItem struct {
	Name      string `json:"name"`
	Own       bool   `json:"own"`
	Unmanaged *struct {
		Owner string `json:"owner"`
	} `json:"unmanaged"`
}

// ownFlags are the own flags of a list, by stack name, and the owner mark of each unmanaged one.
func ownFlags(t *testing.T, what string, rec *envRec) (own map[string]bool, owner map[string]string) {
	t.Helper()
	if rec.code != http.StatusOK {
		t.Fatalf("%s = %d %s", what, rec.code, rec.body)
	}
	own, owner = map[string]bool{}, map[string]string{}
	// The environment's list has its stacks under items, the fleet's in a group for each environment.
	list := decode[struct {
		Items  []ownFlagItem `json:"items"`
		Groups []struct {
			Stacks []ownFlagItem `json:"stacks"`
		} `json:"groups"`
	}](t, rec)
	items := list.Items
	for _, g := range list.Groups {
		items = append(items, g.Stacks...)
	}
	for _, it := range items {
		own[it.Name] = it.Own
		if it.Unmanaged != nil {
			owner[it.Name] = it.Unmanaged.Owner
		}
	}
	return own, owner
}

// ownFlagsAre asserts the list of the environment and the fleet's list.
func (f *envFix) ownFlagsAre(t *testing.T, e envBody, want map[string]bool) (owner map[string]string) {
	t.Helper()
	for what, path := range map[string]string{"list": "/api/env/" + e.ID + "/stacks", "fleet list": "/api/stacks"} {
		own, marks := ownFlags(t, what, f.req(t, http.MethodGet, path, ""))
		if !maps.Equal(own, want) {
			t.Errorf("%s: own = %v, want %v", what, own, want)
		}
		owner = marks
	}
	return owner
}

func TestOwnStackFlag(t *testing.T) {
	t.Parallel()
	for target, fix := range ownStackTargets {
		t.Run("a managed stack "+target, func(t *testing.T) {
			t.Parallel()
			o := fix(t)
			other := newStack(t, o.admin, "other")
			// How often the own service is asked for by its ID, which the lists never do: they answer from what they read anyway.
			var asked atomic.Int64
			if target == "swarm" {
				cfg := swarmManagerEngine()
				cfg.TasksFollowWrites = true
				cfg.FailRead = func(p string) string {
					if p == "/services/"+o.id.ServiceID {
						asked.Add(1)
					}
					return ""
				}
				o.f.fake.Reconfigure(cfg)
			}
			o.f.runsAs(t, o.id)

			o.f.ownFlagsAre(t, o.e, map[string]bool{ownStackName: true, "other": false})
			for id, want := range map[string]bool{o.st.ID: true, other.ID: false} {
				rec := o.f.get(t, o.e, "stacks/"+id)
				if got := decode[ownFlagItem](t, rec); rec.code != http.StatusOK || got.Own != want {
					t.Errorf("detail of %q = %d own %v, want %v", got.Name, rec.code, got.Own, want)
				}
			}
			if n := asked.Load(); n != 0 {
				t.Errorf("the lists and pages asked the engine for the own service %d times, want none", n)
			}

			// The same names on an environment that does not hold the server are not its stack.
			elsewhere := o.id
			if elsewhere.ServiceID != "" {
				elsewhere.ServiceID = "svc-of-another-swarm"
			}
			elsewhere.ContainerID = strings.Repeat("cd", 32)
			o.f.runsAs(t, elsewhere)
			o.f.ownFlagsAre(t, o.e, map[string]bool{ownStackName: false, "other": false})
		})
	}

	// A stack found on the engine keeps the owner mark it had, which the server's own Docker host gives its own.
	t.Run("an unmanaged stack swarm", func(t *testing.T) {
		t.Parallel()
		in := func(stack string) map[string]string { return map[string]string{"com.docker.stack.namespace": stack} }
		f, e := stackEnv(t, nil, selfService("svc-own", "tp_tierplan", in("tp")), selfService("svc-other", "legacy_web", in("legacy")))
		f.runsAs(t, selfid.Identity{ContainerID: ownContainerID, ServiceID: "svc-own", ServiceName: "tp_tierplan", StackNamespace: "tp"})

		owner := f.ownFlagsAre(t, e, map[string]bool{"tp": true, "legacy": false})

		if owner["tp"] != "tierplan" || owner["legacy"] != "" {
			t.Errorf("owner marks = %v, want tierplan for tp alone", owner)
		}
	})

	t.Run("an unmanaged stack standalone", func(t *testing.T) {
		t.Parallel()
		f, e, _ := standaloneEnv(t, nil)
		cfg := ownComposeEngine("tp", "")
		cfg.Containers = append(cfg.Containers, dockertest.FakeContainer{
			ID: "c-legacy", Names: []string{"/legacy-web-1"}, Image: "nginx", State: "running",
			Labels: map[string]string{"com.docker.compose.project": "legacy", "com.docker.compose.service": "web"},
		})
		f.fake.Reconfigure(cfg)
		f.runsAs(t, selfid.Identity{ContainerID: ownContainerID, ComposeProject: "tp", ComposeService: "web"})

		owner := f.ownFlagsAre(t, e, map[string]bool{"tp": true, "legacy": false})

		if owner["tp"] != "tierplan" || owner["legacy"] != "" {
			t.Errorf("owner marks = %v, want tierplan for tp alone", owner)
		}
	})
}
