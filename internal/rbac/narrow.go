// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rbac

import "slices"

// classAllowed reports whether a token of mode m may use a permission of class
// c: a read token holds Read-class permissions, a read-write token Read and
// Write. An invalid mode, and the Never class, hold nothing (D-05, D-10).
func classAllowed(c TokenClass, m TokenMode) bool {
	switch m {
	case TokenModeRead:
		return c == TokenRead
	case TokenModeWrite:
		return c == TokenRead || c == TokenWrite
	}
	return false
}

// validTokenMode reports whether m is one of the two token modes.
func validTokenMode(m TokenMode) bool { return m == TokenModeRead || m == TokenModeWrite }

// validTokenEnvScope reports whether s is one of the two environment scopes.
func validTokenEnvScope(s TokenEnvScope) bool { return s == TokenEnvsAll || s == TokenEnvsListed }

// narrowForToken is the owner's access a, read live by the caller, narrowed by
// the token scope (phase 39 D-05). It is the one place a token's rights are
// computed; every check that resolves through Checker.Access narrows with it.
// The rules, in order:
//
//   - an inactive owner stays inactive;
//   - a Mode or EnvScope that is not one of the valid values grants nothing
//     (D-10: no zero value means unrestricted);
//   - an instance admin's synthesised access becomes an explicit
//     AllEnvironments entry with RoleAdmin, and InstanceAdmin is false, so a
//     token never holds a global permission (D-09);
//   - every entry loses its Extras (D-05);
//   - a read scope caps every role at RoleViewer (D-06);
//   - an All scope keeps the entries; a Listed scope keeps, for each listed
//     environment, the owner's AllEnvironments entry merged with that
//     environment's own, and no AllEnvironments entry, so a Listed scope with
//     no environments holds nothing (D-10);
//   - every entry carries the scope's mode, so Allows applies the token classes.
//
// The scope is copied, so the result never shares the principal's slice.
func (a Access) narrowForToken(scope *TokenScope) Access {
	cp := *scope
	cp.Envs = slices.Clone(scope.Envs)
	if !a.Active {
		return Access{token: &cp}
	}
	out := Access{Active: true, Envs: map[string]EnvAccess{}, token: &cp}
	if !validTokenMode(cp.Mode) || !validTokenEnvScope(cp.EnvScope) {
		return out
	}
	owner := a.Envs
	if a.InstanceAdmin {
		owner = map[string]EnvAccess{
			AllEnvironments: {Role: RoleAdmin, Sources: []Source{{Kind: SourceInstanceAdmin}}},
		}
	}
	narrowed := make(map[string]EnvAccess, len(owner))
	for key, ea := range owner {
		ea.Extras = nil
		ea.Sources = slices.Clone(ea.Sources)
		if cp.Mode == TokenModeRead {
			ea.Role = min(ea.Role, RoleViewer)
		}
		ea.tokenMode = cp.Mode
		narrowed[key] = ea
	}
	if cp.EnvScope == TokenEnvsListed {
		listed := map[string]EnvAccess{}
		for _, id := range cp.Envs {
			if id == "" || id == AllEnvironments {
				continue // an environment ID never names every environment
			}
			ea := narrowed[AllEnvironments].merge(narrowed[id])
			if ea.Role == RoleNone {
				continue
			}
			ea.tokenMode = cp.Mode
			listed[id] = ea
		}
		narrowed = listed
	}
	for key, ea := range narrowed {
		if ea.Role != RoleNone {
			out.Envs[key] = ea
		}
	}
	return out
}
