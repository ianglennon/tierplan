// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/redact"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// What an instance admin is told of an update after it has ended (Phase 52, SELF-09): the dismissal of the bell's entry,
// and the log of the version that failed.

// problemUpdateOutcomeChanged is the 409 of a dismissal of an entry that is not the one the bell has now.
const problemUpdateOutcomeChanged = "update_outcome_changed"

// targetUpdateOutcome is the audit target of a dismissal; its ID is the update's.
const targetUpdateOutcome = "update_outcome"

// problemLogNotFound is the 404 of a log that is not there.
const problemLogNotFound = "log_not_found"

// SelfUpdateLogBody is the end of the log of the version that failed. It is a container's output and may hold secrets
// that no rule recognised.
type SelfUpdateLogBody struct {
	Text      string `json:"text" doc:"The last lines of the log, each ending in a newline: at most 200 lines and 64 KiB. Values that TierPlan recognises as secrets read <hidden>. Empty when no log was kept and there is only taskError"`
	Truncated bool   `json:"truncated" doc:"True when the log was, or may have been, longer than text"`
	TaskError string `json:"taskError" doc:"What swarm said of the task of the version that failed, at most 1 KiB, with values that TierPlan recognises as secrets hidden. Empty for an update of a plain container and when swarm said nothing"`
}

// SelfUpdateLogOutput wraps SelfUpdateLogBody for huma.
type SelfUpdateLogOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         SelfUpdateLogBody
}

// GetSelfUpdateLogInput carries what the audit row of a read records of its request.
type GetSelfUpdateLogInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
}

// auditUpdateLogViewed writes the logs.viewed row of a read that gives the log of the version that failed in the update
// of res. It holds who read it and never what it held. The log is given also when the row cannot be written, as a
// container's is.
func auditUpdateLogViewed(ctx context.Context, d SettingsDeps, p *rbac.Principal, res selfupdatewire.Result, userAgent string) {
	if err := d.Audit.Record(context.WithoutCancel(ctx), audit.Entry{
		Actor: p.AuditActor(), Action: audit.ActionLogsViewed, TargetType: audit.TargetTypeTierPlan, TargetID: res.To.Version,
		Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: userAgent,
		Details: map[string]string{"update_id": res.UpdateID, "outcome": string(res.Outcome)},
	}); err != nil {
		d.Log.Error("could not audit a read of the log of the version that failed", "error", err)
	}
}

// longestLogLine is the most bytes of one line that the helper writes, with its newline.
const longestLogLine = 4*jobs.MaxDetailRunes + 1

// there says whether the log route has anything to give.
func (b SelfUpdateLogBody) there() bool { return b.Text != "" || b.TaskError != "" }

// failedLog is what is kept of the version that failed in the update of res, its log and what swarm said of its task:
// what the state route says there is and what the log route gives, so that the two agree. There is nothing after an
// update that worked. What stands in the log's place and is not a log is logged and is none.
func failedLog(d SettingsDeps, res selfupdatewire.Result) (SelfUpdateLogBody, error) {
	var b SelfUpdateLogBody
	if res.Outcome == selfupdatewire.OutcomeUpdated {
		return b, nil
	}
	b.TaskError = maskedTaskError(res.TaskError)
	raw, there, err := d.UpdateFiles.ReadFailedLog()
	if errors.Is(err, exchange.ErrNotALog) {
		d.Log.Warn("the log of the version that failed is not read", "error", err)
		return b, nil
	}
	if err != nil || !there {
		return b, err
	}
	b.Text, b.Truncated = maskedTail(string(raw))
	return b, nil
}

// longestTaskError is the most bytes of swarm's word on a task that are told.
const longestTaskError = 1 << 10

// maskedTaskError is text, which the helper has hidden the service's values in, masked once more line by line as the
// log is, and cut to longestTaskError at the end of a character.
func maskedTaskError(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, line := range lines {
		lines[i], _ = redact.MaskLogLine(line, nil)
	}
	out := strings.Join(lines, "\n")
	if len(out) > longestTaskError {
		out = strings.ToValidUTF8(out[:longestTaskError], "")
	}
	return out
}

// maskedTail is the end of log, each line masked once more: at most exchange.FailedLogLines lines and
// exchange.FailedLogBytes, whole lines from the end. It is empty when no line holds anything.
//
// truncated says that lines are missing, here or before: the helper keeps the last lines and says nowhere that it left
// any out, so a file that is as full as the helper fills one counts as cut.
func maskedTail(log string) (text string, truncated bool) {
	lines := strings.Split(strings.TrimSuffix(log, "\n"), "\n")
	truncated = len(lines) >= exchange.FailedLogLines || len(log) > exchange.FailedLogBytes-longestLogLine
	lines = lines[max(len(lines)-exchange.FailedLogLines, 0):]
	var kept []string
	size := 0
	for _, line := range slices.Backward(lines) {
		// The values of the failed container's environment are not known here: the helper has hidden those.
		masked, _ := redact.MaskLogLine(line, nil)
		if size += len(masked) + 1; size > exchange.FailedLogBytes {
			truncated = true
			break
		}
		kept = append(kept, masked)
	}
	if !slices.ContainsFunc(kept, func(line string) bool { return line != "" }) {
		return "", false
	}
	slices.Reverse(kept)
	return strings.Join(kept, "\n") + "\n", truncated
}

// DismissSelfUpdateOutcomeInput names the update whose notice is dismissed.
type DismissSelfUpdateOutcomeInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		// UpdateID may be left out as far as the schema goes: the answer to none is the answer to another one.
		UpdateID string `json:"updateId,omitempty" maxLength:"64" doc:"update.updateId of the update_outcome warning that was shown"`
		// Outcome may be left out in the same way. One update can have two outcomes, so the ID alone does not say
		// which warning was read.
		Outcome string `json:"outcome,omitempty" maxLength:"16" doc:"update.outcome of the update_outcome warning that was shown"`
	}
}

// registerSelfUpdateNotice registers POST /api/settings/self-update/dismiss and GET /api/settings/self-update/log. Both
// need the permission that starts an update, which no token ever holds (D-01, D-41, D-63), and ask for no password.
func registerSelfUpdateNotice(r *httpx.Router, d SettingsDeps) {
	internal := func(what string, err error) error {
		d.Log.Error("settings request failed", "step", what, "error", err)
		return huma.Error500InternalServerError("internal error")
	}
	manage := rbac.Requirement{Perm: rbac.PermSelfUpdateManage, Scope: rbac.ScopeGlobal}

	httpx.Register(r, huma.Operation{
		OperationID: "dismissSelfUpdateOutcome",
		Method:      http.MethodPost,
		Path:        "/api/settings/self-update/dismiss",
		Summary:     "Dismiss the notice of how the last update of TierPlan ended",
		Description: "Takes the update_outcome warning out of the bell, for every instance admin and also after a restart; the next outcome is listed again. " +
			"It changes nothing else: GET /api/settings/self-update, the audit log and the job still say how the update ended. " +
			"The body names the warning that was shown, by its updateId and outcome. " +
			"409 " + problemUpdateOutcomeChanged + " when they are not those of the last outcome, or there is none, and nothing is dismissed; so a page that shows an older entry never takes a newer one away, also not the later outcome of the same update. " +
			"Dismissing the same one again answers 204 too. Audited as warning.acknowledged. Needs self_update.manage, an instance admin; no API token holds it.",
		DefaultStatus: http.StatusNoContent,
		Tags:          []string{"settings"},
	}, manage, func(ctx context.Context, in *DismissSelfUpdateOutcomeInput) (*struct{}, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		err := outcome.Dismiss(ctx, outcome.Deps{Store: d.Store, Audit: d.Audit}, in.Body.UpdateID, selfupdatewire.Outcome(in.Body.Outcome), audit.Entry{
			Actor:      p.AuditActor(),
			Action:     audit.ActionWarningAcknowledged,
			TargetType: targetUpdateOutcome,
			TargetID:   in.Body.UpdateID,
			Result:     audit.ResultSuccess,
			IP:         httpx.ClientIP(ctx),
			UserAgent:  in.UserAgent,
			// The row is written only when this is the outcome that is listed, so it is one of the format's words.
			Details: map[string]string{"outcome": in.Body.Outcome},
		})
		switch {
		case errors.Is(err, outcome.ErrNotLast):
			return nil, httpx.Problem(http.StatusConflict, problemUpdateOutcomeChanged, "That notice is no longer the last one.")
		case err != nil:
			return nil, internal("dismiss the notice of an update", err)
		}
		return nil, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "getSelfUpdateLog",
		Method:      http.MethodGet,
		Path:        "/api/settings/self-update/log",
		Summary:     "Get the log of the version of TierPlan that failed",
		Description: "The end of the log of the new version's container, saved before it was removed, for the last update that did not end as updated; it is kept until the next update starts. " +
			"At most 200 lines and 64 KiB. Values that look like secrets are hidden when the log is saved and again here, which cannot recognise every secret. " +
			"For a swarm service, taskError is what swarm said of the task that failed; there may be that and no log. " +
			"404 " + problemLogNotFound + " when neither was kept, after an update that worked and while an update runs. " +
			"A request that answers 200 is audited as logs.viewed with target type " + audit.TargetTypeTierPlan + "; no other request writes a row. " +
			"409 " + problemSelfUpdateUnavailable + " when the server cannot read its own install. Needs self_update.manage, an instance admin; no API token holds it.",
		Tags: []string{"settings"},
	}, manage, func(ctx context.Context, in *GetSelfUpdateLogInput) (*SelfUpdateLogOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if d.UpdateFiles == nil {
			return nil, httpx.Problem(http.StatusConflict, problemSelfUpdateUnavailable, "This server cannot read how it was installed.")
		}
		none := httpx.Problem(http.StatusNotFound, problemLogNotFound, "There is no log of a version that failed.")
		running, err := runningUpdate(d)
		if err != nil {
			return nil, internal("read the state of updates", err)
		}
		if running != nil {
			return nil, none
		}
		res, there, err := d.UpdateFiles.ReadResult()
		if err != nil {
			return nil, internal("read the result of the last update", err)
		}
		if !there {
			return nil, none
		}
		body, err := failedLog(d, res)
		if err != nil {
			return nil, internal("read the log of the version that failed", err)
		}
		if !body.there() {
			return nil, none
		}
		auditUpdateLogViewed(ctx, d, p, res, in.UserAgent)
		return &SelfUpdateLogOutput{CacheControl: "no-store", Body: body}, nil
	})
}
