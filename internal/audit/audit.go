// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package audit is TierPlan's tamper-evident record of what happened (AUTH-08,
// D-39 to D-42).
package audit

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/vault"
)

// ActorType says what kind of principal acted.
type ActorType string

// Actor types.
const (
	ActorUser      ActorType = "user"
	ActorSystem    ActorType = "system"
	ActorAnonymous ActorType = "anonymous"
)

// Actor is who performed an action.
type Actor struct {
	Type ActorType
	ID   string
	Name string
}

// System principals (D-51).
var (
	SystemCLI       = Actor{Type: ActorSystem, ID: "system:cli", Name: "system:cli"}
	SystemRetention = Actor{Type: ActorSystem, ID: "system:audit-retention", Name: "system:audit-retention"}
	SystemRestore   = Actor{Type: ActorSystem, ID: "system:restore", Name: "system:restore"}
	SystemBackup    = Actor{Type: ActorSystem, ID: "system:backup", Name: "system:backup"}
	// SystemACME writes the outcome of a Let's Encrypt run and the changes TierPlan makes to the served certificate by
	// itself (Phase 17, D-09). It matches acme.OwnerScheduler. It is an audit actor only: it holds no permission, so it
	// is not in rbac.SystemPrincipals.
	SystemACME = Actor{Type: ActorSystem, ID: "system:acme", Name: "system:acme"}
	// SystemIngress writes the outcome of per-hostname certificate runs and the changes the scheduler makes to them by
	// itself: issued, renewed, failed, deleted and moved (Phase 20). Like SystemACME it is an audit actor only and holds
	// no permission.
	SystemIngress = Actor{Type: ActorSystem, ID: "system:ingress", Name: "system:ingress"}
	// SystemVulnScan writes the rows the scan service records on its own: a refused report and the results of a revoked
	// source (Phase 32, D-02a). Like SystemACME it is an audit actor only and holds no permission.
	SystemVulnScan = Actor{Type: ActorSystem, ID: "system:vulnscan", Name: "system:vulnscan"}
	// SystemAPITokens writes the token.expired row, the first refused use of an expired personal API token (Phase 40,
	// D-14). Like SystemACME it is an audit actor only and holds no permission.
	SystemAPITokens = Actor{Type: ActorSystem, ID: "system:api-tokens", Name: "system:api-tokens"}
	// SystemUpdate records the outcome of an update of TierPlan whose starter is not known (Phase 52, D-39). Like
	// SystemACME it is an audit actor only and holds no permission.
	SystemUpdate = Actor{Type: ActorSystem, ID: "system:update", Name: "system:update"}
)

// Result is the outcome of an action.
type Result string

// Results.
const (
	ResultSuccess Result = "success"
	ResultFailure Result = "failure"
	ResultDenied  Result = "denied"
)

// Action keys. The backend owns this list; the UI maps each to a label.
const (
	ActionAuthLogin           = "auth.login"
	ActionAuthLoginFailed     = "auth.login_failed"
	ActionAuthLocked          = "auth.locked"
	ActionAuthUnlocked        = "auth.unlocked"
	ActionAuthLogout          = "auth.logout"
	ActionAuthPasswordChanged = "auth.password_changed"
	ActionSetupTokenFailed    = "setup.token_failed"
	ActionSetupCompleted      = "setup.completed"
	ActionSetupAttemptDenied  = "setup.attempt_denied"
	ActionSettingsUpdated     = "settings.updated"
	ActionEnvironmentAdded    = "environment.added"
	ActionEnvironmentRenamed  = "environment.renamed"
	ActionEnvironmentRemoved  = "environment.removed"
	ActionAgentEnrolled       = "agent.enrolled"
	ActionAgentEnrolRefused   = "agent.enrol_refused"
	ActionAgentCertRenewed    = "agent.cert_renewed"
	ActionAgentRevoked        = "agent.revoked"
	ActionAgentBlocked        = "agent.blocked"
	ActionAgentUnblocked      = "agent.unblocked"
	ActionAgentAutoRevoked    = "agent.auto_revoked"
	ActionAgentUpdated        = "agent.updated"
	ActionAgentUpdateFailed   = "agent.update_failed"
	ActionAgentUninstalled    = "agent.uninstalled"
	ActionAgentPolicyDenied   = "agent.policy_denied"

	ActionEnvironmentTokenRotated      = "environment.token_rotated"
	ActionEnvironmentTokenDisabled     = "environment.token_disabled"
	ActionEnvironmentFailover          = "environment.failover"
	ActionEnvironmentClusterAdopted    = "environment.cluster_adopted"
	ActionEnvironmentLocalFolded       = "environment.local_folded"
	ActionEnvironmentAutoUpdateChanged = "environment.auto_update_changed"
	// ActionEnvironmentRestartLoopSettingsChanged is a change of the failures and the window
	// that make a restart loop in one environment (plan 06-35, RES-13).
	ActionEnvironmentRestartLoopSettingsChanged = "environment.restart_loop_settings_changed"
	// ActionEnvironmentSmallSubnetsChanged is a change of the opt-in to small stack subnets, or
	// of their size, in one environment (plan 10-21, D-21).
	ActionEnvironmentSmallSubnetsChanged = "environment.small_subnets_changed"
	// ActionEnvironmentAddressPoolsSaved is a save of the address pools a person entered for a
	// standalone host (plan 10-21, D-07 as amended).
	ActionEnvironmentAddressPoolsSaved = "environment.address_pools_saved"

	ActionWarningAcknowledged = "warning.acknowledged"
	ActionAuditPruned         = "audit.pruned"
	ActionAuditReanchored     = "audit.reanchored"
	ActionPermissionDenied    = "permission.denied"

	ActionUserCreated                = "user.created"
	ActionUserUpdated                = "user.updated"
	ActionUserDisabled               = "user.disabled"
	ActionUserEnabled                = "user.enabled"
	ActionUserDeleted                = "user.deleted"
	ActionUserInviteCreated          = "user.invite_created"
	ActionUserInviteRegenerated      = "user.invite_regenerated"
	ActionUserInviteAccepted         = "user.invite_accepted"
	ActionUserPasswordResetIssued    = "user.password_reset_issued"
	ActionUserPasswordResetCompleted = "user.password_reset_completed"
	ActionUserAdminGranted           = "user.admin_granted"
	ActionUserAdminRevoked           = "user.admin_revoked"
	ActionSessionRevoked             = "session.revoked"
	ActionUserSessionsRevoked        = "user.sessions_revoked"
	ActionTeamCreated                = "team.created"
	ActionTeamRenamed                = "team.renamed"
	ActionTeamDeleted                = "team.deleted"
	ActionTeamMemberAdded            = "team.member_added"
	ActionTeamMemberRemoved          = "team.member_removed"
	ActionAccessGranted              = "access.granted"
	ActionAccessUpdated              = "access.updated"
	ActionAccessRevoked              = "access.revoked"
	ActionOwnerTransferred           = "owner.transferred"
	ActionAutomationPaused           = "automation.paused"
	ActionAutomationResumed          = "automation.resumed"
	ActionBackupExported             = "backup.exported"
	ActionBackupScheduledRun         = "backup.scheduled_run"
	ActionBackupFailed               = "backup.failed"
	ActionBackupChecked              = "backup.checked"
	ActionBackupRestored             = "backup.restored"
	ActionBackupScheduleUpdated      = "backup.schedule_updated"
	ActionBackupUploadDiscarded      = "backup.upload_discarded"
	ActionKeyRotated                 = "key.rotated"
	ActionContainerStarted           = "container.started"
	ActionContainerStopped           = "container.stopped"
	ActionContainerRestarted         = "container.restarted"
	ActionContainerKilled            = "container.killed"
	ActionContainerPaused            = "container.paused"
	ActionContainerUnpaused          = "container.unpaused"
	ActionContainerRemoved           = "container.removed"
	ActionNetworkCreated             = "network.created"
	ActionNetworkRemoved             = "network.removed"
	ActionNetworkInspectSaved        = "network.inspect_saved" // the whole masked inspect of a network, saved before it is removed (D-12)
	ActionNetworkKept                = "network.kept"          // a person asked never to list a network as orphaned or unused (D-11)
	ActionNetworkUnkept              = "network.unkept"        // and took it back
	ActionNetworkConnected           = "network.connected"
	ActionNetworkDisconnected        = "network.disconnected"
	ActionVolumeCreated              = "volume.created"
	ActionVolumeRemoved              = "volume.removed"
	ActionImagePulled                = "image.pulled"
	ActionImageRemoved               = "image.removed"
	ActionImageUntagged              = "image.untagged"
	ActionImagePullCancelled         = "image.pull_cancelled"
	ActionRegistryCredentialCreated  = "registry.credential_created" //nolint:gosec // G101: an action name, not a credential
	ActionRegistryCredentialUpdated  = "registry.credential_updated" //nolint:gosec // G101: an action name, not a credential
	ActionRegistryCredentialDeleted  = "registry.credential_deleted" //nolint:gosec // G101: an action name, not a credential
	ActionRegistryCredentialTested   = "registry.credential_tested"  //nolint:gosec // G101: an action name, not a credential
	ActionLogsViewed                 = "logs.viewed"
	ActionLogsDownloaded             = "logs.downloaded"
	ActionShellOpened                = "shell.opened"
	ActionShellClosed                = "shell.closed"
	ActionShellEnded                 = "shell.ended"
	ActionServiceScaled              = "service.scaled"
	ActionServiceForceUpdated        = "service.force_updated"
	ActionServiceRolledBack          = "service.rolled_back"
	ActionServiceRemoved             = "service.removed"
	ActionServiceUpdated             = "service.updated"
	ActionServiceCreated             = "service.created"
	ActionRestartLoopMuted           = "restart_loop.muted"
	ActionRestartLoopUnmuted         = "restart_loop.unmuted"
	ActionNodeAvailabilityChanged    = "node.availability_changed"
	ActionNodeRoleChanged            = "node.role_changed"
	ActionNodeLabelsChanged          = "node.labels_changed"
	ActionNodeRemoved                = "node.removed"
	ActionSecretCreated              = "secret.created"
	ActionSecretRemoved              = "secret.removed"
	ActionConfigCreated              = "config.created"
	ActionConfigRemoved              = "config.removed"
	ActionSecretRotated              = "secret.rotated"
	ActionConfigRotated              = "config.rotated"
	ActionStackCreated               = "stack.created"
	ActionStackCreatedFromGit        = "stack.created_from_git"
	ActionStackPointedAtGit          = "stack.pointed_at_git"
	ActionStackDraftSaved            = "stack.draft_saved"
	ActionStackDraftDiscarded        = "stack.draft_discarded"
	ActionStackDeployed              = "stack.deployed"
	ActionStackStopped               = "stack.stopped"
	ActionStackStarted               = "stack.started"
	ActionStackRemoved               = "stack.removed"
	ActionStackValueRevealed         = "stack.value_revealed"
	ActionStackAdopted               = "stack.adopted"
	ActionStackDriftAccepted         = "stack.drift_accepted"
	ActionGitCredentialCreated       = "git.credential_created" //nolint:gosec // G101: an action name, not a credential
	ActionGitCredentialUpdated       = "git.credential_updated" //nolint:gosec // G101: an action name, not a credential
	ActionGitCredentialDeleted       = "git.credential_deleted" //nolint:gosec // G101: an action name, not a credential
	ActionGitRepoCreated             = "git.repo_created"
	ActionGitRepoUpdated             = "git.repo_updated"
	ActionGitRepoDeleted             = "git.repo_deleted"
	ActionGitRepoTested              = "git.repo_tested"
	ActionGitHostKeyTrusted          = "git.host_key_trusted"
	ActionGitHostKeyRetrusted        = "git.host_key_retrusted"
	// The sync check of a git stack went into error, or into a different error (D-16). A repeat of the error already
	// recorded writes nothing.
	ActionGitSyncFailed = "git.sync_failed"
	// A person turned a git stack's polling on or off, or changed how often it is checked (D-14).
	ActionGitUpdatesChanged = "git.updates_changed"
	// A webhook accepted a delivery and asked for a check, and a request to a webhook that exists failed its signature.
	// A request to an address that is no webhook writes nothing (D-15). Neither carries the address, the token, the
	// secret or the signature.
	ActionGitWebhookDelivered = "git.webhook_delivered"
	ActionGitWebhookRejected  = "git.webhook_rejected"
	// A person gave a git stack a webhook, replaced its token and secret, or removed it (D-15). The entry names the stack
	// and the git host, never the address, the token or the secret.
	ActionGitWebhookCreated = "git.webhook_created"
	ActionGitWebhookRotated = "git.webhook_rotated"
	ActionGitWebhookRemoved = "git.webhook_removed"
	// A person turned a git stack's automatic deploys on or off (D-18). The entry names the stack.
	ActionGitAutoDeployEnabled  = "git.autodeploy_enabled"
	ActionGitAutoDeployDisabled = "git.autodeploy_disabled"
	// TierPlan deployed a new commit of a git stack by itself, on the authority of the person who turned auto-deploy on
	// (D-20). The actor is the system principal that ran it; the entry names the stack, the commit, what started it (poll
	// or webhook) and the owner.
	ActionGitAutoDeployed = "git.autodeployed"
	// A roll back paused a git stack's automatic deploys, so the repository head is not deployed over the restored
	// revision (D-22). The actor is the person who rolled back; the entry names the stack, the reason (rollback) and the
	// number of the revision restored.
	ActionGitAutoDeployPaused = "git.autodeploy_paused"
	// An Admin of the environment detached a git stack from its repository, so it is an inline stack again (D-25). The entry
	// names the stack, the number of the revision whose files became the draft and its commit, never a path or content.
	ActionGitStackDetached = "git.stack_detached"
	// A person pulled the head of a git stack's ref into its draft. The entry names the stack, the repository, the ref,
	// the folder, the commit that was read and the draft's version; it deploys nothing.
	ActionGitPulled = "git.pulled"
	// An Admin of the environment pointed a git stack at another repository, ref, folder or compose files, as a pending
	// source for review. The entry names the stack, the new repository, ref kind, ref, folder and commit and the ones it
	// replaces; the next good deploy of the draft makes it the stack's source.
	ActionGitSourceChanged = "git.source_changed"
	// One summary row per finished janitor run, scheduled or started by a person, with what it removed, kept, failed and
	// skipped (D-16). The environment is the target; the actor is the person, or the system principal for a scheduled run.
	ActionJanitorCleaned = "janitor.cleaned"
	// An Admin changed an environment's janitor policy: the entry names the fields that changed and the policy's new
	// version (D-15).
	ActionJanitorPolicyChanged = "janitor.policy_changed"
	// An Admin changed the janitor setting of one swarm node: the entry names the node and the fields (D-15).
	ActionJanitorNodePolicyChanged = "janitor.node_policy_changed"
	// An instance admin changed the janitor defaults every environment inherits: the entry names the fields, how many
	// run records the change removed and the defaults' new version (D-15).
	ActionJanitorDefaultsChanged = "janitor.defaults_changed"
	// An Admin kept a container, an image or a network out of cleanup, or took it back: the entry names the kind, the
	// name, the node when the item is local to one, and the bulk operation when there was one (D-13).
	ActionJanitorKept   = "janitor.kept"
	ActionJanitorUnkept = "janitor.unkept"
	// An Admin excluded a stack from the janitor, or included it again: the entry names the stack (D-13).
	ActionStackJanitorExcluded = "stack.janitor_excluded"
	ActionStackJanitorIncluded = "stack.janitor_included"
	// An Admin set the swarm task history limit through the agent: the entry names the value it replaced and the one it
	// set (D-21).
	ActionSwarmTaskHistoryChanged = "swarm.task_history_limit_changed"
	// An Admin changed an environment's image update check schedule: the entry names the fields that changed and the
	// policy's new version (D-01). Scheduled checks and Check now are not audited.
	ActionUpdatesPolicyChanged = "updates.policy_changed"
	// An instance admin changed the update check defaults every environment inherits: the entry names the fields and the
	// defaults' new version (D-01).
	ActionUpdatesDefaultsChanged = "updates.defaults_changed"
	// An Admin of the environment skipped the remote version of one service or container, or took the skip back (D-15).
	// The entry names the kind, the workload, the image and, for a skip, the digest passed over; bulk when it was one of
	// several ticked together.
	ActionImageUpdateSkipped   = "image.update_skipped"
	ActionImageUpdateUnskipped = "image.update_unskipped"
	// An Admin of the environment ignored the updates of an image in the environment or of one service or container, or
	// stopped ignoring them (D-15, D-16). The entry names the scope (image or workload), the image, and for a workload its
	// kind and name.
	ActionImageUpdatesIgnored   = "image.updates_ignored"
	ActionImageUpdatesUnignored = "image.updates_unignored"
	// An image update ended (plan 12-15, IMG-06). image.updated is one that finished well: the entry names the kind, the
	// workload, the image and the digest it ran and now runs. image.update_failed is one that did not, with the reason
	// in TierPlan's words; bulk is set when it was one of several updated together.
	ActionImageUpdated      = "image.updated"
	ActionImageUpdateFailed = "image.update_failed"
	// TierPlan put the previous version back after a failed update (plan 12-22, IMG-07, D-12). The result is success when the
	// previous version runs again and failure when the restore failed too; the entry names the same keys as image.update_failed,
	// the reason being why the update failed.
	ActionImageUpdateRolledBack = "image.update_rolled_back"
	// One environment's part of a bulk update ended (plan 12-30, IMG-06, D-11): the entry names the bulk ID that ties it to the
	// image.updated, image.update_failed and image.update_rolled_back entries of the same selection, how many of the items were
	// updated (done), how many were selected (total), how many were rolled back and how many were skipped.
	ActionImageBulkUpdated = "image.bulk_updated"
)

// The release check actions (Phase 50, REL-05). They are instance-level: the target is TargetType and TargetID
// "settings" and none carries an environment.
const (
	// An admin skipped one release of TierPlan for the whole install, or took the skip back (D-29). The entry names the
	// version. A skip the start removes, because that version runs, writes none (D-30).
	ActionReleaseVersionSkipped   = "release.version_skipped"
	ActionReleaseVersionUnskipped = "release.version_unskipped"
)

// The actions of TierPlan's update of itself (Phase 52, SELF-09, D-39). They are instance-level: the target is
// TargetType TargetTypeTierPlan and TargetID the version the update was to, and none carries an environment. The actor is
// the person who started the update, or SystemUpdate when that is not known. Every entry carries update_id, from, to,
// from_digest and to_digest. The entry of an outcome adds, where there is one, step, reason (a word of the exchange
// format's closed list, or unknown) and exit_code. No entry holds a line of a log or the words of the engine (D-40).
// Reading the log of a version that failed writes ActionLogsViewed with the same target, its update_id and outcome.
const (
	// TargetTypeTierPlan is the target type of every row about TierPlan itself.
	TargetTypeTierPlan = "tierplan"

	// An update was started. The row is written before the snapshot, so a database that is put back holds it (D-15).
	ActionUpdateStarted = "update.started"
	// The new version runs.
	ActionUpdateCompleted = "update.completed"
	// The new version was taken back and the version before it runs again.
	ActionUpdateRolledBack = "update.rolled_back"
	// The update ended without either.
	ActionUpdateFailed = "update.failed"
)

// The actions of a rollout (Phase 54, D-34): the update of the proxies, keepalived and the agents that follows the
// server's own. They are instance-level like the update.* actions: the target is TargetType TargetTypeTierPlan and
// TargetID the version the update is to, none carries an environment, and an environment is named in the details. Every
// entry carries update_id. No entry holds an image reference, a command or a text of an engine (D-33). The actor is the
// person who acted or started the update, or SystemUpdate when that is not known.
const (
	// The server stage ended well and the parts are updated in their order.
	ActionRolloutStarted = "rollout.started"
	// One environment's part of one kind failed. The details name environment_id, kind, reason (a code) and to.
	ActionRolloutPartFailed = "rollout.part_failed"
	// An admin tried a failed part again, skipped it and went on, or ended the rollout.
	ActionRolloutRetried = "rollout.retried"
	ActionRolloutSkipped = "rollout.skipped"
	ActionRolloutEnded   = "rollout.ended"
	// The rollout finished. The details name from and to.
	ActionRolloutCompleted = "rollout.completed"
	// A later update, or another version running, closed the rollout.
	ActionRolloutSuperseded = "rollout.superseded"
	// A rollout that a later update had closed is halted again, because that update failed at the server stage (D-48).
	ActionRolloutReopened = "rollout.reopened"
)

// The HTTPS and Let's Encrypt actions (Phase 17, SET-04). They are instance-level: the target of every row is
// TargetType "https", TargetID "https", and none carries an environment. A run's outcome (issued, renewed, run_failed)
// is written by the system principal SystemACME; an admin who started the run is named only in the detail started_by.
// The entries never carry a token, a key, a CA error text or a certificate: closed facts only (names, issuer, serial,
// dates, error class).
const (
	// TierPlan registered a Let's Encrypt account, or an admin forgot it (D-09).
	ActionHTTPSAccountRegistered = "https.account_registered"
	ActionHTTPSAccountForgotten  = "https.account_forgotten"
	// An admin changed an HTTPS setting. The detail section names which (validation, profile, hsts, dns_credential).
	ActionHTTPSSettingsUpdated = "https.settings_updated"
	// An admin asked to issue or renew the certificate now. The row is written when the run is accepted, before the run's
	// own outcome row (D-10).
	ActionHTTPSIssueRequested = "https.issue_requested"
	ActionHTTPSRenewRequested = "https.renew_requested"
	// A run ended. issued and renewed say whether the new certificate is being served (the detail served); run_failed
	// carries the error class, never the CA's words. A run cancelled before it obtained a certificate writes none of
	// the three (D-27).
	ActionHTTPSIssued    = "https.issued"
	ActionHTTPSRenewed   = "https.renewed"
	ActionHTTPSRunFailed = "https.run_failed"
	// An admin resumed Let's Encrypt after a restore, or stopped using it.
	ActionHTTPSResumed = "https.resumed"
	ActionHTTPSStopped = "https.stopped"
	// An admin tested the Cloudflare token.
	ActionHTTPSDNSTested = "https.dns_tested"
	// TierPlan fell back to its self-signed certificate because the served one expired, and went back to a Let's Encrypt
	// one.
	ActionHTTPSFallbackStarted = "https.fallback_started"
	ActionHTTPSFallbackEnded   = "https.fallback_ended"
	// TierPlan stopped sending HSTS because the certificate it covers is no longer trusted, and sent it again.
	ActionHTTPSHSTSWithdrawn = "https.hsts_withdrawn"
	ActionHTTPSHSTSRestored  = "https.hsts_restored"
	// Install-wide ingress certificate actions, instance-level like the other https.* actions: an admin accepted the
	// Let's Encrypt terms for the ingress certificate directories, or resumed ingress certificates after a restore
	// (Phase 20, D-37). "ingress." is an environment-scoped prefix, so these two use "https." to stay away from
	// environment Admins.
	ActionHTTPSIngressTermsAccepted = "https.ingress_terms_accepted"
	ActionHTTPSIngressResumed       = "https.ingress_resumed"
)

// The ingress actions (Phase 18, D-26). Every key has exactly one dot, so the audit page finds its label under
// audit.actions.ingress, and every row is environment-scoped on that page. Phase 18 records the domain and host
// families (domain_created, domain_credential_replaced, domain_deleted, host_reserved, host_unreserved) inside the
// write transaction of the domain and reservation endpoints. enabled, disabled, claim_*, cert_*, node_* and the
// vip_* actions (vip_enabled, vip_changed, vip_disabled, vip_handoff) are defined here so the audit page labels them
// from the start, and are recorded from Phases 20 to 26. The entries
// never carry a DNS token: the state of the credential is recorded under the key "credential" ("set" or "replaced"),
// which is why the replacement action is named after the credential and not the token.
const (
	// An admin registered an ingress domain, replaced the credential of its DNS provider, or deleted it.
	ActionIngressDomainCreated            = "ingress.domain_created"
	ActionIngressDomainCredentialReplaced = "ingress.domain_credential_replaced"
	ActionIngressDomainDeleted            = "ingress.domain_deleted"
	// An environment reserved a hostname under a domain, or released the reservation.
	ActionIngressHostReserved   = "ingress.host_reserved"
	ActionIngressHostUnreserved = "ingress.host_unreserved"
	// Ingress was switched on or off for an environment (Phase 20 onwards).
	ActionIngressEnabled  = "ingress.enabled"
	ActionIngressDisabled = "ingress.disabled"
	// A stack's claim on its hostnames was replaced or released (Phase 20 onwards).
	ActionIngressClaimReplaced = "ingress.claim_replaced"
	ActionIngressClaimReleased = "ingress.claim_released"
	// A stack claimed hostnames it did not hold (Phase 27, D-22). Details stack, hostnames, count. A refused claim is the
	// same action with Result failure, so the first claim of a hostname is told apart from a replacement of a held one.
	ActionIngressClaimed = "ingress.claimed"
	// A certificate for a hostname was issued, or its issue failed (Phase 22 onwards).
	ActionIngressCertIssued = "ingress.cert_issued"
	ActionIngressCertFailed = "ingress.cert_failed"
	// Per-hostname certificate events (Phase 20, D-33). The scheduler writes renewed, deleted and moved as
	// SystemIngress; an admin writes requested, retried, uploaded, switched_to_acme and domain_issuer_changed.
	// requested: an admin asked for a certificate ahead of a claim. renewed: a certificate was renewed. retried: an admin
	// retried a failed run. uploaded: an admin uploaded their own certificate (replaced, warning). switched_to_acme: an
	// admin put an uploaded hostname back on Let's Encrypt. deleted: an expired or orphaned certificate was removed.
	// moved: a certificate was re-pointed across environments (D-04). domain_issuer_changed: an admin changed the issuer
	// of a domain; certificates and uploads count what it affects.
	ActionIngressCertRequested       = "ingress.cert_requested"
	ActionIngressCertRenewed         = "ingress.cert_renewed"
	ActionIngressCertRetried         = "ingress.cert_retried"
	ActionIngressCertUploaded        = "ingress.cert_uploaded"
	ActionIngressCertSwitchedToACME  = "ingress.cert_switched_to_acme"
	ActionIngressCertDeleted         = "ingress.cert_deleted"
	ActionIngressCertMoved           = "ingress.cert_moved"
	ActionIngressDomainIssuerChanged = "ingress.domain_issuer_changed"
	// A node joined or left the ingress, and the virtual address changed (Phase 24 to 26).
	ActionIngressNodeEnrolled = "ingress.node_enrolled"
	ActionIngressNodeRemoved  = "ingress.node_removed"
	ActionIngressVIPChanged   = "ingress.vip_changed"
	// The virtual IP (Phase 26, A-14). No detail of any of these names the VRRP key; the key generation, never the key,
	// is recorded.
	// vip_enabled: an admin turned the virtual address on (details address, router_id, generation).
	ActionIngressVIPEnabled = "ingress.vip_enabled"
	// vip_disabled: an admin turned the virtual address off (details address, router_id, generation).
	ActionIngressVIPDisabled = "ingress.vip_disabled"
	// vip_handoff: the address was moved off a node before that node was drained (details node, holder, outcome).
	ActionIngressVIPHandoff = "ingress.vip_handoff"
	// vip_moved: the address moved between nodes, written by system:ingress in the move's transaction (Phase 27, D-21;
	// details from, to, reason). Never the key.
	ActionIngressVIPMoved = "ingress.vip_moved"
	// The node lifecycle and the ingress join token (Phase 22). A refused enrolment or connect is
	// ingress.node_enrol_refused (D-35: one action for both, told apart by the "mode" detail, "enrol" or "connect"),
	// written by an anonymous actor through a throttle and never with an environment, because the environment named in
	// an unauthenticated token is attacker-chosen (D-27).
	ActionIngressNodeRevoked       = "ingress.node_revoked"
	ActionIngressJoinTokenCreated  = "ingress.join_token_created"
	ActionIngressJoinTokenRotated  = "ingress.join_token_rotated"
	ActionIngressJoinTokenDisabled = "ingress.join_token_disabled"
	ActionIngressNodeEnrolRefused  = "ingress.node_enrol_refused"
	// The ingress deployment (Phase 24). An admin switched the proxy's access log on or off (24-17). The server queued
	// the wipe of a certificate cache volume on a node it could not reach, and later wiped it (24-27, 24-27). A restore
	// paused an environment's ingress management, and an admin resumed it (24-13, 24-17). None carries a secret.
	ActionIngressAccessLogsChanged = "ingress.access_logs_changed"
	ActionIngressWipeQueued        = "ingress.wipe_queued"
	ActionIngressWipeDone          = "ingress.wipe_done"
	ActionIngressDeployPaused      = "ingress.deploy_paused"
	ActionIngressDeployResumed     = "ingress.deploy_resumed"
	// TierPlan's own ingress route (Phase 28, D-18). self_network_attached: the ensure loop connected TierPlan's own
	// container to the tierplan-self bridge of a standalone host (D-04), written by system:ingress after each connect
	// (details network, container: the short container ID).
	ActionIngressSelfNetworkAttached = "ingress.self_network_attached"
	// self_route_enabled: an instance admin switched TierPlan's own route on, written in the claim's transaction (D-17;
	// details host, environment: the environment's name). A switch-on that failed is a failure row of the same action
	// holding only the step and its code.
	ActionIngressSelfRouteEnabled = "ingress.self_route_enabled"
	// self_route_disabled: an instance admin switched TierPlan's own route off, alone or as the first step of switching
	// ingress off, written in the release's transaction (D-11; details host, environment). A release that failed is a
	// failure row of the same action holding only the step and its code.
	ActionIngressSelfRouteDisabled = "ingress.self_route_disabled"
)

// The vulnerability DB actions (Phase 31, D-21). Both are instance-level, admin-only writes: the target of every row is
// TargetType "vulndb", TargetID "vulndb", and none carries an environment.
const (
	// An instance admin changed the DB settings. The entry carries interval_minutes_from and interval_minutes_to,
	// rate_ceiling_mib_from and rate_ceiling_mib_to, concurrency_from and concurrency_to, and upstream_from and
	// upstream_to: the repository reference only, never a credential (those stay in the registry vault).
	ActionVulnDBSettingsUpdated = "vulndb.settings_updated"
	// An instance admin asked for an upstream check now. The entry is written before the run starts and carries
	// state: "started" when no run was under way as the request arrived, "running" when one was.
	ActionVulnDBRefreshRequested = "vulndb.refresh_requested"
)

// The personal API token actions (Phase 40, D-14). The target of every row is the token: TargetType TargetTypeAPIToken
// and TargetID the token's public ID, so the history of one token is found by its ID. No detail key holds a secret
// word, and the presented token value and its hash are never a detail.
const (
	// TargetTypeAPIToken is the target type of every personal API token row.
	TargetTypeAPIToken = "api_token"

	// A personal API token was created. The entry carries credential_id (the token's ID again), owner_id, name, mode,
	// env_scope and expires_at, plus env_count and env_ids when the scope is listed (env_ids is sorted, comma-joined and
	// may be cut at 512 bytes, env_count is always whole; Phase 41, D-05).
	ActionTokenCreated = "token.created"
	// A personal API token was revoked: by its owner, because the owner was deleted, or by an instance admin from the
	// list of every token. The entry carries credential_id, owner_id, name and reason (owner, owner_deleted or admin),
	// plus owner_kind ("service") for a service account's token.
	ActionTokenRevoked = "token.revoked"
	// A personal API token was refused for the first time after its expiry, once per token per process, by the system
	// actor system:api-tokens. The entry carries credential_id, owner_id and expires_at.
	ActionTokenExpired = "token.expired"
	// A personal API token authenticated a request: one row per token per client address per hour, by the owner. The
	// entry carries credential_id and via, always "bearer", plus previous ("true") when the previous secret of a
	// rotation was used (Phase 41, D-14).
	ActionTokenUsed = "token.used"
	// A personal API token was rotated by its owner: the secret was replaced, name, mode, environments and expiry kept.
	// The entry carries credential_id, owner_id, name, mode, env_scope, env_count and env_ids (listed scope only; env_ids
	// is sorted, comma-joined and may be cut at 512 bytes, env_count is always whole), expires_at and previous_until
	// (when the previous secret stops, RFC 3339, or now). No key holds the new or previous secret, a hash or a hint of
	// either (Phase 41, D-13).
	ActionTokenRotated = "token.rotated"
)

// The service account actions (Phase 42, D-22). The target of every row is the service account: TargetType
// TargetTypeServiceAccount and TargetID its user ID. The actor is the instance admin who made the change, and each entry
// carries username. A service account's token rows reuse the token.* actions with owner_kind "service" added. No detail
// key holds a secret word, and no token value, hash or hint is ever a detail.
const (
	// TargetTypeServiceAccount is the target type of every service account row.
	TargetTypeServiceAccount = "service_account"

	// A service account was created by an instance admin. The entry carries username.
	ActionServiceAccountCreated = "service_account.created"
	// A service account was changed by an instance admin. The entry carries username and fields, the comma-joined names
	// of what changed.
	ActionServiceAccountUpdated = "service_account.updated"
	// A service account was disabled. The entry carries username, ended (sessions ended: a service account has none, so
	// "0") and paused (automations paused: it owns none, so "0"). Disabling revokes no token, so no count of tokens is
	// recorded (D-13).
	ActionServiceAccountDisabled = "service_account.disabled"
	// A disabled service account was enabled again. The entry carries username.
	ActionServiceAccountEnabled = "service_account.enabled"
	// A service account was deleted. The entry carries username, ended (sessions ended, "0"), paused (automations
	// paused, "0") and reassigned (owned things handed to another user, "0": a service account owns none). Its tokens
	// are revoked in the same transaction, and each one has its own token.revoked entry with reason owner_deleted; the
	// count is not a detail of this entry.
	ActionServiceAccountDeleted = "service_account.deleted"
)

// The scan service actions (Phase 32, D-23, D-02a, D-03). No detail key holds a secret word: Record refuses any key
// containing password, token, secret, key, cookie, session or csrf, so a digest is never recorded under a name like
// "image_key".
const (
	// An environment's scan settings changed. TargetType "environment", EnvID set. The entry carries <field>_from and
	// <field>_to for each of enabled, schedule, schedule_preset, share_results, memory_bytes, nano_cpus, max_image_bytes
	// and budget_seconds that changed. When share_results goes to false it also carries shared_results_kept: "true",
	// because results already shared stay visible (D-03).
	ActionVulnScanPolicyChanged = "vuln.scan_policy_changed"
	// An instance admin changed the default scan settings. Instance level: TargetType "vulnscan", TargetID "vulnscan",
	// no environment. The entry carries the same <field>_from and <field>_to keys as the environment action, and
	// env_cap, global_cap and rematch_concurrency the same way.
	ActionVulnScanDefaultsChanged = "vuln.scan_defaults_changed"
	// A scan was started by hand. EnvID set. The entry carries scope, image, platform, stack, force, items and job.
	ActionVulnScanStarted = "vuln.scan_started"
	// A scan report was refused, for a digest or platform that does not match what was asked or for another reason.
	// Written by SystemVulnScan and security-tagged: the entry sets Details[DetailTag] = TagSecurity. It carries agent,
	// node, expected_digest, reported_digest, expected_platform, reported_platform and reason.
	ActionVulnReportRefused = "vuln.report_refused"
	// The results an agent reported were marked as from a revoked source. One row per agent, written by
	// SystemVulnScan, with agent, results and requeued (how many scans were queued again).
	ActionVulnResultSourceRevoked = "vuln.result_source_revoked"
)

// The findings policy actions (Phase 33, D-18, D-15). As with the scan service actions, no detail key holds a secret
// word: Record refuses any key containing password, token, secret, key, cookie, session or csrf. Every constant has
// exactly one dot so the audit page finds its label.
const (
	// A findings threshold changed. For an environment: TargetType "environment", EnvID set. For the instance defaults:
	// TargetType "vulnscan", TargetID "vulnscan", no environment. The entry carries notify_min_from, notify_min_to,
	// block_min_from and block_min_to, only the ones that changed, as CVSS text with one decimal ("7.0").
	ActionVulnThresholdsChanged = "vuln.thresholds_changed"
	// An ignore was created. TargetType "vuln_ignore", TargetID the ignore ID, EnvID set for an environment ignore and
	// empty for an all-environment one. The entry carries ignore_id, scope ("environment" or "all"), vuln_id, pkg,
	// repository, category, reason and expires_at (RFC 3339 UTC or "never").
	ActionVulnIgnoreCreated = "vuln.ignore_created"
	// An ignore was changed. Same target as the creation. The entry carries ignore_id, scope, vuln_id, pkg and
	// repository, and category_from and category_to, reason_from and reason_to, expires_at_from and expires_at_to for
	// the fields that changed.
	ActionVulnIgnoreChanged = "vuln.ignore_changed"
	// An ignore was removed. Same target and keys as the creation.
	ActionVulnIgnoreRemoved = "vuln.ignore_removed"
	// An ignore reached its expiry. Written by SystemVulnScan, with the same target as the creation. The entry carries
	// ignore_id, scope, vuln_id, pkg, repository and expired_at.
	ActionVulnIgnoreExpired = "vuln.ignore_expired"
	// A repository's findings alerts were muted. TargetType "environment", EnvID set. The entry carries repository.
	ActionVulnAlertsMuted = "vuln.alerts_muted"
	// A repository's findings alerts were unmuted. Same target and key as the mute.
	ActionVulnAlertsUnmuted = "vuln.alerts_unmuted"
)

// The two actions of the scan-before-switch gate (GATE-04), written by the gate itself from internal/vulnscan and not by
// a route, one row per image. Both are targeted at the environment (TargetType "environment", EnvID set) and carry
// subject_kind, subject, image, digests (the content keys), outcome ("blocked" or "unverified"), threshold as CVSS text
// with one decimal and db_built (RFC 3339 UTC, absent when no result was judged); a blocked image adds block_count and
// finding_ids (at most 10, highest score first), an unverified one reason_code.
const (
	// A switch was refused. The actor is the caller, or SystemVulnScan for an automatic deploy or update.
	ActionVulnBlockRecorded = "vuln.block_recorded"
	// A refusal was overridden and the switch went ahead. The same details plus reason, the typed text, which is kept
	// whole up to MaxIgnoreReasonDetail like an ignore's reason.
	ActionVulnOverrideUsed = "vuln.override_used"
)

// ActionAuthLinkRefused is an anonymous visitor's refused use of an invite or
// reset link: an unusable link or the per-address limit. It never carries the
// link.
const ActionAuthLinkRefused = "auth.link_refused"

// Errors returned by Record.
var (
	// ErrSecretField means a detail key names a secret; nothing was written.
	ErrSecretField = errors.New("audit: detail key names a secret")
	// ErrInvalidEntry means a required field is missing or unknown.
	ErrInvalidEntry = errors.New("audit: invalid entry")
	// ErrEvidenceTooLarge means an evidence detail is longer than MaxEvidenceValue. Evidence is
	// stored whole or refused, never cut; nothing was written (D-12).
	ErrEvidenceTooLarge = errors.New("audit: evidence detail too large")
)

// metaLastPruned is the app_meta key holding the hex HMAC of the newest entry
// that retention deleted. It seeds the chain if the table is ever empty.
const metaLastPruned = "audit_last_pruned_hmac"

// Length caps for attacker-controlled strings (RESEARCH Pitfall 19). They are
// byte limits; truncation never splits a UTF-8 sequence.
const (
	maxUserAgent   = 512
	maxReason      = 512
	maxName        = 128 // actor id and name, target id, environment id
	maxShort       = 64  // action, target type, ip
	maxDetailKey   = 64
	maxDetailValue = 512
	maxDetails     = 32
)

// MaxEvidenceValue is the most bytes of one evidence detail the writer stores. Evidence is the
// one kind of detail that is kept whole: the full secret-masked inspect document of a network
// removed as orphaned, which D-12 requires in the log before the network is removed so that it
// can be recreated. Every other detail value is cut at 512 bytes, except the ignore reason keys
// (MaxIgnoreReasonDetail). The allowance is one (action, key) pair, named in evidenceKeys, written
// once per delete attempt by an Env Admin, so the audit viewer's 50-entry page stays bounded.
const MaxEvidenceValue = 64 << 10

// MaxIgnoreReasonDetail is the most bytes of an ignore reason the writer keeps in a vuln.ignore_*
// row (D-22): 500 runes times utf8.UTFMax, the most a reason within the ignore store's 500-rune
// bound can take, so such a reason is stored whole. A longer value is cut on a rune boundary and
// never refused, so the audit write of an ignore cannot fail on it. Only the (action, key) pairs
// of ignoreReasonKeys get this limit; every other detail keeps 512 bytes.
const MaxIgnoreReasonDetail = 2000

// ignoreReasonKeys names the detail keys of each ignore action, and of the gate's override, that hold the free-text
// reason.
var ignoreReasonKeys = map[string]map[string]bool{
	ActionVulnIgnoreCreated: {"reason": true},
	ActionVulnIgnoreRemoved: {"reason": true},
	ActionVulnIgnoreChanged: {"reason_from": true, "reason_to": true},
	ActionVulnOverrideUsed:  {"reason": true},
}

// evidenceKeys names the only (action, detail key) pairs whose value is evidence (D-12): stored
// byte for byte up to MaxEvidenceValue, refused with ErrEvidenceTooLarge above it, and refused
// with ErrInvalidEntry when cleaning would alter it, because a changed copy is no evidence.
var evidenceKeys = map[string]string{ActionNetworkInspectSaved: "inspect"}

// DetailTag is the Details key of an entry's tag, and TagSecurity the value that marks an entry
// as security-relevant: a copied agent identity caught on a hello, for one. The audit log
// filters on Details[DetailTag] == TagSecurity through GET /api/audit?tag=security (HARD-03), and
// every agent retire writes it, so a writer sets exactly this key and value.
const (
	DetailTag   = "tag"
	TagSecurity = "security"
)

// secretWords are the (case-insensitive) fragments that make a detail key
// ineligible: secret values are never recorded (D-39, T-01-28).
var secretWords = []string{"password", "token", "secret", "key", "cookie", "session", "csrf"}

// Entry is what a caller records. The writer adds the ID, the timestamp, the
// key ID and the chain fields.
type Entry struct {
	Actor                        Actor
	Action, TargetType, TargetID string
	EnvID                        string
	Result                       Result
	Reason, IP, UserAgent        string
	// Details are extra string facts. Keys that name a secret are rejected.
	Details map[string]string
}

// Writer appends entries to the chain. It is safe for concurrent use, and
// several Writers over separate database handles (the server plus a CLI
// process) may append to the same database: each append is one immediate
// transaction that reads the newest HMAC and inserts the next row.
type Writer struct {
	s   *store.Store
	v   *vault.Vault
	log *slog.Logger
	now func() time.Time
}

// NewWriter returns a Writer. now is injected so tests control the clock; nil
// means time.Now.
func NewWriter(s *store.Store, v *vault.Vault, log *slog.Logger, now func() time.Time) *Writer {
	if log == nil {
		log = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	return &Writer{s: s, v: v, log: log, now: now}
}

// Record appends e in its own transaction. A failure is returned, never
// swallowed: callers fail the request rather than proceed unaudited.
func (w *Writer) Record(ctx context.Context, e Entry) error {
	rec, err := w.prepare(e)
	if err != nil {
		return err
	}
	tx, err := w.s.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("audit: begin: %w", err)
	}
	seq, err := w.appendTx(ctx, tx, rec)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("audit: commit: %w", err)
	}
	w.logEntry(seq, rec)
	return nil
}

// RecordTx appends e inside the caller's write transaction, which must come
// from the store's write pool. The write pool has exactly one connection, so a
// handler that already holds a write transaction MUST use RecordTx: Record
// would wait for a connection the handler is holding. The entry becomes
// visible when the caller commits and disappears if it rolls back. The log
// line is emitted when the entry is appended, before the caller's commit.
func (w *Writer) RecordTx(ctx context.Context, tx *sql.Tx, e Entry) error {
	rec, err := w.prepare(e)
	if err != nil {
		return err
	}
	seq, err := w.appendTx(ctx, tx, rec)
	if err != nil {
		return err
	}
	w.logEntry(seq, rec)
	return nil
}

// prepare validates e, caps and cleans every string and stamps the ID, time
// and key ID. Everything that is hashed is exactly what is stored, so a value
// the database could mangle (invalid UTF-8, NUL) never reaches either.
func (w *Writer) prepare(e Entry) (record, error) {
	switch e.Actor.Type {
	case ActorUser, ActorSystem, ActorAnonymous:
	default:
		return record{}, fmt.Errorf("%w: unknown actor type %q", ErrInvalidEntry, e.Actor.Type)
	}
	switch e.Result {
	case ResultSuccess, ResultFailure, ResultDenied:
	default:
		return record{}, fmt.Errorf("%w: unknown result %q", ErrInvalidEntry, e.Result)
	}
	if e.Action == "" {
		return record{}, fmt.Errorf("%w: no action", ErrInvalidEntry)
	}
	if len(e.Details) > maxDetails {
		return record{}, fmt.Errorf("%w: more than %d details", ErrInvalidEntry, maxDetails)
	}
	details := make(map[string]string, len(e.Details))
	for k, val := range e.Details {
		lower := strings.ToLower(k)
		for _, word := range secretWords {
			if strings.Contains(lower, word) {
				return record{}, fmt.Errorf("%w: %q", ErrSecretField, k)
			}
		}
		if evidenceKeys[e.Action] == k {
			if len(val) > MaxEvidenceValue {
				return record{}, fmt.Errorf("%w: %q is %d bytes, over %d", ErrEvidenceTooLarge, k, len(val), MaxEvidenceValue)
			}
			if clean(val, MaxEvidenceValue) != val {
				return record{}, fmt.Errorf("%w: %q holds invalid UTF-8 or a control character", ErrInvalidEntry, k)
			}
			details[clean(k, maxDetailKey)] = val
			continue
		}
		limit := maxDetailValue
		if ignoreReasonKeys[e.Action][k] {
			limit = MaxIgnoreReasonDetail
		}
		details[clean(k, maxDetailKey)] = clean(val, limit)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return record{}, fmt.Errorf("audit: generate id: %w", err)
	}
	return record{
		ID:         id.String(),
		TS:         w.now().UTC().UnixNano(),
		ActorType:  string(e.Actor.Type),
		ActorID:    clean(e.Actor.ID, maxName),
		ActorName:  clean(e.Actor.Name, maxName),
		Action:     clean(e.Action, maxShort),
		TargetType: clean(e.TargetType, maxShort),
		TargetID:   clean(e.TargetID, maxName),
		EnvID:      clean(e.EnvID, maxName),
		Result:     string(e.Result),
		Reason:     clean(e.Reason, maxReason),
		IP:         clean(e.IP, maxShort),
		UserAgent:  clean(e.UserAgent, maxUserAgent),
		Details:    details,
		KeyID:      w.v.KeyID(),
	}, nil
}

// clean makes s safe to store, hash, export and log: invalid UTF-8 and control
// characters (including NUL and newlines) become U+FFFD, then it is cut to at
// most max bytes on a character boundary.
func clean(s string, max int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		s = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return utf8.RuneError
			}
			return r
		}, s)
	}
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// appendTx chains rec onto the newest entry inside tx and inserts it.
func (w *Writer) appendTx(ctx context.Context, tx *sql.Tx, rec record) (int64, error) {
	q := w.s.Q.WithTx(tx)
	prev, err := lastHMAC(ctx, q)
	if err != nil {
		return 0, err
	}
	details, err := json.Marshal(rec.Details)
	if err != nil {
		return 0, fmt.Errorf("audit: encode details: %w", err)
	}
	mac := computeHMAC(w.v.Subkey(vault.LabelAuditHMAC), prev, rec)
	seq, err := q.InsertAudit(ctx, sqlc.InsertAuditParams{
		ID: rec.ID, Ts: rec.TS,
		ActorType: rec.ActorType, ActorID: rec.ActorID, ActorName: rec.ActorName,
		Action: rec.Action, TargetType: rec.TargetType, TargetID: rec.TargetID,
		EnvID:  sql.NullString{String: rec.EnvID, Valid: rec.EnvID != ""},
		Result: rec.Result, Reason: rec.Reason, Ip: rec.IP, UserAgent: rec.UserAgent,
		Details: string(details), KeyID: rec.KeyID, PrevHmac: prev, Hmac: mac,
	})
	if err != nil {
		return 0, fmt.Errorf("audit: insert: %w", err)
	}
	return seq, nil
}

// lastHMAC is the HMAC the next entry chains from: the newest entry's, else
// the HMAC of the last pruned entry, else 32 zero bytes (genesis).
func lastHMAC(ctx context.Context, q *sqlc.Queries) ([]byte, error) {
	prev, err := q.LastAuditHMAC(ctx)
	if err == nil {
		return prev, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("audit: read newest entry: %w", err)
	}
	meta, err := q.GetMeta(ctx, metaLastPruned)
	if errors.Is(err, sql.ErrNoRows) {
		return make([]byte, genesisLen), nil
	}
	if err != nil {
		return nil, fmt.Errorf("audit: read last pruned hmac: %w", err)
	}
	prev, err = hex.DecodeString(meta)
	if err != nil || len(prev) != genesisLen {
		return nil, fmt.Errorf("audit: app_meta %s is not a hex HMAC-SHA256 value", metaLastPruned)
	}
	return prev, nil
}

// logEntry writes one structured line per entry (D-05). User-controlled text
// is only ever an attribute value, never part of the message.
func (w *Writer) logEntry(seq int64, r record) {
	w.log.Info("audit entry",
		"seq", seq, "id", r.ID,
		"actor_type", r.ActorType, "actor_id", r.ActorID, "actor", r.ActorName,
		"action", r.Action, "target_type", r.TargetType, "target", r.TargetID,
		"env", r.EnvID, "result", r.Result, "reason", r.Reason, "ip", r.IP,
	)
}
