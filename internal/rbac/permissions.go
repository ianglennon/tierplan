// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rbac

// Permission is one registered resource.action permission (D-46). The Go
// registry below is the only place permissions and role grants are defined: a
// role holds a permission when it is at least the permission's MinRole, so the
// database never says what a role may do (D-15b).
type Permission struct {
	Name  Perm
	Scope Scope
	// MinRole is the lowest environment role that holds the permission. It is
	// RoleNone for a global permission, which no environment role holds: only an
	// instance admin does (D-01).
	MinRole Role
	// Extra marks a permission outside the role matrix that an Operator holds
	// only when the assignment carries it explicitly (D-15). An Admin holds it
	// always and a Viewer never.
	Extra bool
	// Dangerous marks permissions AUTH-07 treats specially: exec, secret
	// reveal, volume delete, janitor policy, and the instance-admin-only
	// tokens, deletes and backups.
	Dangerous bool
	// TokenClass is what an API token may do with the permission (D-01). Unset
	// reads as TokenNever, so a permission nobody has classed is not
	// token-eligible; every registry entry sets it explicitly.
	TokenClass  TokenClass
	Description string
}

// Registered permission names.
const (
	PermEnvironmentsRead      Perm = "environments.read"
	PermEnvironmentsCreate    Perm = "environments.create"
	PermEnvironmentsManage    Perm = "environments.manage"
	PermEnvironmentsToken     Perm = "environments.token"
	PermEnvironmentsRevoke    Perm = "environments.revoke"
	PermEnvironmentsDelete    Perm = "environments.delete"
	PermEnvironmentsConfigure Perm = "environments.configure"
	PermEnvironmentsAccess    Perm = "environments.access"
	PermEnvironmentsAudit     Perm = "environments.audit"
	PermContainersRead        Perm = "containers.read"
	PermImagesRead            Perm = "images.read"
	PermImagesPull            Perm = "images.pull"
	PermImagesDelete          Perm = "images.delete"
	PermVolumesRead           Perm = "volumes.read"
	PermNetworksRead          Perm = "networks.read"
	PermContainersControl     Perm = "containers.control"
	PermContainersRemove      Perm = "containers.remove"
	PermNetworksManage        Perm = "networks.manage"
	PermNetworksKeep          Perm = "networks.keep"
	PermNetworksAddressing    Perm = "networks.addressing"
	PermNetworksConnect       Perm = "networks.connect"
	PermVolumesCreate         Perm = "volumes.create"
	PermAuditRead             Perm = "audit.read"
	PermSettingsRead          Perm = "settings.read"
	PermSettingsWrite         Perm = "settings.write"
	PermUsersManage           Perm = "users.manage"
	PermTeamsManage           Perm = "teams.manage"
	PermBackupManage          Perm = "backup.manage"
	PermSelfUpdateManage      Perm = "self_update.manage"
	PermContainersExec        Perm = "containers.exec"
	PermSecretsReveal         Perm = "secrets.reveal"
	PermVolumesDelete         Perm = "volumes.delete"
	PermJanitorPolicy         Perm = "janitor.policy"
	PermJanitorRun            Perm = "janitor.run"
	PermUpdatesCheck          Perm = "updates.check"
	PermUpdatesManage         Perm = "updates.manage"
	PermShellsManage          Perm = "shells.manage"
	PermRegistriesInstance    Perm = "registries.instance"
	PermRegistriesManage      Perm = "registries.manage"
	PermServicesRead          Perm = "services.read"
	PermServicesControl       Perm = "services.control"
	PermServicesManage        Perm = "services.manage"
	PermNodesRead             Perm = "nodes.read"
	PermNodesManage           Perm = "nodes.manage"
	PermSecretsRead           Perm = "secrets.read"
	PermSecretsManage         Perm = "secrets.manage"
	PermConfigsRead           Perm = "configs.read"
	PermConfigsManage         Perm = "configs.manage"
	PermStacksRead            Perm = "stacks.read"
	PermStacksUpdate          Perm = "stacks.update"
	PermStacksDeploy          Perm = "stacks.deploy"
	PermStacksCreate          Perm = "stacks.create"
	PermStacksDelete          Perm = "stacks.delete"
	PermGitRead               Perm = "git.read"
	PermGitManage             Perm = "git.manage"
	PermGitInstance           Perm = "git.instance"
	PermIngressManage         Perm = "ingress.manage"
	PermIngressRead           Perm = "ingress.read"
	PermVulnsScan             Perm = "vulns.scan"
	PermVulnsToggle           Perm = "vulns.toggle"
	PermVulnsSchedule         Perm = "vulns.schedule"
	PermVulnsShare            Perm = "vulns.share"
	PermVulnsPolicy           Perm = "vulns.policy"
	PermVulnsIgnore           Perm = "vulns.ignore"
	PermVulnsIgnoreAll        Perm = "vulns.ignore_all"
	PermVulnsOverride         Perm = "vulns.override"
)

// Registry is a list of permissions. The Checker consults one, so a test can
// give it a registry of its own; production uses DefaultRegistry.
type Registry []Permission

// defaultRegistry lists every permission. environments.read stays scoped to one
// environment, so the overview and the global health stream show only what the
// caller may read. The enrolment permissions that Phase 2 made global
// (create, manage, token, revoke, delete) stay global until the plan that
// rescopes their routes; environments.configure, .access and .audit are the
// environment-scoped ones an environment Admin holds (D-07, D-12).
var defaultRegistry = Registry{
	{Name: PermEnvironmentsRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View an environment"},
	{Name: PermEnvironmentsCreate, Scope: ScopeGlobal, TokenClass: TokenNever, Description: "Add environments"},
	{Name: PermEnvironmentsManage, Scope: ScopeGlobal, TokenClass: TokenNever, Description: "Fold the local host into an environment"},
	{Name: PermEnvironmentsToken, Scope: ScopeGlobal, Dangerous: true, TokenClass: TokenNever, Description: "Show or rotate an environment's join token"},
	{Name: PermEnvironmentsRevoke, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Revoke, block and unblock this environment's agents, and revoke its ingress nodes"},
	{Name: PermEnvironmentsDelete, Scope: ScopeGlobal, Dangerous: true, TokenClass: TokenNever, Description: "Remove environments"},
	{Name: PermEnvironmentsConfigure, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Rename an environment, manage its agents and auto-update, adopt a changed cluster"},
	{Name: PermEnvironmentsAccess, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "See and change who has access to an environment"},
	{Name: PermEnvironmentsAudit, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Read the audit log for an environment"},
	{Name: PermContainersRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View containers"},
	{Name: PermImagesRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View images and their vulnerability findings"},
	{Name: PermVolumesRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View volumes"},
	{Name: PermNetworksRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View networks"},
	{Name: PermContainersControl, Scope: ScopeEnvironment, MinRole: RoleOperator, TokenClass: TokenWrite, Description: "Start, stop, restart, kill, pause and unpause containers"},
	{Name: PermContainersRemove, Scope: ScopeEnvironment, MinRole: RoleOperator, TokenClass: TokenWrite, Description: "Remove containers"},
	{Name: PermImagesPull, Scope: ScopeEnvironment, MinRole: RoleOperator, TokenClass: TokenWrite, Description: "Pull images"},
	{Name: PermImagesDelete, Scope: ScopeEnvironment, MinRole: RoleOperator, TokenClass: TokenWrite, Description: "Remove and untag images"},
	{Name: PermNetworksManage, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Create and delete networks"},
	{Name: PermNetworksKeep, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Keep or stop keeping networks out of the orphan list"},
	{Name: PermNetworksAddressing, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Change the address space settings: small stack subnets and entered address pools"},
	{Name: PermNetworksConnect, Scope: ScopeEnvironment, MinRole: RoleOperator, TokenClass: TokenWrite, Description: "Connect and disconnect containers and networks"},
	{Name: PermVolumesCreate, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Create volumes"},
	{Name: PermAuditRead, Scope: ScopeGlobal, TokenClass: TokenNever, Description: "Read the audit log"},
	{Name: PermSettingsRead, Scope: ScopeGlobal, TokenClass: TokenNever, Description: "View settings, including whether the certificate authority's terms are acknowledged for hostname certificates"},
	{Name: PermSettingsWrite, Scope: ScopeGlobal, TokenClass: TokenNever, Description: "Change settings, including acknowledging the certificate authority's terms for hostname certificates and resuming them after a restore"},
	{Name: PermUsersManage, Scope: ScopeGlobal, TokenClass: TokenNever, Description: "Create, change, disable and delete users"},
	{Name: PermTeamsManage, Scope: ScopeGlobal, TokenClass: TokenNever, Description: "Create teams and change their members"},
	{Name: PermBackupManage, Scope: ScopeGlobal, Dangerous: true, TokenClass: TokenNever, Description: "Back up and restore TierPlan"},
	{Name: PermSelfUpdateManage, Scope: ScopeGlobal, Dangerous: true, TokenClass: TokenNever, Description: "Update TierPlan itself"},
	{Name: PermContainersExec, Scope: ScopeEnvironment, MinRole: RoleOperator, Extra: true, Dangerous: true, TokenClass: TokenNever, Description: "Open a shell in a container"},
	{Name: PermSecretsReveal, Scope: ScopeEnvironment, MinRole: RoleOperator, Extra: true, Dangerous: true, TokenClass: TokenNever, Description: "Reveal secret values"},
	{Name: PermVolumesDelete, Scope: ScopeEnvironment, MinRole: RoleOperator, Extra: true, Dangerous: true, TokenClass: TokenNever, Description: "Delete volumes"},
	{Name: PermJanitorPolicy, Scope: ScopeEnvironment, MinRole: RoleOperator, Extra: true, Dangerous: true, TokenClass: TokenNever, Description: "Change cleanup policy"},
	{Name: PermJanitorRun, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Clean an environment now, keep items out of cleanup and set the swarm task history limit"},
	{Name: PermUpdatesCheck, Scope: ScopeEnvironment, MinRole: RoleOperator, TokenClass: TokenWrite, Description: "Check an environment's images for updates now"},
	{Name: PermUpdatesManage, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Change an environment's image update checks, and skip or ignore its image updates"},
	{Name: PermShellsManage, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "See and end other people's shells"},
	{Name: PermRegistriesInstance, Scope: ScopeGlobal, Dangerous: true, TokenClass: TokenNever, Description: "Manage registry credentials that apply to every environment"},
	{Name: PermRegistriesManage, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Manage this environment's registry credentials"},
	{Name: PermServicesRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View services, their tasks, logs, stats and placement"},
	{Name: PermServicesControl, Scope: ScopeEnvironment, MinRole: RoleOperator, TokenClass: TokenWrite, Description: "Scale, force update, roll back and change the settings of services, and mute their restart-loop alerts"},
	{Name: PermServicesManage, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Create and remove services"},
	{Name: PermNodesRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View swarm nodes"},
	{Name: PermNodesManage, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Drain, pause, activate, promote, demote, label and remove nodes"},
	{Name: PermSecretsRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View swarm secrets' names, labels and users, never their values"},
	{Name: PermSecretsManage, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Create, rotate and delete swarm secrets"},
	{Name: PermConfigsRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View swarm configs and their content"},
	{Name: PermConfigsManage, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Create, rotate and delete swarm configs"},
	{Name: PermStacksRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View stacks, their files, reviews, deploys and logs"},
	{Name: PermStacksUpdate, Scope: ScopeEnvironment, MinRole: RoleOperator, TokenClass: TokenWrite, Description: "Save and discard a stack's draft"},
	{Name: PermStacksDeploy, Scope: ScopeEnvironment, MinRole: RoleOperator, TokenClass: TokenWrite, Description: "Deploy, update, roll back, stop, start and cancel stack operations"},
	{Name: PermStacksCreate, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Create stacks"},
	{Name: PermStacksDelete, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenWrite, Description: "Remove stacks"},
	{Name: PermGitRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View the git repositories and credentials that apply to this environment"},
	{Name: PermGitManage, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Manage this environment's git repositories and credentials, the webhooks of its git stacks, and convert or detach git stacks"},
	{Name: PermGitInstance, Scope: ScopeGlobal, Dangerous: true, TokenClass: TokenNever, Description: "Manage git repositories and credentials that apply to every environment"},
	{Name: PermIngressRead, Scope: ScopeEnvironment, MinRole: RoleViewer, TokenClass: TokenRead, Description: "View this environment's ingress: routes and their conditions, certificates and their budget, nodes, the virtual IP's status and moves, domains and reserved names (never a DNS token), the join token's details (never the token) and the ingress status"},
	{Name: PermIngressManage, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Register, replace the DNS token of and delete this environment's ingress domains, reserve and release hostnames, and preview and change a domain's issuer; request, retry, upload and switch back its hostname certificates; make, rotate and disable the ingress join token; preview and switch ingress and the virtual IP on, change or off and follow their jobs; switch the proxy access log and resume a restored environment"},
	{Name: PermVulnsScan, Scope: ScopeEnvironment, MinRole: RoleOperator, TokenClass: TokenWrite, Description: "Start a vulnerability scan of an image, a stack or the environment"},
	{Name: PermVulnsToggle, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Turn vulnerability scanning on or off for the environment"},
	{Name: PermVulnsSchedule, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Change the environment's scan schedule and scan limits"},
	{Name: PermVulnsShare, Scope: ScopeGlobal, TokenClass: TokenNever, Description: "Choose whether an environment's scan results are shared with other environments"},
	{Name: PermVulnsPolicy, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Change the environment's vulnerability notification and block thresholds"},
	{Name: PermVulnsIgnore, Scope: ScopeEnvironment, MinRole: RoleAdmin, TokenClass: TokenNever, Description: "Ignore vulnerabilities in the environment and mute their alerts"},
	{Name: PermVulnsIgnoreAll, Scope: ScopeGlobal, TokenClass: TokenNever, Description: "Ignore vulnerabilities in every environment"},
	{Name: PermVulnsOverride, Scope: ScopeEnvironment, MinRole: RoleOperator, Extra: true, Dangerous: true, TokenClass: TokenNever, Description: "Deploy or update an image past a vulnerability block"},
}

// DefaultRegistry returns a copy of the registry production runs with.
func DefaultRegistry() Registry {
	return append(Registry(nil), defaultRegistry...)
}

// All returns a copy of every permission, in registry order.
func (r Registry) All() []Permission {
	return append([]Permission(nil), r...)
}

// Lookup finds a permission by name.
func (r Registry) Lookup(p Perm) (Permission, bool) {
	for _, e := range r {
		if e.Name == p {
			return e, true
		}
	}
	return Permission{}, false
}

// All returns a copy of every registered permission, in registry order.
func All() []Permission { return defaultRegistry.All() }

// Lookup finds a registered permission by name.
func Lookup(p Perm) (Permission, bool) { return defaultRegistry.Lookup(p) }

// Require returns the Requirement for a registered permission, with the scope
// the registry declares. It panics for an unknown name, so a typo fails at
// startup.
func Require(p Perm) Requirement {
	reg, ok := Lookup(p)
	if !ok {
		panic("rbac: permission " + string(p) + " is not registered")
	}
	return Requirement{Perm: reg.Name, Scope: reg.Scope}
}
