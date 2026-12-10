// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackopstest

import (
	"context"
	"slices"
	"sync"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// FakeScanGate is a stackops.ScanGate a test scripts: the policy it answers, the verdict it returns, a hook that runs
// when it is asked to judge, and a record of every request. It is safe for the goroutine of a job to call while the
// test reads it.
type FakeScanGate struct {
	// PolicyAnswer is what Policy answers; NewFakeScanGate sets Gated.
	PolicyAnswer stackops.GatePolicy
	// Verdict is what Judge returns. An empty Outcome is stackops.GatePassed.
	Verdict stackops.GateVerdict
	// OnJudge, when set, runs inside Judge with the request, before it answers, so a test can look at the engine at that
	// exact point, call req.Pull, set Verdict from what it pulled, or cancel the deploy's context.
	OnJudge func(stackops.GateRequest)

	mu       sync.Mutex
	requests []stackops.GateRequest
}

// NewFakeScanGate is a gate that gates the environment and passes whatever it is asked.
func NewFakeScanGate() *FakeScanGate {
	return &FakeScanGate{PolicyAnswer: stackops.GatePolicy{Gated: true}}
}

var _ stackops.ScanGate = (*FakeScanGate)(nil)

// Policy answers PolicyAnswer.
func (f *FakeScanGate) Policy(_ context.Context, _ string) stackops.GatePolicy {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.PolicyAnswer
}

// Judge records the request, runs OnJudge and returns Verdict.
func (f *FakeScanGate) Judge(_ context.Context, req stackops.GateRequest, _ *jobs.Reporter) stackops.GateVerdict {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	hook := f.OnJudge
	f.mu.Unlock()
	// The hook runs before the verdict is read, so it may set Verdict (the images it pulled, say) for this very answer.
	if hook != nil {
		hook(req)
	}
	f.mu.Lock()
	v := f.Verdict
	f.mu.Unlock()
	if v.Outcome == "" {
		v.Outcome = stackops.GatePassed
	}
	return v
}

// Requests are the requests Judge was asked, in order.
func (f *FakeScanGate) Requests() []stackops.GateRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// Judged is how many times Judge was asked.
func (f *FakeScanGate) Judged() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}
