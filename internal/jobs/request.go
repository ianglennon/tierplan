// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// This file is what the hub knows of the request that asks for a job. A Request is put into the request's context with
// WithRequest and read back by Hub.StartFor. The start routes and the backup restore set it, and nothing else does: a
// context without one is a start of the system, which no person or token asked for.

package jobs

import (
	"context"
	"slices"
	"sync"
)

// Request is what the hub knows of the request that starts a job, and what became of the start. One Request belongs to one
// request, which may start several jobs, as a fleet run does. Use it by pointer.
type Request struct {
	// TokenID is the ID of the API token that asked, empty for a session. It counts the token's running jobs (D-22) and is
	// kept with each job. Set it before the first start and do not change it.
	TokenID string

	mu          sync.Mutex
	tokenCapped bool
	notRecorded bool
	jobIDs      []string
}

// TokenCapped reports whether a start of this request was refused because its token had the most jobs running.
func (q *Request) TokenCapped() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.tokenCapped
}

// NotRecorded reports whether a start of this request was refused because it could not be recorded (ErrNotRecorded).
func (q *Request) NotRecorded() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.notRecorded
}

// JobIDs are the IDs of the jobs that were started for this request, in the order they started. A refused start adds none.
func (q *Request) JobIDs() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.jobIDs)
}

func (q *Request) noteTokenCapped() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.tokenCapped = true
}

func (q *Request) noteNotRecorded() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.notRecorded = true
}

func (q *Request) noteStarted(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.jobIDs = append(q.jobIDs, id)
}

type requestKey struct{}

// WithRequest is ctx carrying q, for Hub.StartFor to read.
func WithRequest(ctx context.Context, q *Request) context.Context {
	return context.WithValue(ctx, requestKey{}, q)
}

// RequestFrom is the Request ctx carries, nil when it carries none.
func RequestFrom(ctx context.Context) *Request {
	q, _ := ctx.Value(requestKey{}).(*Request)
	return q
}
