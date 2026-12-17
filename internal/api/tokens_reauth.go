// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// maxTokenPassword is the longest currentPassword a token route reads. A longer one is
// refused by the handler, not by the schema, so the refusal never carries the value.
const maxTokenPassword = 1024

// checkTokenPassword is the password re-entry a write token's creation or rotation needs
// (D-02): the signed-in user proves they know their own password in the same request. It is
// changePassword's check, over the same limiter instance, so a guess spends one budget
// whichever route it goes through.
//
// A limited attempt is audited as action denied with reason rate_limited and answered 429;
// a wrong or empty password is audited as action failure with reason current_password_incorrect
// and answered 422 on body.currentPassword. Both rows target the signed-in user (RESEARCH A3, A8),
// whose password it is. details is added to both rows: a service account's token route passes
// owner_id and owner_kind there, so the log says whose token the attempt was for (a person's own
// routes pass nil). It holds no secret. The password is never logged, audited or echoed: a problem
// carries the field and a stable code, no value. A nil return means the password is right.
func checkTokenPassword(ctx context.Context, d AccessDeps, p *rbac.Principal, password, action, userAgent string, details map[string]string) error {
	ip := httpx.ClientIP(ctx)
	record := func(result audit.Result, reason string) error {
		if err := d.Access.Audit.Record(ctx, audit.Entry{
			Actor:      p.AuditActor(),
			Action:     action,
			TargetType: "user",
			TargetID:   p.ID,
			Result:     result,
			Reason:     reason,
			IP:         ip,
			UserAgent:  userAgent,
			Details:    details,
		}); err != nil {
			d.Log.Error("audit refused token password check", "action", action, "error", err)
			return huma.Error500InternalServerError("internal error")
		}
		return nil
	}

	// Before the lookup and the hash: a refused attempt costs almost nothing.
	if d.PasswordLimiter != nil && !d.PasswordLimiter.Allow(p.ID) {
		d.Log.Warn("token password attempts rate limited", "user_id", p.ID, "ip", ip)
		if err := record(audit.ResultDenied, reasonRateLimited); err != nil {
			return err
		}
		return httpx.Problem(http.StatusTooManyRequests, problemRateLimited, "Too many attempts. Wait a minute and try again.")
	}

	u, err := d.Store.RQ.GetUserByID(ctx, p.ID)
	if err != nil {
		d.Log.Error("token password check: look up user", "error", err)
		return huma.Error500InternalServerError("internal error")
	}
	// An empty password is wrong, whatever the hash says.
	ok := password != ""
	if ok {
		ok, err = auth.VerifyPassword(password, u.PasswordHash)
		if err != nil {
			// An unreadable stored hash is a data problem, not a way past the check.
			d.Log.Error("stored password hash is unreadable", "user_id", u.ID, "error", err)
			ok = false
		}
	}
	if ok {
		return nil
	}
	if err := record(audit.ResultFailure, reasonCurrentPasswordIncorrect); err != nil {
		return err
	}
	return validationProblem("body.currentPassword", codeCurrentPasswordIncorrect)
}
