// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/ingresscert"
	"github.com/ianglennon/tierplan/internal/ingressrecon"
	"github.com/ianglennon/tierplan/internal/instance"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Field error codes of POST /api/me/password. password_too_short and
// password_common are shared with the setup wizard; the SPA maps each to its
// UI-SPEC message.
const codeCurrentPasswordIncorrect = "current_password_incorrect" //nolint:gosec // a stable error code, not a credential

// Reasons recorded with a refused password change.
const reasonCurrentPasswordIncorrect = "current_password_incorrect" //nolint:gosec // an audit reason, not a credential

// Warning IDs returned by GET /api/warnings. The plain-HTTP warning is not
// here: only the browser knows how it reached the server.
const (
	warningDataNotPersisted = "data_not_persisted"
	warningKeyBackup        = "key_backup"
	warningRefusalBurst     = "refusal_burst"
	warningBackupFailed     = "backup_failed"
	warningUnknownAgents    = "unknown_agents"
	// The https_ warnings are the HTTPS problems an instance admin sees in the bell
	// (phase 17 D-01).
	warningHTTPSFallback      = "https_cert_fallback"
	warningHTTPSRenewalFailed = "https_renewal_failed"
	warningHTTPSPaused        = "https_acme_paused"
	warningHTTPSClockOff      = "https_clock_off"
	warningHTTPSExpiring      = "https_cert_expiring"
	warningHTTPSTXTLeft       = "https_txt_left"
	// The ingress_ warnings are the per-hostname certificate problems an instance admin sees in
	// the bell (phase 20 D-10, D-32).
	warningIngressCertExpiring      = "ingress_cert_expiring"
	warningIngressCertRenewalFailed = "ingress_cert_renewal_failed"
	warningIngressCertsPaused       = "ingress_certs_paused"
	// warningIngressRenderFailed is TierPlan failing to render an environment's proxy configuration while the proxy
	// keeps serving its last working one (phase 21 D-20, D-29).
	warningIngressRenderFailed = "ingress_render_failed"
	// warningVulnDBStale is the mirror's vulnerability DB being old or never filled, raised only while scanning is
	// in use (phase 31 D-20, VDB-03). It is for instance admins only and blocks nothing.
	warningVulnDBStale = "vuln_db_stale"
	// warningReleaseAvailable tells of a newer TierPlan release (phase 50 D-21, D-43). It is information and no
	// fault, and it is for instance admins only.
	warningReleaseAvailable = "release_available"
	// warningUpdateOutcome tells how the last update of TierPlan itself ended (phase 52 D-40, D-63). It is for instance
	// admins only and one of them can dismiss it.
	warningUpdateOutcome = "update_outcome"
	// warningFileOutdated tells that the compose or stack file of TierPlan's own install named an older or another image
	// when it was last applied (D-30). It is derived, for instance admins only, and cannot be dismissed.
	warningFileOutdated = "file_outdated"
	// warningProxyPrefix turns an observer signal kind into a warning ID: the
	// reverse proxy warnings are proxy_untrusted_forwarded, proxy_url_mismatch and
	// the third kind with the same prefix (D-53).
	warningProxyPrefix = "proxy_"
)

// proxyKinds are the observer's signal kinds in the order the warnings are listed.
var proxyKinds = []string{httpx.SignalUntrustedForwarded, httpx.SignalURLMismatch, httpx.SignalWebSocketFailing}

const (
	// settingKeyBackupAck holds the UTC nanoseconds at which an admin said they
	// had backed up the generated encryption key.
	settingKeyBackupAck = "key_backup_ack"
	// keySourceFile is vault.KeySource() for a key that TierPlan generated into
	// the data directory, the only key it can lose with the container.
	keySourceFile = "file"
	// targetKeyBackup is the audit target of that acknowledgement.
	targetKeyBackup = "key_backup"
)

// AccountDeps are the dependencies of the account and warnings routes.
type AccountDeps struct {
	Sessions *auth.Sessions
	Instance *instance.Instance
	Store    *store.Store
	Audit    *audit.Writer
	// DataDir drives the data_not_persisted warning.
	DataDir datadir.Info
	// Vault drives the key_backup warning.
	Vault *vault.Vault
	// Proxy holds what the reverse proxy observer has seen, for the proxy
	// warnings. Nil means there are none.
	Proxy *httpx.ProxyObserver
	// Checker decides who is an instance admin, who alone sees the refusal_burst
	// warning. Nil means nobody is.
	Checker *rbac.Checker
	// Refusals lists the recent bursts of refused requests for the refusal_burst
	// warning. Nil means there are none.
	Refusals interface{ Bursts(time.Time) []auth.Burst }
	// Now is the clock the bursts are aged by. Nil means time.Now.
	Now func() time.Time
	// Unknown lists the agents refused unknown_agent after a restore, for the
	// unknown_agents warning. Nil means there are none.
	Unknown *agents.UnknownAgents
	// Limiter throttles POST /api/me/password per user ID, right and wrong
	// attempts alike, so a stolen session cannot guess the current password at
	// the speed of the hash alone (T-01-60). Nil means no throttle.
	Limiter *auth.IPLimiter
	// HTTPS lists what is wrong with HTTPS now, for the https_ warnings. Nil means nothing is.
	HTTPS func(ctx context.Context) ([]acme.Alert, error)
	// IngressCerts lists what needs attention among the per-hostname certificates, for the ingress_
	// warnings. Nil means nothing does.
	IngressCerts func(ctx context.Context) ([]ingresscert.Alert, error)
	// IngressRender lists the environments whose proxy configuration could not be rendered, for the
	// ingress_render_failed warning. It is read on every request, so the item comes and goes with the failure.
	// Nil means none.
	IngressRender func() []ingressrecon.Failure
	// VulnDBStates lists the mirror's state rows, for the vuln_db_stale warning. Nil means there are none. An
	// error is logged and lists nothing: the bell never fails for it.
	VulnDBStates func(ctx context.Context) ([]vulndb.State, error)
	// ScanningInUse says whether any environment has scanning on, which decides whether the mirror is worth a
	// vuln_db_stale item at all: an old DB and a never-filled one both say nothing while it is false. Nil means false.
	ScanningInUse func() bool
	// ReleaseNotice is the newer TierPlan release an admin is to be told of, with its v, or empty; for the
	// release_available item. It is read on every request and must make no request of its own. Nil means none. An
	// error is logged and lists nothing: the bell never fails for it.
	ReleaseNotice func(ctx context.Context) (string, error)
	// FileOutdated is what the bell may know of a compose or stack file that named an older or another image, for the
	// file_outdated item. It is asked on every read, so it must answer from memory. Nil means none.
	FileOutdated func(ctx context.Context) (*selfupdate.FileFact, bool)
	// UpdateDriver and UpdateFiles say whether an update of TierPlan is unfinished, while which nothing is told of the
	// file. They are those of SettingsDeps.
	UpdateDriver UpdateStarter
	UpdateFiles  *exchange.Folder
	// ListenPort is the port TierPlan listens on, which the renewal-failed fix names when Let's
	// Encrypt cannot reach it.
	ListenPort int
	// Log receives server-side failures. Nil means slog.Default().
	Log *slog.Logger
}

// ChangePasswordInput is a password change. The length caps bound what the
// server reads; the policy is checked after the current password.
type ChangePasswordInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		CurrentPassword string `json:"currentPassword" maxLength:"1024" doc:"The password the account has now"`
		NewPassword     string `json:"newPassword" maxLength:"1024" doc:"The new password; at least 12 characters, not a common password and not containing the username"`
	}
}

// ChangePasswordBody is the new session's CSRF token.
type ChangePasswordBody struct {
	CSRFToken string `json:"csrfToken" doc:"The CSRF token of the new session, sent as X-CSRF-Token on every mutating request"`
}

// ChangePasswordOutput carries the new session cookie with the body.
type ChangePasswordOutput struct {
	SetCookie    http.Cookie `header:"Set-Cookie"`
	CacheControl string      `header:"Cache-Control"`
	Body         ChangePasswordBody
}

// WarningBody is one instance warning that needs an admin's attention.
type WarningBody struct {
	ID      string `json:"id" enum:"data_not_persisted,key_backup,proxy_untrusted_forwarded,proxy_url_mismatch,proxy_websocket_failing,refusal_burst,backup_failed,unknown_agents,https_cert_fallback,https_renewal_failed,https_acme_paused,https_clock_off,https_cert_expiring,https_txt_left,ingress_cert_expiring,ingress_cert_renewal_failed,ingress_certs_paused,ingress_render_failed,vuln_db_stale,rollout_stopped,rollout_finished,rollout_ended,update_outcome,file_outdated,release_available" doc:"Which warning this is"`
	Reason  string `json:"reason,omitempty" doc:"For data_not_persisted: why the data directory is not persisted"`
	KeyPath string `json:"keyPath,omitempty" doc:"For key_backup: where the generated encryption key is stored"`
	IP      string `json:"ip,omitempty" doc:"For the untrusted-forwarded and failing-upgrade warnings: the address the newest sighting came from"`
	Host    string `json:"host,omitempty" doc:"For proxy_url_mismatch: the host the newest request was for"`
	Scheme  string `json:"scheme,omitempty" doc:"For proxy_url_mismatch: the scheme the newest request effectively used, http or https"`
	URL     string `json:"url,omitempty" doc:"For proxy_url_mismatch: the public URL the request should have matched"`
	Subject string `json:"subject,omitempty" doc:"For refusal_burst: the username that was refused. For backup_failed: why the last scheduled backup failed"`
	Count   int    `json:"count,omitempty" doc:"For refusal_burst: how many times that user was refused inside one minute. For unknown_agents: how many agents TierPlan does not know"`
	// Since is a pointer so that "no good backup yet" leaves it out.
	Since *time.Time        `json:"since,omitempty" doc:"For backup_failed: when the last good scheduled backup finished; absent when there has not been one. For rollout_stopped: when the update stopped. For rollout_finished and rollout_ended: when the update ended"`
	HTTPS *WarningHTTPSBody `json:"https,omitempty" doc:"For the https_ warnings: the facts the bell turns into a headline and a fix"`
	// Ingress is a pointer so that the other warnings leave it out.
	Ingress *WarningIngressCertBody `json:"ingress,omitempty" doc:"For the ingress_ warnings: the facts the bell turns into a headline and a sentence"`
	// IngressRender is a pointer so that the other warnings leave it out.
	IngressRender *WarningIngressRenderBody `json:"ingressRender,omitempty" doc:"For ingress_render_failed: the route TierPlan could not render and why, as a code"`
	// VulnDB is a pointer so that the other warnings leave it out.
	VulnDB *WarningVulnDBBody `json:"vulnDb,omitempty" doc:"For vuln_db_stale: which DB schema, how old its newest build is and the last mirror error, as a code"`
	// Update is a pointer so that the other warnings leave it out.
	Update *WarningUpdate `json:"update,omitempty" doc:"For update_outcome: how the last update of TierPlan ended"`
	// Rollout is a pointer so that the other warnings leave it out.
	Rollout *WarningRollout `json:"rollout,omitempty" doc:"For the rollout_ warnings: how the update of the proxies, virtual IPs and agents stands"`
	// File is a pointer so that the other warnings leave it out.
	File *WarningFile `json:"file,omitempty" doc:"For file_outdated: what the compose or stack file named when it was last applied. The item cannot be dismissed: it goes once a corrected file has been applied"`
	// Release is a pointer so that the other warnings leave it out.
	Release *WarningRelease `json:"release,omitempty" doc:"For release_available: the newer TierPlan release"`
}

// WarningUpdate is the facts of the update_outcome item, the same as those of last in GET /api/settings/self-update. It
// holds no reason and no text of a log (D-40).
type WarningUpdate struct {
	UpdateID       string    `json:"updateId" doc:"The update's ID, which POST /api/settings/self-update/dismiss takes"`
	Outcome        string    `json:"outcome" doc:"updated, rolled_back or failed"`
	NothingChanged bool      `json:"nothingChanged" doc:"True when the server, its container and its data are as before the update was started. False also when that is not known"`
	DataRestored   bool      `json:"dataRestored" doc:"True when the database from just before the update was put back. False also when that is not known"`
	From           string    `json:"from" doc:"The version before the update, with its v"`
	To             string    `json:"to" doc:"The version the update was to, with its v"`
	StartedBy      *string   `json:"startedBy" nullable:"true" doc:"The user name of who started the update; null when it is not known"`
	FinishedAt     time.Time `json:"finishedAt"`
}

// WarningFile is the facts of the file_outdated item. It holds no path, no command, no digest and no text of a label
// (D-30); GET /api/settings/install has the rest.
type WarningFile struct {
	Kind  string `json:"kind" enum:"compose,stack" doc:"Which file names the image"`
	State string `json:"state" enum:"older,other_image" doc:"older: it named an older version than the one that runs; other_image: it named another image by its digest"`
	Named string `json:"named" doc:"The version the file named, X.Y or X.Y.Z without a v, or with a pre-release suffix; empty for other_image"`
}

// WarningRelease is the facts of the release_available item: the version and nothing more. The release
// notes are never in the bell, and there is no time: TierPlan does not date a release.
type WarningRelease struct {
	Version string `json:"version" doc:"The newer release, as vX.Y.Z"`
}

// WarningVulnDBBody is the facts of a vuln_db_stale item: a schema, a level, the build time and age or neverFilled,
// and the last mirror error as a code from the fixed list. It never holds an error text.
type WarningVulnDBBody struct {
	Schema        int        `json:"schema" doc:"The vulnerability DB schema the item is about"`
	Level         string     `json:"level" enum:"warning,error" doc:"warning: the newest build is 3 days old or more, or the mirror was never filled. error: the newest build is 7 days old or more. The item is raised only while scanning is in use"`
	BuiltAt       *time.Time `json:"builtAt,omitempty" doc:"When the newest promoted build was made (the build time, not when it was fetched); absent when the mirror was never filled"`
	AgeSeconds    *int64     `json:"ageSeconds,omitempty" doc:"Now minus builtAt, in seconds; absent when the mirror was never filled, never 0 in its place"`
	NeverFilled   bool       `json:"neverFilled" doc:"True when the mirror holds no build of this schema and scanning is in use"`
	LastErrorCode string     `json:"lastErrorCode" enum:",fetch_failed,digest_mismatch,truncated,bad_layout,size_out_of_band,wrong_schema,older_build,bad_db_file,signature_invalid,no_space" doc:"Why the mirror's last check failed; empty when it did not"`
}

// WarningIngressRenderBody is the facts of the ingress_render_failed warning: a route, a code from a fixed list and a
// count, plus the environment ID of the failure, an identifier and not an error text. It never holds an error text,
// a certificate or any of an environment's secrets.
type WarningIngressRenderBody struct {
	EnvID    string `json:"envId,omitempty" doc:"The environment of the named failure, so the bell can open that environment's Routes tab"`
	Hostname string `json:"hostname,omitempty" doc:"The hostname of the route that could not be rendered; absent when the failure is not about one route"`
	Path     string `json:"path,omitempty" doc:"The path prefix of that route; absent when the failure is not about one route"`
	Code     string `json:"code" enum:"ingress_render_unsafe_value,ingress_render_strip_root,ingress_render_template_delimiter,ingress_render_name_collision,ingress_render_read_failed,ingress_render_failed,ingress_schema_unsupported" doc:"Why the render failed"`
	More     int    `json:"more,omitempty" doc:"How many other failures the item covers; the one named is the oldest"`
}

// WarningIngressCertBody is the facts of one ingress_ warning: closed-vocabulary names, times, a failure
// class and a count. The certificate authority's own problem text is never part of it.
type WarningIngressCertBody struct {
	EnvID         string     `json:"envId,omitempty" doc:"For ingress_cert_expiring and ingress_cert_renewal_failed: the environment of the named certificate, so the bell can open its Certificates tab; absent for ingress_certs_paused"`
	Hostname      string     `json:"hostname,omitempty" doc:"For ingress_cert_expiring and ingress_cert_renewal_failed: the most urgent hostname"`
	Issuer        string     `json:"issuer,omitempty" enum:",staging,production" doc:"For ingress_cert_expiring and ingress_cert_renewal_failed: the issuer of an ACME certificate; absent for an uploaded one"`
	Source        string     `json:"source,omitempty" enum:",acme,upload" doc:"For ingress_cert_expiring and ingress_cert_renewal_failed: where the certificate comes from"`
	NotAfter      *time.Time `json:"notAfter,omitempty" doc:"For ingress_cert_expiring and ingress_cert_renewal_failed: when the certificate expires"`
	Days          int        `json:"days,omitempty" doc:"For ingress_cert_expiring: the warning reached, 14 or 7 days before expiry"`
	Class         string     `json:"class,omitempty" doc:"For ingress_cert_renewal_failed: the error class of the last failed order"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty" doc:"For ingress_cert_renewal_failed: when the order is tried again"`
	Reason        string     `json:"reason,omitempty" enum:",restore" doc:"For ingress_certs_paused: why issuing is paused"`
	More          int        `json:"more,omitempty" doc:"For the kinds that name one hostname: how many other certificates the item covers"`
}

// WarningHTTPSBody is the facts of one https_ warning: closed-vocabulary names, times and counts. The
// CA's own problem text is never part of it; that stays on the HTTPS page.
type WarningHTTPSBody struct {
	Class         string     `json:"class,omitempty" doc:"For https_renewal_failed: the error class of the last failed order"`
	Host          string     `json:"host,omitempty" doc:"For https_renewal_failed: the host the order was for"`
	Port          int        `json:"port,omitempty" doc:"For https_renewal_failed: the port TierPlan listens on, which validation_unreachable names"`
	Profile       string     `json:"profile,omitempty" doc:"For https_renewal_failed: the certificate profile the order asked for"`
	TermsURL      string     `json:"termsUrl,omitempty" doc:"For https_renewal_failed: where the terms of service the CA wants agreed are"`
	Zone          string     `json:"zone,omitempty" doc:"For https_renewal_failed: the DNS zone a DNS-01 failure was about"`
	Target        string     `json:"target,omitempty" doc:"For https_renewal_failed: the delegation target of a DNS-01 failure"`
	Resolvers     []string   `json:"resolvers,omitempty" doc:"For https_renewal_failed: the resolvers a DNS-01 failure asked"`
	NoCertificate bool       `json:"noCertificate,omitempty" doc:"For https_renewal_failed: true when the failing order is the first one and there is no Let's Encrypt certificate yet"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty" doc:"For https_renewal_failed: when the order is tried again"`
	Reason        string     `json:"reason,omitempty" enum:",restore,told_to_wait,failure_guard" doc:"For https_acme_paused: why Let's Encrypt is paused"`
	Until         *time.Time `json:"until,omitempty" doc:"For https_acme_paused: when a Retry-After or the failure guard ends"`
	Source        string     `json:"source,omitempty" enum:",lets_encrypt,cert_files,self_signed" doc:"For https_cert_expiring: where the served certificate comes from"`
	NotAfter      *time.Time `json:"notAfter,omitempty" doc:"For https_cert_expiring and https_cert_fallback: when the certificate expires or expired"`
	OffsetSeconds int64      `json:"offsetSeconds,omitempty" doc:"For https_clock_off: the clock difference to the CA in whole seconds, positive when TierPlan's clock is ahead"`
	MeasuredAt    *time.Time `json:"measuredAt,omitempty" doc:"For https_clock_off: when the difference was measured"`
	Record        string     `json:"record,omitempty" doc:"For https_txt_left: the first left-over TXT record"`
	More          int        `json:"more,omitempty" doc:"For https_txt_left: how many other records are left over"`
	RetryPaused   bool       `json:"retryPaused,omitempty" doc:"For https_txt_left: true when the removal retry has stopped"`
}

// WarningsBody lists the warnings that apply right now.
type WarningsBody struct {
	Items []WarningBody `json:"items" doc:"Only the warnings that apply; empty when there are none"`
}

// WarningsOutput wraps WarningsBody for huma.
type WarningsOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         WarningsBody
}

// AcknowledgeKeyBackupInput is the acknowledgement of the key backup reminder. It has no body.
type AcknowledgeKeyBackupInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
}

// RegisterAccount registers the signed-in user's own password change and the
// instance warnings. Changing your own password is self-service (D-44); the
// warnings reveal deployment details, so they need the settings permissions.
func RegisterAccount(r *httpx.Router, d AccountDeps) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	internal := func(what string, err error) error {
		d.Log.Error("account request failed", "step", what, "error", err)
		return huma.Error500InternalServerError("internal error")
	}

	httpx.Register(r, huma.Operation{
		OperationID: "changePassword",
		Method:      http.MethodPost,
		Path:        "/api/me/password",
		Summary:     "Change the signed-in user's own password",
		Description: "Needs the current password. On success every session of the user ends, this one included, and a new " +
			"session starts: its cookie is set and its CSRF token returned (D-32, D-34). A wrong current password or a new " +
			"password that breaks the policy answers 422 with a stable code per field. Attempts are throttled per user and the " +
			"refusal is 429 rate_limited. Audited as auth.password_changed.",
		Tags: []string{"auth"},
	}, rbac.SelfServiceSessionOnly, func(ctx context.Context, in *ChangePasswordInput) (*ChangePasswordOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil || len(p.SessionIDHash) == 0 {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		ip := httpx.ClientIP(ctx)

		// Before the lookup and the hash: a refused attempt costs almost nothing.
		if d.Limiter != nil && !d.Limiter.Allow(p.ID) {
			d.Log.Warn("password change attempts rate limited", "user_id", p.ID, "ip", ip)
			if err := d.Audit.Record(ctx, audit.Entry{
				Actor:      p.AuditActor(),
				Action:     audit.ActionAuthPasswordChanged,
				TargetType: "user",
				TargetID:   p.ID,
				Result:     audit.ResultDenied,
				Reason:     reasonRateLimited,
				IP:         ip,
				UserAgent:  in.UserAgent,
			}); err != nil {
				return nil, internal("audit refused password change", err)
			}
			return nil, httpx.Problem(http.StatusTooManyRequests, problemRateLimited, "Too many attempts. Wait a minute and try again.")
		}

		u, err := d.Store.RQ.GetUserByID(ctx, p.ID)
		if err != nil {
			return nil, internal("look up user", err)
		}
		var problems []*huma.ErrorDetail
		add := func(location, code string) {
			problems = append(problems, &huma.ErrorDetail{Location: location, Message: code})
		}
		ok, err := auth.VerifyPassword(in.Body.CurrentPassword, u.PasswordHash)
		if err != nil {
			// An unreadable stored hash is a data problem, not a way past the check.
			d.Log.Error("stored password hash is unreadable", "user_id", u.ID, "error", err)
			ok = false
		}
		if !ok {
			add("body.currentPassword", codeCurrentPasswordIncorrect)
		}
		switch err := auth.ValidatePassword(in.Body.NewPassword, u.Username); {
		case errors.Is(err, auth.ErrPasswordTooShort):
			add("body.newPassword", codePasswordTooShort)
		case errors.Is(err, auth.ErrPasswordCommon):
			add("body.newPassword", codePasswordCommon)
		}
		if len(problems) > 0 {
			if !ok {
				// Guessing the current password from a session is worth seeing in the log (T-01-60).
				if err := d.Audit.Record(ctx, audit.Entry{
					Actor:      p.AuditActor(),
					Action:     audit.ActionAuthPasswordChanged,
					TargetType: "user",
					TargetID:   u.ID,
					Result:     audit.ResultFailure,
					Reason:     reasonCurrentPasswordIncorrect,
					IP:         ip,
					UserAgent:  in.UserAgent,
				}); err != nil {
					return nil, internal("audit refused password change", err)
				}
			}
			return nil, &huma.ErrorModel{
				Type:   problemValidationFailed,
				Title:  http.StatusText(http.StatusUnprocessableEntity),
				Status: http.StatusUnprocessableEntity,
				Detail: "validation failed",
				Errors: problems,
			}
		}

		// Hashing is slow and memory-hungry: do it before taking the write
		// connection, so other writers are not held up behind it.
		hash, err := auth.HashPassword(in.Body.NewPassword)
		if err != nil {
			return nil, internal("hash password", err)
		}
		cur, err := d.Store.RQ.GetSessionByHash(ctx, p.SessionIDHash)
		if err != nil {
			return nil, internal("look up session", err)
		}
		remember := cur.Remember != 0

		tx, err := d.Store.Write.BeginTx(ctx, nil)
		if err != nil {
			return nil, internal("begin", err)
		}
		defer func() { _ = tx.Rollback() }() // a no-op once committed
		q := d.Store.Q.WithTx(tx)

		now := time.Now().UTC().UnixNano()
		if err := q.UpdatePassword(ctx, sqlc.UpdatePasswordParams{PasswordHash: hash, PasswordChangedAt: now, UpdatedAt: now, ID: u.ID}); err != nil {
			return nil, internal("update password", err)
		}
		// No session is kept: this one ends too, and the new one below replaces it (D-32).
		// The empty hash matches no row, so every session of the user goes.
		if err := q.DeleteUserSessionsExcept(ctx, sqlc.DeleteUserSessionsExceptParams{UserID: u.ID, IDHash: []byte{}}); err != nil {
			return nil, internal("end sessions", err)
		}
		raw, idHash, err := d.Sessions.CreateTx(ctx, tx, u.ID, remember, ip, in.UserAgent)
		if err != nil {
			return nil, internal("create session", err)
		}
		if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
			Actor:      p.AuditActor(),
			Action:     audit.ActionAuthPasswordChanged,
			TargetType: "user",
			TargetID:   u.ID,
			Result:     audit.ResultSuccess,
			IP:         ip,
			UserAgent:  in.UserAgent,
		}); err != nil {
			return nil, internal("audit password change", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, internal("commit", err)
		}
		return &ChangePasswordOutput{
			SetCookie:    d.Sessions.Cookie(raw, remember, d.Instance.CookieScope()),
			CacheControl: "no-store",
			Body:         ChangePasswordBody{CSRFToken: d.Sessions.CSRFToken(idHash)},
		}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "listWarnings",
		Method:      http.MethodGet,
		Path:        "/api/warnings",
		Summary:     "List the instance warnings that need an admin's attention",
		Description: "Includes data_not_persisted while the data directory would be lost with the container, and key_backup " +
			"while the encryption key TierPlan generated into the data directory has not been acknowledged (D-15, D-59). " +
			"The reverse proxy warnings (the proxy_ ones) are listed while " +
			"TierPlan has seen that problem in the last hour, one item per kind, naming the newest sighting (D-53). " +
			"refusal_burst lists, for instance admins only, each user who was refused ten or more times in a minute in the last hour (D-20). " +
			"backup_failed is listed, for instance admins only, while scheduled backups are on and the newest scheduled run failed; subject is why and since is when the last good backup finished (D-32). " +
			"unknown_agents is listed, for instance admins only, while agents that were installed after the backup this TierPlan was restored from keep trying; count is how many (D-31). " +
			"The https_ items are listed for instance admins only, derived from the Let's Encrypt state, the served certificate and the clock on every read, and cannot be acknowledged. " +
			"vuln_db_stale is listed, for instance admins only and only while some environment has scanning on (an idle mirror is not refreshed on a schedule, so it says nothing), one item per vulnerability DB schema, when the newest mirror build is 72 hours old or more (warning) or 168 hours or more (error), measured from the build time, or when the mirror was never filled (warning, neverFilled, with no builtAt and no ageSeconds); it names the last mirror error as a code and blocks nothing. " +
			"rollout_stopped is listed, for instance admins only, while an update of the proxies, virtual IPs and agents is halted at a failure; rollout.environments names the environments with a failed part, and the item cannot be dismissed: it stays until the update goes on or is ended. " +
			"rollout_finished is listed, for instance admins only, once that update has finished, until one of them dismisses it with POST /api/settings/self-update/rollout/dismiss; rollout.notUpdated and rollout.needsAttention say what was left. " +
			"rollout_ended is listed, for instance admins only, once an admin has ended that update, until it is dismissed the same way; rollout.endedBy says who did. " +
			"An update that failed at its server step, or that a later one superseded, has no rollout_ item. " +
			"update_outcome is listed, for instance admins only, once an update of TierPlan itself has ended, until one of them dismisses it with POST /api/settings/self-update/dismiss; the next outcome is listed again, and while an update runs none is. It is read from the database. Where rollout_finished or rollout_ended tells of the same update, or did before it was dismissed, the outcome updated is not listed: one update has one item. " +
			"file_outdated is listed, for instance admins only, while the compose or stack file of TierPlan's own install, as it was last applied, named an older version than the one that runs or another image; file says which. It cannot be dismissed and is not stored: it goes once a corrected file has been applied. It is answered from memory, so it may be some minutes behind until GET /api/settings/install is read, and while an update of TierPlan is unfinished it is not listed. " +
			"release_available is listed last, for instance admins only, while the last check for new TierPlan releases offers one that nobody has skipped; release.version is that version. It is information and not a fault, is worked out on each read and starts no check. " +
			"The plain-HTTP warning is the browser's to compute and is not listed.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*WarningsOutput, error) {
		items := []WarningBody{}
		if !d.DataDir.Persisted {
			items = append(items, WarningBody{ID: warningDataNotPersisted, Reason: d.DataDir.Reason})
		}
		if d.Vault != nil && d.Vault.KeySource() == keySourceFile {
			_, err := d.Store.RQ.GetSetting(ctx, settingKeyBackupAck)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				items = append(items, WarningBody{ID: warningKeyBackup, KeyPath: filepath.Join(d.DataDir.Path, vault.KeyFile)})
			case err != nil:
				return nil, internal("read key backup acknowledgement", err)
			}
		}
		items = append(items, proxyItems(d)...)
		burstItems, err := refusalItems(ctx, d)
		if err != nil {
			return nil, internal("read refusal bursts", err)
		}
		items = append(items, burstItems...)
		failed, err := backupFailedItems(ctx, d)
		if err != nil {
			return nil, internal("read the scheduled backup runs", err)
		}
		items = append(items, failed...)
		unknown, err := unknownAgentsWarning(ctx, d)
		if err != nil {
			return nil, internal("read the unknown agents", err)
		}
		items = append(items, unknown...)
		httpsList, err := httpsItems(ctx, d)
		if err != nil {
			return nil, internal("read the HTTPS state", err)
		}
		items = append(items, httpsList...)
		renderList, err := ingressRenderItems(ctx, d)
		if err != nil {
			return nil, internal("read the ingress render state", err)
		}
		items = append(items, renderList...)
		ingressList, err := ingressItems(ctx, d)
		if err != nil {
			return nil, internal("read the certificate state", err)
		}
		items = append(items, ingressList...)
		staleList, err := vulnDBStaleItems(ctx, d)
		if err != nil {
			return nil, internal("read the vulnerability DB mirror state", err)
		}
		items = append(items, staleList...)
		rolled, err := rolloutItems(ctx, d)
		if err != nil {
			return nil, internal("read who may be told of an update of the proxies and agents", err)
		}
		items = append(items, rolled...)
		updated, err := updateItems(ctx, d)
		if err != nil {
			return nil, internal("read who may be told of an update", err)
		}
		items = append(items, updated...)
		files, err := fileItems(ctx, d)
		if err != nil {
			return nil, internal("read who may be told of the compose or stack file", err)
		}
		items = append(items, files...)
		// Last: it is information, after everything that is wrong (D-43).
		releaseList, err := releaseItems(ctx, d)
		if err != nil {
			return nil, internal("read who may be told of a release", err)
		}
		items = append(items, releaseList...)
		return &WarningsOutput{CacheControl: "no-store", Body: WarningsBody{Items: items}}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "acknowledgeKeyBackup",
		Method:        http.MethodPost,
		Path:          "/api/warnings/key-backup/ack",
		Summary:       "Acknowledge the encryption key backup reminder",
		Description:   "Records, once for the whole instance, that the generated encryption key has been backed up, and audits it as warning.acknowledged.",
		DefaultStatus: http.StatusNoContent,
		Tags:          []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *AcknowledgeKeyBackupInput) (*struct{}, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		tx, err := d.Store.Write.BeginTx(ctx, nil)
		if err != nil {
			return nil, internal("begin", err)
		}
		defer func() { _ = tx.Rollback() }() // a no-op once committed

		now := time.Now().UTC().UnixNano()
		if err := d.Store.Q.WithTx(tx).UpsertSetting(ctx, sqlc.UpsertSettingParams{
			Key: settingKeyBackupAck, Value: strconv.FormatInt(now, 10), UpdatedAt: now,
		}); err != nil {
			return nil, internal("store acknowledgement", err)
		}
		if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
			Actor:      p.AuditActor(),
			Action:     audit.ActionWarningAcknowledged,
			TargetType: targetKeyBackup,
			TargetID:   targetKeyBackup,
			Result:     audit.ResultSuccess,
			IP:         httpx.ClientIP(ctx),
			UserAgent:  in.UserAgent,
		}); err != nil {
			return nil, internal("audit acknowledgement", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, internal("commit", err)
		}
		return nil, nil
	})
}

// proxyItems turns what the proxy observer has seen into warnings: one per kind,
// from the newest sighting of it. The sightings carry the TCP peer and the
// request's own host and scheme, never a forwarded value, so nothing a caller
// chose is believed here; the bell shows them to settings.read holders only.
func proxyItems(d AccountDeps) []WarningBody {
	if d.Proxy == nil {
		return nil
	}
	newest := map[string]httpx.Signal{}
	for _, s := range d.Proxy.Signals() {
		if _, ok := newest[s.Kind]; !ok {
			newest[s.Kind] = s
		}
	}
	var out []WarningBody
	for _, kind := range proxyKinds {
		s, ok := newest[kind]
		if !ok {
			continue
		}
		w := WarningBody{ID: warningProxyPrefix + kind, IP: s.Peer}
		if kind == httpx.SignalURLMismatch {
			w.Host, w.Scheme, w.URL = s.Host, s.Scheme, d.Instance.PublicURL()
		}
		out = append(out, w)
	}
	return out
}

// refusalItems turns the recent refusal bursts into warnings, one per user
// naming the newest burst, for an active instance admin only: a refusal burst
// names a user, which no one else may see (T-03-39).
func refusalItems(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.Refusals == nil || d.Checker == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	var out []WarningBody
	seen := map[string]bool{}
	for _, b := range d.Refusals.Bursts(now()) { // newest first
		if seen[b.ActorID] {
			continue
		}
		seen[b.ActorID] = true
		out = append(out, WarningBody{ID: warningRefusalBurst, Subject: b.ActorName, Count: b.Count})
	}
	return out, nil
}

// backupFailedItems is the backup_failed warning: while scheduled backups are on
// and the newest finished run did not write a backup, naming why and when the
// last good one finished. A later successful run ends it, and so does turning the
// schedule off, since nothing is then going to run. It is for an active instance
// admin only: the reason can name paths on the host (T-03-114).
func backupFailedItems(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.Checker == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	sched, err := backup.LoadSchedule(ctx, d.Store)
	if err != nil {
		return nil, err
	}
	if !sched.Enabled {
		return nil, nil
	}
	last, err := d.Store.RQ.LastScheduleRun(ctx)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && last.Ok != 0) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	item := WarningBody{ID: warningBackupFailed, Subject: last.Error}
	switch good, err := d.Store.RQ.LastSuccessfulScheduleRun(ctx); {
	case err == nil && good.FinishedAt.Valid:
		since := time.Unix(0, good.FinishedAt.Int64).UTC()
		item.Since = &since
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	return []WarningBody{item}, nil
}

// unknownAgentsWarning is the unknown_agents warning: how many agents are being
// refused unknown_agent right now, for an active instance admin only (the list
// names nodes and addresses). It is derived from the in-memory registry, so it
// empties by itself 24 hours after the agents stop trying (D-31).
func unknownAgentsWarning(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.Unknown == nil || d.Checker == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	list, err := unknownAgentItems(ctx, UnknownAgentsDeps{Unknown: d.Unknown, Store: d.Store, Now: d.Now})
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	return []WarningBody{{ID: warningUnknownAgents, Count: len(list)}}, nil
}

// httpsWarningIDs maps each HTTPS alert kind to its warning ID.
var httpsWarningIDs = map[acme.AlertKind]string{
	acme.AlertFallback:      warningHTTPSFallback,
	acme.AlertRenewalFailed: warningHTTPSRenewalFailed,
	acme.AlertPaused:        warningHTTPSPaused,
	acme.AlertClockOff:      warningHTTPSClockOff,
	acme.AlertExpiring:      warningHTTPSExpiring,
	acme.AlertTXTLeft:       warningHTTPSTXTLeft,
}

// httpsItems is the https_ warnings, for an active instance admin only: they name hosts, zones and
// resolvers. Each is derived from the state on every read, so it goes with its cause and there is
// nothing to acknowledge (D-02).
func httpsItems(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.HTTPS == nil || d.Checker == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	alerts, err := d.HTTPS(ctx)
	if err != nil {
		return nil, err
	}
	var out []WarningBody
	for _, al := range alerts {
		id, ok := httpsWarningIDs[al.Kind]
		if !ok {
			continue
		}
		b := &WarningHTTPSBody{
			Class: al.Class, Host: al.Host, Profile: al.Profile, TermsURL: al.TermsURL, Zone: al.Zone, Target: al.Target,
			Resolvers: al.Resolvers, NoCertificate: al.NoCertificate, NextAttemptAt: timePtr(al.NextAttemptAt),
			Reason: al.Reason, Until: timePtr(al.Until), Source: al.Source, NotAfter: timePtr(al.NotAfter),
			OffsetSeconds: int64(al.Offset / time.Second), MeasuredAt: timePtr(al.MeasuredAt), Record: al.Record,
			More: al.More, RetryPaused: al.RetryPaused,
		}
		if al.Kind == acme.AlertRenewalFailed {
			b.Port = d.ListenPort
		}
		out = append(out, WarningBody{ID: id, HTTPS: b})
	}
	return out, nil
}

// ingressWarningIDs maps each certificate alert kind to its warning ID.
var ingressWarningIDs = map[ingresscert.AlertKind]string{
	ingresscert.AlertExpiring:      warningIngressCertExpiring,
	ingresscert.AlertRenewalFailed: warningIngressCertRenewalFailed,
	ingresscert.AlertPaused:        warningIngressCertsPaused,
}

// ingressItems is the ingress_ warnings, for an active instance admin only, like the https_ ones: they name
// hostnames across every environment. Each is derived from the state on every read. In Phase 20 an
// environment Admin sees their certificates through the API list, not here.
func ingressItems(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.IngressCerts == nil || d.Checker == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	alerts, err := d.IngressCerts(ctx)
	if err != nil {
		return nil, err
	}
	var out []WarningBody
	for _, al := range alerts {
		id, ok := ingressWarningIDs[al.Kind]
		if !ok {
			continue
		}
		out = append(out, WarningBody{ID: id, Ingress: &WarningIngressCertBody{
			EnvID: al.EnvID, Hostname: al.Hostname, Issuer: al.Issuer, Source: al.Source, NotAfter: timePtr(al.NotAfter), Days: al.Days,
			Class: al.Class, NextAttemptAt: timePtr(al.NextAttemptAt), Reason: al.Reason, More: al.More,
		}})
	}
	return out, nil
}

// ingressRenderItems is the ingress_render_failed warning, for an active instance admin only like the ingress
// certificate items: it names hostnames across every environment. It is derived on every read from the reconciler's
// failures and never stored. Several failures give one item that names the oldest (it has kept its proxy frozen
// longest) and counts the others, so many broken routes cannot flood the bell.
func ingressRenderItems(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.IngressRender == nil || d.Checker == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	failures := d.IngressRender()
	if len(failures) == 0 {
		return nil, nil
	}
	oldest := failures[0]
	for _, f := range failures[1:] {
		if f.Since.Before(oldest.Since) || (f.Since.Equal(oldest.Since) && f.EnvID < oldest.EnvID) {
			oldest = f
		}
	}
	return []WarningBody{{ID: warningIngressRenderFailed, IngressRender: &WarningIngressRenderBody{
		EnvID: oldest.EnvID, Hostname: oldest.Hostname, Path: oldest.PathPrefix, Code: oldest.Code, More: len(failures) - 1,
	}}}, nil
}

// vulnDBStaleItems is the vuln_db_stale warning, for an active instance admin only: it tells of the install's
// vulnerability DB mirror, which a viewer or an environment's admin has no business with. It is derived on every read
// from the mirror's state rows and the clock and never stored. A failure to read the rows is logged and lists
// nothing, so the bell still answers.
func vulnDBStaleItems(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.VulnDBStates == nil || d.Checker == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	states, err := d.VulnDBStates(ctx)
	if err != nil {
		log := d.Log
		if log == nil {
			log = slog.Default()
		}
		log.Warn("warnings: read the vulnerability DB mirror state", "err", err)
		return nil, nil
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	return staleItems(states, d.ScanningInUse != nil && d.ScanningInUse(), now()), nil
}

// releaseItems is the release_available item, for an active instance admin only: that this TierPlan is behind a
// release, which may close a hole, is not for a viewer or an environment's admin to learn. It is derived on every
// read from what the last check stored and is never stored itself, so it goes when the version is skipped, the check
// is turned off, the offer is withdrawn or that version runs. A failure to read the notice is logged and lists
// nothing, so the bell still answers.
func releaseItems(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.ReleaseNotice == nil || d.Checker == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	version, err := d.ReleaseNotice(ctx)
	if err != nil {
		log := d.Log
		if log == nil {
			log = slog.Default()
		}
		log.Warn("warnings: read the release notice", "err", err)
		return nil, nil
	}
	if version == "" {
		return nil, nil
	}
	return []WarningBody{{ID: warningReleaseAvailable, Release: &WarningRelease{Version: version}}}, nil
}

// updateItems is the update_outcome item, for an active instance admin only: how the last update of TierPlan itself
// ended, until one of them dismisses it. It is read from the database alone, with no engine call and no file read, since
// every open page reads the bell. A failure to read it is logged and lists nothing.
func updateItems(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.Checker == nil || d.Store == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	last, there, err := outcome.Last(ctx, outcome.Deps{Store: d.Store})
	if err != nil {
		log := d.Log
		if log == nil {
			log = slog.Default()
		}
		log.Warn("warnings: read the outcome of the last update", "err", err)
		return nil, nil
	}
	// A finished or ended update of the proxies and agents says it instead: one update, one item.
	if !there || last.Outcome == selfupdatewire.OutcomeUpdated && rolloutTells(ctx, d, last.UpdateID) {
		return nil, nil
	}
	return []WarningBody{{ID: warningUpdateOutcome, Update: &WarningUpdate{
		UpdateID: last.UpdateID, Outcome: string(last.Outcome), NothingChanged: last.NothingChanged, DataRestored: last.DataRestored,
		From: last.From, To: last.To, StartedBy: nameOrNull(last.StartedBy), FinishedAt: last.FinishedAt,
	}}}, nil
}

// fileItems is the file_outdated item, for an active instance admin only: that the file is behind, and how TierPlan is
// deployed, is not for others to learn. It is answered from memory, is never stored and has no dismissal. There is none
// while an update is unfinished, when the file is between two states, and the install is not read for it then.
func fileItems(ctx context.Context, d AccountDeps) ([]WarningBody, error) {
	if d.FileOutdated == nil || d.Checker == nil {
		return nil, nil
	}
	a, err := d.Checker.Access(ctx, httpx.PrincipalFrom(ctx))
	if err != nil {
		return nil, err
	}
	if !a.Active || !a.InstanceAdmin {
		return nil, nil
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	if updateUnfinished(SettingsDeps{UpdateDriver: d.UpdateDriver, UpdateFiles: d.UpdateFiles, Log: log}) {
		return nil, nil
	}
	fact, ok := d.FileOutdated(ctx)
	if !ok {
		return nil, nil
	}
	return []WarningBody{{ID: warningFileOutdated, File: &WarningFile{
		Kind: string(fact.Kind), State: string(fact.State), Named: fact.Named,
	}}}, nil
}

// timePtr is t in UTC, or nil when t is the zero time.
func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}
