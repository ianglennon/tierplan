// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/release"
)

const (
	// problemReleaseCheckUnavailable is the 409 of a server that does not check for TierPlan releases
	// (D-01).
	problemReleaseCheckUnavailable = "release_check_unavailable"
	// problemReleaseCheckOff is the 409 of a check asked for while the check is off (D-20).
	problemReleaseCheckOff = "release_check_off"
	// problemReleaseCheckLocked is the 409 every write to the switch answers with while
	// TIERPLAN_RELEASE_CHECK fixes it (D-19).
	problemReleaseCheckLocked = "release_check_locked"
	// problemReleaseNotOffered is the 409 of a skip of a version that is not the offered one (D-30).
	problemReleaseNotOffered = "release_not_offered"
	// problemReleaseNotSkipped is the 409 of an undo that names another version than the skipped one
	// (D-30).
	problemReleaseNotSkipped = "release_not_skipped"
)

// ReleaseOfferBody is a release that can be installed.
type ReleaseOfferBody struct {
	Version string `json:"version" doc:"The release, with its v, such as v0.5.0"`
}

// ReleaseSkipBody is a release an admin passed over.
type ReleaseSkipBody struct {
	Version  string `json:"version" doc:"The skipped release, with its v, such as v0.5.0"`
	UserName string `json:"userName" doc:"Who skipped it, by the name they had then"`
	At       string `json:"at" format:"date-time" doc:"When it was skipped"`
}

// ReleaseBlockedBody is a newer release that is not offered.
type ReleaseBlockedBody struct {
	Version string `json:"version" doc:"The release, with its v, such as v0.5.0"`
	Reason  string `json:"reason" doc:"Why it is not offered: incomplete when not all of its images are published, unverified when a signature of it could not be verified"`
}

// ReleaseStateBody is what the server knows of newer TierPlan releases.
type ReleaseStateBody struct {
	Enabled           bool                         `json:"enabled" doc:"Whether the check for new TierPlan releases is on: TIERPLAN_RELEASE_CHECK when it is set, otherwise the stored choice. While false nothing is contacted and no result of an earlier check is told"`
	StoredEnabled     bool                         `json:"storedEnabled" doc:"The choice kept in the database, which TIERPLAN_RELEASE_CHECK overrides without changing and which comes back when the variable is removed"`
	Locked            bool                         `json:"locked" doc:"True while the TIERPLAN_RELEASE_CHECK environment variable fixes the switch"`
	LockVar           string                       `json:"lockVar,omitempty" doc:"The environment variable that fixes the switch; left out when it is not locked"`
	Running           string                       `json:"running" doc:"The running version"`
	UnavailableReason string                       `json:"unavailableReason" doc:"Why this build never checks: not_release for a development, snapshot or edge build and other_source for a build of another source repository; empty when it does check"`
	Offer             Nullable[ReleaseOfferBody]   `json:"offer" doc:"The newest release above the running version whose images all exist and verify; null when there is none, nothing was checked yet, a higher version than the one found is skipped or the check is off. A skipped release that is found stays the offer"`
	Skip              Nullable[ReleaseSkipBody]    `json:"skip" doc:"The release an admin skipped, for the whole install, while it is the offer or above what the last check found; null when there is none, a higher version is offered or the check is off"`
	Blocked           Nullable[ReleaseBlockedBody] `json:"blocked" doc:"The highest release above the offer, or above the running version when there is no offer, that the last successful check would not offer; null when there is none, nothing was checked yet or the check is off"`
	LastCheckAt       string                       `json:"lastCheckAt,omitempty" format:"date-time" doc:"When the last check ended; absent when there has been none and while the check is off"`
	LastOkAt          string                       `json:"lastOkAt,omitempty" format:"date-time" doc:"When the last check that did not fail ended; absent when there has been none and while the check is off"`
	LastErrorCode     string                       `json:"lastErrorCode" doc:"Why the last check failed: registry_unreachable, registry_refused, rate_limited, unexpected_answer, trust_root_unavailable or timed_out; empty when it did not fail and while the check is off"`
	Checking          bool                         `json:"checking" doc:"True while a check is running; false while the check is off"`
}

// ReleaseStateOutput wraps ReleaseStateBody for huma.
type ReleaseStateOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         ReleaseStateBody
}

// ReleaseNotesBody is what is kept of the release notes of one release.
type ReleaseNotesBody struct {
	Version   string `json:"version" doc:"The release, with its v, such as v0.5.0"`
	Body      string `json:"body" doc:"The notes: Markdown that the TierPlan project wrote for the release on GitHub. A client must not render any HTML in it. Empty when the release has none or when they were not had"`
	Truncated bool   `json:"truncated" doc:"True when the notes were longer than the server keeps and were cut at a line end"`
	Missing   bool   `json:"missing" doc:"True when the server has not had the notes of this release from GitHub yet; a later check tries again"`
}

// ReleaseNotesListBody is the notes of the releases an upgrade to the offer would bring.
type ReleaseNotesListBody struct {
	Releases     []ReleaseNotesBody `json:"releases" nullable:"false" doc:"The releases above the running version up to the offered one, a skipped one included, newest first, ten at most; empty when nothing is offered or the check is off"`
	OlderOmitted bool               `json:"olderOmitted" doc:"True when there are more releases between the running version and the offer than are listed, all of them older"`
}

// ReleaseNotesOutput wraps ReleaseNotesListBody for huma.
type ReleaseNotesOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         ReleaseNotesListBody
}

// UpdateReleaseSettingsInput turns the release check on or off.
type UpdateReleaseSettingsInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		Enabled bool `json:"enabled" required:"true" doc:"True to let the server check for new TierPlan releases, false to have it contact nothing for that"`
	}
}

// SkipReleaseInput passes over one version.
type SkipReleaseInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		Version string `json:"version" required:"true" maxLength:"64" pattern:"^v[0-9]+\\.[0-9]+\\.[0-9]+$" doc:"The release to skip, with its v, such as v0.5.0: the version the offer named when it was read"`
	}
}

// UnskipReleaseInput takes the skip of one version back.
type UnskipReleaseInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Version   string `query:"version" required:"true" maxLength:"64" pattern:"^v[0-9]+\\.[0-9]+\\.[0-9]+$" doc:"The release whose skip to take back, with its v, such as v0.5.0: the version the skip named when it was read"`
}

// RegisterReleaseSettings registers GET and PUT /api/settings/releases, GET
// /api/settings/releases/notes and POST /api/settings/releases/check: whether there is a newer
// TierPlan, what it changes, the switch of the check, and asking again (REL-01 to REL-04), and PUT and DELETE
// /api/settings/releases/skip: passing over one version and taking that back (REL-05). All need a global settings
// permission, which no token ever holds (D-25). With no release check in the dependencies the routes are there all the same, so that
// the document is complete, and answer 409.
func RegisterReleaseSettings(r *httpx.Router, d SettingsDeps) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	unavailable := func() error {
		return httpx.Problem(http.StatusConflict, problemReleaseCheckUnavailable, "This server does not check for TierPlan releases.")
	}
	current := func(ctx context.Context) (*ReleaseStateOutput, error) {
		s, err := d.Releases.State(ctx)
		if err != nil {
			d.Log.Error("release check settings request failed", "step", "read the state", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		b := ReleaseStateBody{
			Enabled:       d.Instance.ReleaseCheckEnabled(),
			StoredEnabled: d.Instance.ReleaseCheckStored(),
			Locked:        d.Instance.ReleaseCheckLocked(),
			Running:       s.Running, UnavailableReason: s.Unavailable,
			LastErrorCode: s.LastErrorCode, Checking: s.Checking,
		}
		if b.Locked {
			b.LockVar = config.EnvReleaseCheck
		}
		if s.Offer != "" {
			b.Offer = Some(ReleaseOfferBody{Version: s.Offer})
		}
		if s.Skip.Version != "" {
			b.Skip = Some(ReleaseSkipBody{Version: s.Skip.Version, UserName: s.Skip.UserName, At: s.Skip.At.UTC().Format(time.RFC3339Nano)})
		}
		if s.Blocked.Version != "" {
			b.Blocked = Some(ReleaseBlockedBody{Version: s.Blocked.Version, Reason: s.Blocked.Reason})
		}
		if !s.LastCheckAt.IsZero() {
			b.LastCheckAt = s.LastCheckAt.UTC().Format(time.RFC3339Nano)
		}
		if !s.LastOKAt.IsZero() {
			b.LastOkAt = s.LastOKAt.UTC().Format(time.RFC3339Nano)
		}
		return &ReleaseStateOutput{CacheControl: "no-store", Body: b}, nil
	}

	// The stored value and the cache must change together, one writer at a time.
	var mu sync.Mutex

	httpx.Register(r, huma.Operation{
		OperationID: "getReleaseState",
		Method:      http.MethodGet,
		Path:        "/api/settings/releases",
		Summary:     "Get what is known of newer TierPlan releases",
		Description: "The release on offer, when the server last looked, and the switch of the check: enabled is whether it is on, storedEnabled the choice in the database, which " +
			config.EnvReleaseCheck + " overrides without changing, locked whether that variable fixes the switch and lockVar its name. " +
			"While the check is off the answer holds no result of an earlier check. " +
			"409 " + problemReleaseCheckUnavailable + " when the server has no release check. Needs settings.read; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*ReleaseStateOutput, error) {
		if d.Releases == nil {
			return nil, unavailable()
		}
		return current(ctx)
	})

	// Apart from the state, which a client reads again and again while a check runs: ten releases'
	// notes can be 2 MB.
	httpx.Register(r, huma.Operation{
		OperationID: "getReleaseNotes",
		Method:      http.MethodGet,
		Path:        "/api/settings/releases/notes",
		Summary:     "Get the release notes of the newer TierPlan releases",
		Description: "The notes of the releases above the running version up to the offered one, newest first, ten at most, as the server stored them during a check. " +
			"Each body is Markdown written by the TierPlan project on GitHub; a client must not render HTML from it. " +
			"Reading them starts no request, and the check never fails because notes could not be had: a release without them has missing true. " +
			"The list is empty when nothing is offered, while the check is off and on a build that does not check. " +
			"A skipped release that is the offer has its notes listed as any other. " +
			"409 " + problemReleaseCheckUnavailable + " when the server has no release check. Needs settings.read; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*ReleaseNotesOutput, error) {
		if d.Releases == nil {
			return nil, unavailable()
		}
		notes, err := d.Releases.Notes(ctx)
		if err != nil {
			d.Log.Error("release check settings request failed", "step", "read the release notes", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		b := ReleaseNotesListBody{Releases: []ReleaseNotesBody{}, OlderOmitted: notes.OlderOmitted}
		for _, n := range notes.Releases {
			b.Releases = append(b.Releases, ReleaseNotesBody{Version: n.Version, Body: n.Body, Truncated: n.Truncated, Missing: n.Missing})
		}
		return &ReleaseNotesOutput{CacheControl: "no-store", Body: b}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "updateReleaseSettings",
		Method:      http.MethodPut,
		Path:        "/api/settings/releases",
		Summary:     "Turn the check for new TierPlan releases on or off",
		Description: "While off, the server contacts nothing to look for releases of itself, a check that is running is ended, its request in flight included, and stores nothing, and no result of an earlier check is told. " +
			"Turning it on starts a check at once, unless one was started within the last minute; the answer then has checking true. " +
			"The image update checks are not affected. Takes effect at once. A request for the value already stored answers 200 and is not audited. " +
			"Each change is audited as settings.updated with release_check_from and release_check_to (on or off). " +
			"While " + config.EnvReleaseCheck + " fixes the switch every write is refused with 409 " + problemReleaseCheckLocked +
			", the fixed value included, and nothing is stored or audited. " +
			"409 " + problemReleaseCheckUnavailable + " when the server has no release check. Needs settings.write; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *UpdateReleaseSettingsInput) (*ReleaseStateOutput, error) {
		if d.Releases == nil {
			return nil, unavailable()
		}
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		fail := func(what string, err error) error {
			d.Log.Error("release check settings request failed", "step", what, "error", err)
			return huma.Error500InternalServerError("internal error")
		}
		mu.Lock()
		defer mu.Unlock()

		// Before any comparison, store or audit: the lock refuses every write, the fixed value
		// included, like the write tokens switch.
		if d.Instance.ReleaseCheckLocked() {
			return nil, httpx.Problem(http.StatusConflict, problemReleaseCheckLocked, "Set by the "+config.EnvReleaseCheck+" environment variable.")
		}
		tx, err := d.Store.Write.BeginTx(ctx, nil)
		if err != nil {
			return nil, fail("begin", err)
		}
		defer func() { _ = tx.Rollback() }() // a no-op once committed
		// What is stored decides whether this is a change, and not the value in memory, which is behind
		// it until the next poll of the settings when another process changed the row.
		before, err := d.Instance.ReleaseCheckStoredTx(ctx, tx, d.Store.Q)
		if err != nil {
			return nil, fail("read the switch", err)
		}
		changed := in.Body.Enabled != before
		if changed {
			if err := d.Instance.SetReleaseCheck(ctx, tx, d.Store.Q, in.Body.Enabled); err != nil {
				return nil, fail("store the switch", err)
			}
			if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
				Actor: p.AuditActor(), Action: audit.ActionSettingsUpdated, TargetType: targetSettings, TargetID: targetSettings,
				Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent,
				Details: map[string]string{"release_check_from": onOff(before), "release_check_to": onOff(in.Body.Enabled)},
			}); err != nil {
				return nil, fail("audit the switch", err)
			}
			if err := tx.Commit(); err != nil {
				return nil, fail("commit", err)
			}
		}
		// The row has the asked value now, whoever wrote it. After the switch is in force: off ends the
		// round under way, on starts one.
		if changed || d.Instance.ReleaseCheckStored() != in.Body.Enabled {
			d.Instance.ApplyReleaseCheck(in.Body.Enabled)
			d.Releases.SwitchChanged(in.Body.Enabled)
		}
		return current(ctx)
	})

	// write makes one change of the skip, and its audit entry when it changed something, in one
	// transaction, and answers the state after it.
	write := func(ctx context.Context, userAgent, action string, change func(*sql.Tx, audit.Actor) (version string, changed bool, err error)) (*ReleaseStateOutput, error) {
		if d.Releases == nil {
			return nil, unavailable()
		}
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		fail := func(what string, err error) error {
			d.Log.Error("release check settings request failed", "step", what, "error", err)
			return huma.Error500InternalServerError("internal error")
		}
		// The switch cannot turn between asking it and the commit.
		mu.Lock()
		defer mu.Unlock()
		tx, err := d.Store.Write.BeginTx(ctx, nil)
		if err != nil {
			return nil, fail("begin", err)
		}
		defer func() { _ = tx.Rollback() }() // a no-op once committed
		version, changed, err := change(tx, p.AuditActor())
		switch {
		case errors.Is(err, release.ErrUnavailable):
			return nil, unavailable()
		case errors.Is(err, release.ErrOff):
			return nil, httpx.Problem(http.StatusConflict, problemReleaseCheckOff, "The check for new TierPlan releases is off.")
		case errors.Is(err, release.ErrNotOffered):
			return nil, httpx.Problem(http.StatusConflict, problemReleaseNotOffered, "That version is not on offer any more, so nothing was skipped.")
		case errors.Is(err, release.ErrNotSkipped):
			return nil, httpx.Problem(http.StatusConflict, problemReleaseNotSkipped, "Another version is skipped now, so nothing was changed.")
		case err != nil:
			return nil, fail(action, err)
		}
		if changed {
			details := map[string]string{}
			if version != "" {
				details["version"] = version
			}
			if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
				Actor: p.AuditActor(), Action: action, TargetType: targetSettings, TargetID: targetSettings,
				Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: userAgent,
				Details: details,
			}); err != nil {
				return nil, fail("audit the skip", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, fail("commit", err)
		}
		return current(ctx)
	}

	httpx.Register(r, huma.Operation{
		OperationID: "skipRelease",
		Method:      http.MethodPut,
		Path:        "/api/settings/releases/skip",
		Summary:     "Skip one TierPlan release",
		Description: "Passes over the offered release for the whole install, with who and when. version is the version the offer named when it was read: " +
			"409 " + problemReleaseNotOffered + " when it is not the offered one any more, and then nothing is skipped. " +
			"A skip of the version that is skipped already answers 200, keeps the first person and time and is not audited. " +
			"Each skip is audited as release.version_skipped with the version. " +
			"409 " + problemReleaseCheckOff + " while the check is off, and 409 " + problemReleaseCheckUnavailable +
			" when this server does not check for releases. Needs settings.write; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *SkipReleaseInput) (*ReleaseStateOutput, error) {
		return write(ctx, in.UserAgent, audit.ActionReleaseVersionSkipped, func(tx *sql.Tx, who audit.Actor) (string, bool, error) {
			changed, err := d.Releases.SkipTx(ctx, tx, in.Body.Version, who.ID, who.Name)
			return in.Body.Version, changed, err
		})
	})

	httpx.Register(r, huma.Operation{
		OperationID: "unskipRelease",
		Method:      http.MethodDelete,
		Path:        "/api/settings/releases/skip",
		Summary:     "Undo the skip of a TierPlan release",
		Description: "Takes the skip back, whoever made it, also while the check is off. version is the version the skip named when it was read: " +
			"409 " + problemReleaseNotSkipped + " when another version is the skipped one, and then nothing is changed. " +
			"With nothing skipped it answers 200 and writes no audit entry; " +
			"otherwise it is audited as release.version_unskipped with the version. " +
			"409 " + problemReleaseCheckUnavailable + " when the server has no release check. Needs settings.write; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *UnskipReleaseInput) (*ReleaseStateOutput, error) {
		return write(ctx, in.UserAgent, audit.ActionReleaseVersionUnskipped, func(tx *sql.Tx, _ audit.Actor) (string, bool, error) {
			return d.Releases.UnskipTx(ctx, tx, in.Version)
		})
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "checkReleases",
		Method:        http.MethodPost,
		Path:          "/api/settings/releases/check",
		Summary:       "Check for a newer TierPlan release now",
		DefaultStatus: http.StatusAccepted,
		Description: "Starts a check, or joins the one that is running, and answers before it ends: read the state until checking is false. " +
			"One check a minute is started for the whole server, whoever asks, and a check the server made by itself counts: " +
			"within a minute of the last start the answer is 429 " + problemTooManyRequests + " with Retry-After in seconds. " +
			"409 " + problemReleaseCheckUnavailable + " when this server does not check for releases because of its build, and 409 " + problemReleaseCheckOff + " while the check is off. Needs settings.write; no API token holds it.",
		Tags:      []string{"settings"},
		Responses: checkReleasesResponses(r),
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*ReleaseStateOutput, error) {
		if d.Releases == nil {
			return nil, unavailable()
		}
		result, wait, err := d.Releases.CheckNow(ctx)
		switch {
		case errors.Is(err, release.ErrOff):
			return nil, httpx.Problem(http.StatusConflict, problemReleaseCheckOff, "The check for new TierPlan releases is off.")
		case err != nil:
			return nil, unavailable()
		case result == release.CheckRefused:
			// Rounded up, so that a caller that waits it out is let through.
			seconds := strconv.FormatInt(int64((wait+time.Second-1)/time.Second), 10)
			return nil, huma.ErrorWithHeaders(
				httpx.Problem(http.StatusTooManyRequests, problemTooManyRequests, "A check was started less than a minute ago. Wait "+seconds+" seconds and try again."),
				http.Header{"Retry-After": {seconds}})
		}
		return current(ctx)
	})
}

// checkReleasesResponses are the error answers of POST /api/settings/releases/check: the 429 with its
// Retry-After, and the answer for every other error, which huma adds by itself only to a route that
// states none.
func checkReleasesResponses(r *httpx.Router) map[string]*huma.Response {
	problem := map[string]*huma.MediaType{"application/problem+json": {
		Schema: r.API().OpenAPI().Components.Schemas.Schema(reflect.TypeFor[huma.ErrorModel](), true, "ErrorModel"),
	}}
	return map[string]*huma.Response{
		"429": {
			Description: "A check was started less than a minute ago",
			Headers: map[string]*huma.Param{"Retry-After": {
				Description: "Seconds until a check can be started",
				Schema:      &huma.Schema{Type: huma.TypeString},
			}},
			Content: problem,
		},
		"default": {Description: "Error", Content: problem},
	}
}
