// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"fmt"
	"net"
	"regexp"
	"strings"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// The placement constraint evaluator (RES-12). It follows swarmkit's
// manager/constraint package, which is what the scheduler itself runs, so the answer
// to "does this node match" is the one the swarm gives (RESEARCH Pattern 9): the
// operators are == and != only, values compare without regard to case, the label prefixes
// (node.labels., engine.labels.) do too and the names of labels do not, a field a node
// lacks is the empty string, and a key nobody defined matches no node. web/src/features/placement/constraint.ts is the same evaluator for
// the browser, and both read constraint-vectors.json.

var (
	// constraintKey and constraintValue are swarmkit's patterns. They are anchored and
	// bounded by RE2, so a hostile constraint cannot make the parse slow (T-06-35).
	constraintKey   = regexp.MustCompile(`^(?i)[a-z_][a-z0-9\-_.]+$`)
	constraintValue = regexp.MustCompile(`^(?i)[a-z0-9:\-_\s\.\*\(\)\?\+\[\]\\\^\$\|\/]+$`)
)

// Constraint is one parsed placement constraint: key, operator and value.
type Constraint struct {
	Key, Value string
	// Equal is true for ==, false for !=.
	Equal bool
}

// NodeFacts are the facts of one node that a constraint reads.
type NodeFacts struct {
	ID, Hostname, IP, Role, OS, Arch string
	Labels, EngineLabels             map[string]string
}

// ParseConstraint reads one constraint of the form key==value or key!=value. The key
// and the value are trimmed. A constraint with another operator, an empty side or a
// character the swarm does not accept is an error.
func ParseConstraint(s string) (Constraint, error) {
	for _, op := range []string{"==", "!="} {
		key, value, found := strings.Cut(s, op)
		if !found {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !constraintKey.MatchString(key) {
			return Constraint{}, fmt.Errorf("constraint %q: key %q is invalid", s, key)
		}
		if !constraintValue.MatchString(value) {
			return Constraint{}, fmt.Errorf("constraint %q: value %q is invalid", s, value)
		}
		return Constraint{Key: key, Value: value, Equal: op == "=="}, nil
	}
	return Constraint{}, fmt.Errorf("constraint %q: expected key==value or key!=value", s)
}

// NodeFactsOf takes the facts a constraint reads from a cluster node row. The role is the one the node holds
// now (NodeRow.EffectiveRole), as the scheduler reads it, not the one its spec asks for.
func NodeFactsOf(n dockerx.NodeRow) NodeFacts {
	return NodeFacts{
		ID: n.ID, Hostname: n.Hostname, IP: n.Address, Role: n.EffectiveRole(), OS: n.OS, Arch: n.Arch,
		Labels: n.Labels, EngineLabels: n.EngineLabels,
	}
}

const (
	nodeLabelPrefix   = "node.labels."
	engineLabelPrefix = "engine.labels."
)

// hasLabelPrefix reports whether key is prefix followed by at least one more character, the prefix
// compared without regard to case, as swarmkit's NodeMatches does.
func hasLabelPrefix(key, prefix string) bool {
	return len(key) > len(prefix) && strings.EqualFold(key[:len(prefix)], prefix)
}

// NodeLabel returns the name of the node label the constraint reads (the part of its key after
// node.labels., which is case-sensitive) and true, or "" and false for a constraint on anything else.
// The prefix is read without regard to case, as the swarm reads it.
func (c Constraint) NodeLabel() (string, bool) {
	if !hasLabelPrefix(c.Key, nodeLabelPrefix) {
		return "", false
	}
	return c.Key[len(nodeLabelPrefix):], true
}

// Matches reports whether the node satisfies the constraint.
func (c Constraint) Matches(n NodeFacts) bool {
	key := strings.ToLower(c.Key)
	switch {
	case key == "node.id":
		return c.matchValue(n.ID)
	case key == "node.hostname":
		return c.matchValue(n.Hostname)
	case key == "node.ip":
		return c.matchIP(n.IP)
	case key == "node.role":
		return c.matchValue(n.Role)
	case key == "node.platform.os":
		return c.matchValue(n.OS)
	case key == "node.platform.arch":
		return c.matchValue(n.Arch)
	// swarmkit matches the prefix without regard to case (strings.EqualFold) and the label name
	// after it with it, and a key that is only the prefix is no label key at all.
	case hasLabelPrefix(c.Key, nodeLabelPrefix):
		return c.matchValue(n.Labels[c.Key[len(nodeLabelPrefix):]])
	case hasLabelPrefix(c.Key, engineLabelPrefix):
		return c.matchValue(n.EngineLabels[c.Key[len(engineLabelPrefix):]])
	}
	// A key the swarm does not define matches no node, whichever the operator.
	return false
}

func (c Constraint) matchValue(got string) bool {
	return strings.EqualFold(c.Value, got) == c.Equal
}

// matchIP compares the node's address with an address or a CIDR. A value that is
// neither matches no node, whichever the operator.
func (c Constraint) matchIP(addr string) bool {
	node := net.ParseIP(addr)
	if ip := net.ParseIP(c.Value); ip != nil {
		return ip.Equal(node) == c.Equal
	}
	if _, subnet, err := net.ParseCIDR(c.Value); err == nil {
		return subnet.Contains(node) == c.Equal
	}
	return false
}

// NodeMatches answers as swarmkit's nodeMatches does, which is what decides whether the swarm keeps a task
// on its node through a placement change: when the constraints do not parse, constraint.Parse
// fails and the swarm goes on with none, so every node matches. A caller that must tell a typo from
// a mismatch uses MatchesAll.
func NodeMatches(constraints []string, n NodeFacts) bool {
	ok, err := MatchesAll(constraints, n)
	return err != nil || ok
}

// MatchesAll reports whether the node satisfies every constraint; no constraints
// match every node. A constraint that does not parse is an error, and the error says
// which, so a caller never reads a typo as "no node matches".
func MatchesAll(constraints []string, n NodeFacts) (bool, error) {
	parsed := make([]Constraint, 0, len(constraints))
	for _, s := range constraints {
		c, err := ParseConstraint(s)
		if err != nil {
			return false, err
		}
		parsed = append(parsed, c)
	}
	for _, c := range parsed {
		if !c.Matches(n) {
			return false, nil
		}
	}
	return true, nil
}
