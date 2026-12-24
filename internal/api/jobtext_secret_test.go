// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// A job's items are stored for a week and shown to everyone who sees the environment (D-46). Here a remote system repeats a
// made-up credential in its words, and no item may hold it: a registry, the manager that refuses a service, a scanning agent.

// wantNoWords fails when the text holds any of the given words.
func wantNoWords(t *testing.T, what, text string, words ...string) {
	t.Helper()
	for _, w := range words {
		if strings.Contains(text, w) {
			t.Errorf("%s holds %q: %s", what, w, text)
		}
	}
}

// itemsText is every field of every item of a job, as the record encodes text.
func itemsText(t *testing.T, items []jobs.Item) string {
	t.Helper()
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// shownText is the label, detail and message of every item: what no starter-only result may reach.
func shownText(items []jobs.Item) string {
	var b strings.Builder
	for _, it := range items {
		b.WriteString(it.Label + "\n" + it.Detail + "\n" + it.Message + "\n")
	}
	return b.String()
}

func TestJobTextHoldsNoSecret(t *testing.T) {
	t.Parallel()

	const (
		registryPass   = "made-up-registry-pass-51c07e"
		registryBearer = "made-up-bearer-value-9a2d44" //nolint:gosec // G101: a made-up value, so a test can prove it never reaches a job
	)
	const signIn = "https://puller:" + registryPass + "@registry.example with Authorization: Bearer " + registryBearer
	for name, tc := range map[string]struct {
		cfg  dockertest.FakeConfig
		code string
	}{
		"a pull, the registry refuses": {dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 403, Message: "denied for " + signIn}}, dockerx.PullCodeDenied},
		"a pull, the stream fails":     {dockertest.FakeConfig{PullStreamError: "layer exploded for " + signIn}, dockerx.PullCodeFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.cfg.Hostname = "node-1"
			f, e := dashEnv(t, tc.cfg)
			rec := f.startPull(t, e, `{"ref":"busybox:1.36.1"}`)
			if rec.code != http.StatusAccepted {
				t.Fatalf("status = %d: %s", rec.code, rec.body)
			}
			id := decode[pullStarted](t, rec).JobID
			f.pullDone(t, id)
			job, ok := f.jobHub.Get(id)
			if !ok || len(job.Items) != 1 {
				t.Fatalf("job = %+v, %v", job, ok)
			}
			wantNoWords(t, "an item of the pull", itemsText(t, job.Items), registryPass, registryBearer)
			if it := job.Items[0]; it.State != jobs.ItemFailed || it.Code != tc.code || it.Message != stackops.PullMessages[tc.code] {
				t.Errorf("item = %+v, want failed with %s and the pull's own sentence", it, tc.code)
			}
		})
	}

	// The manager refuses an edit and repeats a value of the service's spec in its words. The words are kept in the result, for
	// the starter alone, and the scrub on read is what keeps them from everyone else, before and after the hub forgets the job.
	// A starter with secrets.reveal reads the value while the hub holds the job. The record never has it, so once the hub has
	// forgotten the job they read the same words with the value hidden (D-47).
	const refusal = "the manager refuses this spec: DB=" + editDB
	for name, tc := range map[string]struct {
		reveals bool
		// warns has the manager accept the edit and put the same words in a warning.
		warns bool
	}{
		"a service write, a starter without secrets.reveal":           {},
		"a service write, a starter with secrets.reveal":              {reveals: true},
		"a service write with a warning, without secrets.reveal":      {warns: true},
		"a service write with a warning, a starter who may reveal it": {reveals: true, warns: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gate := stackopstest.NewFakeScanGate()
			cfg := engineHolding([]string{editNewImage}, editableService(func(s *dockertest.FakeService) {
				if tc.warns {
					s.UpdateWarnings = []string{refusal}
				} else {
					s.UpdateError = refusal
				}
			}))
			var record *jobstore.Store
			f, e := gatedServiceEnvOf(t, gate, func(f *envFix) {
				record = jobstore.New(f.st, f.clk.now, slog.New(slog.DiscardHandler))
				f.jobRecord = record
				f.jobHub = jobs.New(jobs.Options{Now: f.clk.now, Store: record})
				t.Cleanup(f.jobHub.Close)
			}, cfg)
			var starter *roleCaller
			if tc.reveals {
				starter = f.revealCaller(t, e, "starter-1")
			} else {
				starter = f.caller(t, e, "starter-1", "operator")
			}
			other := f.caller(t, e, "operator-2", "operator")

			_, body := starter.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = editNewImage })
			jobID := waitServiceJob(t, f, starter.apply("svc-api", body))

			read := func(c *roleCaller) string {
				t.Helper()
				rec := f.call(t, authReq{method: http.MethodGet, path: "/api/jobs/" + jobID, cookie: c.cookie, csrf: c.csrf})
				if rec.Code != http.StatusOK {
					t.Fatalf("read: %d %s, want 200", rec.Code, rec.Body)
				}
				return rec.Body.String()
			}
			check := func(from string, shown bool) {
				t.Helper()
				wantNoWords(t, "another reader's job "+from, read(other), editDB, "refuses this spec")
				own := read(starter)
				if !strings.Contains(own, "refuses this spec") {
					t.Errorf("the starter's job %s = %s, want the manager's words: the failure was not met", from, own)
				}
				if got := strings.Contains(own, editDB); got != shown {
					t.Errorf("the starter's job %s holds the value: %v, want %v", from, got, shown)
				}
			}

			held, ok := f.jobHub.Get(jobID)
			if !ok {
				t.Fatal("the hub does not hold the job")
			}
			wantNoWords(t, "a label, detail or message", shownText(held.Items), editDB, "refuses this spec")
			check("from the hub", tc.reveals)

			// The hub writes a job's end behind the job and keeps the job until it has: Close returns once every end is written.
			f.jobHub.Close()
			f.clk.t = f.clk.t.Add(11 * time.Minute)
			if _, ok := f.jobHub.Get(jobID); ok {
				t.Fatal("the hub still holds the job, so the record would not be read")
			}
			row, found, err := record.Get(testsupport.Context(t), jobID)
			if err != nil || !found {
				t.Fatalf("record: found %v, %v", found, err)
			}
			wantNoWords(t, "a stored label, detail or message", shownText(row.Items), editDB, "refuses this spec")
			wantNoWords(t, "the stored row", itemsText(t, row.Items), editDB)
			check("from the record", false)
		})
	}

	const agentWords = "trivy: cannot sign in to registry.example with password=made-up-agent-value-3b7c"
	for name, tc := range map[string]struct {
		answer func() (tunnel.ScanOutcome, error)
		code   string
	}{
		"a vulnerability scan, the agent's error frame": {
			func() (tunnel.ScanOutcome, error) {
				return tunnel.ScanOutcome{Result: scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: "job-1", Error: scanwire.ErrScannerError, Detail: agentWords}}, nil
			},
			scanwire.ErrScannerError,
		},
		// Two holders: the words of the second lost agent are the ones the item's failure is made from.
		"a vulnerability scan, the stream to the agent fails": {
			func() (tunnel.ScanOutcome, error) { return tunnel.ScanOutcome{}, errors.New(agentWords) },
			vulnscan.CodeAgentGone,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := &textScanHub{answer: tc.answer}
			job := scanWithAgent(t, hub)

			if hub.runs.Load() == 0 {
				t.Fatal("the agent was never asked to scan")
			}
			wantNoWords(t, "an item of the scan", itemsText(t, job.Items), "made-up-agent-value-3b7c", "cannot sign in")
			if len(job.Items) != 1 {
				t.Fatalf("items = %+v, want one", job.Items)
			}
			if it := job.Items[0]; it.State != jobs.ItemFailed || it.Code != tc.code || it.Message == "" {
				t.Errorf("item = %+v, want failed with %s and TierPlan's sentence", it, tc.code)
			}
		})
	}
}

// textScanHub is idle agents whose every scan gets the same answer.
type textScanHub struct {
	answer func() (tunnel.ScanOutcome, error)
	runs   atomic.Int32
}

func (h *textScanHub) RunScan(context.Context, string, tunnel.ScanCall) (tunnel.ScanOutcome, error) {
	h.runs.Add(1)
	return h.answer()
}

func (h *textScanHub) ScanView(string) (tunnel.ScanView, bool) {
	return tunnel.ScanView{
		Facts: wire.ScanFacts{
			V: wire.ScanProtoVersion, Scanner: "trivy", ScannerVersion: "0.77.0", ScannerDigest: "sha256:" + strings.Repeat("2", 64),
			State: wire.ScanStateIdle, DB: wire.ScanDBPresent, DBSchema: 2, Limits: wire.ScanLimits{Concurrency: 1},
		},
		DB: tunnel.AgentDB{DB: wire.ScanDBPresent, Schema: 2, BuiltAt: scanImagesAt},
	}, true
}

func (h *textScanHub) OfferDB(string) bool { return true }

// scanWithAgent runs a real on-demand scan of one image, held by two of the hub's agents, and returns the job as it ended.
func scanWithAgent(t *testing.T, hub vulnscan.ScanHub) jobs.Job {
	t.Helper()
	const env = "env-a"
	ctx := testsupport.Context(t)
	st := storetest.New(t)
	if _, err := st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at)
		VALUES (?, 'agent', ?, '', 1, 1, 1)`, env, env); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return scanImagesAt }
	policies := &vulnscan.PolicyStore{Q: st.Q, W: st.Write}
	_, version, err := policies.Env(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	on := true
	if _, err := policies.SetEnv(ctx, st.Q, env, vulnscan.Overrides{Enabled: &on}, version, "test", now()); err != nil {
		t.Fatal(err)
	}
	cache := &vulnscan.PolicyCache{Store: policies, Envs: func(context.Context) ([]string, error) { return []string{env}, nil }}
	if err := cache.Load(ctx); err != nil {
		t.Fatal(err)
	}
	k := vulnscan.Key{Digest: "sha256:" + strings.Repeat("7", 64), Platform: "linux/amd64"}
	holder := func(agent string) vulnscan.Holder {
		return vulnscan.Holder{
			EnvID: env, AgentID: agent, NodeID: agent, Role: "worker", Connected: true, StoreKind: dockerx.StoreKindClassic,
			InspectID: k.Digest, Platform: k.Platform,
		}
	}
	holders := &listHolders{byEnv: map[string][]vulnscan.Holder{env: {holder("agent-a"), holder("agent-b")}}}
	results := vulnscan.NewStore(st, now)
	service := vulnscan.NewService(vulnscan.ServiceConfig{
		Store: results, Policy: cache, Holders: holders, Hub: hub, Ingest: &vulnscan.Ingester{Store: results, Now: now},
		Mirror: func(int) (time.Time, bool) { return scanImagesAt, true }, Tick: 10 * time.Millisecond,
		Log: slog.New(slog.DiscardHandler),
	})
	run, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		service.Run(run)
	}()
	t.Cleanup(func() {
		stop()
		testsupport.Await(t, "the scan service to stop", stopped)
	})
	jobHub := jobs.New(jobs.Options{})
	t.Cleanup(jobHub.Close)
	od := &vulnscan.OnDemand{Service: service, Store: results, Holders: holders, Policy: cache, Jobs: jobHub}

	started, err := od.Start(ctx, vulnscan.StartRequest{
		EnvID: env, Scope: vulnscan.ScanScope{All: true}, Owner: "user:u1",
		Actor: audit.Actor{Type: audit.ActorUser, ID: "u1", Name: "Una"}, IP: authIP, UserAgent: authUA,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	job, err := jobHub.Wait(ctx, started.ID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	return job
}
