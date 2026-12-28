// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package servertest_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// A server that starts beside an update a helper has claimed holds every change, and the admin's session goes on.
func TestStartBesideAnUpdate(t *testing.T) {
	const id = "0199b7c2-1111-7000-8000-000000000001"
	encode := func(v any) []byte {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	at := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	s := servertest.Start(t, servertest.Options{
		Host: "127.0.0.1", Version: "v0.5.1",
		// No engine: a server that holds changes looks after a helper, and must not ask the host's own Docker.
		Env: map[string]string{"DOCKER_HOST": "unix://" + t.TempDir() + "/no-engine.sock"},
		UpdateFiles: map[string][]byte{
			selfupdatewire.PlanFile: encode(selfupdatewire.Plan{
				V: selfupdatewire.Version, UpdateID: id, CreatedAt: at,
				From: selfupdatewire.Release{Version: "v0.5.0"}, To: selfupdatewire.Release{Version: "v0.5.1"},
			}),
			selfupdatewire.ClaimFile: encode(selfupdatewire.Claim{
				V: selfupdatewire.Version, UpdateID: id, By: selfupdatewire.PartyHelper, At: at,
			}),
		},
	})

	if code, body := s.Do(http.MethodGet, "/api/me", nil); code != http.StatusOK {
		t.Errorf("GET /api/me: %d %s", code, body)
	}
	if code, body := s.Do(http.MethodPost, "/api/environments", map[string]string{"kind": "local"}); code != http.StatusServiceUnavailable {
		t.Errorf("POST /api/environments: %d %s, want 503", code, body)
	}
}
