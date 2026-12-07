// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// offlineDBUpstream points the server's vulnerability DB mirror at a registry on this machine that holds no tag, so a
// mirror round that scanning switched on fails at once and nothing is fetched from the internet. Every test that turns
// scanning on starts with it, before the first policy write.
func offlineDBUpstream(t *testing.T, srv *servertest.Server) {
	t.Helper()
	reg := registrytest.New(t, registrytest.Options{})
	s := vulndb.DefaultSettings()
	s.Upstream = reg.Host() + "/aquasecurity/trivy-db"
	if err := vulndb.SaveSettings(testsupport.Context(t), srv.Core().Store().Q, s); err != nil {
		t.Fatalf("point the DB upstream at the offline registry: %v", err)
	}
}

// scanDefaults reads GET /api/settings/vulns/scan.
func scanDefaults(t *testing.T, srv *servertest.Server) api.VulnScanDefaultsBody {
	t.Helper()
	code, body := srv.Do(http.MethodGet, "/api/settings/vulns/scan", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/settings/vulns/scan: %d %s", code, body)
	}
	var d api.VulnScanDefaultsBody
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("decode the scan defaults: %v: %s", err, body)
	}
	return d
}

// putScanDefaults saves d over the version it carries.
func putScanDefaults(t *testing.T, srv *servertest.Server, d api.VulnScanDefaultsBody) api.VulnScanDefaultsBody {
	t.Helper()
	code, body := srv.Do(http.MethodPut, "/api/settings/vulns/scan", d)
	if code != http.StatusOK {
		t.Fatalf("PUT /api/settings/vulns/scan: %d %s", code, body)
	}
	var out api.VulnScanDefaultsBody
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode the saved scan defaults: %v: %s", err, body)
	}
	return out
}

// setScanning turns scanning on or off in the instance defaults, as the settings page does.
func setScanning(t *testing.T, srv *servertest.Server, on bool) api.VulnScanDefaultsBody {
	t.Helper()
	d := scanDefaults(t, srv)
	d.Enabled = on
	return putScanDefaults(t, srv, d)
}

// staleVulnDBItems are the vuln_db_stale items of GET /api/warnings.
func staleVulnDBItems(t *testing.T, srv *servertest.Server) []api.WarningBody {
	t.Helper()
	code, body := srv.Do(http.MethodGet, "/api/warnings", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/warnings: %d %s", code, body)
	}
	var w api.WarningsBody
	if err := json.Unmarshal(body, &w); err != nil {
		t.Fatalf("decode the warnings: %v: %s", err, body)
	}
	var out []api.WarningBody
	for _, it := range w.Items {
		if it.ID == "vuln_db_stale" {
			out = append(out, it)
		}
	}
	return out
}

// D-24 (SCAN-04, empty): on a fresh install the hub's scan setting is the policy's, and the policy is off, so no
// environment's setting is unset and none is on.
func TestVulnScanBootSource(t *testing.T) {
	srv := servertest.Start(t, servertest.Options{Host: "127.0.0.1"})
	src := srv.Core().ScanSettings()
	if src == nil {
		t.Fatal("the hub has no scan setting source")
	}
	env := srv.CreateAgentEnvironment("Fresh")
	for _, id := range []string{env.ID, "an-environment-nobody-made"} {
		if got := src.ScanSetting(id); got != tunnel.ScanSettingOff {
			t.Errorf("the scan setting of %q on a fresh install is %v, want off", id, got)
		}
	}
	if d := scanDefaults(t, srv); d.Enabled {
		t.Errorf("the seeded defaults have scanning on: %+v", d)
	}
	if items := staleVulnDBItems(t, srv); len(items) != 0 {
		t.Errorf("a fresh install raises %+v, want no vuln_db_stale item", items)
	}

	// The hub's source follows the policy: on in the defaults is on for the environment, with no restart.
	offlineDBUpstream(t, srv)
	setScanning(t, srv, true)
	if got := src.ScanSetting(env.ID); got != tunnel.ScanSettingOn {
		t.Errorf("after scanning is turned on the setting is %v, want on", got)
	}
}

// D-24a: through the real predicate on a running server, scanning on in the defaults raises the never-filled
// vuln_db_stale item and scanning off everywhere removes it.
func TestVulnScanBellFollowsPolicy(t *testing.T) {
	srv := servertest.Start(t, servertest.Options{Host: "127.0.0.1"})
	// An environment must exist for the cache to count one that scans.
	srv.CreateAgentEnvironment("Bell")
	offlineDBUpstream(t, srv)

	if items := staleVulnDBItems(t, srv); len(items) != 0 {
		t.Fatalf("before scanning is on the bell has %+v, want no vuln_db_stale item", items)
	}
	setScanning(t, srv, true)
	items := staleVulnDBItems(t, srv)
	if len(items) != 1 || items[0].VulnDB == nil || !items[0].VulnDB.NeverFilled {
		t.Fatalf("with scanning on the bell has %+v, want the one never-filled item", items)
	}
	setScanning(t, srv, false)
	if items := staleVulnDBItems(t, srv); len(items) != 0 {
		t.Fatalf("with scanning off again the bell has %+v, want none", items)
	}
}
