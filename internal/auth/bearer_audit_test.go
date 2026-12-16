// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth_test

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
)

// failingRecorder refuses every entry and counts the attempts.
type failingRecorder struct{ calls atomic.Int32 }

func (f *failingRecorder) Record(context.Context, audit.Entry) error {
	f.calls.Add(1)
	return errors.New("audit store down")
}

// TestBearerAuditFailureDoesNotFailTheRequest: token.used is best effort, so a
// recorder that fails is logged and the token still authenticates (research A6).
func TestBearerAuditFailureDoesNotFailTheRequest(t *testing.T) {
	f := newCompositeFixture(t)
	raw := f.mint(t, "tok-fail")
	rec := &failingRecorder{}
	b := auth.NewBearer(f.st, auth.BearerOptions{
		Now: f.clk.now, Usage: auth.NewTokenUsage(f.st, slog.New(slog.DiscardHandler), f.clk.now),
		Audit: rec, Log: slog.New(slog.DiscardHandler),
	})
	r := request(false, "Bearer "+raw)
	p, err := b.Authenticate(r, raw)
	if err != nil || p == nil || p.Token == nil || p.Token.ID != "tok-fail" {
		t.Fatalf("Authenticate = %+v, %v; want the token principal", p, err)
	}
	if rec.calls.Load() != 1 {
		t.Fatalf("recorder calls = %d, want 1", rec.calls.Load())
	}
}
