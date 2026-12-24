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
	// Key is the idempotency key the request was sent with, nil when it was sent without one. The Persister records it with
	// each job started for the request, in one step with the job (D-19). Set it before the first start and do not change it.
	Key *Key

	mu          sync.Mutex
	tokenCapped bool
	notRecorded bool
	jobIDs      []string
}

// Key names the request of a start, so that the same request sent again starts nothing (JOB-03). Its values are made by the
// caller of the hub: never the key as it was sent, nor any part of the request.
type Key struct {
	// Scope is who sent the key: a key is that principal's own (D-16).
	Scope string
	// Hash stands for the key.
	Hash string
	// Fingerprint stands for the request the key was sent with.
	Fingerprint string
}

// RecordedKey is what was recorded of a key that has started a job.
type RecordedKey struct {
	// Fingerprint is that of the request that first used the key.
	Fingerprint string
	// Answer is the first answer to that request, nil when none was recorded.
	Answer []byte
	// Jobs are the recorded jobs started for the key, oldest first, as they are on record.
	Jobs []Job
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
