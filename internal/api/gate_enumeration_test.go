// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Phase 35, D-22: which paths reach the scan-before-switch gate and which are exempt, and why.

// A swarm stack deploy that changes an image asks the gate the fixture was built with, through StacksDeps.Scan and ops().
func TestGateEnumerationWiring(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := stackEnvTuned(t, func(f *envFix) { f.scanGate = gate })
	admin := f.caller(t, e, "envadmin-1", "admin")
	operator := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "wired")

	f.deployGood(t, operator, st.ID, composeWeb127)

	if n := gate.Judged(); n != 1 {
		t.Fatalf("Judge was called %d times for one swarm deploy, want 1", n)
	}
}

// gateWriteNames are the calls that write an image to an engine or hand a stack to a deploy path. A function of internal/
// (the engine client in internal/dockerx aside) that makes one is listed below, either as gated or as exempt with its reason.
var gateWriteNames = map[string]bool{
	"ServiceUpdate": true, "ServiceSpecUpdate": true, "ServiceCreate": true, "ContainerCreate": true, "ComposeUp": true,
	"DeploySwarm": true, "DeployStandalone": true, "DeploySystem": true,
}

// gateSite is one row of the enumeration: a function as "internal/<path>.go:Func" (a method as "Recv.Func") and why it is
// in the table.
type gateSite struct{ site, reason string }

// gatedSites are the functions that reach an engine write only after the scan-before-switch gate was asked.
var gatedSites = []gateSite{
	{"internal/stackops/deploy_swarm.go:Deps.DeploySwarm", "the swarm deploy's scan step sits between lookup and the first write (plan 35-01); a Rollback input is exempt (D-21)"},
	{"internal/stackops/stackops.go:Deps.up", "the standalone compose up, reached only from the tail that has the scan step before it (plan 35-04)"},
	{"internal/updates/apply_service.go:Applier.updateService", "a swarm service update asks the gate after the pull and before the ServiceUpdate (plan 35-05)"},
	{"internal/updates/apply_container.go:Applier.updateContainer", "a container update asks the gate after the pull and before the create (plan 35-05)"},
	{"internal/api/stackdeploy.go:deployDraft", "every swarm deploy, git auto-deploy and webhook deploy: calls Deps.DeploySwarm without Rollback"},
	{"internal/api/stackdeploy.go:deployStandaloneStack", "every standalone deploy, git auto-deploy and webhook deploy: calls Deps.DeployStandalone without Rollback"},
	{"internal/api/updates_stack.go:stackUpdate.revise", "a stack update (and so a bulk update's stack items): calls the two deploys without Rollback"},
	{"internal/swarmops/create.go:Create", "the Gate hook in commit sits after the image pin and before the first object or service write; the Services page routes set it in a gated environment and run the create in a service_write job under the operation lock (plans 35-25, 35-26)"},
	{"internal/swarmops/apply.go:Apply", "the Gate hook in commit sits after the image pin and before the first object or service write; the Services page routes set it in a gated environment and run the edit in a service_write job under the operation lock (plans 35-25, 35-26); a write that keeps the running digest is not a switch (D-20)"},
}

// exemptSites are the functions that write to an engine and are not a gated deploy or update, each with the reason.
// The list belongs to the image gate, the scan before a switch of a user's image (D-35): it names the writes that the
// gate is not asked about, and says nothing about who may change TierPlan's own service. No refusal of a change of the
// server's own service has an exception: the general paths are never called by the update helper, whose write is the
// narrow one of D-35, one service by the ID in the plan, against the version just read, from the raw spec.
var exemptSites = []gateSite{
	{"internal/api/stackdeploy.go:rollbackStack", "a manual roll back restores a revision that ran, so no new image is switched to (D-21, GATE-05); it sets Rollback: true"},
	{"internal/api/updates_stack.go:rollbackFailedUpdate", "the automatic roll back after a failed stack update restores the revision that ran (D-21, GATE-05); it sets Rollback: true"},
	{"internal/updates/apply_service.go:Applier.rollbackService", "puts a service back on the image it ran before a failed update (D-21, GATE-05)"},
	{"internal/stackops/lifecycle.go:lifecycle.recreate", "a stack start recreates a service from its stored spec, with the image the stack ran (GATE-05)"},
	{"internal/stackops/lifecycle.go:lifecycle.startSwarm", "a stack start scales services back up with the images the stack already ran (GATE-05)"},
	{"internal/stackops/lifecycle.go:lifecycle.stopSwarm", "a stack stop scales services to zero and writes no new image (GATE-05)"},
	{"internal/swarmops/rotate.go:rotation.service", "a rotation re-writes the service with the image it runs, so no image is switched to; it stays exempt by the maintainer's decision of 2026-12-10 (GATE-05)"},
	{"internal/ingressdeploy/enable.go:Service.ensureService", "TierPlan's own ingress service, not a compose stack (D-21, Open Question 3)"},
	{"internal/ingressdeploy/ensure.go:Service.ensureKeepalived", "TierPlan's own keepalived service, not a compose stack (D-21, Open Question 3)"},
	{"internal/ingressdeploy/ensure_standalone.go:Service.runSystemJob", "TierPlan's own ingress on a standalone host, for the ensure loop's redeploy and the way back of its proxy: DeploySystem sets SkipSystem itself (D-21)"},
	{"internal/ingressdeploy/standalone_enable.go:standaloneEnable.systemStep", "TierPlan's own ingress on a standalone host: DeploySystem sets SkipSystem itself (D-21)"},
	{"internal/ingressdeploy/vip_change.go:vipChangeRun.replace", "TierPlan's own virtual IP service, not a compose stack (Open Question 3)"},
	{"internal/ingressdeploy/vip_change.go:vipChangeRun.roll", "TierPlan's own virtual IP service, not a compose stack (Open Question 3)"},
	{"internal/ingressdeploy/vip_enable.go:vipRun.makeService", "TierPlan's own virtual IP service, not a compose stack (Open Question 3)"},
	{"internal/selfupdate/probes.go:askCreate", "the readiness check's question whether a create is let through: it names an image and a container that cannot exist, so nothing is made"},
	{"internal/selfupdate/probes.go:askServiceUpdate", "the readiness check's question whether the update of a service is let through: it names a service and an image that cannot exist, so nothing is changed"},
	{"internal/selfupdate/launch/launch.go:Start", "TierPlan's own update helper, not a compose stack: it runs the image of the server that is running"},
	{"internal/selfupdate/helper/service.go:run.writeSpecUntil", "writes TierPlan's own service: the image of a release whose signature was verified before the update began, the image that ran before it, and its replica count and update settings"},
	{"internal/selfupdate/helper/replace.go:run.create", "TierPlan's own server container, not a compose stack: its image is a TierPlan release whose signature was verified before the update began"},
}

// rollbackSites are the only functions that build a deploy input with Rollback set (D-21): the exemption is the call
// path's, and no request can set it.
var rollbackSites = []string{
	"internal/api/stackdeploy.go:rollbackStack",
	"internal/api/updates_stack.go:rollbackFailedUpdate",
}

// gateFunc is one function of internal/ as the static walk saw it.
type gateFunc struct {
	calls        map[string]bool
	rollbackTrue int
	// literals counts the deploy inputs (stackops.SwarmDeployInput, StandaloneDeployInput) built in the function, and
	// withRollback how many of them set Rollback: true.
	literals, withRollback int
}

// funcName is "Func", or "Recv.Func" for a method.
func funcName(fd *ast.FuncDecl) string {
	name := fd.Name.Name
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return name
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if ix, ok := t.(*ast.IndexExpr); ok {
		t = ix.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + name
	}
	return name
}

// isTrue says whether e is the identifier true.
func isTrue(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "true"
}

// isDeployInput says whether t names a stack deploy input type of stackops.
func isDeployInput(t ast.Expr) bool {
	sel, ok := t.(*ast.SelectorExpr)
	return ok && (sel.Sel.Name == "SwarmDeployInput" || sel.Sel.Name == "StandaloneDeployInput")
}

// walkInternal parses every non-test Go file under internal/ except internal/dockerx, and answers what each function calls
// and where it sets Rollback to true, keyed "internal/<path>.go:Func".
func walkInternal(t *testing.T) map[string]*gateFunc {
	t.Helper()
	root := filepath.Join("..", "..") // internal/api -> the repository root
	out := map[string]*gateFunc{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "internal/dockerx" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		file, perr := parser.ParseFile(fset, p, nil, 0)
		if perr != nil {
			return perr
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fn := &gateFunc{calls: map[string]bool{}}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					switch f := x.Fun.(type) {
					case *ast.SelectorExpr:
						fn.calls[f.Sel.Name] = true
					case *ast.Ident:
						fn.calls[f.Name] = true
					}
				case *ast.CompositeLit:
					rb := false
					for _, el := range x.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Rollback" && isTrue(kv.Value) {
								rb = true
								fn.rollbackTrue++
							}
						}
					}
					if x.Type != nil && isDeployInput(x.Type) {
						fn.literals++
						if rb {
							fn.withRollback++
						}
					}
				case *ast.AssignStmt:
					for i, l := range x.Lhs {
						if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "Rollback" && i < len(x.Rhs) && isTrue(x.Rhs[i]) {
							fn.rollbackTrue++
						}
					}
				}
				return true
			})
			out[rel+":"+funcName(fd)] = fn
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}
	return out
}

// D-22, static half: every function that writes an image to an engine or hands a stack to a deploy path is in the gated
// table or the exempt table with its reason, no table row is stale, and the exemption of a roll back is only ever set by the
// two call paths that are one (D-21). A new caller fails here, naming the table it belongs in.
func TestGateEnumerationStatic(t *testing.T) {
	t.Parallel()
	funcs := walkInternal(t)

	listed := map[string]string{}
	for _, tbl := range []struct {
		name string
		rows []gateSite
	}{{"gated", gatedSites}, {"exempt", exemptSites}} {
		for _, r := range tbl.rows {
			if r.reason == "" {
				t.Errorf("%s row %s has no reason", tbl.name, r.site)
			}
			if prev, dup := listed[r.site]; dup {
				t.Errorf("%s is in both the %s table and the %s table", r.site, prev, tbl.name)
			}
			listed[r.site] = tbl.name
		}
	}

	found := map[string]bool{}
	for site, fn := range funcs {
		var hit []string
		for name := range gateWriteNames {
			if fn.calls[name] {
				hit = append(hit, name)
			}
		}
		if len(hit) == 0 {
			continue
		}
		slices.Sort(hit)
		found[site] = true
		if _, ok := listed[site]; !ok {
			t.Errorf("%s calls %s and is in neither gatedSites nor exemptSites of gate_enumeration_test.go: gate it (and add it to gatedSites) or add it to exemptSites with the reason it is not a deploy or update of a compose stack", site, strings.Join(hit, ", "))
		}
	}
	for site, tbl := range listed {
		if !found[site] {
			t.Errorf("%s is in the %s table but no function of that name calls an engine write or a deploy any more: remove the row", site, tbl)
		}
	}

	// D-21 by call path: the roll backs set Rollback in every deploy input they build, and nobody else sets it.
	for _, site := range rollbackSites {
		fn, ok := funcs[site]
		switch {
		case !ok:
			t.Errorf("%s is not found: a roll back call path was renamed or removed, update rollbackSites", site)
		case fn.literals == 0:
			t.Errorf("%s builds no deploy input literal, so the check of its Rollback has nothing to look at", site)
		case fn.withRollback != fn.literals:
			t.Errorf("%s builds %d deploy inputs and only %d set Rollback: true: a roll back that does not set it would be gated (D-21)", site, fn.literals, fn.withRollback)
		}
	}
	for site, fn := range funcs {
		if fn.rollbackTrue > 0 && !slices.Contains(rollbackSites, site) {
			t.Errorf("%s sets Rollback to true: only rollbackStack and rollbackFailedUpdate may exempt a deploy from the gate (D-21)", site)
		}
	}
}

// gateSeen is what the engine and the environment's lock looked like at one Judge call.
type gateSeen struct {
	// writes is how many service updates, service creates, container creates and compose runs were made since the watch began.
	writes    int
	held      bool
	automatic bool
}

// watchGate makes the gate record, at each Judge, how many writes the engine has had since now (writes counts them) and
// whether the environment's operation lock is held (D-10, D-22). The observation is sent on a channel: it is read after the
// job ended, never judged from the job's goroutine.
func watchGate(gate *stackopstest.FakeScanGate, f *envFix, envID string, writes func() int) *gateWatch {
	base := writes()
	w := &gateWatch{seen: make(chan gateSeen, 8), since: func() int { return writes() - base }}
	gate.OnJudge = func(req stackops.GateRequest) {
		_, held := f.stackLocks.Held(envID)
		w.seen <- gateSeen{writes: w.since(), held: held, automatic: req.Automatic}
	}
	return w
}

// gateWatch is what watchGate records: the observations, and how many writes the engine has had since the watch began.
type gateWatch struct {
	seen  chan gateSeen
	since func() int
}

// engineWrites counts the writes of an image to the fake engine: swarm services written and containers created.
func engineWrites(f *envFix) func() int {
	return func() int {
		return len(f.fake.ServiceUpdates()) + len(f.fake.ServiceCreates()) + len(f.fake.ContainerCreates())
	}
}

// wantJudgedFirst fails unless the gate judged exactly once since before, with the lock held and no write made yet, and with
// the request's Automatic as automatic says: only a deploy a poll or a webhook started is automatic and so can carry no
// override (D-19).
func wantJudgedFirst(t *testing.T, gate *stackopstest.FakeScanGate, before int, w *gateWatch, automatic bool) {
	t.Helper()
	// The counter must see what the path writes, or a zero at Judge would prove nothing.
	if w.since() == 0 {
		t.Error("the path wrote nothing the watch counts, so a clean Judge proves nothing")
	}
	if n := gate.Judged() - before; n != 1 {
		t.Fatalf("Judge was called %d times, want once", n)
	}
	select {
	case s := <-w.seen:
		if s.writes != 0 {
			t.Errorf("the engine had %d writes at Judge, want none: the gate must come before the switch", s.writes)
		}
		if !s.held {
			t.Errorf("the environment's operation lock was not held at Judge (D-10)")
		}
		if s.automatic != automatic {
			t.Errorf("the request's Automatic = %v, want %v", s.automatic, automatic)
		}
	default:
		t.Fatal("Judge ran but recorded nothing")
	}
}

// withGate is the fixture tune that gives the routes the scripted gate.
func withGate(gate *stackopstest.FakeScanGate) func(*envFix) {
	return func(f *envFix) { f.scanGate = gate }
}

// D-22, behavioural half and GATE-01: the ten paths that switch an image each call Judge once for the changed image,
// under the environment's operation lock, before any write to the engine for it.
func TestGateEnumerationPaths(t *testing.T) {
	t.Parallel()
	t.Run("swarm_deploy", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		f, e := stackEnvTuned(t, withGate(gate))
		admin := f.caller(t, e, "envadmin-1", "admin")
		operator := f.caller(t, e, "operator-1", "operator")
		st := newStack(t, admin, "swarmdeploy")
		seen := watchGate(gate, f, e.ID, engineWrites(f))

		f.deployGood(t, operator, st.ID, composeWeb127)

		wantJudgedFirst(t, gate, 0, seen, false)
	})

	t.Run("standalone_deploy", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		f, e, up := standaloneEnvTuned(t, nil, withGate(gate))
		admin := f.caller(t, e, "envadmin-1", "admin")
		operator := f.caller(t, e, "operator-1", "operator")
		st := newStack(t, admin, "solodeploy")
		seen := watchGate(gate, f, e.ID, func() int { _, n := up.lastProject(); return n })

		f.deployGood(t, operator, st.ID, composeWeb127)

		wantJudgedFirst(t, gate, 0, seen, false)
	})

	t.Run("git_auto_deploy", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		a := newAutoFixTuned(t, withGate(gate))
		operator := a.f.asRoleOn(t, "u-operator", a.env, "operator")
		a.turnOn(t, operator)
		seen := watchGate(gate, a.f, a.env, engineWrites(a.f))
		before := gate.Judged()
		a.commitCompose(t, "services:\n  web:\n    image: nginx:1.28\n    env_file: web.env\n", "bump nginx")

		a.checkNow(t, operator, a.stackID, a.ended)
		if job := a.f.awaitDeploy(t, a.lastJob(t)); job.State != "done" {
			t.Fatalf("job = %+v, want it done", job)
		}

		wantJudgedFirst(t, gate, before, seen, true)
	})

	t.Run("webhook_deploy", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		h := newHookFixTuned(t, withGate(gate))
		h.release()
		operator := h.f.asRoleOn(t, "u-operator", h.env, "operator")
		if rec := h.f.credCall(t, operator, http.MethodPut, h.gitRoute(h.stackID)+"/auto-deploy", `{"enabled":true}`); rec.Code != http.StatusOK {
			t.Fatalf("turn on auto-deploy: %d %s", rec.Code, rec.Body)
		}
		h.awaitChecks(t)
		wh := h.makeWebhook(t, "github", "")
		seen := watchGate(gate, h.f, h.env, engineWrites(h.f))
		before := gate.Judged()
		h.repo.Commit(t, map[string]string{"stacks/web/compose.yaml": "services:\n  web:\n    image: nginx:1.28\n    env_file: web.env\n"}, "bump nginx")

		body := `{"ref":"refs/heads/main"}`
		if rec := h.deliver(t, wh.token(), body, githubSig(wh.Secret, body)); rec.Code != http.StatusAccepted {
			t.Fatalf("delivery: %d %s", rec.Code, rec.Body)
		}
		h.awaitChecks(t)
		var jobID string
		if err := h.f.st.Read.QueryRow(`SELECT job_id FROM stack_deploys WHERE stack_id = ? ORDER BY started_at DESC, id DESC LIMIT 1`, h.stackID).Scan(&jobID); err != nil {
			t.Fatalf("the webhook delivery started no deploy: %v", err)
		}
		if job := h.f.awaitDeploy(t, jobID); job.State != "done" {
			t.Fatalf("job = %+v, want it done", job)
		}

		wantJudgedFirst(t, gate, before, seen, true)
	})

	t.Run("stack_update", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		s := newShopWith(t, withGate(gate), "web", "api")
		s.move(t, "web", 'b')
		seen := watchGate(gate, s.f, s.e.ID, engineWrites(s.f))
		before := gate.Judged()

		s.updateStack(t, s.operator, "service", "shop_web", map[string]string{"shop_web": updDigest('b')})

		wantJudgedFirst(t, gate, before, seen, false)
	})

	t.Run("service_update", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
		f, e := updateEnvTuned(t, heads, withGate(gate), nil, plainService("web", 'a'))
		if rec := f.checkNow(t, e); rec.code != http.StatusOK {
			t.Fatalf("check now: %d %s", rec.code, rec.body)
		}
		seen := watchGate(gate, f, e.ID, engineWrites(f))

		rec := f.runUpdate(t, e, "web", map[string]string{"web": updDigest('b')})
		if rec.code != http.StatusAccepted {
			t.Fatalf("update: %d %s", rec.code, rec.body)
		}
		if job := f.awaitUpdate(t, decode[updateRunAnswer](t, rec).JobID); job.State != jobs.JobDone {
			t.Fatalf("job = %s: %+v, want it done", job.State, job.Items)
		}

		wantJudgedFirst(t, gate, 0, seen, false)
	})

	t.Run("container_update", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		heads := newScriptedHeads(map[string]headAnswer{"team/app": {digest: updDigest('b')}})
		f, e := containerEnvWith(t, heads, containerEngine(plainContainer()), func(a *updates.Applier) { a.Scan = gate })
		if rec := f.checkNow(t, e); rec.code != http.StatusOK {
			t.Fatalf("check now: %d %s", rec.code, rec.body)
		}
		seen := watchGate(gate, f, e.ID, engineWrites(f))

		rec := f.req(t, http.MethodPost, "/api/env/"+e.ID+"/updates/run", containerRunBody("app", map[string]string{"app": updDigest('b')}))
		if rec.code != http.StatusAccepted {
			t.Fatalf("update: %d %s", rec.code, rec.body)
		}
		if job := f.awaitUpdate(t, decode[updateRunAnswer](t, rec).JobID); job.State != jobs.JobDone {
			t.Fatalf("job = %s: %+v, want it done", job.State, job.Items)
		}

		wantJudgedFirst(t, gate, 0, seen, false)
	})

	t.Run("bulk_update", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
		f, e := bulkSwarmTuned(t, heads, withGate(gate), nil, plainService("web", 'a'))
		seen := watchGate(gate, f, e.ID, engineWrites(f))

		rec := f.bulkRun(t, bulkItem(e.ID, "service", "web", map[string]string{"web": updDigest('b')}))
		if rec.code != http.StatusAccepted {
			t.Fatalf("bulk update: %d %s", rec.code, rec.body)
		}
		ans := decode[bulkAnswer](t, rec)
		if job := f.awaitUpdate(t, ans.jobOf(t, e.ID)); job.State != jobs.JobDone {
			t.Fatalf("job = %s: %+v, want it done", job.State, job.Items)
		}

		wantJudgedFirst(t, gate, 0, seen, false)
	})

	t.Run("service_create", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		f, e := gatedServiceEnvTuned(t, nil, withGate(gate), editableService(nil))
		admin := f.caller(t, e, "envadmin-1", "admin")
		seen := watchGate(gate, f, e.ID, engineWrites(f))

		waitDone(t, f, jobIDOf(t, admin.create(chatBody(t, nil, nil))))

		wantJudgedFirst(t, gate, 0, seen, false)
	})

	t.Run("service_edit", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		f, e := gatedServiceEnvTuned(t, nil, withGate(gate), editableService(nil))
		operator := f.caller(t, e, "operator-1", "operator")
		seen := watchGate(gate, f, e.ID, engineWrites(f))
		_, body := operator.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })

		waitDone(t, f, jobIDOf(t, operator.apply("svc-api", body)))

		wantJudgedFirst(t, gate, 0, seen, false)
	})
}

// waitDone waits for a service job to end and fails unless it ended done.
func waitDone(t *testing.T, f *envFix, jobID string) {
	t.Helper()
	job, err := f.jobHub.Wait(testsupport.Context(t), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != jobs.JobDone {
		t.Fatalf("job = %s: %+v, want it done", job.State, job.Items)
	}
}

// D-21 and GATE-05: a manual roll back, the automatic roll back after a failed stack update and a stack's stop and start reach
// the engine and never ask the gate. (A roll back restores an image that ran; a stop and a start switch no image.)
func TestGateEnumerationExemptPaths(t *testing.T) {
	t.Parallel()
	t.Run("manual_rollback", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		f, e := stackEnvTuned(t, withGate(gate))
		admin := f.caller(t, e, "envadmin-1", "admin")
		operator := f.caller(t, e, "operator-1", "operator")
		st := newStack(t, admin, "manualrb")
		f.deployGood(t, operator, st.ID, composeWeb127)
		f.deployGood(t, operator, st.ID, composeWeb128)
		judged, writes := gate.Judged(), len(f.fake.ServiceUpdates())

		rec := operator.do(http.MethodPost, rollbackPath(st.ID), "")
		if rec.Code != http.StatusAccepted {
			t.Fatalf("roll back: %d %s", rec.Code, rec.Body)
		}
		started := answerOf[rollbackStarted](t, rec)
		if job := f.awaitDeploy(t, started.JobID); job.State != "done" {
			t.Fatalf("roll back job = %+v, want it done", job)
		}

		if n := len(f.fake.ServiceUpdates()); n <= writes {
			t.Errorf("service updates = %d, want the roll back to have written to the engine (was %d)", n, writes)
		}
		if n := gate.Judged(); n != judged {
			t.Errorf("Judge was called %d times by a manual roll back, want none", n-judged)
		}
	})

	t.Run("update_auto_rollback", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		s := newShopWith(t, func(f *envFix) {
			f.scanGate = gate
			f.stackClock = &instantClock{now: time.Unix(1_700_000_000, 0)}
		}, "web", "api")
		s.move(t, "web", 'b')
		s.rejectNewVersion("web", 'b')
		judged := gate.Judged()

		_, _ = s.startUpdate(t, "stack", "shop")

		revs := s.f.revisions(t, s.st.ID)
		if len(revs) != 3 || revs[2].Outcome != "good" {
			t.Fatalf("revisions = %+v, want the failed update 2 and a good automatic roll back 3", revs)
		}
		if origin, from := s.f.revisionOrigin(t, s.st.ID, 3); origin != "rollback" || from != 1 {
			t.Fatalf("revision 3 = %q restored from %d, want the automatic roll back of #1", origin, from)
		}
		if n := gate.Judged() - judged; n != 1 {
			t.Errorf("Judge was called %d times, want once for the update and none for its roll back", n)
		}
	})

	t.Run("stop_start", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		f, e := stackEnvTuned(t, withGate(gate))
		admin := f.caller(t, e, "envadmin-1", "admin")
		operator := f.caller(t, e, "operator-1", "operator")
		st := newStack(t, admin, "pause")
		f.deployGood(t, operator, st.ID, composeWebAndApi)
		judged, writes := gate.Judged(), len(f.fake.ServiceUpdates())

		f.lifecycle(t, operator, stopPath(st.ID))
		f.lifecycle(t, operator, startPath(st.ID))

		if n := len(f.fake.ServiceUpdates()); n <= writes {
			t.Errorf("service updates = %d, want the stop and the start to have written to the engine (was %d)", n, writes)
		}
		if n := gate.Judged(); n != judged {
			t.Errorf("Judge was called %d times by a stop and a start, want none", n-judged)
		}
	})

	// A service edit that keeps the running digest switches no image (D-20): it answers synchronously and is never judged.
	t.Run("service_edit_same_digest", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		f, e := gatedServiceEnvTuned(t, nil, withGate(gate), editableService(nil))
		operator := f.caller(t, e, "operator-1", "operator")
		_, body := operator.maskedSpec("svc-api", func(spec map[string]any) {
			mode, _ := spec["Mode"].(map[string]any)
			replicated, _ := mode["Replicated"].(map[string]any)
			replicated["Replicas"] = 3
		})

		wantSyncApply(t, f, gate, operator.apply("svc-api", body))
		if ups := f.fake.ServiceUpdates(); len(ups) != 1 || ups[0].Spec.Mode.Replicated == nil || *ups[0].Spec.Mode.Replicated.Replicas != 3 {
			t.Errorf("service updates = %+v, want the one that set three replicas", ups)
		}
	})

	// A rotation of a secret a service uses re-writes the service with the image it runs: exempt by decision (GATE-05).
	t.Run("secret_rotation", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		cfg := swarmManagerEngine(rotateServices()...)
		rotateObjects(&cfg)
		f, e := gatedServiceEnvOf(t, gate, nil, cfg)

		rec := f.rotateCall(t, e, "secrets", "sec-db", "rotate", rotateBody(rotateValue, ""))
		if rec.code != http.StatusOK {
			t.Fatalf("rotate: %d %s", rec.code, rec.body)
		}

		if n := len(f.fake.ServiceUpdates()); n == 0 {
			t.Error("the rotation updated no service, so a zero Judge proves nothing")
		}
		if n := gate.Judged(); n != 0 {
			t.Errorf("Judge was called %d times by a rotation, want none", n)
		}
	})
}
