// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/proto/wire"
)

const (
	// targetVulnDB is the audit target of a DB settings change and of a refresh request.
	targetVulnDB = "vulndb"

	// The state a refresh request answers.
	vulnDBRefreshStarted = "started"
	vulnDBRefreshRunning = "running"

	problemVulnDBIntervalInvalid    = "interval_invalid"
	problemVulnDBRateCeilingInvalid = "rate_ceiling_invalid"
	problemVulnDBConcurrencyInvalid = "concurrency_invalid"
	problemVulnDBUpstreamInvalid    = "upstream_invalid"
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
	RateCeilingMiB  int    `json:"rateCeilingMiB" minimum:"1" maximum:"32" doc:"The most the mirror sends to one agent, in MiB per second, 1 to 32. This is per transfer: up to concurrency transfers run at once, so the server's total can be concurrency times this"`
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

// UpdateVulnDBSettingsInput changes the settings it names and leaves the others alone.
type UpdateVulnDBSettingsInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		IntervalMinutes *int    `json:"intervalMinutes,omitempty" minimum:"60" maximum:"10080" doc:"New minutes between upstream checks, 60 to 10080"`
		RateCeilingMiB  *int    `json:"rateCeilingMiB,omitempty" minimum:"1" maximum:"32" doc:"New ceiling on each transfer to an agent, in MiB per second, 1 to 32. It is per transfer: up to concurrency transfers run at once, so the server's total can be concurrency times this"`
		Concurrency     *int    `json:"concurrency,omitempty" minimum:"1" maximum:"8" doc:"New number of agents fed the DB at once, 1 to 8"`
		Upstream        *string `json:"upstream,omitempty" maxLength:"255" doc:"New upstream repository: a registry host and path with no tag or digest. An empty string goes back to the built-in list"`
	}
}

// RefreshVulnDBBody is the answer of POST /api/settings/vulns/db/refresh.
type RefreshVulnDBBody struct {
	State string `json:"state" enum:"started,running" doc:"started: a check began now. running: one was already in flight and this request joined it"`
}

// RefreshVulnDBOutput wraps RefreshVulnDBBody for huma.
type RefreshVulnDBOutput struct {
	Body RefreshVulnDBBody
}

// EnvVulnDBAgent is the DB state of one live agent.
type EnvVulnDBAgent struct {
	AgentID    string     `json:"agentId" doc:"The agent's ID"`
	NodeID     string     `json:"nodeId" doc:"The swarm node the agent runs on; empty on a standalone host"`
	Hostname   string     `json:"hostname" doc:"The host the agent runs on, as it reported it"`
	DB         string     `json:"db" enum:"present,absent,unknown" doc:"present: the agent holds a DB. absent: it holds none. unknown: it has not said yet"`
	Schema     int        `json:"schema" minimum:"0" doc:"The DB schema the agent holds; 0 when it holds none"`
	BuiltAt    *time.Time `json:"builtAt,omitempty" doc:"When the agent's DB was built upstream. Absent when it holds none"`
	AgeSeconds *int64     `json:"ageSeconds,omitempty" minimum:"0" doc:"Now minus builtAt, in seconds. Absent when the agent holds no DB, never 0 for that"`
	Level      string     `json:"level" enum:"none,current,stale,escalated" doc:"How old the agent's DB is, judged server-side with the thresholds of the bell items: none when it holds no DB, current while the build is young, stale from the age at which the bell warns, escalated from the age at which it becomes an error"`
	State      string     `json:"state" enum:",current,queued,syncing,failed,retrying" doc:"The sync state. current: it holds the mirror's build. queued: waiting for a turn. syncing: bytes of total are arriving. failed: errorCode says why. retrying: the next attempt is at retryAt. Empty: nothing has been offered"`
	Bytes      int64      `json:"bytes" minimum:"0" doc:"While syncing, the bytes received"`
	Total      int64      `json:"total" minimum:"0" doc:"While syncing, the bytes expected"`
	ErrorCode  string     `json:"errorCode" enum:",fetch_failed,digest_mismatch,truncated,bad_layout,size_out_of_band,wrong_schema,older_build,bad_db_file,signature_invalid,no_space,busy,insecure_session,invalid_offer,scanner_unavailable,disabled_by_host,stopped,install_failed,protocol" doc:"While failed, why; empty otherwise"`
	RetryAt    *time.Time `json:"retryAt,omitempty" doc:"While retrying, when the next attempt is due"`
}

// EnvVulnDBBody is the answer of GET /api/env/{envId}/vulns/db.
type EnvVulnDBBody struct {
	Agents        []EnvVulnDBAgent `json:"agents" doc:"The live agents, by node ID and then agent ID"`
	BuiltAt       *time.Time       `json:"builtAt,omitempty" doc:"The oldest build among the agents that hold a DB. Absent when none does"`
	AgeSeconds    *int64           `json:"ageSeconds,omitempty" minimum:"0" doc:"Now minus builtAt, in seconds. Absent when builtAt is"`
	Level         string           `json:"level" enum:"none,current,stale,escalated" doc:"How old the oldest DB among the agents is, judged server-side with the thresholds of the bell items: none when no agent holds a DB, current while the build is young, stale from the age at which the bell warns, escalated from the age at which it becomes an error"`
	MirrorBuiltAt *time.Time       `json:"mirrorBuiltAt,omitempty" doc:"When the mirror's DB for the default schema was built, to compare with the agents'. Absent while the mirror has never been filled"`
}

// EnvVulnDBOutput wraps EnvVulnDBBody for huma.
type EnvVulnDBOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         EnvVulnDBBody
}

// vulnDBAgents turns the hub's views into the answer: sorted by node and then agent (the contract lives here,
// whatever order the hub hands them over in), with a build time and an age only for an agent that holds a DB.
func vulnDBAgents(views []tunnel.AgentDB, now time.Time) (agents []EnvVulnDBAgent, oldest time.Time) {
	views = slices.Clone(views)
	slices.SortStableFunc(views, func(a, b tunnel.AgentDB) int {
		if c := strings.Compare(a.NodeID, b.NodeID); c != 0 {
			return c
		}
		return strings.Compare(a.AgentID, b.AgentID)
	})
	agents = make([]EnvVulnDBAgent, 0, len(views))
	for _, v := range views {
		db := v.DB
		if db != wire.ScanDBPresent && db != wire.ScanDBAbsent {
			db = wire.ScanDBUnknown
		}
		a := EnvVulnDBAgent{
			Level: envs.VulnDBLevelNone, AgentID: v.AgentID, NodeID: v.NodeID, Hostname: v.Hostname, DB: db, Schema: v.Schema, State: v.State,
			Bytes: v.Bytes, Total: v.Total, ErrorCode: v.ErrorCode, RetryAt: instantPtr(v.RetryAt),
		}
		// Only a present DB has a build time to age from; an absent or unknown one is never given 0.
		if db == wire.ScanDBPresent {
			a.BuiltAt, a.AgeSeconds = instantPtr(v.BuiltAt), ageSecondsPtr(v.BuiltAt, now)
			a.Level = envs.VulnDBLevel(v.BuiltAt, now)
			if !v.BuiltAt.IsZero() && (oldest.IsZero() || v.BuiltAt.Before(oldest)) {
				oldest = v.BuiltAt
			}
		}
		agents = append(agents, a)
	}
	return agents, oldest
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
		return vulnDBStatus(ctx, d)
	})

	var writeMu sync.Mutex
	httpx.Register(r, huma.Operation{
		OperationID: "updateVulnDBSettings",
		Method:      http.MethodPatch,
		Path:        "/api/settings/vulns/db",
		Summary:     "Change the vulnerability DB settings",
		Description: "Only the fields sent are changed: intervalMinutes (60 to 10080), rateCeilingMiB (1 to 32), concurrency (1 to 8) and upstream (a repository with a registry host and no tag or digest; empty for the built-in list). " +
			"A value outside its range, or an upstream that is not such a repository, answers 422 and nothing is stored. " +
			"A request that changes nothing answers 200 and is not audited. Each change is audited as vulndb.settings_updated with the old and new value of every changed field. " +
			"Needs settings.write, which is the instance admin's.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *UpdateVulnDBSettingsInput) (*VulnDBStatusOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if d.States == nil || d.Settings == nil || d.SaveSettings == nil || d.Store == nil || d.Audit == nil {
			return nil, vulnDBUnavailable()
		}
		fail := func(what string, err error) error {
			d.log().Error("vulndb settings request failed", "step", what, "error", err)
			return huma.Error500InternalServerError("internal error")
		}
		// The read and the write are one step: two changes of different fields must not undo each other.
		writeMu.Lock()
		defer writeMu.Unlock()
		before, err := d.Settings(ctx)
		if err != nil {
			return nil, fail("read the settings", err)
		}
		next, details := before, map[string]string{}
		if v := in.Body.IntervalMinutes; v != nil && time.Duration(*v)*time.Minute != before.Interval {
			details["interval_minutes_from"], details["interval_minutes_to"] = strconv.Itoa(int(before.Interval/time.Minute)), strconv.Itoa(*v)
			next.Interval = time.Duration(*v) * time.Minute
		}
		if v := in.Body.RateCeilingMiB; v != nil && int64(*v)<<20 != before.RateCeiling {
			details["rate_ceiling_mib_from"], details["rate_ceiling_mib_to"] = strconv.FormatInt(before.RateCeiling>>20, 10), strconv.Itoa(*v)
			next.RateCeiling = int64(*v) << 20
		}
		if v := in.Body.Concurrency; v != nil && *v != before.Concurrency {
			details["concurrency_from"], details["concurrency_to"] = strconv.Itoa(before.Concurrency), strconv.Itoa(*v)
			next.Concurrency = *v
		}
		if v := in.Body.Upstream; v != nil && *v != before.Upstream {
			details["upstream_from"], details["upstream_to"] = before.Upstream, *v
			next.Upstream = *v
		}
		if err := vulndb.Validate(next); err != nil {
			return nil, vulnDBSettingProblem(err)
		}
		if len(details) == 0 {
			return vulnDBStatus(ctx, d)
		}
		tx, err := d.Store.Write.BeginTx(ctx, nil)
		if err != nil {
			return nil, fail("begin", err)
		}
		defer func() { _ = tx.Rollback() }() // a no-op once committed
		if err := d.SaveSettings(ctx, tx, next); err != nil {
			return nil, fail("store the settings", err)
		}
		if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
			Actor: p.AuditActor(), Action: audit.ActionVulnDBSettingsUpdated, TargetType: targetVulnDB, TargetID: targetVulnDB,
			Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent, Details: details,
		}); err != nil {
			return nil, fail("audit the settings change", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, fail("commit", err)
		}
		return vulnDBStatus(ctx, d)
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "refreshVulnDB",
		Method:        http.MethodPost,
		Path:          "/api/settings/vulns/db/refresh",
		DefaultStatus: http.StatusAccepted,
		Summary:       "Check upstream for a newer vulnerability DB now",
		Description: "Starts a check of every schema the mirror holds without waiting for the schedule, and answers at once: state started when this request began it, running when a check was already in flight and this request joined it. " +
			"It works whether or not any environment has scanning on. Audited as vulndb.refresh_requested. Needs settings.write, which is the instance admin's.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *struct {
		UserAgent string `header:"User-Agent" hidden:"true"`
	}) (*RefreshVulnDBOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if d.Refresh == nil || d.Audit == nil {
			return nil, vulnDBUnavailable()
		}
		fail := func(what string, err error) error {
			d.log().Error("vulndb refresh request failed", "step", what, "error", err)
			return huma.Error500InternalServerError("internal error")
		}
		// The request is audited before the round starts, so a failed audit write never leaves a check that ran with
		// no entry. The entry's state is what the request found on arrival; the answer's is what Refresh did, and
		// the two differ only when a round began or ended between the two reads.
		seen := vulnDBRefreshStarted
		if d.Refreshing != nil && d.Refreshing() {
			seen = vulnDBRefreshRunning
		}
		if err := d.Audit.Record(ctx, audit.Entry{
			Actor: p.AuditActor(), Action: audit.ActionVulnDBRefreshRequested, TargetType: targetVulnDB, TargetID: targetVulnDB,
			Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent, Details: map[string]string{"state": seen},
		}); err != nil {
			return nil, fail("audit the request", err)
		}
		running, err := d.Refresh(ctx)
		if err != nil {
			return nil, fail("start the check", err)
		}
		state := vulnDBRefreshStarted
		if running {
			state = vulnDBRefreshRunning
		}
		return &RefreshVulnDBOutput{Body: RefreshVulnDBBody{State: state}}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "getEnvVulnDB",
		Method:      http.MethodGet,
		Path:        "/api/env/{envId}/vulns/db",
		Summary:     "Get the vulnerability DB state of an environment's agents",
		Description: "For each live agent, by node ID and then agent ID: whether it holds a DB, its schema, when that DB was built and how old it is, and the sync state (current, queued, syncing with bytes of total, failed with the code, retrying with the time of the next attempt). " +
			"The environment's builtAt is the oldest build among its agents; it and every age are absent when no agent holds a DB. Needs environments.read (Viewer) on the environment.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsRead, Scope: rbac.ScopeEnvironment}, func(ctx context.Context, _ *EnvironmentPathInput) (*EnvVulnDBOutput, error) {
		env := httpx.EnvFrom(ctx)
		if env == nil || d.Views == nil {
			return nil, vulnDBUnavailable()
		}
		now := d.now()
		agents, oldest := vulnDBAgents(d.Views(env.ID), now)
		body := EnvVulnDBBody{Agents: agents, BuiltAt: instantPtr(oldest), AgeSeconds: ageSecondsPtr(oldest, now), Level: envs.VulnDBLevel(oldest, now)}
		if d.States != nil {
			rows, err := d.States(ctx)
			if err != nil {
				d.log().Error("vulndb environment request failed", "step", "read the mirror state", "error", err)
				return nil, huma.Error500InternalServerError("internal error")
			}
			for _, r := range rows {
				if r.Schema == vulndb.DefaultSchema {
					body.MirrorBuiltAt = instantPtr(r.BuiltAt)
				}
			}
		}
		return &EnvVulnDBOutput{CacheControl: "no-store", Body: body}, nil
	})
}

// vulnDBSettingProblem is the 422 for a setting Validate refused, with a type that names the setting.
func vulnDBSettingProblem(err error) error {
	var fe *vulndb.FieldError
	if !errors.As(err, &fe) {
		return httpx.Problem(http.StatusUnprocessableEntity, "", err.Error())
	}
	ptype := problemVulnDBUpstreamInvalid
	switch fe.Field {
	case "interval":
		ptype = problemVulnDBIntervalInvalid
	case "rate_ceiling":
		ptype = problemVulnDBRateCeilingInvalid
	case "concurrency":
		ptype = problemVulnDBConcurrencyInvalid
	}
	return httpx.Problem(http.StatusUnprocessableEntity, ptype, fe.Msg)
}

// vulnDBStatus is the status answer: the mirror's state and the stored settings, read now. A settings write answers
// with it too, so the answer shows what is stored.
func vulnDBStatus(ctx context.Context, d VulnDBDeps) (*VulnDBStatusOutput, error) {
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
	body := VulnDBStatusBody{Settings: vulnDBSettingsBody(s), Upstreams: vulnDBUpstreams(d, s), Schemas: vulnDBSchemas(rows, next, d.now())}
	if d.Refreshing != nil {
		body.Refreshing = d.Refreshing()
	}
	return &VulnDBStatusOutput{CacheControl: "no-store", Body: body}, nil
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
