// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The remove and stop routes mask an engine's words with the stack's own secrets, read from its stored definition before
// anything is removed (phase 49 review, WR-C1, D-46). Every value is made up.
func TestStackRemoveStoresNoSecretOfTheStack(t *testing.T) {
	t.Parallel()
	const secret = "made-up-remove-secret-91aa" //nolint:gosec // G101: a made-up value
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	st := newStack(t, admin, "veil")
	v := saveCompose(t, admin, st.ID, "services:\n  web:\n    image: nginx:1.27-alpine\n    environment:\n      TOKEN: ${TOKEN}\n",
		`[{"name":"TOKEN","value":"`+secret+`","secret":true}]`)
	if job := f.deployAndWait(t, admin, st.ID, `{"draftVersion":`+itoaT(v)+`}`); job.State != "done" {
		t.Fatalf("deploy = %+v", job)
	}
	cfg := swarmManagerEngine()
	cfg.RemoveErrors = map[string]string{"veil_default": "rpc error: used by TOKEN=" + secret}
	f.fake.Reconfigure(cfg)

	rec := admin.do(http.MethodPost, removePath(st.ID), removeBody("veil", false))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body)
	}
	id := startedJobID(t, rec)
	f.awaitDeploy(t, id)
	job, ok := f.jobHub.Get(id)
	if !ok {
		t.Fatal("the hub does not have the removal")
	}
	raw, err := json.Marshal(job.Items)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) || !strings.Contains(string(raw), "used by TOKEN=") {
		t.Errorf("items = %s, want the engine's words with the secret hidden", raw)
	}
	lines, _ := f.jobHub.Output(id)
	for _, l := range lines {
		if strings.Contains(l.Text, secret) {
			t.Errorf("an output line holds the secret: %q", l.Text)
		}
	}
}
