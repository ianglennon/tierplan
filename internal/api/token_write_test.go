// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// A read-write bearer token acts as its owner on the write routes, and a read-only one does not
// (plan 41-17, D-03, TSCP-03, ROADMAP criterion 2). The fixtures are the stack deploy and the
// service scale tests': a fake swarm manager behind the real router, policy, composite
// authenticator, job hub and audit writer. No request here carries a cookie or a CSRF token.

// bearerDo sends one request with a personal token and nothing else: no cookie, no CSRF token.
func (f *authFixture) bearerDo(t *testing.T, secret, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: method, path: path, body: body, headers: map[string]string{"Authorization": "Bearer " + secret}})
}

// mintModeToken makes a token of the given mode ("read" or "write") for the named user through the
// access service and returns its ID and secret. The route's password check is the route's own and is
// proven by TestTokenPasswordReentry; here the token is the given.
func mintModeToken(t *testing.T, f *authFixture, owner, mode string) (id, secret string) {
	t.Helper()
	info, secret, err := f.access.CreateToken(context.Background(), tokenActor(owner), "id-"+owner, access.CreateTokenInput{Name: mode + "-" + owner, Mode: mode})
	if err != nil {
		t.Fatalf("create %s token for %s: %v", mode, owner, err)
	}
	return info.ID, secret
}

// deployableStack makes a stack with a saved draft, as sessions do (stacks.create is Never for a token),
// and returns its ID and the draft's version.
func deployableStack(t *testing.T, f *envFix, e envBody) (stackID string, version int64) {
	t.Helper()
	admin := f.caller(t, e, "envadmin-1", "admin")
	st := newStack(t, admin, "tracer")
	rec := admin.saveDraft(st.ID, saveBody(1, stacks.StarterCompose+"# tuned\n", `[{"name":"WEB_PORT","value":"9090","secret":false}]`))
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	saved := answerOf[saveAnswer](t, rec)
	return st.ID, saved.Version
}

func deployPath(e envBody, stackID string) string {
	return "/api/env/" + e.ID + "/stacks/" + stackID + "/deploys"
}

func scaleRoute(e envBody) string { return "/api/env/" + e.ID + "/services/scale" }

const scaleToFive = `{"targets":[{"serviceId":"svc-web","replicas":5}]}`

func TestWriteTokenDeploysAndScales(t *testing.T) {
	t.Parallel()

	t.Run("deploy", func(t *testing.T) {
		t.Parallel()
		f, e := stackEnv(t, nil)
		stackID, version := deployableStack(t, f, e)
		f.addEnvUser(t, "operator-1", e.ID, "operator")
		_, secret := mintModeToken(t, f.authFixture, "operator-1", "write")

		rec := f.bearerDo(t, secret, http.MethodPost, deployPath(e, stackID), `{"draftVersion":`+itoaT(version)+`}`)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("deploy with a write token: %d %s, want 202", rec.Code, rec.Body)
		}
		var started struct {
			JobID string `json:"jobId"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || started.JobID == "" {
			t.Fatalf("deploy answer = %s (%v)", rec.Body, err)
		}
		if job := f.awaitDeploy(t, started.JobID); job.State != "done" {
			t.Fatalf("job = %+v, want done", job)
		}
		if svcs := f.fake.ServiceCreates(); len(svcs) != 1 || svcs[0].Spec.Name != "tracer_web" {
			t.Fatalf("service creates = %+v, want exactly tracer_web", svcs)
		}

		// The audit row is the operator's, as if the operator had deployed in a session.
		var actor string
		if err := f.st.Read.QueryRow(`SELECT actor_id FROM audit_log WHERE action = 'stack.deployed'`).Scan(&actor); err != nil {
			t.Fatal(err)
		}
		if actor != "id-operator-1" {
			t.Errorf("the deploy's actor = %q, want id-operator-1", actor)
		}
	})

	t.Run("scale", func(t *testing.T) {
		t.Parallel()
		f, e := serviceEnv(t, webService())
		f.addEnvUser(t, "operator-1", e.ID, "operator")
		_, secret := mintModeToken(t, f.authFixture, "operator-1", "write")

		rec := f.bearerDo(t, secret, http.MethodPost, scaleRoute(e), scaleToFive)
		if rec.Code != http.StatusOK {
			t.Fatalf("scale with a write token: %d %s, want 200", rec.Code, rec.Body)
		}
		ans := decode[scaleAnswer](t, &envRec{code: rec.Code, body: rec.Body.Bytes()})
		if len(ans.Results) != 1 || ans.Results[0].Result != "done" || ans.Results[0].Replicas != 5 {
			t.Fatalf("answer = %s", rec.Body)
		}
		if ups := f.fake.ServiceUpdates(); len(ups) != 1 || ups[0].ServiceID != "svc-web" {
			t.Fatalf("service updates = %+v, want one on svc-web", ups)
		}
		if w := f.fake.Writes(); !slices.Equal(w, []string{"POST /services/svc-web/update?version=4"}) {
			t.Errorf("writes = %v", w)
		}
	})

	t.Run("read token refused", func(t *testing.T) {
		t.Parallel()
		refused := func(t *testing.T, rec *httptest.ResponseRecorder, what string) {
			t.Helper()
			if rec.Code != http.StatusForbidden || problemType(t, rec) != "token_read_only" {
				t.Fatalf("%s with a read token: %d %s, want 403 token_read_only", what, rec.Code, rec.Body)
			}
		}
		t.Run("deploy", func(t *testing.T) {
			t.Parallel()
			f, e := stackEnv(t, nil)
			stackID, version := deployableStack(t, f, e)
			f.addEnvUser(t, "operator-1", e.ID, "operator")
			_, secret := mintModeToken(t, f.authFixture, "operator-1", "read")
			refused(t, f.bearerDo(t, secret, http.MethodPost, deployPath(e, stackID), `{"draftVersion":`+itoaT(version)+`}`), "deploy")
			if w := f.fake.Writes(); len(w) != 0 {
				t.Errorf("the engine saw writes %v from a read token", w)
			}
		})
		t.Run("scale", func(t *testing.T) {
			t.Parallel()
			f, e := serviceEnv(t, webService())
			f.addEnvUser(t, "operator-1", e.ID, "operator")
			_, secret := mintModeToken(t, f.authFixture, "operator-1", "read")
			refused(t, f.bearerDo(t, secret, http.MethodPost, scaleRoute(e), scaleToFive), "scale")
			if w := f.fake.Writes(); len(w) != 0 {
				t.Errorf("the engine saw writes %v from a read token", w)
			}
		})
	})
}
