// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// TierPlan's own route is a system route: its conditions are derived like any route's, with the tierplan-self network as
// the network it must be attached to (Phase 28 A-07), and its state follows RouteStates' precedence. An input that was not
// read is never reported ready (Phase 27 rule).

// systemRoute is TierPlan's own route as the store holds it.
var systemRoute = ingress.Route{Hostname: "tp.apps.example.org", PathPrefix: "/", Service: "tierplan", Port: 7480, Scheme: ingress.SchemeHTTPS}

// systemServingInput is the environment's input with the system route in the current bundle and both active nodes connected
// and applied it.
func systemServingInput() stackops.RouteStateInput {
	key := stackops.RouteKey{Hostname: systemRoute.Hostname, Path: "/"}
	return stackops.RouteStateInput{
		Enabled: true, BundleKnown: true, NodesApplied: true, ActiveNodes: 2, LiveNodes: 2, AppliedNodes: 2,
		InBundle: map[stackops.RouteKey]bool{key: true},
	}
}

func TestSystemRouteConditions(t *testing.T) {
	t.Parallel()
	key := stackops.RouteKey{Hostname: systemRoute.Hostname, Path: "/"}
	type cond struct{ state, reason string }
	ready := cond{stackops.CondReady, ""}
	cases := []struct {
		name                    string
		edit                    func(*stackops.RouteStateInput)
		attached, attachedKnown bool
		want                    [5]cond
		state, reason           string
	}{
		{
			name: "attached, certificate ready and applied", attached: true, attachedKnown: true,
			want:  [5]cond{ready, ready, ready, ready, ready},
			state: stackops.RouteServing,
		},
		{
			name: "not attached", attached: false, attachedKnown: true,
			edit: func(in *stackops.RouteStateInput) { in.InBundle = map[stackops.RouteKey]bool{} },
			want: [5]cond{
				ready, {stackops.CondNotReady, stackops.ReasonSelfNotAttached}, {stackops.CondUnknown, stackops.ReasonSelfNotAttached},
				ready, {stackops.CondNotReady, stackops.ReasonNotInBundle},
			},
			state: stackops.RouteNotAttached, reason: stackops.ReasonSelfNotAttached,
		},
		{
			name: "attachment not observed yet", attached: true, attachedKnown: false,
			want: [5]cond{
				ready, {stackops.CondUnknown, stackops.ReasonNotObserved}, {stackops.CondUnknown, stackops.ReasonNotObserved}, ready, ready,
			},
			state: stackops.RouteUnknown,
		},
		{
			name: "certificate pending", attached: true, attachedKnown: true,
			edit: func(in *stackops.RouteStateInput) {
				in.InBundle = map[stackops.RouteKey]bool{}
				in.Skipped = map[stackops.RouteKey]string{key: stackops.ReasonNoCertificate}
			},
			want: [5]cond{
				ready, ready, ready, {stackops.CondNotReady, stackops.ReasonNoCertificate}, {stackops.CondNotReady, stackops.ReasonNotInBundle},
			},
			state: stackops.RouteWaitingCertificate, reason: stackops.ReasonNoCertificate,
		},
		{
			name: "TierPlan's own input cannot be rendered (WR-09)", attached: true, attachedKnown: true,
			edit: func(in *stackops.RouteStateInput) {
				in.InBundle = map[stackops.RouteKey]bool{}
				in.Skipped = map[stackops.RouteKey]string{key: stackops.ReasonSelfInputInvalid}
			},
			want: [5]cond{
				ready, ready, {stackops.CondNotReady, stackops.ReasonSelfInputInvalid}, {stackops.CondUnknown, stackops.ReasonSelfInputInvalid},
				{stackops.CondNotReady, stackops.ReasonNotInBundle},
			},
			state: stackops.RouteBackendNotRunning,
		},
		{
			name: "bundle not applied by every node", attached: true, attachedKnown: true,
			edit:  func(in *stackops.RouteStateInput) { in.NodesApplied, in.AppliedNodes = false, 1 },
			want:  [5]cond{ready, ready, ready, ready, {stackops.CondNotReady, stackops.ReasonNodesBehind}},
			state: stackops.RoutePending,
		},
		{
			name: "no bundle yet", attached: true, attachedKnown: true,
			edit: func(in *stackops.RouteStateInput) { *in = stackops.RouteStateInput{Enabled: true} },
			want: [5]cond{
				ready, ready, ready, {stackops.CondUnknown, stackops.ReasonNoBundle}, {stackops.CondUnknown, stackops.ReasonNoBundle},
			},
			state: stackops.RoutePending,
		},
		{
			name: "ingress off", attached: true, attachedKnown: true,
			edit: func(in *stackops.RouteStateInput) { in.Enabled = false },
			want: [5]cond{
				ready, {stackops.CondUnknown, stackops.ReasonIngressOff}, {stackops.CondUnknown, stackops.ReasonIngressOff},
				{stackops.CondUnknown, stackops.ReasonIngressOff}, {stackops.CondUnknown, stackops.ReasonIngressOff},
			},
			state: stackops.RouteIngressOff,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := systemServingInput()
			if tc.edit != nil {
				tc.edit(&in)
			}
			conds := stackops.SystemRouteConditions(in, systemRoute, tc.attached, tc.attachedKnown)
			if len(conds) != len(conditionOrder) {
				t.Fatalf("conditions = %+v, want five", conds)
			}
			for i, c := range conds {
				if c.Code != conditionOrder[i] {
					t.Errorf("condition %d = %q, want %q", i, c.Code, conditionOrder[i])
				}
				if got := (cond{c.State, c.Reason}); got != tc.want[i] {
					t.Errorf("%s = %+v, want %+v", c.Code, got, tc.want[i])
				}
				if c.State == stackops.CondReady && c.Reason != "" {
					t.Errorf("%s is ready with reason %q", c.Code, c.Reason)
				}
			}
			if a := conds[4]; a.Applied != in.AppliedNodes || a.Total != in.ActiveNodes {
				t.Errorf("applied counts = %d of %d, want %d of %d", a.Applied, a.Total, in.AppliedNodes, in.ActiveNodes)
			}
			state, reason := stackops.SystemRouteState(conds)
			if state != tc.state || reason != tc.reason {
				t.Errorf("state = %q (%q), want %q (%q)", state, reason, tc.state, tc.reason)
			}
		})
	}

	t.Run("a list that is not the five is unknown", func(t *testing.T) {
		t.Parallel()
		if state, _ := stackops.SystemRouteState(nil); state != stackops.RouteUnknown {
			t.Errorf("state of no conditions = %q, want unknown", state)
		}
	})
}

// D-13: with no node connected the system route's applied condition is not ready with no_nodes and its state is no_proxy
// with an empty reason, the state RouteStates gives a stack route from the same input; self not attached still wins.
func TestSystemRouteStateNoProxy(t *testing.T) {
	t.Parallel()
	noProxy := func() stackops.RouteStateInput {
		in := systemServingInput()
		in.LiveNodes, in.AppliedNodes, in.NodesApplied = 0, 0, false
		return in
	}
	t.Run("no connected node is no_proxy with no reason", func(t *testing.T) {
		t.Parallel()
		conds := stackops.SystemRouteConditions(noProxy(), systemRoute, true, true)
		if a := conds[4]; a.State != stackops.CondNotReady || a.Reason != stackops.ReasonNoNodes {
			t.Errorf("applied = %s/%s, want not_ready/no_nodes", a.State, a.Reason)
		}
		if state, reason := stackops.SystemRouteState(conds); state != stackops.RouteNoProxy || reason != "" {
			t.Errorf("state = %q (%q), want no_proxy with an empty reason", state, reason)
		}
	})
	t.Run("self not attached still wins", func(t *testing.T) {
		t.Parallel()
		conds := stackops.SystemRouteConditions(noProxy(), systemRoute, false, true)
		if state, reason := stackops.SystemRouteState(conds); state != stackops.RouteNotAttached || reason != stackops.ReasonSelfNotAttached {
			t.Errorf("state = %q (%q), want not_attached (self_not_attached)", state, reason)
		}
	})
	t.Run("the stack route state is the same from the same input", func(t *testing.T) {
		t.Parallel()
		in := noProxy()
		in.Routes = []ingress.Route{systemRoute}
		in.Running, in.Attached = map[string]int{"tierplan": 1}, map[string]bool{"tierplan": true}
		got := stackops.RouteStates(in)
		state, _ := stackops.SystemRouteState(stackops.SystemRouteConditions(in, systemRoute, true, true))
		if len(got) != 1 || got[0].State != state || state != stackops.RouteNoProxy {
			t.Errorf("RouteStates = %+v, SystemRouteState = %q, want both no_proxy", got, state)
		}
	})
	t.Run("a connected node that applied the bundle serves", func(t *testing.T) {
		t.Parallel()
		in := systemServingInput()
		in.ActiveNodes, in.LiveNodes, in.AppliedNodes = 3, 1, 1
		if state, _ := stackops.SystemRouteState(stackops.SystemRouteConditions(in, systemRoute, true, true)); state != stackops.RouteServing {
			t.Errorf("state = %q, want serving", state)
		}
	})
}
