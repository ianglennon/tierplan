// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rbac

import (
	"slices"
	"strings"
)

// SourceKind says where a grant came from (D-06).
type SourceKind string

// Where a grant can come from.
const (
	// SourceInstanceAdmin is the instance-admin flag: Admin on every environment.
	SourceInstanceAdmin SourceKind = "instance"
	// SourceAllEnvironments is an assignment made to the user that applies to
	// every environment (D-05).
	SourceAllEnvironments SourceKind = "all"
	// SourceTeam is an assignment made to a team the user belongs to.
	SourceTeam SourceKind = "team"
	// SourceDirect is an assignment made to the user on one environment.
	SourceDirect SourceKind = "direct"
)

// rank orders the kinds as the user page lists them.
func (k SourceKind) rank() int {
	switch k {
	case SourceInstanceAdmin:
		return 0
	case SourceAllEnvironments:
		return 1
	case SourceTeam:
		return 2
	}
	return 3
}

// Source is one grant that contributes to a user's access. TeamID and TeamName
// are set for SourceTeam only.
type Source struct {
	Kind     SourceKind
	TeamID   string
	TeamName string
}

func compareSources(a, b Source) int {
	if c := a.Kind.rank() - b.Kind.rank(); c != 0 {
		return c
	}
	if c := strings.Compare(a.TeamName, b.TeamName); c != 0 {
		return c
	}
	return strings.Compare(a.TeamID, b.TeamID)
}

// EnvAccess is a user's effective access to one environment: the highest role
// any grant gives, the union of the dangerous extras, and every source that
// contributed (D-06). The zero value is no access.
type EnvAccess struct {
	Role    Role
	Extras  []Perm
	Sources []Source

	// tokenMode is the mode of the API token the access was narrowed for
	// (phase 39 D-05). The zero value means no token: a session's access.
	tokenMode TokenMode
}

// Allows reports whether the access holds an environment-scoped permission: the
// role is at least the permission's MinRole, and a permission that is an Extra
// is held by an Admin always, by an Operator only when an assignment carries it,
// and by a Viewer never (D-15, D-16, D-17). Under a token the permission's token
// class must also be one the token's mode allows, and no Extra is held whatever
// the role (phase 39 D-05).
func (a EnvAccess) Allows(reg Permission) bool {
	if a.tokenMode != 0 && (reg.Extra || !classAllowed(reg.TokenClass, a.tokenMode)) {
		return false
	}
	if reg.Scope != ScopeEnvironment || a.Role == RoleNone || a.Role < reg.MinRole {
		return false
	}
	if !reg.Extra || a.Role == RoleAdmin {
		return true
	}
	return a.Role >= RoleOperator && slices.Contains(a.Extras, reg.Name)
}

// IsEnvAdmin reports whether the access is an environment Admin's own: Role is
// RoleAdmin and the access was not narrowed for a token. The privileged-spec
// policies (CheckServiceSpec, CheckComposeDeploy) accept a privileged spec from
// an Env Admin only; a token is never an Env Admin there, whatever its owner
// holds (phase 39 gap G1, AK1 CP-10).
func (a EnvAccess) IsEnvAdmin() bool { return a.Role == RoleAdmin && a.tokenMode == 0 }

// stricterMode is the stricter of two token modes, where the zero value (no
// token) yields to any token mode and read is stricter than write.
func stricterMode(a, b TokenMode) TokenMode {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	}
	return min(a, b)
}

// merge folds b into a: the higher role, the union of extras and of sources,
// and the stricter token mode.
func (a EnvAccess) merge(b EnvAccess) EnvAccess {
	out := EnvAccess{Role: max(a.Role, b.Role), tokenMode: stricterMode(a.tokenMode, b.tokenMode)}
	out.Extras = append(append([]Perm(nil), a.Extras...), b.Extras...)
	slices.Sort(out.Extras)
	out.Extras = slices.Compact(out.Extras)
	out.Sources = append(append([]Source(nil), a.Sources...), b.Sources...)
	slices.SortStableFunc(out.Sources, compareSources)
	out.Sources = slices.Compact(out.Sources)
	if len(out.Extras) == 0 {
		out.Extras = nil
	}
	if len(out.Sources) == 0 {
		out.Sources = nil
	}
	return out
}

// Merge folds b into a by the rules the evaluator itself uses: the higher role,
// the union of extras and of sources. Callers that explain access (the
// environment Access tab) fold with it so they cannot disagree with enforcement.
func (a EnvAccess) Merge(b EnvAccess) EnvAccess { return a.merge(b) }

// Access is everything one user may do: whether the account is usable at all,
// whether it is an instance admin, and its access to each environment. Envs is
// keyed by environment ID, with AllEnvironments for grants that apply to every
// environment.
type Access struct {
	// Active is false for a disabled or deleted user, who is allowed nothing
	// whatever the rest of the struct says (D-22c).
	Active bool
	// InstanceAdmin is the users.instance_admin flag. It only counts while Active.
	InstanceAdmin bool
	Envs          map[string]EnvAccess

	// adminExtras is the extras an instance admin's synthesised access carries:
	// every Extra permission of the registry the Access was built with.
	adminExtras []Perm

	// token is the scope the access was narrowed for (phase 39 D-05), nil for a
	// session. It is set only by narrowForToken.
	token *TokenScope
}

// Token is the scope this access was narrowed for, or nil when it is a
// session's (or a system principal's) access. The scope is the Access's own
// copy; callers must not change it.
func (a Access) Token() *TokenScope { return a.token }

// For is the effective access to one environment: the AllEnvironments grants
// merged with the environment's own. An instance admin has Admin with every
// extra and the one source SourceInstanceAdmin. An environment ID of "" matches
// the all-environments grants only. Access narrowed for a token carries the
// token's mode on what For returns, so Allows applies the token classes; a
// token whose mode is not valid holds nothing (phase 39 D-10).
func (a Access) For(envID string) EnvAccess {
	if !a.Active {
		return EnvAccess{}
	}
	if a.token != nil {
		if !validTokenMode(a.token.Mode) {
			return EnvAccess{}
		}
		out := a.forEnv(envID)
		out.tokenMode = a.token.Mode
		return out
	}
	return a.forEnv(envID)
}

// forEnv is For without the token stamp.
func (a Access) forEnv(envID string) EnvAccess {
	if a.InstanceAdmin {
		return EnvAccess{
			Role:    RoleAdmin,
			Extras:  slices.Clone(a.adminExtras),
			Sources: []Source{{Kind: SourceInstanceAdmin}},
		}
	}
	out := a.Envs[AllEnvironments].merge(EnvAccess{})
	if envID != "" && envID != AllEnvironments {
		out = out.merge(a.Envs[envID])
	}
	return out
}
