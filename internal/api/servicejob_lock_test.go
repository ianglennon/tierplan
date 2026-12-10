// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/updates"
)

// TestOperationLockedByServiceWrite: a deploy refused because a Services-page create or edit holds the environment's lock
// is told that the service is being changed, not that an image update runs, with the kind, the service and the job in
// the problem's details and no empty stack named.
func TestOperationLockedByServiceWrite(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	operator := f.caller(t, e, "operator-1", "operator")
	alpha := newStack(t, admin, "alpha")
	h := stackops.Holder{
		Kind: stackops.HolderKindServiceWrite, JobID: "job-svc", Workload: "web", By: "ada",
		Started: time.Date(2026, 1, 1, 8, 30, 0, 0, time.UTC),
	}
	release, _, ok := f.stackLocks.TryAcquire(e.ID, h)
	if !ok {
		t.Fatal("the lock was not free")
	}
	t.Cleanup(release)

	rec := operator.deploy(alpha.ID, `{"draftVersion":1}`)
	if rec.Code != http.StatusConflict || problemType(t, rec) != "operation_locked" {
		t.Fatalf("a deploy while a service is changed: %d %s, want 409 operation_locked", rec.Code, rec.Body)
	}
	pr := problemOf(t, rec)
	if want := "Service web is being changed on " + e.Name + ", started 2026-01-01T08:30:00Z. Try again when it finishes."; pr.Detail != want {
		t.Errorf("detail = %q, want %q", pr.Detail, want)
	}
	var named []string
	for _, er := range pr.Errors {
		named = append(named, er.Location+"="+er.Message)
	}
	for _, want := range []string{"kind=service_write", "workload=web", "job=job-svc", "started=2026-01-01T08:30:00Z"} {
		if !slices.Contains(named, want) {
			t.Errorf("errors = %v, want %s", named, want)
		}
	}
	if slices.ContainsFunc(named, func(s string) bool { return strings.HasPrefix(s, "stack=") || strings.HasPrefix(s, "stackId=") }) {
		t.Errorf("errors = %v, want no empty stack named", named)
	}
	if got := updates.HolderKind(h); got != updates.HolderService {
		t.Errorf("HolderKind of a service write = %q, want %q", got, updates.HolderService)
	}
}
