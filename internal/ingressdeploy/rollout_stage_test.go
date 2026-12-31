// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The stage of the proxies and keepalived over the production parts.

// loopSays fails unless the deployer's port says want of the environment's loop of kind, since since.
func loopSays(t *testing.T, r *rig, kind rollout.Kind, since time.Time, want rollout.LoopState) {
	t.Helper()
	got, err := r.svc.RolloutPort().LoopState(testsupport.Context(t), r.envID, kind, since)
	if err != nil || got != want {
		t.Errorf("the loop of the %s says %q, %v, want %q", kind, got, err, want)
	}
}

// TestRolloutLoopState: the classes of the loop's passes in the rollout's words.
func TestRolloutLoopState(t *testing.T) {
	r := enabledRig(t, rigOptions{})
	ctx := testsupport.Context(t)
	at := time.Date(2026, 11, 21, 12, 30, 0, 0, time.UTC)
	for class, want := range map[string]rollout.LoopState{
		ingressdeploy.EnsureOK:             rollout.LoopQuiet,
		ingressdeploy.EnsureUnreachable:    rollout.LoopUnreachable,
		ingressdeploy.EnsureLocked:         rollout.LoopBusy,
		ingressdeploy.EnsurePaused:         rollout.LoopBusy,
		ingressdeploy.EnsurePrivilegedLost: rollout.LoopNotAllowed,
		ingressdeploy.EnsureWriteFailed:    rollout.LoopWriteFailed,
		ingressdeploy.EnsureUpdateFailed:   rollout.LoopWriteFailed,
	} {
		if err := r.istore.RecordEnsure(ctx, r.envID, at, class); err != nil {
			t.Fatal(err)
		}
		loopSays(t, r, rollout.KindProxy, at, want)
		// A pass that ended before the part was opened says nothing of it.
		loopSays(t, r, rollout.KindProxy, at.Add(time.Nanosecond), rollout.LoopQuiet)
	}
	loopSays(t, r, rollout.KindKeepalived, at, rollout.LoopOff) // no virtual IP
	r.pause()
	loopSays(t, r, rollout.KindProxy, at.Add(time.Hour), rollout.LoopBusy)
	if _, err := r.istore.SetEnabled(ctx, r.envID, false, audit.SystemIngress.ID, nil); err != nil {
		t.Fatal(err)
	}
	loopSays(t, r, rollout.KindProxy, at, rollout.LoopOff)
}

// answer changes what the fake host's next deploy answers.
func (f *fakeSystem) answer(result stackops.DeployResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.result = result
}

// TestRolloutReadOnlyHost: a write refused by a read-only host is the class of any failed write; the port tells it apart,
// so that the part is left to the user and not called failed (D-10).
func TestRolloutReadOnlyHost(t *testing.T) {
	r := newStandaloneRig(t, standaloneRigOptions{})
	wantStandaloneDone(t, r.enable(ingressdeploy.EnableRequest{}))
	r.change(func(h *hostFixture) { h.Proxy = nil })
	r.sys.answer(stackops.DeployResult{Code: stackops.CodeHostReadOnly})
	r.round()
	loopSays(t, r.rig, rollout.KindProxy, time.Time{}, rollout.LoopNotAllowed)
	r.sys.answer(stackops.DeployResult{Code: "deploy_failed"})
	r.round()
	loopSays(t, r.rig, rollout.KindProxy, time.Time{}, rollout.LoopWriteFailed)
}
