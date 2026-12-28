// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build selfupdatetest

// The faults are variables of the whole test binary, so these tests do not run in parallel.

package server

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/selfupdate/faults"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

func TestFaultNeverReadyWritesNoReport(t *testing.T) {
	t.Cleanup(func() { faults.NeverReady = false })
	faults.NeverReady = true
	dir, f := probationFolder(t, planAndClaim(t, selfupdatewire.PartyHelper))
	p := newProbation(dir, startRole(f, "v0.5.1"), "v0.5.1", strings.Repeat("ef", 32), slog.New(slog.DiscardHandler))
	p.run(context.Background(), func(context.Context) error { return nil })
	if _, there, err := f.ReadReady(); there || err != nil {
		t.Fatalf("ready.json %v %v", there, err)
	}
}

func TestFaultSickHealthFailsAfterReady(t *testing.T) {
	t.Cleanup(func() { faults.Sick = false })
	for _, sick := range []bool{false, true} {
		faults.Sick = sick
		setServerVersion(t, "v0.5.1")
		dir, _ := probationFolder(t, planAndClaim(t, selfupdatewire.PartyHelper))
		cfg := testConfig(t, map[string]string{
			"TIERPLAN_DATA_DIR": dir, "TIERPLAN_LISTEN": "127.0.0.1:0", "DOCKER_HOST": "unix://" + dir + "/no-engine.sock",
		})
		srv, err := Build(context.Background(), cfg, slog.New(slog.DiscardHandler))
		check(t, err)
		t.Cleanup(func() { _ = srv.Close() })
		handler := srv.httpServer().Handler
		status := func(path string) int {
			req := httptest.NewRequest(http.MethodGet, "https://localhost"+path, nil)
			req.TLS = &tls.ConnectionState{}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			return rec.Code
		}
		if got := status("/healthz"); got != http.StatusOK {
			t.Fatalf("sick %v: healthz before ready = %d", sick, got)
		}
		close(srv.probation.reported)
		want := http.StatusOK
		if sick {
			want = http.StatusInternalServerError
		}
		if got := status("/healthz"); got != want {
			t.Errorf("sick %v: healthz after ready = %d, want %d", sick, got, want)
		}
		if got := status("/api/version"); got != http.StatusOK {
			t.Errorf("sick %v: another route = %d", sick, got)
		}
	}
}
