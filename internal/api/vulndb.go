// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/vulndb"
)

// The vulnerability DB mirror and the DB state of each environment's agents (phase 31, D-13, D-15, D-19, D-21).
// Docker is not involved: the mirror's state is in the database and each agent's view is in the tunnel hub.

// VulnDBDeps are the dependencies of the vulnerability DB routes. Every function is required by the route that
// uses it; a route whose function is nil answers 503.
type VulnDBDeps struct {
	// States lists the mirror's state rows, one per schema it holds.
	States func(ctx context.Context) ([]vulndb.State, error)
	// Settings reads the four DB settings.
	Settings func(ctx context.Context) (vulndb.Settings, error)
	// SaveSettings stores the settings inside tx, which also holds the audit entry.
	SaveSettings func(ctx context.Context, tx *sql.Tx, s vulndb.Settings) error
	// Upstreams is the effective list of repositories the mirror reads, in order, for s.
	Upstreams func(s vulndb.Settings) []string
	// Refresh starts a round at once and returns; running is true when one was already in flight.
	Refresh func(ctx context.Context) (running bool, err error)
	// NextCheck is when the next scheduled round is due; false when none is (scanning is not in use).
	NextCheck func() (time.Time, bool)
	// Refreshing reports whether a round is in flight.
	Refreshing func() bool
	// Views is the DB view of every live agent of an environment.
	Views func(envID string) []tunnel.AgentDB
	// Store is the database the settings and the audit entry are written to.
	Store *store.Store
	// Audit records the changes. Required by the write routes.
	Audit *audit.Writer
	// Now is the clock ages are measured on. Nil means time.Now.
	Now func() time.Time
	// Log receives server-side failures. Nil means slog.Default().
	Log *slog.Logger
}

func (d VulnDBDeps) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d VulnDBDeps) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

// VulnDBMirrorSchema is the mirror's state for one DB schema.
type VulnDBMirrorSchema struct {
	Schema              int        `json:"schema" minimum:"1" doc:"The DB schema number. The mirror holds the schema the scanner pins and every schema an agent reported in the last 14 days"`
	Digest              string     `json:"digest" doc:"The digest of the DB the mirror serves; empty while it has never been filled"`
	BuiltAt             *time.Time `json:"builtAt,omitempty" doc:"When the served DB was built upstream (its UpdatedAt). Absent while the mirror has never been filled"`
	AgeSeconds          *int64     `json:"ageSeconds,omitempty" minimum:"0" doc:"Now minus builtAt, in seconds. Absent while the mirror has never been filled, never 0 for that"`
	FetchedAt           *time.Time `json:"fetchedAt,omitempty" doc:"When the served DB was downloaded"`
	LastCheckAt         *time.Time `json:"lastCheckAt,omitempty" doc:"When upstream was last asked, whether or not that changed anything"`
	NextCheckAt         *time.Time `json:"nextCheckAt,omitempty" doc:"When the next scheduled check is due. Absent while no environment has scanning on, since nothing is checked then"`
	LastErrorCode       string     `json:"lastErrorCode" enum:",fetch_failed,digest_mismatch,truncated,bad_layout,size_out_of_band,wrong_schema,older_build,bad_db_file,signature_invalid,no_space" doc:"Why the last check failed; empty when it did not"`
	LastErrorDetail     string     `json:"lastErrorDetail" doc:"The human line for lastErrorCode"`
	ConsecutiveFailures int        `json:"consecutiveFailures" minimum:"0" doc:"How many checks in a row failed"`
	RefusalCode         string     `json:"refusalCode" enum:",fetch_failed,digest_mismatch,truncated,bad_layout,size_out_of_band,wrong_schema,older_build,bad_db_file,signature_invalid,no_space,busy,insecure_session,invalid_offer,scanner_unavailable,disabled_by_host,stopped,install_failed,protocol" doc:"The code an agent last refused the served DB with; empty when none did"`
	RefusalCount        int        `json:"refusalCount" minimum:"0" doc:"How many agents refused the served DB"`
}

// VulnDBSettingsBody is the four DB settings.
type VulnDBSettingsBody struct {
	IntervalMinutes int    `json:"intervalMinutes" minimum:"60" maximum:"10080" doc:"Minutes between upstream checks, 60 to 10080"`
	RateCeilingMiB  int    `json:"rateCeilingMiB" minimum:"1" maximum:"32" doc:"The most the mirror sends to agents, in MiB per second in total, 1 to 32"`
	Concurrency     int    `json:"concurrency" minimum:"1" maximum:"8" doc:"How many agents are fed the DB at once, 1 to 8"`
	Upstream        string `json:"upstream" maxLength:"255" doc:"One repository with an explicit registry host and no tag or digest, for example registry.example.com/mirror/trivy-db. Empty means the built-in list"`
}

// VulnDBStatusBody is the answer of GET /api/settings/vulns/db.
type VulnDBStatusBody struct {
	Settings   VulnDBSettingsBody   `json:"settings"`
	Upstreams  []string             `json:"upstreams" doc:"The repositories the mirror reads, in the order it tries them: the upstream setting when set, else the built-in list"`
	Refreshing bool                 `json:"refreshing" doc:"True while a check is running"`
	Schemas    []VulnDBMirrorSchema `json:"schemas" doc:"One entry per schema, in ascending order. The default schema is always listed, filled or not"`
}

// VulnDBStatusOutput wraps VulnDBStatusBody for huma.
type VulnDBStatusOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnDBStatusBody
}

func vulnDBSettingsBody(s vulndb.Settings) VulnDBSettingsBody {
	return VulnDBSettingsBody{
		IntervalMinutes: int(s.Interval / time.Minute),
		RateCeilingMiB:  int(s.RateCeiling >> 20),
		Concurrency:     s.Concurrency,
		Upstream:        s.Upstream,
	}
}

// instantPtr is t as a pointer, nil for the zero time, so an instant never set is absent and never year 1.
func instantPtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// ageSecondsPtr is the whole seconds from built to now (D-19). It is nil when built is the zero time, so an age is
// never made from a time nobody built, and never negative.
func ageSecondsPtr(built, now time.Time) *int64 {
	if built.IsZero() {
		return nil
	}
	n := int64(now.Sub(built) / time.Second)
	if n < 0 {
		n = 0
	}
	return &n
}

// vulnDBSchemas turns the state rows into the answer: ascending by schema, with the default schema always there.
func vulnDBSchemas(rows []vulndb.State, next *time.Time, now time.Time) []VulnDBMirrorSchema {
	rows = slices.Clone(rows)
	if !slices.ContainsFunc(rows, func(r vulndb.State) bool { return r.Schema == vulndb.DefaultSchema }) {
		rows = append(rows, vulndb.State{Schema: vulndb.DefaultSchema})
	}
	slices.SortFunc(rows, func(a, b vulndb.State) int { return a.Schema - b.Schema })
	out := make([]VulnDBMirrorSchema, 0, len(rows))
	for _, r := range rows {
		out = append(out, VulnDBMirrorSchema{
			Schema: r.Schema, Digest: r.Digest,
			BuiltAt: instantPtr(r.BuiltAt), AgeSeconds: ageSecondsPtr(r.BuiltAt, now),
			FetchedAt: instantPtr(r.FetchedAt), LastCheckAt: instantPtr(r.LastCheckAt), NextCheckAt: next,
			LastErrorCode: r.LastErrorCode, LastErrorDetail: r.LastErrorDetail, ConsecutiveFailures: r.ConsecutiveFailures,
			RefusalCode: r.RefusalCode, RefusalCount: r.RefusalCount,
		})
	}
	return out
}

func vulnDBUnavailable() error {
	return httpx.Problem(http.StatusServiceUnavailable, "vulndb_unavailable", "The vulnerability DB mirror is not running on this server.")
}

// RegisterVulnDB registers the vulnerability DB routes: the mirror and its settings under /api/settings/vulns/db
// and the DB state of an environment's agents under /api/env/{envId}/vulns/db.
func RegisterVulnDB(r *httpx.Router, d VulnDBDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "getVulnDBStatus",
		Method:      http.MethodGet,
		Path:        "/api/settings/vulns/db",
		Summary:     "Get the vulnerability DB mirror and its settings",
		Description: "For each DB schema the mirror holds: the digest it serves, when that DB was built (builtAt) and how old it is (ageSeconds, now minus builtAt, never the download time), " +
			"when it was downloaded and last checked, when the next check is due, and why the last check failed. builtAt and ageSeconds are absent while the mirror has never been filled. " +
			"Also the four settings and the repositories read. Needs settings.read, which is the instance admin's.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*VulnDBStatusOutput, error) {
		if d.States == nil || d.Settings == nil {
			return nil, vulnDBUnavailable()
		}
		fail := func(what string, err error) error {
			d.log().Error("vulndb status request failed", "step", what, "error", err)
			return huma.Error500InternalServerError("internal error")
		}
		rows, err := d.States(ctx)
		if err != nil {
			return nil, fail("read the mirror state", err)
		}
		s, err := d.Settings(ctx)
		if err != nil {
			return nil, fail("read the settings", err)
		}
		var next *time.Time
		if d.NextCheck != nil {
			if at, ok := d.NextCheck(); ok {
				next = instantPtr(at)
			}
		}
		body := VulnDBStatusBody{
			Settings:  vulnDBSettingsBody(s),
			Upstreams: vulnDBUpstreams(d, s),
			Schemas:   vulnDBSchemas(rows, next, d.now()),
		}
		if d.Refreshing != nil {
			body.Refreshing = d.Refreshing()
		}
		return &VulnDBStatusOutput{CacheControl: "no-store", Body: body}, nil
	})
}

// vulnDBUpstreams is the effective upstream list, never nil so the answer holds an array.
func vulnDBUpstreams(d VulnDBDeps, s vulndb.Settings) []string {
	var list []string
	if d.Upstreams != nil {
		list = d.Upstreams(s)
	}
	if list == nil {
		list = []string{}
	}
	return list
}
