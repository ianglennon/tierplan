// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// The placement constraint evaluator (plan 06-11, RES-12, RESEARCH Pattern 9). The
// vector file is shared with the browser's evaluator (constraint.test.ts), so the two
// cannot disagree about which nodes a constraint matches.

const constraintVectors = "../../web/src/features/placement/constraint-vectors.json"

type vectorNode struct {
	ID           string            `json:"id"`
	Hostname     string            `json:"hostname"`
	IP           string            `json:"ip"`
	Role         string            `json:"role"`
	OS           string            `json:"os"`
	Arch         string            `json:"arch"`
	Labels       map[string]string `json:"labels"`
	EngineLabels map[string]string `json:"engineLabels"`
}

type vector struct {
	Constraint string     `json:"constraint"`
	Node       vectorNode `json:"node"`
	Matches    bool       `json:"matches"`
	Error      bool       `json:"error"`
}

func loadVectors(t *testing.T) []vector {
	t.Helper()
	raw, err := os.ReadFile(constraintVectors)
	if err != nil {
		t.Fatalf("read the shared constraint vectors: %v", err)
	}
	var vs []vector
	if err := json.Unmarshal(raw, &vs); err != nil {
		t.Fatalf("parse %s: %v", constraintVectors, err)
	}
	return vs
}

func factsOf(n vectorNode) NodeFacts { return NodeFacts(n) }

func TestConstraintVectorsHoldEnoughCases(t *testing.T) {
	if n := len(loadVectors(t)); n < 30 {
		t.Fatalf("the shared vectors hold %d cases, want at least 30", n)
	}
}

func TestConstraintMatchesTheSharedVectors(t *testing.T) {
	for _, v := range loadVectors(t) {
		t.Run(v.Constraint, func(t *testing.T) {
			got, err := MatchesAll([]string{v.Constraint}, factsOf(v.Node))
			if v.Error {
				if err == nil {
					t.Fatalf("MatchesAll(%q) = %v, nil; want a parse error", v.Constraint, got)
				}
				if _, perr := ParseConstraint(v.Constraint); perr == nil {
					t.Fatalf("ParseConstraint(%q) accepted a constraint the vectors call an error", v.Constraint)
				}
				return
			}
			if err != nil {
				t.Fatalf("MatchesAll(%q): %v", v.Constraint, err)
			}
			if got != v.Matches {
				t.Errorf("MatchesAll(%q) on node %q = %v, want %v", v.Constraint, v.Node.ID, got, v.Matches)
			}
		})
	}
}

func TestParseConstraintKeepsKeyOperatorAndValue(t *testing.T) {
	c, err := ParseConstraint("  node.labels.disk != SSD ")
	if err != nil {
		t.Fatalf("ParseConstraint: %v", err)
	}
	if c.Key != "node.labels.disk" || c.Value != "SSD" || c.Equal {
		t.Errorf("c = %+v, want key node.labels.disk, value SSD, not equal", c)
	}
	if c, err := ParseConstraint("node.role==manager"); err != nil || !c.Equal {
		t.Errorf("ParseConstraint(==) = %+v, %v, want Equal", c, err)
	}
}

func TestMatchesAllNeedsEveryConstraintAndRefusesABadOne(t *testing.T) {
	n := NodeFacts{ID: "n1", Role: "worker", Labels: map[string]string{"disk": "ssd"}}
	if ok, err := MatchesAll(nil, n); err != nil || !ok {
		t.Errorf("no constraints = %v, %v, want a match", ok, err)
	}
	if ok, err := MatchesAll([]string{"node.role==worker", "node.labels.disk==ssd"}, n); err != nil || !ok {
		t.Errorf("both true = %v, %v, want a match", ok, err)
	}
	if ok, err := MatchesAll([]string{"node.role==worker", "node.labels.disk==hdd"}, n); err != nil || ok {
		t.Errorf("one false = %v, %v, want no match", ok, err)
	}
	ok, err := MatchesAll([]string{"node.role==worker", "node.role=manager"}, n)
	if err == nil || ok {
		t.Errorf("a bad constraint = %v, %v, want an error and no match", ok, err)
	}
	if err != nil && !strings.Contains(err.Error(), "node.role=manager") {
		t.Errorf("the error %q does not name the constraint", err)
	}
}

func TestNodeFactsOfReadsTheClusterRow(t *testing.T) {
	got := NodeFactsOf(dockerx.NodeRow{
		ID: "n1", Hostname: "mgr-a", Role: "manager", OS: "linux", Arch: "aarch64", Address: "10.0.0.5",
		Labels: map[string]string{"zone": "a"}, EngineLabels: map[string]string{"type": "gpu"},
	})
	if got.ID != "n1" || got.Hostname != "mgr-a" || got.IP != "10.0.0.5" || got.Role != "manager" || got.OS != "linux" || got.Arch != "aarch64" {
		t.Errorf("facts = %+v", got)
	}
	if got.Labels["zone"] != "a" || got.EngineLabels["type"] != "gpu" {
		t.Errorf("facts labels = %v, engine labels = %v", got.Labels, got.EngineLabels)
	}
}

// The scheduler matches node.role against the role a node holds, not the one its spec asks for, which differ while a
// node is being promoted or demoted. A row with no observed role (a test's, or any not read from the swarm) uses Role.
func TestNodeFactsOfReadsTheRoleTheNodeHolds(t *testing.T) {
	t.Parallel()
	if got := NodeFactsOf(dockerx.NodeRow{Role: "worker", ObservedRole: "manager"}).Role; got != "manager" {
		t.Errorf("role = %q, want the observed manager", got)
	}
	if got := NodeFactsOf(dockerx.NodeRow{Role: "manager", ObservedRole: "worker"}).Role; got != "worker" {
		t.Errorf("role = %q, want the observed worker", got)
	}
	if got := NodeFactsOf(dockerx.NodeRow{Role: "manager"}).Role; got != "manager" {
		t.Errorf("role = %q, want the spec role when there is no observed one", got)
	}
}

// Swarm matches node.ip against the address Docker reports, so a node reported at 0.0.0.0 keeps that address as its
// fact even when its manager address names another: a node.ip constraint naming the manager address's host does not
// match it, as it does not in swarm.
func TestNodeFactsOfKeepsTheReportedAddressForNodeIP(t *testing.T) {
	row := dockerx.NodeRow{ID: "n1", Hostname: "mgr-a", Role: "manager", Address: "0.0.0.0", ManagerAddr: "192.168.4.12:2377"}
	facts := NodeFactsOf(row)
	if facts.IP != "0.0.0.0" {
		t.Fatalf("facts.IP = %q, want the reported 0.0.0.0", facts.IP)
	}
	for s, want := range map[string]bool{
		"node.ip==192.168.4.12": false,
		"node.ip!=192.168.4.12": true,
	} {
		c, err := ParseConstraint(s)
		if err != nil {
			t.Fatalf("ParseConstraint(%q): %v", s, err)
		}
		if got := c.Matches(facts); got != want {
			t.Errorf("%s matches = %v, want %v", s, got, want)
		}
	}
}

// swarmkit's NodeMatches reads a constraint that does not parse as no constraint at all (the Parse error is
// logged and the empty list matches every node), which is what decides whether the swarm keeps a task.
func TestNodeMatchesFollowsSwarmkitForAConstraintThatDoesNotParse(t *testing.T) {
	t.Parallel()
	n := NodeFacts{ID: "n1", Role: "worker", Labels: map[string]string{"disk": "ssd"}}
	tests := []struct {
		name        string
		constraints []string
		want        bool
	}{
		{"none", nil, true},
		{"a match", []string{"node.labels.disk==ssd"}, true},
		{"a mismatch", []string{"node.labels.disk==hdd"}, false},
		{"one that does not parse among others", []string{"node.labels.disk==hdd", "not a constraint"}, true},
		{"a value the swarm refuses", []string{"node.labels.disk==a@b"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := NodeMatches(tc.constraints, n); got != tc.want {
				t.Errorf("NodeMatches(%q) = %v, want %v", tc.constraints, got, tc.want)
			}
		})
	}
}

func TestParseConstraintAcceptsABarInAValueAsSwarmkitDoes(t *testing.T) {
	t.Parallel()
	c, err := ParseConstraint("node.labels.tier==a|b")
	if err != nil || c.Value != "a|b" {
		t.Fatalf("ParseConstraint = %+v, %v, want the value a|b", c, err)
	}
}

func TestNodeLabelReadsThePrefixWithoutRegardToCase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		key  string
		name string
		ok   bool
	}{
		{"node.labels.zone", "zone", true},
		{"Node.Labels.Zone", "Zone", true},
		{"node.labels.", "", false},
		{"engine.labels.zone", "", false},
		{"node.role", "", false},
	}
	for _, tc := range tests {
		name, ok := Constraint{Key: tc.key}.NodeLabel()
		if name != tc.name || ok != tc.ok {
			t.Errorf("NodeLabel(%q) = %q, %v, want %q, %v", tc.key, name, ok, tc.name, tc.ok)
		}
	}
}
