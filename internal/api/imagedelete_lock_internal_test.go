// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// The paths of a remove of scope unused that no server built the usual way can reach (plan 48-07, D-10). Both call the
// handler itself on dependencies with no environment reader, which panics when it is used.

func unusedRequest() *ImageRemoveInput {
	in := &ImageRemoveInput{}
	in.Body.Scope = scopeUnused
	in.Body.Targets = []ImageRemoveTarget{{NodeID: "node-1", ImageID: "sha256:1"}}
	return in
}

func TestUnusedDeleteFreesTheLockOnAPanic(t *testing.T) {
	t.Parallel()
	locks := stackops.NewLocks()
	d := ImagesDeps{Locks: locks, Log: slog.New(slog.DiscardHandler)}
	panicked := func() (panicked bool) {
		defer func() { panicked = recover() != nil }()
		_, _ = removeImages(context.Background(), d, &rbac.Principal{Name: "ops"}, "env-1", "local", unusedRequest())
		return false
	}()
	if !panicked {
		t.Fatal("the read of the environment did not panic, so nothing was proven")
	}
	if h, held := locks.Held("env-1"); held {
		t.Fatalf("the lock is still held after a panic: %+v", h)
	}
}

// A server with no operation lock deletes nothing: it answers 500 before it reads anything.
func TestUnusedDeleteWithoutAnOperationLock(t *testing.T) {
	t.Parallel()
	d := ImagesDeps{Log: slog.New(slog.DiscardHandler)}
	out, err := removeImages(context.Background(), d, &rbac.Principal{Name: "ops"}, "env-1", "local", unusedRequest())
	var status huma.StatusError
	if out != nil || !errors.As(err, &status) || status.GetStatus() != http.StatusInternalServerError {
		t.Fatalf("answer = %+v, error = %v, want a 500", out, err)
	}
}
