// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/gitsync"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/selfid"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func gitsyncTokenHash(token string) string { return gitsync.TokenHash(token) }

// The webhook receiver, POST /hooks/git/{token} (plan 09-22, GIT-05, D-15, T-09-66 to T-09-70). Nothing a request says
// is believed: a delivery that proves itself makes the stack check its repository, and that is all.

// snapshots counts the revisions of the stack, which a deploy would add to.
func (h *hookFix) snapshots(t *testing.T) int {
	t.Helper()
	var n int
	if err := h.f.st.Read.QueryRow(`SELECT count(*) FROM stack_snapshots WHERE stack_id = ?`, h.stackID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// pendingSnapshots counts the revisions of the stack that have no outcome yet, which a deploy in progress would add to.
func (h *hookFix) pendingSnapshots(t *testing.T) int {
	t.Helper()
	var n int
	if err := h.f.st.Read.QueryRow(`SELECT count(*) FROM stack_snapshots WHERE stack_id = ? AND outcome = 'pending'`, h.stackID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestWebhookTriggersCheck is the tracer: a push to GitHub reaches TierPlan through a signed delivery and the stack shows
// behind, with nothing deployed by the webhook.
func TestWebhookTriggersCheck(t *testing.T) {
	t.Parallel()
	h := newOpenHookFix(t)
	wh := h.makeWebhook(t, "github", "")
	revisions := h.snapshots(t)
	if got := h.readGit(t, h.admin, h.stackID); got.Status != "unknown" {
		t.Fatalf("before any check the status is %q, want unknown", got.Status)
	}

	head := h.repo.Commit(t, map[string]string{"stacks/web/web.env": "A=pushed\n"}, "push to web")
	body := `{"ref":"refs/heads/main","after":"` + head + `"}`
	rec := h.deliver(t, wh.token(), body, githubSig(wh.Secret, body))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("delivery: %d %s, want 202", rec.Code, rec.Body)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("the 202 carries a body: %q", rec.Body)
	}
	h.awaitChecks(t)

	got := h.readGit(t, h.admin, h.stackID)
	if got.Status != "behind" || got.Behind != 1 || got.HeadSha != head {
		t.Errorf("after the delivery = %+v, want behind by 1 at %s", got, head)
	}
	if n := h.snapshots(t); n != revisions {
		t.Errorf("revisions = %d, want %d: a webhook never deploys", n, revisions)
	}
	var last, result string
	if err := h.f.st.Read.QueryRow(`SELECT COALESCE(webhook_last_at, 0), webhook_last_result FROM stack_git WHERE stack_id = ?`, h.stackID).Scan(&last, &result); err != nil {
		t.Fatal(err)
	}
	if last == "0" || result != "accepted" {
		t.Errorf("last delivery = %q %q, want the time and accepted", last, result)
	}
}

// TestWebhookNoOracle: an unknown token, a bad signature and a paused webhook look the same to the caller.
func TestWebhookNoOracle(t *testing.T) {
	t.Parallel()
	h := newOpenHookFix(t)
	h.f.addUser(t, "envadmin", false)
	h.f.addEnvRole(t, "envadmin", h.env, "admin")
	cookie, csrf := h.f.signIn(t, "envadmin", false)
	rec, wh := h.createWebhook(t, credentialUser{cookie, csrf}, `{"flavour":"github"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create webhook: %d %s", rec.Code, rec.Body)
	}
	body := `{"zen":"x"}`

	unknown := h.deliver(t, strings.Repeat("A", 43), body, githubSig(wh.Secret, body))
	badSig := h.deliver(t, wh.token(), body, githubSig("another secret", body))
	noSig := h.deliver(t, wh.token(), body, nil)

	// The owner stops being an Admin of the environment: the next delivery pauses the webhook and answers like the rest.
	if _, err := h.f.st.Write.Exec(`DELETE FROM role_assignments WHERE id = ?`, "ra-envadmin-"+h.env); err != nil {
		t.Fatal(err)
	}
	paused := h.deliver(t, wh.token(), body, githubSig(wh.Secret, body))

	for name, got := range map[string]*httptest.ResponseRecorder{"unknown token": unknown, "bad signature": badSig, "no signature": noSig, "paused": paused} {
		if got.Code != http.StatusNotFound || got.Body.Len() != 0 {
			t.Errorf("%s: %d %q, want 404 with an empty body", name, got.Code, got.Body)
		}
		for _, hdr := range []string{"Cache-Control", "Content-Type", "Content-Length"} {
			if a, b := got.Header().Get(hdr), unknown.Header().Get(hdr); a != b {
				t.Errorf("%s: %s = %q, the unknown token's is %q", name, hdr, a, b)
			}
		}
	}
	var state string
	if err := h.f.st.Read.QueryRow(`SELECT state FROM owned_resources WHERE kind = ? AND resource_id = ?`, gitsync.KindGitWebhook, h.stackID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "paused_lacks_permission" {
		t.Errorf("owned state = %q, want paused_lacks_permission once the owner lost the permission", state)
	}
	// None of them started a check.
	if got := h.readGit(t, h.admin, h.stackID); got.Status != "unknown" || got.CheckedAt != "" {
		t.Errorf("state = %+v, want never checked: no refused request may trigger a check", got)
	}
}

// TestWebhookLimits: the body is capped at 5 MiB before any lookup, and deliveries are limited per address and per token.
func TestWebhookLimits(t *testing.T) {
	t.Parallel()
	h := newHookFix(t)
	wh := h.makeWebhook(t, "github", "")

	big := strings.Repeat("x", 6<<20)
	if rec := h.deliver(t, wh.token(), big, githubSig(wh.Secret, big)); rec.Code != http.StatusRequestEntityTooLarge || rec.Body.Len() != 0 {
		t.Errorf("6 MiB body: %d %q, want 413 and no body", rec.Code, rec.Body)
	}
	if rec := h.deliver(t, strings.Repeat("B", 43), big, nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("6 MiB body to an unknown token: %d, want 413 (the size is judged before any lookup)", rec.Code)
	}
	var recorded int
	if err := h.f.st.Read.QueryRow(`SELECT count(*) FROM stack_git WHERE webhook_last_at IS NOT NULL`).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if recorded != 0 {
		t.Error("a request that was too big was recorded as a delivery")
	}
	almost := strings.Repeat("y", 5<<20)
	if rec := h.deliver(t, wh.token(), almost, githubSig(wh.Secret, almost)); rec.Code != http.StatusAccepted {
		t.Errorf("a body of exactly 5 MiB: %d, want 202", rec.Code)
	}

	// Per token: 10 a minute. The 5 MiB delivery above was the first; 9 more pass, the 11th is refused.
	body := `{}`
	for i := 2; i <= 10; i++ {
		if rec := h.deliver(t, wh.token(), body, githubSig(wh.Secret, body)); rec.Code != http.StatusAccepted {
			t.Fatalf("delivery %d: %d, want 202", i, rec.Code)
		}
	}
	if rec := h.deliver(t, wh.token(), body, githubSig(wh.Secret, body)); rec.Code != http.StatusTooManyRequests || rec.Body.Len() != 0 {
		t.Errorf("11th delivery in a minute: %d %q, want 429 and no body", rec.Code, rec.Body)
	}
	h.release()
	h.awaitChecks(t)

	// Per address: 60 a minute, whatever they name. Another address is not affected.
	g := h
	for i := 1; i <= 60; i++ {
		if rec := g.deliverFrom(t, "198.51.100.7", fmt.Sprintf("%043d", i), body, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("request %d from one address: %d, want 404", i, rec.Code)
		}
	}
	if rec := g.deliverFrom(t, "198.51.100.7", strings.Repeat("C", 43), body, nil); rec.Code != http.StatusTooManyRequests {
		t.Errorf("61st request in a minute from one address: %d, want 429", rec.Code)
	}
	if rec := g.deliverFrom(t, "198.51.100.8", strings.Repeat("C", 43), body, nil); rec.Code != http.StatusNotFound {
		t.Errorf("another address: %d, want 404", rec.Code)
	}
	// The window moves on: a minute later the address has its budget back.
	g.f.clk.t = g.f.clk.t.Add(61 * time.Second)
	if rec := g.deliverFrom(t, "198.51.100.7", strings.Repeat("C", 43), body, nil); rec.Code != http.StatusNotFound {
		t.Errorf("a minute later: %d, want 404", rec.Code)
	}
}

// TestWebhookIgnoresPayload: nothing in the body chooses what is checked. A body that names another branch and a made-up
// commit checks the stack's own ref; a body that is not JSON is accepted the same way; a ping only checks.
func TestWebhookIgnoresPayload(t *testing.T) {
	t.Parallel()
	h := newOpenHookFix(t)
	wh := h.makeWebhook(t, "github", "")
	head := h.repo.Commit(t, map[string]string{"stacks/web/web.env": "A=real\n"}, "the real push")
	revisions, pending := h.snapshots(t), h.pendingSnapshots(t)

	fake := strings.Repeat("ab", 20)
	body := `{"ref":"refs/heads/some-other-branch","after":"` + fake + `","repository":{"clone_url":"https://evil.example/x.git"},"commits":[{"modified":["stacks/web/compose.yaml"]}]}`
	if rec := h.deliver(t, wh.token(), body, githubSig(wh.Secret, body)); rec.Code != http.StatusAccepted {
		t.Fatalf("a payload naming another branch: %d %s, want 202", rec.Code, rec.Body)
	}
	h.awaitChecks(t)
	got := h.readGit(t, h.admin, h.stackID)
	if got.HeadSha != head || got.HeadSha == fake || got.Status != "behind" || got.Ref != "main" {
		t.Errorf("state = %+v, want the head of the stack's own ref %s, never the SHA in the body", got, head)
	}

	// Not JSON at all, with a valid signature.
	junk := "\x00\x01 not json {{{"
	if rec := h.deliver(t, wh.token(), junk, githubSig(wh.Secret, junk)); rec.Code != http.StatusAccepted {
		t.Errorf("a body that is not JSON: %d, want 202", rec.Code)
	}
	h.awaitChecks(t)

	// A ping event: accepted, and it only checks.
	ping := `{"zen":"Keep it logically awesome.","hook_id":1}`
	hdr := githubSig(wh.Secret, ping)
	hdr["X-GitHub-Event"] = "ping"
	if rec := h.deliver(t, wh.token(), ping, hdr); rec.Code != http.StatusAccepted {
		t.Errorf("a ping: %d, want 202", rec.Code)
	}
	h.awaitChecks(t)
	if n := h.snapshots(t); n != revisions {
		t.Errorf("revisions = %d, want %d: nothing a delivery says deploys", n, revisions)
	}
	if n := h.pendingSnapshots(t); n != pending {
		t.Errorf("%d revisions pending, was %d: a webhook started a deploy", n, pending)
	}
}

// TestWebhookEveryFlavourDelivers: each git host's own proof is accepted by its own webhook and by no other.
func TestWebhookEveryFlavourDelivers(t *testing.T) {
	t.Parallel()
	body := `{"event":"push"}`
	for name, tc := range map[string]struct {
		flavour, placement string
		good, bad          func(secret string) map[string]string
	}{
		"gitlab": {"gitlab", "", func(s string) map[string]string { return map[string]string{"X-Gitlab-Token": s} },
			func(string) map[string]string { return map[string]string{"X-Gitlab-Token": "wrong"} }},
		"gitea": {"gitea", "", func(s string) map[string]string {
			m := githubSig(s, body)
			return map[string]string{"X-Gitea-Signature": strings.TrimPrefix(m["X-Hub-Signature-256"], "sha256=")}
		}, func(string) map[string]string { return githubSig("wrong", body) }},
		"generic in the address": {"generic", "path", func(string) map[string]string { return nil }, nil},
		"generic with a header": {"generic", "header", func(s string) map[string]string { return map[string]string{"Authorization": "Bearer " + s} },
			func(string) map[string]string { return map[string]string{"Authorization": "Bearer wrong"} }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newOpenHookFix(t)
			wh := h.makeWebhook(t, tc.flavour, tc.placement)
			if tc.bad != nil {
				if rec := h.deliver(t, wh.token(), body, tc.bad(wh.Secret)); rec.Code != http.StatusNotFound {
					t.Errorf("a wrong proof: %d, want 404", rec.Code)
				}
			}
			if rec := h.deliver(t, wh.token(), body, tc.good(wh.Secret)); rec.Code != http.StatusAccepted {
				t.Fatalf("a right proof: %d %s, want 202", rec.Code, rec.Body)
			}
			h.awaitChecks(t)
			if got := h.readGit(t, h.admin, h.stackID); got.CheckedAt == "" {
				t.Errorf("state = %+v, want the stack checked", got)
			}
		})
	}
}

// TestWebhookAuditAndLogs: an accepted delivery and a bad signature on a known webhook are audited, an unknown token is
// not, and neither the audit rows nor any log line hold the address, the token, the secret or a signature.
func TestWebhookAuditAndLogs(t *testing.T) {
	t.Parallel()
	h := newOpenHookFix(t)
	wh := h.makeWebhook(t, "github", "")
	body := `{"ref":"refs/heads/main"}`
	good := githubSig(wh.Secret, body)
	bad := githubSig("another secret", body)

	if rec := h.deliver(t, strings.Repeat("D", 43), body, good); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown token: %d", rec.Code)
	}
	if rec := h.deliver(t, wh.token(), body, bad); rec.Code != http.StatusNotFound {
		t.Fatalf("bad signature: %d", rec.Code)
	}
	if rec := h.deliver(t, wh.token(), body, good); rec.Code != http.StatusAccepted {
		t.Fatalf("good delivery: %d", rec.Code)
	}
	h.awaitChecks(t)

	delivered := h.f.auditRowsOf(t, audit.ActionGitWebhookDelivered)
	rejected := h.f.auditRowsOf(t, audit.ActionGitWebhookRejected)
	if len(delivered) != 1 || len(rejected) != 1 {
		t.Fatalf("audit rows: %d delivered, %d rejected, want 1 and 1 (an unknown token writes nothing)", len(delivered), len(rejected))
	}
	for _, r := range append(delivered, rejected...) {
		if r.TargetType != "stack" || r.TargetID != h.stackID || r.EnvID != h.env || r.Details["stack"] != "web" || r.Details["flavour"] != "github" {
			t.Errorf("audit row = %+v, want the stack, its environment, its name and the flavour", r)
		}
	}
	if rejected[0].Result != "failure" || rejected[0].Details["reason"] != "bad_signature" || delivered[0].Result != "success" {
		t.Errorf("results = %q (%v) and %q, want failure bad_signature and success", rejected[0].Result, rejected[0].Details, delivered[0].Result)
	}
	if got := h.f.audits(t, audit.ActionGitWebhookDelivered)[0]; got.ActorType != "system" || got.ActorID != "system:webhook" {
		t.Errorf("actor = %s %s, want system system:webhook", got.ActorType, got.ActorID)
	}

	// The whole audit log, the logs and every answer are free of what must stay secret.
	rows, err := h.f.st.Read.Query(`SELECT action || ' ' || target_id || ' ' || COALESCE(reason, '') || ' ' || COALESCE(details, '') || ' ' || COALESCE(user_agent, '') FROM audit_log`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var dump strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		dump.WriteString(line + "\n")
	}
	dump.WriteString(h.f.logs.String())
	for what, secret := range map[string]string{
		"the token": wh.token(), "the secret": wh.Secret, "the address": wh.URL, "the signature": good["X-Hub-Signature-256"],
		"the wrong signature": bad["X-Hub-Signature-256"], "the token hash": gitsyncTokenHash(wh.token()),
	} {
		if strings.Contains(dump.String(), secret) {
			t.Errorf("the audit log or the logs hold %s", what)
		}
	}
	// After the show-once answer nothing returns them: the git route is free of them too.
	rec := h.f.credCall(t, h.admin, http.MethodGet, h.gitRoute(h.stackID), "")
	for what, secret := range map[string]string{"the token": wh.token(), "the secret": wh.Secret} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("the git summary holds %s", what)
		}
	}
}

// TestWebhookRejectionsSpendNothing: a caller who holds only a webhook's address cannot use up the budget the real git
// host delivers with, flood the audit log or overwrite the delivery state shown on the Git tab (WR-D01). Rejections are
// bounded by the per-address limit, their audit rows are sampled, and they answer like an unknown token even when sampled
// out (no 429 oracle).
func TestWebhookRejectionsSpendNothing(t *testing.T) {
	t.Parallel()
	h := newOpenHookFix(t)
	wh := h.makeWebhook(t, "github", "")
	body := `{}`
	bad := githubSig("not the secret", body)
	unknown := h.deliverFrom(t, "198.51.100.1", strings.Repeat("E", 43), body, bad)

	// 40 rejections from 40 addresses: more than the 10 a minute a delivery is allowed.
	for i := 0; i < 40; i++ {
		rec := h.deliverFrom(t, fmt.Sprintf("203.0.113.%d", i+1), wh.token(), body, bad)
		if rec.Code != unknown.Code || rec.Body.Len() != unknown.Body.Len() || rec.Header().Get("Cache-Control") != unknown.Header().Get("Cache-Control") {
			t.Fatalf("rejection %d: %d %q, want what an unknown token gets: %d %q", i, rec.Code, rec.Body, unknown.Code, unknown.Body)
		}
	}
	if n := len(h.f.auditRowsOf(t, audit.ActionGitWebhookRejected)); n != 3 {
		t.Errorf("%d rejected-delivery rows after 40 rejections in a minute, want the sample of 3", n)
	}
	var recorded int
	if err := h.f.st.Read.QueryRow(`SELECT count(*) FROM stack_git WHERE webhook_last_at IS NOT NULL`).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if recorded != 0 {
		t.Error("a rejected request overwrote the webhook's last delivery")
	}
	// The real delivery still gets its full budget of 10 a minute.
	good := githubSig(wh.Secret, body)
	for i := 1; i <= 10; i++ {
		if rec := h.deliver(t, wh.token(), body, good); rec.Code != http.StatusAccepted {
			t.Fatalf("real delivery %d after the flood: %d, want 202", i, rec.Code)
		}
	}
	h.awaitChecks(t)
}

// TestWebhookUserAgentCutOnARuneBoundary: the sender's User-Agent is kept in the audit row at 200 bytes without splitting
// a character (IN-D01).
func TestWebhookUserAgentCutOnARuneBoundary(t *testing.T) {
	t.Parallel()
	h := newOpenHookFix(t)
	wh := h.makeWebhook(t, "github", "")
	body := `{}`
	hdr := githubSig("not the secret", body)
	hdr["User-Agent"] = strings.Repeat("a", 199) + "é€" // the 2-byte é straddles byte 200
	if rec := h.deliver(t, wh.token(), body, hdr); rec.Code != http.StatusNotFound {
		t.Fatalf("rejected delivery: %d", rec.Code)
	}
	rows := h.f.auditRowsOf(t, audit.ActionGitWebhookRejected)
	if len(rows) != 1 {
		t.Fatalf("%d rejected rows, want 1", len(rows))
	}
	var ua string
	if err := h.f.st.Read.QueryRow(`SELECT COALESCE(user_agent, '') FROM audit_log WHERE action = ?`, audit.ActionGitWebhookRejected).Scan(&ua); err != nil {
		t.Fatal(err)
	}
	if ua != strings.Repeat("a", 199) || !utf8.ValidString(ua) {
		t.Errorf("user agent = %q (%d bytes), want 199 letters and no split character", ua, len(ua))
	}
}

// A push to the repository of the stack TierPlan runs in deploys nothing (SELF-07, D-55), whether a poll finds it or a webhook
// says so: the webhook is accepted as ever, the deploy is refused with own_stack, the stack's sync state says why, and the same
// commit is not tried again. The bell asks nobody for a fix or a review of it: no deploy of that stack is ever run from
// TierPlan, and the stack's page says so.
func TestOwnStackAutomationRefused(t *testing.T) {
	t.Parallel()
	for _, trigger := range []string{"poll", "webhook"} {
		t.Run(trigger, func(t *testing.T) {
			t.Parallel()
			own := selfid.Identity{ContainerID: ownContainerID, ServiceID: "svc-own", ServiceName: "web_tierplan", StackNamespace: "web"}
			a := newAutoFixTuned(t, func(f *envFix) {
				f.self = selfid.NewSource(testsupport.Context(t), func(context.Context) (selfid.Identity, error) { return own, nil }, f.clk.now)
				// The bell asks the image updates, which hold the identity, whether a stack is the own one.
				f.updateHeads = newScriptedHeads(map[string]headAnswer{})
			})
			// The swarm holds the server's own service in the stack web. Each question whether a deploy is of TierPlan's own
			// stack asks for that service by its ID, which counts the tries.
			var tried atomic.Int64
			cfg := swarmManagerEngine(selfService("svc-own", "web_tierplan", map[string]string{"com.docker.stack.namespace": "web"}))
			cfg.TasksFollowWrites = true
			cfg.FailRead = func(p string) string {
				if p == "/services/svc-own" {
					tried.Add(1)
				}
				return ""
			}
			a.f.fake.Reconfigure(cfg)
			operator := a.f.asRoleOn(t, "u-operator", a.env, "operator")
			a.turnOn(t, operator)
			hook := &hookFix{gitStackFix: a.gitStackFix, stackID: a.stackID}
			var wh webhookAnswer
			if trigger == "webhook" {
				a.f.inst.Apply(a.f.inst.Name(), "https://example.com")
				wh = hook.makeWebhook(t, "github", "")
			}
			head := a.commitCompose(t, "services:\n  web:\n    image: nginx:1.28\n    env_file: web.env\n", "bump nginx")

			if trigger == "webhook" {
				body := `{"ref":"refs/heads/main","after":"` + head + `"}`
				if rec := hook.deliver(t, wh.token(), body, githubSig(wh.Secret, body)); rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
					t.Fatalf("delivery: %d %s, want 202 with no body", rec.Code, rec.Body)
				}
				for more := true; more; {
					more = testsupport.Await(t, "the check the delivery started ended", a.triggered)
				}
			} else {
				a.poll(t)
			}

			untouched := func(when string) {
				t.Helper()
				got := a.readGit(t, a.admin, a.stackID)
				if got.Status != "error" || got.ReasonCode != "auto_deploy_blocked" || got.ReasonDetail != ownStackSentence || got.DeployedSha == head {
					t.Errorf("%s: git = %+v, want error auto_deploy_blocked with the sentence and nothing deployed", when, got)
				}
				if revs := a.f.revisions(t, a.stackID); len(revs) != 1 {
					t.Errorf("%s: revisions = %+v, want the first alone", when, revs)
				}
				var deploys int
				if err := a.f.st.Read.QueryRow(`SELECT COUNT(*) FROM stack_deploys`).Scan(&deploys); err != nil || deploys != 0 {
					t.Errorf("%s: deploys = %d %v, want none", when, deploys, err)
				}
				if n := len(a.f.jobHub.List(func(jobs.Job) bool { return true })); n != 0 {
					t.Errorf("%s: jobs = %d, want none", when, n)
				}
				if h, held := a.f.stackLocks.Held(a.env); held {
					t.Errorf("%s: the lock is held by %+v", when, h)
				}
				if w := a.f.fake.Writes(); len(w) != 0 {
					t.Errorf("%s: writes = %v, want none", when, w)
				}
			}
			untouched("after the " + trigger)
			if n := tried.Load(); n != 1 {
				t.Errorf("tries = %d, want the one", n)
			}
			a.poll(t)
			untouched("after the next poll")
			if n := tried.Load(); n != 1 {
				t.Errorf("tries after the next poll = %d, want still one: nothing was committed since", n)
			}
			told := func() []string {
				t.Helper()
				rec := a.f.credCall(t, a.admin, http.MethodGet, "/api/environments/warnings", "")
				var body struct {
					Items []autoBellItem `json:"items"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
					t.Fatalf("warnings: %d %s %v", rec.Code, rec.Body, err)
				}
				var out []string
				for _, it := range body.Items {
					if it.StackID == a.stackID {
						out = append(out, it.ID)
					}
				}
				return out
			}
			if got := told(); len(got) != 0 {
				t.Errorf("the bell tells %v of the held commit of TierPlan's own stack, want nothing", got)
			}
			// A repository that cannot be read is still something to put right.
			if _, err := a.f.st.Write.Exec(`UPDATE stack_git_state SET reason_code = 'fetch_failed' WHERE stack_id = ?`, a.stackID); err != nil {
				t.Fatal(err)
			}
			if got := told(); !slices.Equal(got, []string{"git_sync_error"}) {
				t.Errorf("the bell tells %v of a repository that cannot be read, want its sync error", got)
			}
			if _, err := a.f.st.Write.Exec(`UPDATE stack_git_state SET reason_code = 'auto_deploy_blocked' WHERE stack_id = ?`, a.stackID); err != nil {
				t.Fatal(err)
			}

			// What the automation is told: a code of its own, and that trying again changes nothing.
			var version int64
			if err := a.f.st.Read.QueryRow(`SELECT version FROM stack_snapshots WHERE stack_id = ? AND kind = 'draft'`, a.stackID).Scan(&version); err != nil {
				t.Fatal(err)
			}
			p := rbac.OnBehalf("system:gitsync", a.userID(t, "u-operator"))
			_, err := deployerOf(a.f).DeployDraft(testsupport.Context(t), p, a.env, a.stackID, version, "poll")
			var ref *api.DeployRefusal
			if !errors.As(err, &ref) || ref.Code != "own_stack" || ref.Retry || ref.Detail != ownStackSentence {
				t.Errorf("DeployDraft = %v, want the refusal own_stack without retry", err)
			}
		})
	}
}
