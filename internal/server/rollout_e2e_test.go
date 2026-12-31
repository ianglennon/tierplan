// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingress/ingressstore"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/ingressbundle"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// One update of TierPlan and of what it runs, through the HTTP API: a swarm with the proxy, the virtual IP and the agent
// service on it, reached through its manager's agent, while TierPlan runs beside it on a host of its own. The engines and
// the agent are fakes and the clocks are the test's; the releases are the signed fixtures of v0.4.0.

const (
	e2eHost     = "tierplan.example"
	e2ePassword = "correct horse battery"
	// keepalivedHelper is the container whose log says who holds the virtual IP.
	keepalivedHelper = "ka-1"
	agentService     = "tierplan-agent"
	// e2eNode is the ID of the swarm's one node, in the form of swarm's own.
	e2eNode = "n1n1n1n1n1n1n1n1n1n1n1n1n"
)

type e2eFleet struct {
	t *testing.T
	// u is the server before the update, with the data directory and the engine of its own host.
	u *updatable
	// srv and ts are the server that answers now.
	srv *Server
	ts  *httptest.Server
	// clock dates and paces the rollout and the ingress loops; uclock is what the update itself waits by.
	clock, uclock *acmetest.Clock

	// swarm is the engine of the swarm's one node, which the server reaches through its agent.
	swarm        *dockertest.Fake
	envID, token string
	identity     tunneltest.Identity
	agent        *tunneltest.Conn
	control      io.ReadWriteCloser
	// told are the update messages the agent was sent.
	told chan wire.Update
	// seq numbers the lines of the virtual IP's log.
	seq uint64
}

// newE2EFleet makes the fleet around a server of v0.3.0: the swarm's proxy, its virtual IP when vip is set, and its
// agents run v0.3.0 too.
func newE2EFleet(t *testing.T, vip bool) *e2eFleet {
	t.Helper()
	f := &e2eFleet{
		t: t, clock: acmetest.NewClock(time.Now()), uclock: acmetest.NewClock(updateStartedAt), told: make(chan wire.Update, 8),
		swarm: dockertest.NewFake(t, dockertest.FakeConfig{
			Hostname: "node-1", Version: "29.1.0",
			SwarmState: "active", SwarmControl: true, SwarmClusterID: "cluster-1", SwarmNodeID: e2eNode, TasksFollowWrites: true,
			NodeRows: []dockertest.FakeNode{{ID: e2eNode, Hostname: "node-1", Role: "manager", State: "ready", Availability: "active"}},
			Networks: []dockertest.FakeNetwork{{
				ID: "ing1", Name: "ingress", Driver: "overlay", Scope: "swarm", Ingress: true, Subnets: []string{"10.0.0.0/24"},
			}},
			ServiceRows: []dockertest.FakeService{{
				ID: "svc-agent", Name: agentService, Mode: "global", Labels: map[string]string{"tierplan.agent": "true"},
				Image: agents.AgentImage("v0.3.0"),
			}},
			Containers: []dockertest.FakeContainer{{
				ID: keepalivedHelper, Names: []string{"/" + keepalivedHelper}, State: "running", Labels: map[string]string{
					ingress.LabelComponent: ingress.ComponentKeepalived, "com.docker.swarm.service.name": ingress.ServiceNameKeepalived,
				},
			}},
		}),
	}
	f.u = newUpdatable(t, rolloutClock(f.clock), WithJanitorClock(f.clock), updateClock(f.uclock))
	f.srv, f.ts = f.u.srv, f.u.ts
	ctx := testsupport.Context(t)

	// The address agents and proxies dial.
	tx, err := f.srv.Store().Write.BeginTx(ctx, nil)
	check(t, err)
	check(t, f.srv.inst.SetTx(ctx, tx, f.srv.Store().Q.WithTx(tx), "TierPlan", "https://"+e2eHost))
	check(t, tx.Commit())
	f.srv.inst.Apply("TierPlan", "https://"+e2eHost)

	f.addSwarm()

	ing := ingressstore.New(ingressstore.Deps{St: f.srv.store, Vault: f.srv.vault, Notifier: ingress.NewNotifier()})
	_, err = ing.SetEnabled(ctx, f.envID, true, "u1", nil)
	check(t, err)
	want := []string{ingress.ServiceName}
	if vip {
		sealed, err := ing.SealVIPKey(f.envID, []byte(strings.Repeat("k", 32)))
		check(t, err)
		check(t, ing.PutVIP(ctx, ingressstore.VIPConfig{
			EnvID: f.envID, Address: netip.MustParseAddr("192.0.2.50"), PrefixLen: 24, RouterID: 51, RouterDerived: true,
			KeySealed: sealed, KeyGeneration: 1, Enabled: true,
		}))
		want = append(want, ingress.ServiceNameKeepalived)
	}
	// The swarm finishes every update of a service at once, which its status says.
	for _, service := range []string{ingress.ServiceName, ingress.ServiceNameKeepalived, agentService} {
		f.swarm.SetUpdateState(service, "completed", "update completed")
	}
	// The loop makes what is missing at a round in which the manager's engine has answered.
	f.until("the proxy and the virtual IP of v0.3.0 to be made", func() bool {
		for _, service := range want {
			if f.image(service) == "" {
				return false
			}
		}
		return true
	})
	return f
}

// addSwarm makes the swarm's environment and enrols the agent of its manager.
func (f *e2eFleet) addSwarm() {
	f.t.Helper()
	var added struct {
		ID      string `json:"id"`
		Install struct {
			JoinToken string `json:"joinToken"`
		} `json:"install"`
	}
	f.post("/api/environments", map[string]any{"kind": "agent", "name": "Production"}, http.StatusCreated, &added)
	f.envID, f.token = added.ID, added.Install.JoinToken
	f.connect("0.3.0")
}

// connect is the agent dialling the server that answers now, with the version it runs.
func (f *e2eFleet) connect(version string) {
	t := f.t
	t.Helper()
	if f.agent != nil {
		_ = f.agent.WS.CloseNow()
	}
	dialer := &tunneltest.Server{HTTP: f.ts, Clock: tunneltest.NewClock(time.Now())}
	a := tunneltest.Agent{
		Aud: e2eHost, Version: version, LongLived: true,
		Facts: &wire.Facts{
			EngineID: "ENG:node-1", Hostname: "node-1", EngineReachable: true,
			Swarm:  &wire.SwarmFacts{State: "active", NodeID: e2eNode, ClusterID: "cluster-1", Control: true},
			Policy: wire.PolicyFacts{SelfUpdate: true, PrivilegedServices: true},
		},
	}
	if f.identity.AgentID == "" {
		a.Token = f.token
	} else {
		a.Identity = &f.identity
	}
	f.agent = dialer.Dial(t, a)
	if f.agent.Refuse != nil || f.agent.Err != nil {
		t.Fatalf("the agent was not welcomed: %+v %v", f.agent.Refuse, f.agent.Err)
	}
	f.identity = f.agent.Identity
	f.agent.ProxyDocker(t, f.swarm.SocketPath())
	f.control = f.agent.OpenControl(t)
	// The server takes the session and reads the engine behind it in its own time, and the test's clocks would run far
	// ahead of it: it moves on once the swarm has been read through this agent.
	testsupport.Poll(t, testsupport.Deadline, "the server to read the swarm through its agent", func() (bool, string) { // testsupport: external, the engine's answer over the agent's tunnel
		if err := f.srv.clusters.Refresh(testsupport.Context(t), f.envID); err != nil {
			return false, err.Error()
		}
		return true, ""
	})
	go func(r io.Reader, told chan<- wire.Update) {
		lines := bufio.NewScanner(r)
		for lines.Scan() {
			var msg wire.Update
			if json.Unmarshal(lines.Bytes(), &msg) == nil && msg.T == wire.TypeUpdate {
				told <- msg
			}
		}
	}(f.control, f.told)
}

// answer is the agent's answer to the update it was sent.
func (f *e2eFleet) answer(msg wire.Update, ok bool) {
	f.t.Helper()
	res := wire.UpdateResult{T: wire.TypeUpdateResult, ID: msg.ID, OK: ok}
	if !ok {
		res.Error = wire.UpdateErrImageNotOwnRepository
	}
	line, err := json.Marshal(res)
	check(f.t, err)
	_, err = f.control.Write(append(line, '\n'))
	check(f.t, err)
}

// roll is the manager's agent carrying out the update it was told: it writes the agents' service, and the agent that
// comes back runs version.
func (f *e2eFleet) roll(msg wire.Update, version string) {
	f.t.Helper()
	f.answer(msg, true)
	if !f.swarm.ReplaceServiceSpec(agentService, swarm.ServiceSpec{
		Annotations:  swarm.Annotations{Name: agentService, Labels: map[string]string{"tierplan.agent": "true"}},
		TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: msg.Image}},
		Mode:         swarm.ServiceMode{Global: &swarm.GlobalService{}},
	}) {
		f.t.Fatal("there is no agent service")
	}
	f.connect(version)
}

// request sends one request of the admin to the server that answers now.
func (f *e2eFleet) request(method, path string, body any) (int, []byte) {
	f.t.Helper()
	var in io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		check(f.t, err)
		in = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(testsupport.Context(f.t), method, f.ts.URL+path, in)
	check(f.t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", f.u.csrf)
	req.AddCookie(f.u.cookie)
	resp, err := f.ts.Client().Do(req)
	check(f.t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	check(f.t, err)
	return resp.StatusCode, raw
}

func (f *e2eFleet) do(method, path string, body any, status int, into any) {
	f.t.Helper()
	code, raw := f.request(method, path, body)
	if code != status {
		f.t.Fatalf("%s %s: %d %s, want %d", method, path, code, raw, status)
	}
	if into != nil {
		check(f.t, json.Unmarshal(raw, into))
	}
}

func (f *e2eFleet) get(path string, into any) {
	f.t.Helper()
	f.do(http.MethodGet, path, nil, http.StatusOK, into)
}

func (f *e2eFleet) post(path string, body any, status int, into any) {
	f.t.Helper()
	f.do(http.MethodPost, path, body, status, into)
}

// spec is the spec of the swarm's service, when there is one with a container.
func (f *e2eFleet) spec(service string) (swarm.ServiceSpec, bool) {
	f.t.Helper()
	client := &http.Client{Transport: &http.Transport{DialContext: f.swarm.DialContext, DisableKeepAlives: true}}
	req, err := http.NewRequestWithContext(testsupport.Context(f.t), http.MethodGet, "http://docker/services/"+service, nil)
	check(f.t, err)
	resp, err := client.Do(req)
	check(f.t, err)
	defer func() { _ = resp.Body.Close() }()
	var svc swarm.Service
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&svc) != nil || svc.Spec.TaskTemplate.ContainerSpec == nil {
		return swarm.ServiceSpec{}, false
	}
	return svc.Spec, true
}

// image is the image of the swarm's service, without its digest; empty when there is none.
func (f *e2eFleet) image(service string) string {
	f.t.Helper()
	spec, ok := f.spec(service)
	if !ok {
		return ""
	}
	image, _, _ := strings.Cut(spec.TaskTemplate.ContainerSpec.Image, "@")
	return image
}

// e2eView is the progress page's answer.
type e2eView struct {
	Run *struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"run"`
	Rows []struct {
		ID     string `json:"id"`
		Kind   string `json:"kind"`
		State  string `json:"state"`
		Reason string `json:"reason"`
	} `json:"rows"`
}

func (f *e2eFleet) view() e2eView {
	f.t.Helper()
	var v e2eView
	f.get("/api/settings/self-update/rollout", &v)
	return v
}

// parts are the rows of the progress page as "kind state", in their order.
func (f *e2eFleet) parts() []string {
	var out []string
	for _, r := range f.view().Rows {
		out = append(out, strings.TrimSpace(r.Kind+" "+r.State+" "+r.Reason))
	}
	return out
}

func (f *e2eFleet) runState() string {
	v := f.view()
	if v.Run == nil {
		return ""
	}
	return v.Run.State
}

// until lets the coordinator make one pass after another until cond holds: each pass ends when the coordinator waits
// for the next, which is when the clock is moved again.
func (f *e2eFleet) until(what string, cond func() bool) {
	f.t.Helper()
	for range 200 {
		f.clock.AwaitTimer(f.t, rollout.CoordinatorPoll)
		if cond() {
			return
		}
		f.clock.Advance(rollout.CoordinatorPoll)
	}
	f.t.Fatalf("200 passes of the coordinator did not bring %s: the run is %s, its rows %q", what, f.runState(), f.parts())
}

// held is what the virtual IP's helper writes while its node holds the address.
func (f *e2eFleet) held() {
	f.t.Helper()
	f.seq++
	line, err := ingressbundle.VIPEvent{
		Event: ingressbundle.VIPEventState, State: ingressbundle.VIPStateMaster, Node: e2eNode, Seq: f.seq,
	}.MarshalLine()
	check(f.t, err)
	f.swarm.AppendLogs(keepalivedHelper, dockertest.FakeLogLine{Time: f.clock.Now(), Text: string(line)})
}

// begin starts the update to v0.4.0 as the settings page does, and takes the old server through its closing until the
// helper has the update and the stop signal has come.
func (f *e2eFleet) begin() selfupdatewire.Plan {
	t := f.t
	t.Helper()
	u := f.u
	u.run()
	var ready struct {
		Confirmation string `json:"confirmation"`
	}
	f.get("/api/settings/update-readiness", &ready)
	f.post("/api/settings/self-update/start", map[string]any{
		"currentPassword": e2ePassword, "confirmation": ready.Confirmation,
	}, http.StatusAccepted, nil)

	req := u.closed()
	stubExec(t, func() error { return nil })
	ended := make(chan error, 1)
	go func() { ended <- Restart(u.ctx, RestartExec, req) }()
	f.uclock.AwaitTimer(t, time.Second)
	u.stop()
	check(t, testsupport.Await(t, "the old server's process to end", ended))
	check(t, u.srv.unlock())
	// The old process left its last wait on the clock, which is as long as the new server's: it goes, so that final does
	// not take it for that one.
	f.uclock.Advance(time.Second)
	plan, there, err := u.folder.ReadPlan()
	if err != nil || !there {
		t.Fatalf("no plan: %t %v", there, err)
	}
	return plan
}

// boot builds a server of version on the same data directory and engine, as the process that starts next.
func (f *e2eFleet) boot(version, selfID string) {
	t := f.t
	t.Helper()
	setServerVersion(t, version)
	srv, err := Build(context.Background(), testConfig(t, engineEnv(f.u.dir, f.u.fake)), slog.New(slog.DiscardHandler),
		append(noSchedules(), WithSelfContainerID(selfID), rolloutClock(f.clock), WithJanitorClock(f.clock), updateClock(f.uclock),
			WithoutReleaseScheduler(), WithReleaseCheck(ReleaseCheckOptions{Transport: f.u.registry, EmbeddedRoot: releasetest.TrustedRoot()}))...)
	check(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	f.srv, f.ts = srv, serve(t, srv)
}

// bootNew is the start of the new server: its container runs and the old one is stopped.
func (f *e2eFleet) bootNew(plan selfupdatewire.Plan) {
	t := f.t
	t.Helper()
	cfg := f.u.cfg
	cfg.Containers = slices.Clone(cfg.Containers)
	cfg.Containers[0].Names, cfg.Containers[0].State = []string{"/tierplan-" + plan.UpdateID}, "exited"
	cfg.Containers = append(cfg.Containers, dockertest.FakeContainer{
		ID: newServerID, Names: []string{"/tierplan"}, Image: "registry.example/tierplan:0.4.0", ImageID: newImage, State: "running",
		Inspect: dockertest.FakeInspect{ImageID: newImage, Document: ownDocument(newServerID, "tierplan", newImage, f.u.dir, f.u.fake.SocketPath())},
	})
	f.u.fake.Reconfigure(cfg)
	f.boot("v0.4.0", newServerID)
}

// finish is the helper saying how the update ended.
func (f *e2eFleet) finish(plan selfupdatewire.Plan, o selfupdatewire.Outcome, reason selfupdatewire.Reason) {
	f.t.Helper()
	writeResult(f.t, f.u.folder, selfupdatewire.Result{
		UpdateID: plan.UpdateID, JobID: plan.JobID, Outcome: o, Reason: reason, By: selfupdatewire.PartyHelper,
		Step: selfupdatewire.StepObserving, From: plan.From, To: plan.To, Actor: plan.Actor,
		StartedAt: f.clock.Now(), FinishedAt: f.clock.Now(),
	})
}

// final ends the new server's probation with an update that succeeded.
func (f *e2eFleet) final(plan selfupdatewire.Plan) {
	t := f.t
	t.Helper()
	f.uclock.AwaitTimer(t, updatePass)
	f.finish(plan, selfupdatewire.OutcomeUpdated, "")
	f.uclock.Advance(updatePass)
	testsupport.Await(t, "the hold to be lifted", f.srv.update.lifted)
}

// bell are the warnings of the rollout.
func (f *e2eFleet) bell() []string {
	f.t.Helper()
	var answer struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	f.get("/api/warnings", &answer)
	var out []string
	if len(answer.Items) == 0 {
		// A server with its key beside its data always says so: an empty list is a list read wrongly.
		f.t.Fatal("the bell holds nothing at all")
	}
	for _, w := range answer.Items {
		if strings.HasPrefix(w.ID, "rollout_") {
			out = append(out, w.ID)
		}
	}
	return out
}

// audited are the entries of the audit log about updates, as "action by actor", in order.
func (f *e2eFleet) audited() []string {
	f.t.Helper()
	rows, err := f.srv.Store().Read.Query(`SELECT action, actor_name FROM audit_log
		WHERE action LIKE 'update.%' OR action LIKE 'rollout.%' OR action LIKE 'agent.update%' ORDER BY seq`)
	check(f.t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var action, actor string
		check(f.t, rows.Scan(&action, &actor))
		out = append(out, action+" by "+actor)
	}
	check(f.t, rows.Err())
	return out
}

func (f *e2eFleet) wantAudit(want ...string) {
	f.t.Helper()
	if got := f.audited(); !slices.Equal(got, want) {
		f.t.Errorf("the audit log holds\n%q\nwant\n%q", got, want)
	}
}

// stateOf is the state of the run with this ID on record.
func (f *e2eFleet) stateOf(runID string) rollout.RunState {
	f.t.Helper()
	var state string
	check(f.t, f.srv.Store().Read.QueryRow(`SELECT state FROM rollout_runs WHERE id = ?`, runID).Scan(&state))
	return rollout.RunState(state)
}

// decide is one of the three decisions about a halted update.
func (f *e2eFleet) decide(what, kind string) {
	f.t.Helper()
	v := f.view()
	body := map[string]any{"runId": v.Run.ID, "currentPassword": e2ePassword}
	if kind != "" {
		for _, r := range v.Rows {
			if r.Kind == kind && r.State == "failed" {
				body["rowId"] = r.ID
			}
		}
	}
	f.post("/api/settings/self-update/rollout/"+what, body, http.StatusNoContent, nil)
}

// proxyOn and keepalivedOn say whether the service runs the image of version.
func (f *e2eFleet) proxyOn(version string) bool {
	return f.image(ingress.ServiceName) == ingressdeploy.IngressImage(version)
}

func (f *e2eFleet) keepalivedOn(version string) bool {
	return f.image(ingress.ServiceNameKeepalived) == ingressdeploy.KeepalivedImage(version)
}

// An admin asks what an update covers and starts it: the old server leaves the list behind, the new one shows it and
// touches nothing while it is on probation, and once the update is final the proxies, the virtual IP and the agents
// follow in this order.
func TestRolloutEndToEnd(t *testing.T) {
	f := newE2EFleet(t, true)

	var plan struct {
		Environments []struct {
			Name       string `json:"name"`
			ProxyNodes int    `json:"proxyNodes"`
			VIP        bool   `json:"vip"`
			AgentNodes int    `json:"agentNodes"`
		} `json:"environments"`
		Skipped []any `json:"skipped"`
		Manual  []any `json:"manual"`
	}
	f.get("/api/settings/self-update/rollout/plan", &plan)
	if e := plan.Environments; len(e) != 1 || e[0].Name != "Production" || e[0].ProxyNodes != 1 || !e[0].VIP || e[0].AgentNodes != 1 ||
		len(plan.Skipped) != 0 || len(plan.Manual) != 0 {
		t.Fatalf("the list before the start is %+v", plan)
	}
	all := []string{"proxy queued", "keepalived queued", "agent queued"}

	update := f.begin()
	writes := len(f.swarm.ServiceUpdates())
	f.bootNew(update)
	if got := f.runState(); got != "server" {
		t.Errorf("on probation the run is %q, want server", got)
	}
	if got := f.parts(); !slices.Equal(got, all) {
		t.Errorf("on probation the rows are %q, want %q", got, all)
	}
	if got := len(f.swarm.ServiceUpdates()); got != writes || len(f.told) != 0 {
		t.Errorf("on probation %d services were written and %d agents told", got-writes, len(f.told))
	}

	f.final(update)
	f.connect("0.3.0")
	f.clock.AwaitTimer(t, rollout.CoordinatorPoll)
	f.clock.Advance(rollout.SettleAfterStart)

	f.until("the proxy on v0.4.0", func() bool { return f.proxyOn("v0.4.0") })
	if !f.keepalivedOn("v0.3.0") || len(f.told) != 0 {
		t.Errorf("with the proxy under way the virtual IP runs %q and %d agents are told", f.image(ingress.ServiceNameKeepalived), len(f.told))
	}
	f.until("the virtual IP on v0.4.0", func() bool { return f.keepalivedOn("v0.4.0") })
	if got := f.parts(); got[0] != "proxy done" || len(f.told) != 0 {
		t.Errorf("when the virtual IP is written the rows are %q and %d agents are told", got, len(f.told))
	}
	f.held()
	var msg wire.Update
	f.until("the agent to be told", func() bool {
		select {
		case msg = <-f.told:
			return true
		default:
			return false
		}
	})
	if got := f.parts(); got[1] != "keepalived done" || msg.Image != agents.AgentImage("v0.4.0") {
		t.Errorf("the agent is told %q with the rows %q", msg.Image, got)
	}
	f.roll(msg, "0.4.0")
	f.until("the update to be done", func() bool { return f.runState() == "done" })

	if got, want := f.parts(), []string{"proxy done", "keepalived done", "agent done"}; !slices.Equal(got, want) {
		t.Errorf("the rows are %q, want %q", got, want)
	}
	var job struct {
		State string `json:"state"`
	}
	f.get("/api/jobs/"+update.JobID, &job)
	if job.State != "done" {
		t.Errorf("the job is %s, want done", job.State)
	}
	want := []string{
		"update.started by admin",
		"update.completed by admin",
		"rollout.started by admin",
		"agent.updated by system:agent-update",
		"rollout.completed by admin",
	}
	if got := f.audited(); !slices.Equal(got, want) {
		t.Errorf("the audit log holds\n%q\nwant\n%q", got, want)
	}
}

// waits fails unless the progress page has the rows want.
func (f *e2eFleet) waits(when string, want []string) {
	f.t.Helper()
	if got := f.parts(); !slices.Equal(got, want) {
		f.t.Fatalf("%s the rows are %q, want %q", when, got, want)
	}
}

// The hosts can connect to the new server only once its probation is over, so the time they are waited for counts from
// then and not from the start of the process, however long the probation took. It is the same after a plain restart.
func TestRolloutWaitsForTheHostsToComeBack(t *testing.T) {
	queued := []string{"proxy queued", "agent queued"}
	// longest is close to the longest wait of an agent before it dials again.
	const longest = 58 * time.Second
	// later moves the clock on by d and lets the coordinator look.
	later := func(f *e2eFleet, d time.Duration) {
		f.clock.AwaitTimer(f.t, rollout.CoordinatorPoll)
		f.clock.Advance(d)
		f.clock.AwaitTimer(f.t, rollout.CoordinatorPoll)
	}
	updated := func(f *e2eFleet) {
		f.t.Helper()
		f.until("the proxy on v0.4.0", func() bool { return f.proxyOn("v0.4.0") })
		f.roll(f.tellsAgent(), "0.4.0")
		f.until("the update to be done", func() bool { return f.runState() == "done" })
		f.waits("in the end", []string{"proxy done", "agent done"})
	}
	for _, c := range []struct {
		name       string
		held, away time.Duration
	}{
		{"after a probation longer than the settle time", rollout.SettleAfterStart + 5*time.Second, 0},
		{"after a normal probation, by an agent that dials again late", 36 * time.Second, longest},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newE2EFleet(t, false)
			update := f.begin()
			f.bootNew(update)
			f.clock.Advance(c.held)
			f.final(update)
			later(f, c.away)
			f.waits("before the agent is back", queued)
			f.connect("0.3.0")
			updated(f)
		})
	}

	t.Run("after a restart with nothing held", func(t *testing.T) {
		f := newE2EFleet(t, false)
		update := f.begin()
		f.bootNew(update)
		f.final(update)
		check(t, f.srv.Close())
		f.clock.Advance(time.Hour)
		f.boot("v0.4.0", newServerID)
		later(f, longest)
		f.waits("before the agent is back", queued)
		f.connect("0.3.0")
		updated(f)
	})

	t.Run("on the old server, after the probation ended in a rollback", func(t *testing.T) {
		f := halted(t)
		update := f.begin()
		f.bootNew(update)
		f.clock.Advance(rollout.SettleAfterStart + 5*time.Second)
		check(t, f.srv.Close())
		f.finish(update, selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		f.u.fake.Reconfigure(f.u.cfg)
		f.boot("v0.3.0", oldServerID)
		f.swarm.RefuseServiceUpdates(ingress.ServiceName, "")
		f.decide("retry", "proxy")
		later(f, longest)
		f.waits("before the agent is back", queued)
		f.connect("0.2.0")
		f.until("the proxy on v0.3.0", func() bool { return f.proxyOn("v0.3.0") })
	})
}

// halted leaves the fleet where an earlier update of TierPlan stopped: the run from v0.2.0 to the server's v0.3.0 found
// its proxy on v0.2.0, the swarm refused the write, and the agents, still on v0.2.0, wait behind it.
func halted(t *testing.T) *e2eFleet {
	t.Helper()
	f := newE2EFleet(t, false)
	// The run is on record before anything is behind, so that no loop of the server's brings a part along by itself. It
	// stands at the server's step, which holds every part and which nothing carries out, until the fleet is as it should be.
	seedRollout(t, f.srv.Store(), rollout.Run{
		ID: "run-1", UpdateID: "up-1", ActorID: "u1", ActorName: "admin", FromVersion: "v0.2.0", ToVersion: "v0.3.0",
		State: rollout.RunServer, CreatedAt: f.clock.Now(), UpdatedAt: f.clock.Now(),
	}, rollout.Row{
		ID: "r-proxy", EnvID: f.envID, EnvName: "Production", Kind: rollout.KindProxy, NodeID: e2eNode, NodeName: "node-1",
		State: rollout.StateQueued, ServiceName: ingress.ServiceName, FromVersion: "v0.2.0",
		FromImage: ingressdeploy.IngressImage("v0.2.0"), ToVersion: "v0.3.0", ToImage: ingressdeploy.IngressImage("v0.3.0"),
	}, rollout.Row{
		ID: "r-agent", EnvID: f.envID, EnvName: "Production", Kind: rollout.KindAgent, NodeID: f.identity.AgentID,
		NodeName: "node-1", State: rollout.StateQueued, ServiceName: agentService, FromVersion: "v0.2.0",
		FromImage: agents.AgentImage("v0.2.0"), ToVersion: "v0.3.0", ToImage: agents.AgentImage("v0.3.0"),
	})
	f.replace(ingress.ServiceName, ingressdeploy.IngressImage("v0.2.0"))
	f.replace(agentService, agents.AgentImage("v0.2.0"))
	f.connect("0.2.0")
	if !f.swarm.RefuseServiceUpdates(ingress.ServiceName, "boom") {
		t.Fatal("there is no proxy service")
	}
	// Now it goes on, as after the server's own update (D-17).
	check(t, f.srv.rollout.store.Settle(testsupport.Context(t), "v0.3.0", false))
	f.srv.rollout.wake()()
	f.until("the run to halt at the proxy", func() bool { return f.runState() == "halted" })
	if got := f.parts(); len(got) != 2 || !strings.HasPrefix(got[0], "proxy failed") || got[1] != "agent queued" || len(f.told) != 0 {
		t.Fatalf("the halted run's rows are %q and %d agents are told", got, len(f.told))
	}
	if got := f.bell(); len(got) != 1 || !strings.HasPrefix(got[0], "rollout_stopped") {
		t.Errorf("the bell holds %q, want the halted rollout", got)
	}
	return f
}

// replace gives the service another image, as if it had been written that way.
func (f *e2eFleet) replace(service, image string) {
	f.t.Helper()
	spec, ok := f.spec(service)
	if ok {
		spec.TaskTemplate.ContainerSpec.Image = image
		ok = f.swarm.ReplaceServiceSpec(service, spec)
	}
	if !ok {
		f.t.Fatalf("there is no service %s", service)
	}
}

// tellsAgent waits for the agent to be told to update.
func (f *e2eFleet) tellsAgent() wire.Update {
	f.t.Helper()
	var msg wire.Update
	f.until("the agent to be told", func() bool {
		select {
		case msg = <-f.told:
			return true
		default:
			return false
		}
	})
	return msg
}

// ensured lets the ingress loop make a whole round from here. The loop may stand anywhere in its wait, so the first
// move of the clock only brings it to a wait that starts now, and the second ends that one.
func (f *e2eFleet) ensured() {
	f.t.Helper()
	for range 2 {
		f.clock.Advance(ingressdeploy.EnsureTick)
		f.clock.AwaitTimer(f.t, ingressdeploy.EnsureTick)
	}
}

// A halted update waits for a person. Try again, Skip and End each take it further, and the start of another update
// closes it, unless that update is rolled back.
func TestRolloutHaltAndGoOn(t *testing.T) {
	t.Run("try again after another update was rolled back", func(t *testing.T) {
		f := halted(t)

		update := f.begin()
		f.bootNew(update)
		if state := f.stateOf("run-1"); state != rollout.RunSuperseded {
			t.Errorf("with another update started the halted run is %s, want superseded", state)
		}
		check(t, f.srv.Close())
		f.finish(update, selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		f.u.fake.Reconfigure(f.u.cfg)
		f.boot("v0.3.0", oldServerID)
		f.connect("0.2.0")
		if got := f.parts(); f.runState() != "halted" || len(got) != 2 || !strings.HasPrefix(got[0], "proxy failed") {
			t.Fatalf("after the rollback the run is %s with %q, want it halted as before", f.runState(), got)
		}

		f.swarm.RefuseServiceUpdates(ingress.ServiceName, "")
		f.decide("retry", "proxy")
		f.until("the proxy on v0.3.0", func() bool { return f.proxyOn("v0.3.0") })
		f.roll(f.tellsAgent(), "0.3.0")
		f.until("the older update to be done", func() bool { return f.runState() == "done" })
		if state := f.stateOf("run-1"); state != rollout.RunDone {
			t.Errorf("the older update is %s, want done and shown", state)
		}
		if got := f.bell(); !slices.ContainsFunc(got, func(w string) bool { return strings.HasPrefix(w, "rollout_finished") }) {
			t.Errorf("the bell holds %q, want the older update as finished", got)
		}
		if !f.proxyOn("v0.3.0") {
			t.Errorf("the proxy runs %q", f.image(ingress.ServiceName))
		}
		f.wantAudit(
			"rollout.started by admin", "rollout.part_failed by admin",
			"update.started by admin", "rollout.superseded by admin", "update.rolled_back by admin", "rollout.reopened by system:update",
			"rollout.retried by admin", "agent.updated by system:agent-update", "rollout.completed by admin",
		)
	})

	t.Run("skip", func(t *testing.T) {
		f := halted(t)
		f.swarm.RefuseServiceUpdates(ingress.ServiceName, "")
		f.decide("skip", "proxy")
		f.roll(f.tellsAgent(), "0.3.0")
		f.until("the update to be done", func() bool { return f.runState() == "done" })
		if got := f.parts(); len(got) != 2 || !strings.HasPrefix(got[0], "proxy skipped") || got[1] != "agent done" {
			t.Errorf("the rows are %q, want the proxy skipped and the agent done", got)
		}
		// What was skipped keeps its version until the next rollout, over more rounds of the loop than End needs below to
		// bring it along.
		for range 5 {
			f.ensured()
		}
		if !f.proxyOn("v0.2.0") {
			t.Errorf("the skipped proxy runs %q", f.image(ingress.ServiceName))
		}
		if got := f.bell(); len(got) != 1 || !strings.HasPrefix(got[0], "rollout_finished") {
			t.Errorf("the bell holds %q, want the finished rollout", got)
		}
		f.wantAudit(
			"rollout.started by admin", "rollout.part_failed by admin", "rollout.skipped by admin",
			"agent.updated by system:agent-update", "rollout.completed by admin",
		)
	})

	t.Run("end", func(t *testing.T) {
		f := halted(t)
		f.decide("skip", "proxy")
		f.answer(f.tellsAgent(), false)
		f.until("the run to halt at the agent", func() bool { return f.runState() == "halted" })
		// Try again sends the message again: what the updater remembers of the first try does not hold it back.
		f.decide("retry", "agent")
		f.answer(f.tellsAgent(), false)
		f.until("the run to halt at the agent again", func() bool { return f.runState() == "halted" })

		f.swarm.RefuseServiceUpdates(ingress.ServiceName, "")
		f.decide("end", "")
		// The loops take what is behind along, the part that was skipped among it (D-50). The agent is connected all the
		// while: it is sent its update without connecting again.
		f.until("the proxy to follow", func() bool { return f.proxyOn("v0.3.0") })
		f.roll(f.tellsAgent(), "0.3.0")
		if got := f.bell(); len(got) != 1 || !strings.HasPrefix(got[0], "rollout_ended") {
			t.Errorf("the bell holds %q, want the ended rollout", got)
		}
		f.wantAudit(
			"rollout.started by admin", "rollout.part_failed by admin", "rollout.skipped by admin",
			"agent.updated by system:agent-update", "agent.update_failed by system:agent-update", "rollout.part_failed by admin",
			"rollout.retried by admin",
			"agent.updated by system:agent-update", "agent.update_failed by system:agent-update", "rollout.part_failed by admin",
			"rollout.ended by admin", "agent.updated by system:agent-update",
		)
	})
}

// A new server that fails leaves the hosts as they were: the old one says that the update failed at its own step, and
// its loops go on as before.
func TestRolloutServerRollsBack(t *testing.T) {
	f := newE2EFleet(t, false)
	update := f.begin()
	writes := len(f.swarm.ServiceUpdates())
	f.bootNew(update)
	check(t, f.srv.Close())
	f.finish(update, selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
	f.u.fake.Reconfigure(f.u.cfg)
	f.boot("v0.3.0", oldServerID)
	f.connect("0.3.0")

	var v struct {
		Run *struct {
			State string `json:"state"`
		} `json:"run"`
	}
	f.get("/api/settings/self-update/rollout", &v)
	if v.Run != nil && v.Run.State != "failed" {
		t.Errorf("the run is %s, want failed or none", v.Run.State)
	}
	var state string
	check(t, f.srv.Store().Read.QueryRow(`SELECT state FROM rollout_runs WHERE update_id = ?`, update.UpdateID).Scan(&state))
	if state != string(rollout.RunFailed) {
		t.Errorf("the run on record is %s, want failed", state)
	}
	// A round of the loop with the agent back finds nothing to do: the hosts run the server's version.
	f.ensured()
	if got := len(f.swarm.ServiceUpdates()); got != writes || len(f.told) != 0 || f.bell() != nil {
		t.Errorf("%d services were written, %d agents told, the bell holds %q", got-writes, len(f.told), f.bell())
	}
	verdict, err := f.srv.ingressGate.Held(testsupport.Context(t), f.envID, rollout.KindProxy, "")
	if err != nil || verdict.Held {
		t.Errorf("the gate answers %+v %v, want open", verdict, err)
	}
}
