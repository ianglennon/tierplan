// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rbac_test

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// TestRegistryPinsEveryPermissionsTokenClass pins the token class of every
// permission as the AK1 workshop of plan 39-01 decided it (D-01, D-06, D-09).
// The map is written by hand from that record, not from the registry, so a class
// changed in permissions.go without a decision fails here, and a permission added
// later without a class fails naming it.
func TestRegistryPinsEveryPermissionsTokenClass(t *testing.T) {
	const (
		read  = "read"
		write = "write"
		never = "never"
	)
	want := map[rbac.Perm]string{
		// Read: the Viewer *.read family (CP-4 adds configs, git, secrets, ingress).
		"environments.read": read,
		"containers.read":   read,
		"images.read":       read,
		"volumes.read":      read,
		"networks.read":     read,
		"services.read":     read,
		"nodes.read":        read,
		"secrets.read":      read,
		"configs.read":      read,
		"stacks.read":       read,
		"git.read":          read,
		"ingress.read":      read,

		// Write: the remaining environment-scoped Operator and Admin actions
		// (CP-3 the destructive ones, CP-2 vulns.scan).
		"containers.control":  write,
		"containers.remove":   write,
		"images.pull":         write,
		"images.delete":       write,
		"networks.manage":     write,
		"networks.keep":       write,
		"networks.addressing": write,
		"networks.connect":    write,
		"volumes.create":      write,
		"janitor.run":         write,
		"updates.check":       write,
		"updates.manage":      write,
		"services.control":    write,
		"services.manage":     write,
		"nodes.manage":        write,
		"secrets.manage":      write,
		"configs.manage":      write,
		"stacks.update":       write,
		"stacks.deploy":       write,
		"stacks.delete":       write,
		"vulns.scan":          write,

		// Never: every global permission.
		"environments.create": never,
		"environments.manage": never,
		"environments.token":  never,
		"environments.delete": never,
		"audit.read":          never,
		"settings.read":       never,
		"settings.write":      never,
		"users.manage":        never,
		"teams.manage":        never,
		"backup.manage":       never,
		"self_update.manage":  never,
		"registries.instance": never,
		"git.instance":        never,
		"vulns.share":         never,
		"vulns.ignore_all":    never,
		// Never: access-managing, agent-administering, credential-bearing,
		// Extra or Dangerous environment permissions (D-06, D-09, CP-1, CP-2).
		"environments.revoke":    never,
		"environments.configure": never,
		"environments.access":    never,
		"environments.audit":     never,
		"containers.exec":        never,
		"secrets.reveal":         never,
		"volumes.delete":         never,
		"janitor.policy":         never,
		"shells.manage":          never,
		"registries.manage":      never,
		"stacks.create":          never,
		"git.manage":             never,
		"ingress.manage":         never,
		"vulns.toggle":           never,
		"vulns.schedule":         never,
		"vulns.policy":           never,
		"vulns.ignore":           never,
		"vulns.override":         never,
	}
	all := rbac.All()
	if len(want) != 66 || len(all) != len(want) {
		t.Errorf("%d pinned classes and %d registered permissions, want 65 of each", len(want), len(all))
	}
	seen := map[rbac.Perm]bool{}
	for _, p := range all {
		seen[p.Name] = true
		class, ok := want[p.Name]
		if !ok {
			t.Errorf("%s has no pinned token class: give it a token class in the registry and here", p.Name)
			continue
		}
		if got := p.TokenClass.String(); got != class {
			t.Errorf("%s has token class %s, the AK1 record says %s", p.Name, got, class)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("%s is pinned but not registered", name)
		}
	}
}

// TestTokenClassRules checks the D-06 rules over the whole registry, whatever the
// pinned map says: a read scope is capped at what a Viewer holds, and nothing
// global, Extra or Dangerous is token-eligible.
func TestTokenClassRules(t *testing.T) {
	namedNever := []rbac.Perm{
		rbac.PermEnvironmentsAccess, rbac.PermEnvironmentsAudit, rbac.PermEnvironmentsConfigure,
		rbac.PermEnvironmentsRevoke, rbac.PermUsersManage, rbac.PermTeamsManage, rbac.PermAuditRead,
		rbac.PermShellsManage, rbac.PermRegistriesManage, rbac.PermGitManage, rbac.PermStacksCreate,
	}
	for _, name := range namedNever {
		p, ok := rbac.Lookup(name)
		if !ok {
			t.Errorf("%s is not registered", name)
			continue
		}
		if p.TokenClass != rbac.TokenNever {
			t.Errorf("%s is %s, D-06 says never", name, p.TokenClass)
		}
	}
	for _, p := range rbac.All() {
		switch p.TokenClass {
		case rbac.TokenRead:
			if p.Scope != rbac.ScopeEnvironment || p.MinRole != rbac.RoleViewer || p.Extra || p.Dangerous {
				t.Errorf("%s is read but not a plain Viewer environment permission (scope %v, min role %s, extra %v, dangerous %v)",
					p.Name, p.Scope, p.MinRole, p.Extra, p.Dangerous)
			}
		case rbac.TokenWrite:
			if p.Scope != rbac.ScopeEnvironment || p.Extra || p.Dangerous {
				t.Errorf("%s is write but global, extra or dangerous (scope %v, extra %v, dangerous %v)",
					p.Name, p.Scope, p.Extra, p.Dangerous)
			}
		case rbac.TokenNever:
		default:
			t.Errorf("%s has an unknown token class %s", p.Name, p.TokenClass)
		}
		if p.Scope == rbac.ScopeGlobal && p.TokenClass != rbac.TokenNever {
			t.Errorf("%s is global and %s, want never", p.Name, p.TokenClass)
		}
		if (p.Extra || p.Dangerous) && p.TokenClass != rbac.TokenNever {
			t.Errorf("%s is extra or dangerous and %s, want never", p.Name, p.TokenClass)
		}
	}
}
