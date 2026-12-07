// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/agent/internal/scan/pin"
	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// noEngine is an Engine whose every method panics: a service built on it proves
// that what it does makes no engine call.
type noEngine struct{ Engine }

func TestFactsBeforeProbeIsUnknown(t *testing.T) {
	s := newTestService(t, nil, func(c *Config) { c.Engine = noEngine{} })

	f := s.Facts()

	want := wire.ScanFacts{
		V:              1, // the test pin names no wrapperProto: no rematch
		Scanner:        "trivy",
		ScannerVersion: "0.76.2",
		ScannerDigest:  testIndexDigest,
		DB:             wire.ScanDBUnknown,
		DBSyncSchema:   2,
		State:          wire.ScanStateIdle,
		Limits:         wire.ScanLimits{BudgetSeconds: 600},
	}
	if *f != want {
		t.Errorf("facts before a probe = %+v, want %+v", *f, want)
	}
}

func TestFactsReportDBSyncSchema(t *testing.T) {
	pinned := publishedPin().DBSchema
	if pinned == 0 {
		t.Fatal("the test pin names no DB schema, so the facts below would prove nothing")
	}
	rows := []struct {
		name string
		mod  func(*Config)
		want int
	}{
		{"scanning is allowed", nil, pinned},
		{"the host owner turned scanning off", func(c *Config) { c.On, c.OffReason = false, wire.ScanReasonHostOff }, 0},
		{"a read-only agent", func(c *Config) { c.On, c.OffReason = false, wire.ScanReasonReadOnly }, 0},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			s, _ := probeRig(t, row.mod)
			if got := s.Facts().DBSyncSchema; got != row.want {
				t.Errorf("DBSyncSchema before a probe = %d, want %d", got, row.want)
			}
			if got := refreshed(t, s).DBSyncSchema; got != row.want {
				t.Errorf("DBSyncSchema after a probe = %d, want %d", got, row.want)
			}
		})
	}
}

func TestFactsStates(t *testing.T) {
	rows := []struct {
		name   string
		setup  func(t *testing.T) *Service
		state  string
		reason string
	}{
		{"idle", func(t *testing.T) *Service {
			s, _ := probeRig(t, nil)
			refreshed(t, s)
			return s
		}, wire.ScanStateIdle, ""},
		{"disabled by the host owner", func(t *testing.T) *Service {
			s, _ := probeRig(t, func(c *Config) { c.On, c.OffReason = false, wire.ScanReasonHostOff })
			refreshed(t, s)
			return s
		}, wire.ScanStateDisabledByHost, wire.ScanReasonHostOff},
		{"disabled by a read-only agent", func(t *testing.T) *Service {
			s, _ := probeRig(t, func(c *Config) { c.On, c.OffReason = false, wire.ScanReasonReadOnly })
			return s
		}, wire.ScanStateDisabledByHost, wire.ScanReasonReadOnly},
		{"disabled with no reason given reads as host_off", func(t *testing.T) *Service {
			s, _ := probeRig(t, func(c *Config) { c.On = false })
			return s
		}, wire.ScanStateDisabledByHost, wire.ScanReasonHostOff},
		{"disabled beats an engine that is down", func(t *testing.T) *Service {
			s, eng := probeRig(t, func(c *Config) { c.On, c.OffReason = false, wire.ScanReasonHostOff })
			eng.errs["Info"] = errInjected
			refreshed(t, s)
			return s
		}, wire.ScanStateDisabledByHost, wire.ScanReasonHostOff},
		{"off after a scan_off", func(t *testing.T) *Service {
			s, _ := probeRig(t, nil)
			if res := s.Off(testsupport.Context(t)); !res.Removed {
				t.Fatalf("Off = %+v, want removed", res)
			}
			return s
		}, wire.ScanStateOff, ""},
		{"unavailable: the host is too small", func(t *testing.T) *Service {
			s, eng := probeRig(t, nil)
			eng.memTotal = 512 << 20
			refreshed(t, s)
			return s
		}, wire.ScanStateUnavailable, wire.ScanReasonHostTooSmall},
		{"unavailable: the scanner is not published", func(t *testing.T) *Service {
			s, _ := probeRig(t, func(c *Config) { c.Pin = unpublishedPin() })
			refreshed(t, s)
			return s
		}, wire.ScanStateUnavailable, wire.ScanReasonScannerUnpublished},
		{"unavailable: the engine is unreachable", func(t *testing.T) *Service {
			s, eng := probeRig(t, nil)
			eng.errs["Info"] = errInjected
			refreshed(t, s)
			return s
		}, wire.ScanStateUnavailable, wire.ScanReasonEngineUnreachable},
		{"unavailable: the scanner image cannot be pulled", func(t *testing.T) *Service {
			r := newServeRig(t, 0, nil)
			delete(r.eng.images, testRef)
			res := r.open(r.request("no-image", scantest.FixtureRef)).result(t)
			if res.Error != scanwire.ErrScannerUnavailable {
				t.Fatalf("scan result error = %q, want %s", res.Error, scanwire.ErrScannerUnavailable)
			}
			return r.svc
		}, wire.ScanStateUnavailable, wire.ScanReasonScannerUnavailable},
		{"running while a job runs", func(t *testing.T) *Service {
			r := newServeRig(t, 1, nil)
			r.open(r.request("job-1", scantest.FixtureRef))
			testsupport.Await(t, "the scan to start", r.gate.started)
			return r.svc
		}, wire.ScanStateRunning, ""},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f := row.setup(t).Facts()
			if f.State != row.state || f.Reason != row.reason {
				t.Errorf("state = %q reason = %q, want %q and %q", f.State, f.Reason, row.state, row.reason)
			}
			if !wire.ValidScanState(f.State) || (f.Reason != "" && !wire.ValidScanReason(f.Reason)) {
				t.Errorf("state %q or reason %q is not one the server accepts", f.State, f.Reason)
			}
		})
	}
}

func TestFactsRecoverWhenTheCauseGoes(t *testing.T) {
	s, eng := probeRig(t, nil)
	eng.errs["Info"] = errInjected
	if f := refreshed(t, s); f.State != wire.ScanStateUnavailable || f.Reason != wire.ScanReasonEngineUnreachable {
		t.Fatalf("with the engine down: state %q reason %q", f.State, f.Reason)
	}
	eng.mu.Lock()
	delete(eng.errs, "Info")
	eng.mu.Unlock()
	if f := refreshed(t, s); f.State != wire.ScanStateIdle || f.Reason != "" {
		t.Errorf("with the engine back: state %q reason %q, want idle", f.State, f.Reason)
	}
}

func TestFactsScannerUnavailableEndsWhenAnEnsureSucceeds(t *testing.T) {
	r := newServeRig(t, 0, nil)
	delete(r.eng.images, testRef)
	if res := r.open(r.request("no-image", scantest.FixtureRef)).result(t); res.Error != scanwire.ErrScannerUnavailable {
		t.Fatalf("first scan error = %q, want %s", res.Error, scanwire.ErrScannerUnavailable)
	}
	if f := r.svc.Facts(); f.Reason != wire.ScanReasonScannerUnavailable {
		t.Fatalf("after the failed pull: reason %q, want scanner_unavailable", f.Reason)
	}

	r.eng.mu.Lock()
	r.eng.pullable[testRef] = pinnedImage()
	r.eng.mu.Unlock()
	r.open(r.request("with-image", scantest.FixtureRef)).resultOK(t, scantest.FixtureRef)

	if f := r.svc.Facts(); f.State != wire.ScanStateIdle || f.Reason != "" {
		t.Errorf("after a later ensure succeeded: state %q reason %q, want idle", f.State, f.Reason)
	}
}

// A refusal that lasts until somebody acts is reported in the hello as
// unavailable, not idle, and clears with the next ensure that succeeds (AG-11).
func TestFactsPersistentRefusalsAreUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  string
		spoil func(r *serveRig)
		mend  func(r *serveRig)
	}{
		{
			name: "scanner digest mismatch",
			code: scanwire.ErrScannerDigestMismatch,
			spoil: func(r *serveRig) {
				r.eng.images[testRef] = ImageInfo{ID: "sha256:" + strings.Repeat("5", 64), RepoDigests: []string{testRepo + "@" + otherDigest}}
			},
			mend: func(r *serveRig) { r.eng.images[testRef] = pinnedImage() },
		},
		{
			name: "sandbox mismatch",
			code: scanwire.ErrSandboxMismatch,
			spoil: func(r *serveRig) {
				r.eng.mutate = func(in *container.InspectResponse) { in.HostConfig.NetworkMode = "bridge" }
				r.eng.mutateLeft = 2
			},
			mend: func(r *serveRig) { r.eng.mutateLeft = 0 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newServeRig(t, 0, nil)
			r.eng.mu.Lock()
			tc.spoil(r)
			r.eng.mu.Unlock()
			if res := r.open(r.request("refused", scantest.FixtureRef)).result(t); res.Error != tc.code {
				t.Fatalf("scan error = %q, want %s", res.Error, tc.code)
			}
			if f := r.svc.Facts(); f.State != wire.ScanStateUnavailable || f.Reason != wire.ScanReasonScannerUnavailable {
				t.Fatalf("after %s: state %q reason %q, want unavailable with scanner_unavailable", tc.code, f.State, f.Reason)
			}

			r.eng.mu.Lock()
			tc.mend(r)
			r.eng.mu.Unlock()
			r.open(r.request("mended", scantest.FixtureRef)).resultOK(t, scantest.FixtureRef)
			if f := r.svc.Facts(); f.State != wire.ScanStateIdle || f.Reason != "" {
				t.Errorf("after a later ensure succeeded: state %q reason %q, want idle", f.State, f.Reason)
			}
		})
	}
}

func TestFactsLimitsAreTheHostEffectiveLimits(t *testing.T) {
	s, eng := probeRig(t, nil)
	eng.memTotal, eng.ncpu = 8<<30, 8

	f := refreshed(t, s)

	want := wire.ScanLimits{MemoryBytes: 2 << 30, NanoCPUs: 2_000_000_000, Concurrency: 1, MaxImageBytes: 4 << 30, BudgetSeconds: 600}
	if f.Limits != want {
		t.Errorf("limits = %+v, want %+v", f.Limits, want)
	}

	owner, _ := probeRig(t, func(c *Config) {
		c.Ceilings = Ceilings{MemoryBytes: 1 << 30, NanoCPUs: 1_000_000_000, Concurrency: 2, MaxImageBytes: 1 << 30}
	})
	got := refreshed(t, owner).Limits
	want = wire.ScanLimits{MemoryBytes: 1 << 30, NanoCPUs: 1_000_000_000, Concurrency: 2, MaxImageBytes: 1 << 30, BudgetSeconds: 600}
	if got != want {
		t.Errorf("limits under the host owner's ceilings = %+v, want %+v", got, want)
	}
}

func TestTrailerRefreshesDBFacts(t *testing.T) {
	// A job's own trailer reaches the facts through the job result.
	r := newJobRig(t)
	res := r.run(t, r.request(nil))
	if res.Trailer == nil {
		t.Fatal("the job result carries no trailer")
	}
	if f := r.svc.Facts(); f.DB != wire.ScanDBUnknown {
		t.Fatalf("DB before the trailer was noted = %q, want unknown", f.DB)
	}
	r.svc.noteTrailer(res.Trailer)
	f := r.svc.Facts()
	if f.DB != wire.ScanDBPresent || f.DBSchema != 2 || f.DBUpdatedAt != "2026-11-30T18:59:40Z" {
		t.Errorf("facts after the trailer: DB=%q schema=%d updatedAt=%q, want present, 2, 2026-11-30T18:59:40Z", f.DB, f.DBSchema, f.DBUpdatedAt)
	}

	// A newer DB in a later trailer replaces the first.
	r.svc.noteTrailer(&scanwire.Trailer{V: 1, DBSchema: 3, DBUpdatedAt: "2026-12-01T06:00:00+01:00"})
	f = r.svc.Facts()
	if f.DBSchema != 3 || f.DBUpdatedAt != "2026-12-01T05:00:00Z" {
		t.Errorf("facts after a later trailer: schema=%d updatedAt=%q, want 3 and the UTC time", f.DBSchema, f.DBUpdatedAt)
	}

	// A trailer with no DB, or a time that does not parse, changes nothing.
	r.svc.noteTrailer(nil)
	r.svc.noteTrailer(&scanwire.Trailer{V: 1})
	r.svc.noteTrailer(&scanwire.Trailer{V: 1, DBSchema: 9, DBUpdatedAt: "yesterday"})
	if f = r.svc.Facts(); f.DBSchema != 3 {
		t.Errorf("schema after trailers with no usable DB = %d, want it kept at 3", f.DBSchema)
	}
}

func TestFactsStringsAreCapped(t *testing.T) {
	long := strings.Repeat("a", 300)

	// A pin text and an override of 300 characters: neither may grow the hello.
	s, _ := probeRig(t, func(c *Config) {
		p := *publishedPin()
		p.TrivyVersion = long
		c.Pin = &p
		c.Version = "dev"
		c.Override = "registry.example/" + strings.Repeat("r", 230) + "@" + otherDigest
	})
	f := s.Facts()
	for name, v := range map[string]string{
		"ScannerVersion": f.ScannerVersion,
		"ScannerDigest":  f.ScannerDigest,
		"DBUpdatedAt":    f.DBUpdatedAt,
	} {
		if len(v) > wire.MaxScanFactText {
			t.Errorf("%s is %d bytes, want at most %d", name, len(v), wire.MaxScanFactText)
		}
	}
	if len(f.ScannerVersion) != wire.MaxScanFactText {
		t.Errorf("ScannerVersion is %d bytes, want it cut to %d", len(f.ScannerVersion), wire.MaxScanFactText)
	}
	if f.ScannerDigest != otherDigest {
		t.Errorf("ScannerDigest = %q, want the override's digest %s", f.ScannerDigest, otherDigest)
	}
	if _, err := pin.Select(*publishedPin(), "dev", "registry.example/"+strings.Repeat("r", 230)+"@"+otherDigest); err != nil {
		t.Fatalf("the long override must be a valid reference for this test to mean anything: %v", err)
	}

	// A cut never splits a character.
	multibyte := strings.Repeat("é", 100)
	if got := cutText(multibyte); len(got) > wire.MaxScanFactText || !utf8.ValidString(got) {
		t.Errorf("cutText of two-byte characters = %d bytes, valid=%v", len(got), utf8.ValidString(got))
	}
	if got := cutText("short"); got != "short" {
		t.Errorf("cutText(short) = %q", got)
	}
}

// Facts.Scan.V is the rematch protocol only when the scanner image the agent would
// run can re-match, so the server never sends a rematch to a wrapper that cannot
// (D-08a).
func TestFactsScanProtoFollowsTheSelectedScannerImage(t *testing.T) {
	withProto := func(n int) func(*Config) {
		return func(c *Config) { p := *c.Pin; p.WrapperProto = n; c.Pin = &p }
	}
	rows := []struct {
		name string
		mod  func(*Config)
		want int
	}{
		{"a pin with no wrapperProto", nil, 1},
		{"wrapperProto 1", withProto(1), 1},
		{"wrapperProto 2", withProto(2), wire.ScanProtoRematch},
		{"an unpublished pin with wrapperProto 2", func(c *Config) { c.Pin = unpublishedPin(); c.Pin.WrapperProto = 2 }, 1},
		{"a development override over a pin with no wrapperProto", func(c *Config) {
			c.Version, c.Override = "dev", "registry.example/scanner:dev"
		}, wire.ScanProtoRematch},
		{"an override in a release build is ignored", func(c *Config) {
			c.Version, c.Override = "v0.3.0", "registry.example/scanner:dev"
		}, 1},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			s := newTestService(t, nil, func(c *Config) {
				c.Engine = noEngine{}
				if row.mod != nil {
					row.mod(c)
				}
			})
			if got := s.Facts().V; got != row.want {
				t.Errorf("Facts().V = %d, want %d", got, row.want)
			}
			if got := s.canRematch(); got != (row.want == wire.ScanProtoRematch) {
				t.Errorf("canRematch = %v for V %d", got, row.want)
			}
		})
	}
}
