// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build swarm

package agents_test

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/acme/dns"
	"github.com/ianglennon/tierplan/internal/acme/dns/dnstest"
	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/ingressrender/traefiktest"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The way back of a standalone host's proxy on a real engine (D-18, D-36): swarm's rollback is Docker's work, this one is
// TierPlan's own, with Compose, the image the container had and a host that still holds it.

const (
	// rpProxy is the name Compose gives the one proxy container of the host's project, rpAgent the agent's.
	rpProxy = ingress.ProjectName + "-" + ingress.ProxyComposeService + "-1"
	rpAgent = "tierplan-agent"
	// rpProxyLimit is how long the server waits for the standalone proxy before it takes it back, in place of the product's
	// 5 minutes (server.WithRolloutLimits). A good proxy is ready half a minute after its start, when its first health
	// check and report are due; a broken one is still starting at the limit.
	rpProxyLimit = 90 * time.Second
	// rpWait bounds a wait for something the server or the engine does by itself.
	rpWait = 5 * time.Minute

	rpRoute        = "web.apps.example.com"
	rpBody         = "tp-rollout-route-ok"
	rpBackendImage = "ghcr.io/tp-test/web:1"
	rpBusybox      = "busybox:1.36.1"
)

// rpProxyImage is the proxy image a server of version installs.
func rpProxyImage(version string) string { return ingressdeploy.IngressImage(version) }

// rpFix is a server of the old release with one standalone host: its agent and its proxy run the old release, and the
// proxy serves one route over HTTPS.
type rpFix struct {
	t    *testing.T
	host *dockertest.Node
	srv  *servertest.Server
	env  servertest.Created
	// pulled says that the proxy's images come from the release registry, so that each has a digest. Otherwise they are
	// loaded into a host whose image store gives a loaded image none.
	pulled bool
	ca     *traefiktest.CA
	// domain is the ID of the registered domain, and reserved counts the names held back under it (rounds).
	domain   string
	reserved int
}

// give puts one of the images `make ingress-release-images` builds on the host under the release's name of version: in the
// registry for a host that pulls, so that the host does not hold it, and else in the host's own store.
func (f *rpFix) give(built, version string) {
	f.t.Helper()
	name := rpProxyImage(version)
	sh(f.t, f.host, "docker tag "+built+" "+name)
	if f.pulled {
		pushRelease(f.t, f.host, name)
		sh(f.t, f.host, "docker image rm "+name)
	}
}

func startRPFix(t *testing.T, pulled bool) *rpFix {
	t.Helper()
	// The classic image store gives a loaded image no digest on every engine; the containerd store of Engine 29 gives one.
	daemon := ""
	if !pulled {
		daemon = `{"features":{"containerd-snapshotter":false}}`
	}
	f := &rpFix{t: t, pulled: pulled, ca: traefiktest.NewCA(t)}
	f.host = dockertest.StartHostWith(t, "", daemon)
	loadReleases(t, f.host)
	dumpOnFailure(t, f.host)
	t.Cleanup(func() {
		if t.Failed() {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			out, _ := f.host.Sh(ctx, "docker ps -a; docker logs --tail 40 "+rpProxy+" 2>&1")
			t.Logf("the proxy's last log lines:\n%s", strings.TrimSpace(out))
		}
	})
	for _, image := range []string{"tierplan-ingress:v0.2.0", "tierplan-ingress:v0.2.1", "tierplan-ingress:broken", rpBusybox} {
		dockertest.LoadImage(t, image, f.host)
	}
	startReleaseRegistry(t, f.host)
	sh(t, f.host, "docker tag "+rpBusybox+" "+rpBackendImage)
	pushRelease(t, f.host, rpBackendImage)
	f.give("tierplan-ingress:v0.2.0", oldRelease)

	provider := dnstest.NewFakeProvider()
	provider.AddZone("example.com")
	f.srv = servertest.Start(t, servertest.Options{
		Host: f.host.Gateway, Version: oldRelease,
		// Nothing of the test asks a public certificate authority or DNS provider.
		Env:           map[string]string{"TIERPLAN_ACME_DIRECTORY_URL": "https://127.0.0.1:1/directory"},
		ACMEDNS:       &acme.DNSDeps{Providers: map[string]dns.Factory{"cloudflare": provider.Factory("token")}},
		RolloutLimits: rollout.Limits{ProxyStandalone: rpProxyLimit},
	})
	f.env = f.srv.CreateAgentEnvironment("edge")
	sh(t, f.host, f.env.Install.Standalone.Command)
	f.srv.WaitOnline(f.env.ID, time.Minute)

	f.job("/api/env/"+f.env.ID+"/ingress/enable", map[string]any{}, "/api/env/"+f.env.ID+"/ingress/jobs/")
	f.srv.WaitFor("the proxy to be enrolled and ready", rpWait, func() (bool, string) {
		var st struct {
			Nodes struct{ Enrolled, Ready int } `json:"nodes"`
		}
		raw := f.call(http.MethodGet, "/api/env/"+f.env.ID+"/ingress/status", nil, http.StatusOK, &st)
		return st.Nodes.Enrolled == 1 && st.Nodes.Ready == 1, string(raw)
	})
	f.route()
	return f
}

// call calls the API as the admin, fails the test unless the answer is want, and reads it into out when that is not nil.
func (f *rpFix) call(method, path string, body any, want int, out any) []byte {
	f.t.Helper()
	code, raw := f.srv.Do(method, path, body)
	if code != want {
		f.t.Fatalf("%s %s = %d %s, want %d", method, path, code, raw, want)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			f.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return raw
}

// job starts a job at path, which has to answer 202, and waits until jobs+its ID says that it is done.
func (f *rpFix) job(path string, body any, jobs string) {
	f.t.Helper()
	var started struct {
		JobID string `json:"jobId"`
	}
	f.call(http.MethodPost, path, body, http.StatusAccepted, &started)
	var state, last string
	f.srv.WaitFor("the job of "+path+" to end", rpWait, func() (bool, string) {
		var job struct {
			State string `json:"state"`
		}
		last = string(f.call(http.MethodGet, jobs+started.JobID, nil, http.StatusOK, &job))
		state = job.State
		return state != "running", last
	})
	if state != "done" {
		f.t.Fatalf("the job of %s ended %s: %s", path, state, last)
	}
}

// route gives the host one stack with a route under a domain, with an uploaded certificate, and waits until the proxy
// serves it.
func (f *rpFix) route() {
	t := f.t
	t.Helper()
	env := "/api/env/" + f.env.ID
	var domain struct {
		ID string `json:"id"`
	}
	f.call(http.MethodPost, env+"/ingress/domains", map[string]any{"suffix": "apps.example.com", "token": "token"}, http.StatusCreated, &domain)
	f.domain = domain.ID
	// More than the day a certificate must have left to be served.
	chain, key := f.ca.LeafValidFor(t, 5*24*time.Hour, rpRoute)
	f.call(http.MethodPost, env+"/ingress/certificates/upload", map[string]any{
		"hostname": rpRoute, "certificatePem": string(chain), "privateKeyPem": string(key),
	}, http.StatusCreated, nil)

	compose := "services:\n  web:\n    image: " + rpBackendImage + "\n" +
		"    command: [\"sh\", \"-c\", \"mkdir -p /www && echo " + rpBody + " > /www/index.html && exec httpd -f -p 80 -h /www\"]\n" +
		"    labels:\n      tierplan.ingress.host: " + rpRoute + "\n      tierplan.ingress.port: \"80\"\n"
	var stack struct {
		ID string `json:"id"`
	}
	f.call(http.MethodPost, env+"/stacks", map[string]any{"name": "web", "compose": compose}, http.StatusCreated, &stack)
	var draft struct {
		Version int64 `json:"version"`
	}
	f.call(http.MethodGet, env+"/stacks/"+stack.ID+"/draft", nil, http.StatusOK, &draft)
	deploys := env + "/stacks/" + stack.ID + "/deploys"
	f.job(deploys, map[string]any{"draftVersion": draft.Version}, deploys+"/")
	f.served()
}

// page asks the host's port 443 for the route, with the test CA as the only root.
func (f *rpFix) page() (string, error) {
	tr := &http.Transport{
		TLSClientConfig:   &tls.Config{ServerName: rpRoute, RootCAs: f.ca.Pool(), MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(testsupport.Context(f.t), http.MethodGet, "https://"+net.JoinHostPort(f.host.IP, "443")+"/", nil)
	if err != nil {
		return "", err
	}
	req.Host = rpRoute
	resp, err := (&http.Client{Transport: tr, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("status %d", resp.StatusCode)
	}
	return strings.TrimSpace(string(body)), err
}

// served waits until the route answers with the backend's page.
func (f *rpFix) served() {
	f.t.Helper()
	f.srv.WaitFor("the route "+rpRoute+" to answer", rpWait, func() (bool, string) {
		body, err := f.page()
		return err == nil && body == rpBody, fmt.Sprintf("%q %v", body, err)
	})
}

// proxyView is what the engine says of the proxy container: its ID, the ID of its image and whether it runs.
type proxyView struct {
	Container, Image, State string
}

// proxy reads the proxy container, the zero value while the host has none.
func (f *rpFix) proxy() proxyView {
	f.t.Helper()
	out, err := f.host.Sh(testsupport.Context(f.t), "docker inspect -f '{{.Id}} {{.Image}} {{.State.Status}}' "+rpProxy+" 2>/dev/null")
	fields := strings.Fields(out)
	if err != nil || len(fields) != 3 {
		return proxyView{}
	}
	return proxyView{Container: fields[0], Image: fields[1], State: fields[2]}
}

// containerID is the ID of the container of a name.
func (f *rpFix) containerID(name string) string {
	f.t.Helper()
	return strings.TrimSpace(sh(f.t, f.host, "docker inspect -f '{{.Id}}' "+name))
}

// repoDigests are the references with a digest that the host's engine has for an image.
func (f *rpFix) repoDigests(image string) []string {
	f.t.Helper()
	var out []string
	raw := sh(f.t, f.host, "docker image inspect -f '{{json .RepoDigests}}' "+image)
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &out); err != nil {
		f.t.Fatalf("the digests of %s: %v: %s", image, err, raw)
	}
	return out
}

// runs is the store of the rollout of the server that answers now.
func (f *rpFix) runs() *rollout.Store {
	core := f.srv.Core()
	return rollout.NewStore(core.Store()).WithAudit(core.Audit())
}

// begin writes the rollout of an update from the old release to the new one, as the old server does when it starts one:
// the proxy of the host, then its agent.
func (f *rpFix) begin(agentID, name string) {
	t := f.t
	t.Helper()
	row := func(kind rollout.Kind, image string) rollout.Row {
		return rollout.Row{
			EnvID: f.env.ID, EnvName: "edge", Kind: kind, NodeID: agentID, NodeName: name, ConnectedBefore: true,
			FromVersion: oldRelease, ToVersion: newRelease, ToImage: image,
		}
	}
	runs, ctx := f.runs(), testsupport.Context(t)
	err := runs.InTx(ctx, func(tx *sql.Tx) error {
		return runs.Begin(ctx, tx, rollout.Start{
			UpdateID: "update-to-" + newRelease, Actor: selfupdatewire.Actor{ID: "u1", Name: "admin"}, From: oldRelease, To: newRelease,
			Rows: []rollout.Row{row(rollout.KindProxy, rpProxyImage(newRelease)), row(rollout.KindAgent, agents.AgentImage(newRelease))},
		})
	})
	if err != nil {
		t.Fatalf("write the rollout: %v", err)
	}
}

// rollout reads the run and its row of each kind.
func (f *rpFix) rollout() (run rollout.Run, proxy, agent rollout.Row) {
	f.t.Helper()
	view, err := f.runs().Current(testsupport.Context(f.t))
	if err != nil || view == nil {
		f.t.Fatalf("read the rollout: %+v %v", view, err)
	}
	for _, r := range view.Rows {
		switch r.Kind {
		case rollout.KindProxy:
			proxy = r
		case rollout.KindAgent:
			agent = r
		}
	}
	return view.Run, proxy, agent
}

// awaitRun waits until the run is in state with no way back left to answer, and returns it as it is then.
func (f *rpFix) awaitRun(state rollout.RunState) (rollout.Run, rollout.Row, rollout.Row) {
	f.t.Helper()
	f.srv.WaitFor("the rollout to be "+string(state), rpWait, func() (bool, string) {
		run, proxy, agent := f.rollout()
		said := fmt.Sprintf("run %s; proxy %s %s %s %s; agent %s %s; the container %+v",
			run.State, proxy.State, proxy.Reason, proxy.Note, proxy.Rollback, agent.State, agent.Reason, f.proxy())
		return run.State == state && (state != rollout.RunHalted || proxy.Rollback != ""), said
	})
	return f.rollout()
}

// rounds waits for two passes of the ingress loop over the environment that ended after this call, as the loop records
// them. A name held back under the domain is a change of the ingress, which the loop takes a pass for at once; without
// one it takes a pass each minute.
func (f *rpFix) rounds() {
	f.t.Helper()
	at := func() int64 {
		f.t.Helper()
		row, err := f.srv.Core().Store().RQ.GetIngressDeployState(testsupport.Context(f.t), f.env.ID)
		if err != nil {
			f.t.Fatalf("read the ingress state: %v", err)
		}
		return row.EnsureAt
	}
	for range 2 {
		last := at()
		f.reserved++
		f.call(http.MethodPost, "/api/env/"+f.env.ID+"/ingress/domains/"+f.domain+"/reserved",
			map[string]any{"hostname": fmt.Sprintf("round%d.apps.example.com", f.reserved)}, http.StatusCreated, nil)
		f.srv.WaitFor("a pass of the ingress loop", rpWait, func() (bool, string) {
			now := at()
			return now > last, fmt.Sprintf("the last pass is of %d", now)
		})
	}
}

// TestRolloutProxyRollback updates a standalone host whose proxy cannot take the new release: the new proxy runs and
// never gets ready. The server waits its limit, records the failure, brings the project up again on the image the
// container had, by its digest and, for an image that has none, by its ID, and halts the rollout: the agent of the host is
// not touched and no later pass of the ingress loop writes the proxy. Try again with a good image under the same name then
// finishes the rollout, the proxy first and the agent after it (D-14, D-15, D-18, D-36).
func TestRolloutProxyRollback(t *testing.T) {
	// The cases run one after the other: the version the server reports belongs to the whole process.
	for name, pulled := range map[string]bool{"digest": true, "no digest": false} {
		t.Run(name, func(t *testing.T) { rolloutProxyRollback(t, pulled) })
	}
}

func rolloutProxyRollback(t *testing.T, pulled bool) {
	f := startRPFix(t, pulled)
	list := f.srv.Agents(f.env.ID)
	if len(list) != 1 || list[0].AgentVersion != oldRelease {
		t.Fatalf("agents = %+v, want one at %s", list, oldRelease)
	}
	agentID := list[0].ID
	agentBefore := f.containerID(rpAgent)
	before := f.proxy()
	if before.State != "running" || before.Image == "" {
		t.Fatalf("the proxy before the update = %+v, want it running", before)
	}
	digests := f.repoDigests(before.Image)
	if pulled != (len(digests) > 0) {
		t.Fatalf("the digests of the proxy's image = %v, want some only for a pulled one", digests)
	}

	f.give("tierplan-ingress:broken", newRelease)
	f.begin(agentID, f.host.Hostname)
	f.srv.Restart(newRelease)

	// The broken proxy takes the place of the good one, and nothing answers for the route.
	f.srv.WaitFor("the proxy to be on the new image", rpWait, func() (bool, string) {
		now := f.proxy()
		run, proxy, _ := f.rollout()
		return now.State == "running" && now.Image != before.Image, fmt.Sprintf("%+v; run %s, proxy %s %s", now, run.State, proxy.State, proxy.Reason)
	})
	if body, err := f.page(); err == nil {
		t.Errorf("the route answers %q with the broken proxy, want no answer", body)
	}

	// The limit passes with the proxy still starting, which is a time-out (the contract of 54-04), and it is put back.
	run, row, agentRow := f.awaitRun(rollout.RunHalted)
	if row.State != rollout.StateFailed || row.Reason != rollout.ReasonTimeout || row.Rollback != rollout.RolledBackDone {
		t.Fatalf("the proxy's row = %s %s, way back %s; want failed timeout with the way back done", row.State, row.Reason, row.Rollback)
	}
	// The row names exactly the image the container had: by a digest the host has for it, and else by its ID.
	if pulled {
		_, digest, found := strings.Cut(row.FromImage, "@")
		if !found || row.FromDigest != digest || !slices.ContainsFunc(digests, func(d string) bool { return strings.HasSuffix(d, "@"+digest) }) {
			t.Errorf("the row holds the image %q (digest %q), want one of %v", row.FromImage, row.FromDigest, digests)
		}
	} else if row.FromImage != before.Image || row.FromDigest != "" {
		t.Errorf("the row holds the image %q (digest %q), want the image ID %s", row.FromImage, row.FromDigest, before.Image)
	}
	back := f.proxy()
	if back.Image != before.Image || back.State != "running" {
		t.Fatalf("the proxy after the way back = %+v, want it running the image %s", back, before.Image)
	}
	f.served()
	if agentRow.State != rollout.StateQueued {
		t.Errorf("the agent's row = %s %s, want queued: a halted rollout opens nothing", agentRow.State, agentRow.Reason)
	}

	// Later passes of the loop leave the proxy alone, and the agent stays as it was.
	f.rounds()
	if now := f.proxy(); now != back {
		t.Errorf("the proxy after two more passes of the loop = %+v, want %+v", now, back)
	}
	list = f.srv.Agents(f.env.ID)
	if len(list) != 1 || list[0].AgentVersion != oldRelease || f.containerID(rpAgent) != agentBefore {
		t.Errorf("agents of the halted rollout = %+v, want the same container at %s", list, oldRelease)
	}

	// A good image takes the same name, and the admin tries the proxy again.
	f.give("tierplan-ingress:v0.2.1", newRelease)
	f.call(http.MethodPost, "/api/settings/self-update/rollout/retry",
		map[string]any{"runId": run.ID, "rowId": row.ID, "currentPassword": servertest.AdminPassword}, http.StatusNoContent, nil)
	_, row, agentRow = f.awaitRun(rollout.RunDone)
	if row.State != rollout.StateDone || agentRow.State != rollout.StateDone {
		t.Errorf("rows of the finished rollout: proxy %s %s, agent %s %s; want both done", row.State, row.Reason, agentRow.State, agentRow.Reason)
	}
	after := f.proxy()
	if after.Image == before.Image || after.State != "running" {
		t.Errorf("the proxy after Try again = %+v, want it running another image than %s", after, before.Image)
	}
	if got := strings.TrimSpace(sh(t, f.host, "docker exec "+rpProxy+" /usr/local/bin/tierplan-ingress --version")); got != newRelease {
		t.Errorf("the proxy's version = %q, want %s", got, newRelease)
	}
	f.served()
	f.srv.WaitFor("the agent to run "+newRelease, rpWait, func() (bool, string) {
		rows := f.srv.Agents(f.env.ID)
		return len(rows) == 1 && rows[0].ID == agentID && rows[0].Connected && rows[0].AgentVersion == newRelease, summariseAgents(rows)
	})
}
