// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/proto/dbwire"
)

// VulnDBOptions adjusts how the server runs the vulnerability DB mirror (phase 31). Every field is a test seam:
// its zero value is what production runs.
type VulnDBOptions struct {
	// Clock is the time the mirror and its scheduler read and wait on. Nil means the wall clock.
	Clock stackops.Clock
	// ScanningInUse says whether any environment has scanning on; a scheduled round runs only while it answers
	// true. Nil means false, so a server that is not scanning downloads nothing (Pitfall 12).
	ScanningInUse func() bool
	// Limits bounds the unpacked trivy.db the mirror accepts. The zero value is dbwire.MirrorLimits, whose floor
	// of 0.5 GiB is above the 64 KiB fixture DB the tests use.
	Limits dbwire.Limits
	// Timer and Rand replace the hub's promotion delay timer and random source (tunnel.DBTimer, tunnel.DBRand).
	Timer tunnel.DBTimer
	Rand  func(n int64) int64
}

// WithVulnDB sets VulnDBOptions for Build. It exists for tests, which supply a clock, the scanning predicate, the
// fixture limits and the hub's timer. It is a Go option only, like WithJanitorClock: no flag, setting or
// environment variable reaches it, so a production build, which calls Build without it, mirrors only while
// scanning is in use and with the real limits.
func WithVulnDB(o VulnDBOptions) Option {
	return func(b *buildOptions) { b.vulnDB = o }
}

// WithScanSetting sets where the tunnel hub reads an environment's scan setting. It exists for tests, which turn the
// setting on so the hub offers the DB. It is a Go option only, like WithVulnDB: until the scan setting source of
// phase 32 exists, a production build has none, so the hub answers "unset" and never pushes a DB (D-12).
func WithScanSetting(src tunnel.ScanSettingSource) Option {
	return func(b *buildOptions) { b.scanSetting = src }
}

// vulnDB is the mirror, its scheduler and the source the hub reads it through.
type vulnDB struct {
	mirror *vulndb.Mirror
	sched  *vulndb.Scheduler
	source tunnel.DBSource
}

// buildVulnDB builds the mirror under <dataDir>/vulndb over the registry egress policy and the resolver's stored
// credentials, removes what a crash left in it, and gives hub its DB source, its settings and the promotion
// fan-out. ctx is the lifetime of the settings reads; set vdb.mirror.Base to the server's background context before
// the first refresh, so a fetch in flight ends when the server stops.
func buildVulnDB(ctx context.Context, st *store.Store, dataDir string, egress registry.EgressPolicy, resolver *registry.Resolver, hub *tunnel.Hub, o VulnDBOptions, log *slog.Logger) *vulnDB {
	clock := o.Clock
	if clock == nil {
		clock = stackops.RealClock()
	}
	settings := func(ctx context.Context) (vulndb.Settings, error) { return vulndb.LoadSettings(ctx, st.RQ) }
	m := &vulndb.Mirror{
		Store:    vulndb.NewStateStore(st, clock.Now),
		Dir:      filepath.Join(dataDir, "vulndb"),
		Clients:  vulndb.NewClients(resolver, egress, buildinfo.Get().Version, log),
		Settings: settings,
		Limits:   o.Limits,
		Clock:    clock.Now,
		Log:      log,
	}
	if err := m.Sweep(ctx); err != nil {
		log.Warn("vulndb: remove what an earlier run left in the mirror directory", "err", err)
	}
	sched := &vulndb.Scheduler{
		Mirror: m, Settings: settings, Clock: clock, Rand: o.Rand, ScanningInUse: o.ScanningInUse, Log: log,
	}
	// A schema an agent reports for the first time is refreshed at the next opportunity (D-16).
	m.Wake = sched.Kick
	src := dbSource{m: m}
	hub.WithDBSource(src).WithDBSettings(transferSettings(ctx, settings, log))
	if o.Timer != nil {
		hub.WithDBTimer(o.Timer)
	}
	if o.Rand != nil {
		hub.WithDBRand(o.Rand)
	}
	m.OnPromote = hub.DBPromoted
	return &vulnDB{mirror: m, sched: sched, source: src}
}

// built is the build time of the DB the mirror holds for schema, the scan service's Mirror.
func (v *vulnDB) built(schema int) (time.Time, bool) {
	b, ok := v.mirror.Latest(schema)
	return b.BuiltAt, ok
}

// firstFetchPending says whether the mirror's first DB of schema is on its way, the scan service's MirrorPending.
func (v *vulnDB) firstFetchPending(schema int) bool { return v.mirror.FirstFetchPending(schema) }

// transferSettings is where the hub reads the sender's settings. The hub asks from a session's goroutine, a few
// times a second while a transfer runs, so each read is bounded. A read that fails keeps the last settings that
// were read, so a transient database error does not lift a ceiling the operator set low for a thin link; only
// before the first good read are the defaults used (the zero DBSyncSettings).
func transferSettings(ctx context.Context, settings func(context.Context) (vulndb.Settings, error), log *slog.Logger) func() tunnel.DBSyncSettings {
	var mu sync.Mutex
	var last tunnel.DBSyncSettings
	return func() tunnel.DBSyncSettings {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		s, err := settings(rctx)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			log.Warn("vulndb: read the settings for a transfer, keeping the last ones read", "err", err)
			return last
		}
		last = tunnel.DBSyncSettings{Ceiling: s.RateCeiling, Concurrency: s.Concurrency, MinBehind: tunnel.DefaultDBMinBehind}
		return last
	}
}

// apiDeps are the dependencies of the vulnerability DB routes (D-21), over the same mirror, scheduler and hub the
// transfers use.
func (v *vulnDB) apiDeps(st *store.Store, aud *audit.Writer, hub *tunnel.Hub, log *slog.Logger) api.VulnDBDeps {
	return api.VulnDBDeps{
		States:   v.mirror.Store.List,
		Settings: func(ctx context.Context) (vulndb.Settings, error) { return vulndb.LoadSettings(ctx, st.RQ) },
		SaveSettings: func(ctx context.Context, tx *sql.Tx, s vulndb.Settings) error {
			return vulndb.SaveSettings(ctx, st.Q.WithTx(tx), s)
		},
		Upstreams: func(s vulndb.Settings) []string {
			if s.Upstream != "" {
				return []string{s.Upstream}
			}
			if len(v.mirror.Defaults) > 0 {
				return v.mirror.Defaults
			}
			return vulndb.DefaultUpstreams
		},
		Refresh:    v.sched.RefreshNow,
		NextCheck:  v.sched.NextCheck,
		Refreshing: v.sched.Running,
		Views:      hub.DBViews,
		Store:      st,
		Audit:      aud,
		Log:        log,
	}
}

// bellDeps are the reads of the environment bell's vuln_db_behind item (D-20): the scan setting the hub reads, the live DB view
// of each environment's agents and the build time of the mirror's promoted DB. A nil scan source reads as off everywhere, as it
// does for the hub's offers.
func (v *vulnDB) bellDeps(hub *tunnel.Hub, scan tunnel.ScanSettingSource) *api.VulnDBBellDeps {
	return &api.VulnDBBellDeps{
		ScanOn: func(envID string) bool { return scan != nil && scan.ScanSetting(envID) == tunnel.ScanSettingOn },
		Agents: hub.DBViews,
		MirrorBuilt: func(schema int) (time.Time, bool) {
			b, ok := v.mirror.Latest(schema)
			return b.BuiltAt, ok
		},
	}
}

// dbSource adapts the mirror to the hub's DBSource.
type dbSource struct{ m *vulndb.Mirror }

func (d dbSource) Latest(schema int) (tunnel.DBBuild, bool) {
	b, ok := d.m.Latest(schema)
	if !ok {
		return tunnel.DBBuild{}, false
	}
	return tunnel.DBBuild{Schema: b.Schema, Digest: b.Digest, Size: b.Size, BuiltAt: b.BuiltAt}, true
}

func (d dbSource) Open(schema int, digest string) (tunnel.DBBlob, error) {
	f, err := d.m.Open(schema, digest)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (d dbSource) NoteSchema(schema int) { d.m.NoteSchema(schema) }

func (d dbSource) Refused(schema int, digest, code string) { d.m.Refused(schema, digest, code) }
