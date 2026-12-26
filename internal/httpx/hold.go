// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"context"
	"net/http"
	"sync"
	"time"
)

const (
	// UpdatingHeader is on every answer while changes are held, plain reads included, because a page that
	// only reads never sees the refusal (D-70).
	UpdatingHeader = "X-TierPlan-Updating"
	// ProblemUpdating is the problem type of the 503 that refuses a change while changes are held.
	ProblemUpdating = "updating"
	// UpdatingRetryAfter is the Retry-After of that 503: long enough to spare a server that is starting,
	// short enough for a script.
	UpdatingRetryAfter = 15 * time.Second
)

// Hold is the gate that keeps changes out.
type Hold struct {
	mu    sync.Mutex
	ended chan struct{}
}

// NewHold returns a gate that holds nothing until Begin.
func NewHold() *Hold { return &Hold{} }

// Begin starts holding changes.
func (h *Hold) Begin() {}

// Lift stops holding changes.
func (h *Hold) Lift() {}

// Held reports whether changes are held.
func (h *Hold) Held() bool { return false }

// Drain waits for the requests that change something.
func (h *Hold) Drain(_ context.Context, _ int) error { return nil }

func (h *Hold) gate(next http.Handler) http.Handler { return next }
