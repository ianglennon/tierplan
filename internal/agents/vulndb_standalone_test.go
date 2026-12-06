// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package agents_test

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// scanEverywhere answers "on" for every environment, as the scan setting does for one that has scanning switched on.
type scanEverywhere struct{}

func (scanEverywhere) ScanSetting(string) tunnel.ScanSetting { return tunnel.ScanSettingOn }

// vulnDBStatusAnswer is the part of GET /api/settings/vulns/db this test reads.
type vulnDBStatusAnswer struct {
	Schemas []struct {
		Schema  int        `json:"schema"`
		Digest  string     `json:"digest"`
		BuiltAt *time.Time `json:"builtAt"`
	} `json:"schemas"`
}

// vulnDBEnvAnswer is the part of GET /api/env/{envId}/vulns/db this test reads.
type vulnDBEnvAnswer struct {
	Agents []struct {
		AgentID string     `json:"agentId"`
		DB      string     `json:"db"`
		Schema  int        `json:"schema"`
		BuiltAt *time.Time `json:"builtAt"`
		State   string     `json:"state"`
		Bytes   int64      `json:"bytes"`
	} `json:"agents"`
	MirrorBuiltAt *time.Time `json:"mirrorBuiltAt"`
}

// TestVulnDBReachesAStandaloneAgent runs the whole distribution path on a real engine (VDB-01, VDB-02, VDB-03):
// a fake registry holds the fixture DB; the server, told through the API to read it with a stored credential,
// mirrors it, offers it to a real agent whose scanner volume holds no DB, the agent receives it and installs it
// through its scanner container, and the next scan's report carries the DB's build time. Nothing is placed in
// the volume by hand. A restart of the agent then moves no bytes: it names the build it holds.
func TestVulnDBReachesAStandaloneAgent(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	const repo = "mirror/trivy-db"
	reg := registrytest.New(t, registrytest.Options{User: "mirror", Password: "throwaway-pw"})
	reg.SetTag(repo, "2", registrytest.Artifact(vulndb.ArtifactMediaType, blob.Bytes))

	r := startScanRigCfg(t, servertest.Options{
		ScanSetting: scanEverywhere{},
		VulnDB: &server.VulnDBOptions{
			// The 64 KiB fixture is under the production floor, and no promotion waits for its place in the fan-out.
			Limits: dbwire.Limits{MinUnpacked: 0, MaxUnpacked: 1 << 20},
			Rand:   func(int64) int64 { return 0 },
		},
	}, scanRigConfig{seedDB: false})
	srv, envID := r.srv, r.env.ID

	// The admin stores the registry's sign-in, with its certificate authority, and points the mirror at it.
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: reg.Certificate().Raw}))
	if status, raw := srv.Do(http.MethodPost, "/api/registries", map[string]any{
		"name": "mirror-upstream", "type": "generic", "host": reg.Host(), "username": "mirror", "secret": "throwaway-pw", "caPem": caPEM,
	}); status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create the registry credential: status %d: %s", status, credentialFree(raw))
	}
	upstream := reg.Host() + "/" + repo
	if status, raw := srv.Do(http.MethodPatch, "/api/settings/vulns/db", map[string]any{"upstream": upstream}); status != http.StatusOK {
		t.Fatalf("set the upstream override: status %d: %s", status, raw)
	}

	// Before any refresh nothing was mirrored, and the agent holds no DB.
	status := readVulnDBStatus(t, srv)
	if len(status.Schemas) == 0 || status.Schemas[0].Digest != "" {
		t.Fatalf("before the refresh the mirror shows %+v, want it empty", status.Schemas)
	}
	if f := r.sess.Facts.Scan; f == nil || f.DB == wire.ScanDBPresent {
		t.Fatalf("the agent's hello carries scan facts %+v, want no DB present", f)
	}

	if code, raw := srv.Do(http.MethodPost, "/api/settings/vulns/db/refresh", nil); code != http.StatusAccepted {
		t.Fatalf("refresh now: status %d: %s", code, raw)
	}
	var promoted vulnDBStatusAnswer
	srv.WaitFor("the mirror to hold the fixture DB", testsupport.Deadline, func() (bool, string) {
		promoted = readVulnDBStatus(t, srv)
		for _, s := range promoted.Schemas {
			if s.Schema == blob.Schema && s.Digest == blob.Digest {
				return true, ""
			}
		}
		return false, fmt.Sprintf("%+v", promoted.Schemas)
	})
	// The scanner reports a build time in whole seconds; the mirror keeps the nanoseconds of metadata.json.
	want := blob.UpdatedAt.Truncate(time.Second)
	for _, s := range promoted.Schemas {
		if s.Schema == blob.Schema && (s.BuiltAt == nil || !s.BuiltAt.Truncate(time.Second).Equal(want)) {
			t.Fatalf("the mirror's build time is %v, want the fixture's %s", s.BuiltAt, want)
		}
	}

	// The promotion went to the connected agent at once, and the agent installed it in its scanner container.
	srv.WaitFor("the agent to hold the fixture DB", 2*time.Minute, func() (bool, string) {
		v := readEnvVulnDB(t, srv, envID)
		if len(v.Agents) != 1 {
			return false, fmt.Sprintf("agents %+v", v.Agents)
		}
		a := v.Agents[0]
		return a.State == tunnel.DBStateCurrent && a.DB == wire.ScanDBPresent && a.BuiltAt != nil && a.BuiltAt.Truncate(time.Second).Equal(want) && a.Schema == blob.Schema,
			fmt.Sprintf("state %q db %q schema %d built %v bytes %d", a.State, a.DB, a.Schema, a.BuiltAt, a.Bytes)
	})
	if v := readEnvVulnDB(t, srv, envID); v.MirrorBuiltAt == nil || !v.MirrorBuiltAt.Truncate(time.Second).Equal(want) {
		t.Errorf("the environment's mirror build time is %v, want %s", v.MirrorBuiltAt, want)
	}

	// The next scan runs on the DB that arrived: its report carries the fixture's build time.
	res, _ := r.scan(t, "vdb-1")
	if !res.Report.DB.UpdatedAt.Equal(want) || res.Report.DB.Schema != blob.Schema {
		t.Errorf("the report's DB is schema %d built %s, want schema %d built %s", res.Report.DB.Schema, res.Report.DB.UpdatedAt, blob.Schema, want)
	}

	// The agent restarts. Its hello names the build it holds, so the hub opens no transfer.
	agents := srv.Agents(envID)
	if len(agents) != 1 {
		t.Fatalf("agents = %+v, want the one that enrolled", agents)
	}
	out, err := r.host.Sh(testsupport.Context(t), "docker restart $(docker ps -q --filter label=tierplan.agent=true)")
	if err != nil {
		t.Fatalf("restart the agent: %v: %s", err, out)
	}
	next, err := srv.Core().Tunnel().AwaitSession(testsupport.Context(t), agents[0].ID, func(s *tunnel.Session) bool { return s != nil && s != r.sess })
	if err != nil {
		t.Fatalf("the restarted agent has no new session: %v", err)
	}
	if f := next.Facts.Scan; f == nil || f.DB != wire.ScanDBPresent {
		t.Fatalf("the restarted agent's hello carries scan facts %+v, want its DB present", f)
	}
	// The hello names the build the agent holds, and the hub compares it with the mirror's before it opens any
	// stream, so the view has nothing to say about a transfer: no state at all, or current, never queued or syncing.
	var moved string
	srv.WaitFor("the restarted agent to show the same build", 2*time.Minute, func() (bool, string) {
		v := readEnvVulnDB(t, srv, envID)
		if len(v.Agents) != 1 {
			return false, fmt.Sprintf("agents %+v", v.Agents)
		}
		a := v.Agents[0]
		if a.State == tunnel.DBStateQueued || a.State == tunnel.DBStateSyncing || a.Bytes != 0 {
			moved = fmt.Sprintf("state %q bytes %d", a.State, a.Bytes)
		}
		return a.DB == wire.ScanDBPresent && a.BuiltAt != nil && a.BuiltAt.Truncate(time.Second).Equal(want),
			fmt.Sprintf("db %q state %q built %v bytes %d", a.DB, a.State, a.BuiltAt, a.Bytes)
	})
	if moved != "" {
		t.Errorf("the restarted agent was offered a transfer (%s), want none: it already held the build", moved)
	}
	if got := reg.BlobGets(); got != 1 {
		t.Errorf("the registry served the layer %d times, want once, for the one promotion", got)
	}
}

// credentialFree is a response body safe to print: the test's credentials are throwaway, but nothing that could
// echo one is ever logged.
func credentialFree(raw []byte) string {
	s := string(raw)
	if i := strings.Index(s, "secret"); i >= 0 {
		return s[:i] + "…"
	}
	return s
}

func readVulnDBStatus(t *testing.T, srv *servertest.Server) vulnDBStatusAnswer {
	t.Helper()
	code, raw := srv.Do(http.MethodGet, "/api/settings/vulns/db", nil)
	if code != http.StatusOK {
		t.Fatalf("read the mirror status: status %d: %s", code, raw)
	}
	var out vulnDBStatusAnswer
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode the mirror status: %v", err)
	}
	return out
}

func readEnvVulnDB(t *testing.T, srv *servertest.Server, envID string) vulnDBEnvAnswer {
	t.Helper()
	code, raw := srv.Do(http.MethodGet, "/api/env/"+envID+"/vulns/db", nil)
	if code != http.StatusOK {
		t.Fatalf("read the environment's DB state: status %d: %s", code, raw)
	}
	var out vulnDBEnvAnswer
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode the environment's DB state: %v", err)
	}
	return out
}
