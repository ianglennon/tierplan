// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package audit_test

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
)

// phase3DetailKeys maps every Phase 3 action to the detail keys the plans that
// record it must use. Recording each with exactly those keys proves none of them
// trips the secret-word filter (RESEARCH Pitfall 12): a key such as "token" or
// "session_key" would be refused and the action silently never audited.
var phase3DetailKeys = map[string][]string{
	audit.ActionUserCreated:                {"username", "link_kind", "display_name"},
	audit.ActionUserUpdated:                {"username", "fields"},
	audit.ActionUserDisabled:               {"username", "ended", "paused"},
	audit.ActionUserEnabled:                {"username"},
	audit.ActionUserDeleted:                {"username", "ended", "paused", "reassigned"},
	audit.ActionUserInviteCreated:          {"username", "expires_at"},
	audit.ActionUserInviteRegenerated:      {"username", "expires_at"},
	audit.ActionUserInviteAccepted:         {"username", "link_kind"},
	audit.ActionUserPasswordResetIssued:    {"username", "ended", "expires_at"},
	audit.ActionUserPasswordResetCompleted: {"username"},
	audit.ActionUserAdminGranted:           {"username"},
	audit.ActionUserAdminRevoked:           {"username"},
	audit.ActionSessionRevoked:             {"username", "handle", "device"},
	audit.ActionUserSessionsRevoked:        {"username", "ended"},
	audit.ActionTeamCreated:                {"name"},
	audit.ActionTeamRenamed:                {"name", "old_name"},
	audit.ActionTeamDeleted:                {"name", "members", "impact_count", "impact"},
	audit.ActionTeamMemberAdded:            {"team", "username"},
	audit.ActionTeamMemberRemoved:          {"team", "username", "impact_count", "impact"},
	audit.ActionAccessGranted:              {"subject_type", "subject", "role", "scope", "extras"},
	audit.ActionAccessUpdated:              {"subject_type", "subject", "role", "scope", "extras"},
	audit.ActionAccessRevoked:              {"subject_type", "subject", "role", "scope", "impact_count", "impact"},
	audit.ActionOwnerTransferred:           {"kind", "resource", "from", "to"},
	audit.ActionAutomationPaused:           {"kind", "resource", "state", "owner"},
	audit.ActionAutomationResumed:          {"kind", "resource", "state", "owner"},
	audit.ActionBackupExported:             {"file", "size", "source"},
	audit.ActionBackupScheduledRun:         {"file", "size"},
	audit.ActionBackupFailed:               {"stage", "error"},
	audit.ActionBackupChecked:              {"format", "schema", "app_version"},
	audit.ActionBackupRestored:             {"source_instance", "backup_created", "app_version", "schema", "source"},
	audit.ActionBackupScheduleUpdated:      {"enabled", "frequency", "time_utc", "keep"},
	audit.ActionBackupUploadDiscarded:      {"source"},
	audit.ActionAuditReanchored:            {"source_instance", "backup_created", "old_kid", "old_head", "entries", "chain_verified"},
	audit.ActionKeyRotated:                 {"old_kid", "new_kid", "old_head", "entries", "attestation"},
}

func TestEveryPhase3ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	if got := len(phase3DetailKeys); got != 34 {
		t.Fatalf("the table covers %d actions, want the 34 of the Phase 3 vocabulary", got)
	}
	f := newFixture(t)
	for action, keys := range phase3DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != 34 {
		t.Fatalf("verify = %+v", got)
	}
}

// phase40DetailKeys maps every Phase 40 action to the detail keys the plans that
// record it must use, for the same reason as phase3DetailKeys. None of them may
// carry the token secret or its hash: the presented value is never a detail (D-14).
var phase40DetailKeys = map[string][]string{
	audit.ActionTokenCreated: {"credential_id", "owner_id", "name", "mode", "env_scope", "expires_at"},
	audit.ActionTokenRevoked: {"credential_id", "owner_id", "name", "reason"},
	audit.ActionTokenExpired: {"credential_id", "owner_id", "expires_at"},
	audit.ActionTokenUsed:    {"credential_id", "via"},
}

func TestEveryPhase40ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	if got := len(phase40DetailKeys); got != 4 {
		t.Fatalf("the table covers %d actions, want the 4 of the Phase 40 vocabulary", got)
	}
	f := newFixture(t)
	for action, keys := range phase40DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase40DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
}

// phase41DetailKeys maps every Phase 41 action to the detail keys the plans that
// record it must use, for the same reason as phase3DetailKeys. The rotation row is
// the new action; token.created and token.used gain keys. None of them may carry
// the token secret, its hash or its hint (Phase 40 D-14): previous_until is a time
// and previous is a flag.
var phase41DetailKeys = map[string][]string{
	audit.ActionTokenRotated: {"credential_id", "owner_id", "name", "mode", "env_scope", "env_count", "env_ids", "expires_at", "previous_until"},
	audit.ActionTokenCreated: {"env_count", "env_ids"},
	audit.ActionTokenUsed:    {"previous"},
}

func TestEveryPhase41ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	if got := len(phase41DetailKeys); got != 3 {
		t.Fatalf("the table covers %d actions, want the 3 of the Phase 41 vocabulary", got)
	}
	f := newFixture(t)
	record := func(action string, keys []string) {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	for action, keys := range phase41DetailKeys {
		record(action, keys)
	}
	// The instance write-tokens switch records its old and new value on settings.updated (D-05).
	record(audit.ActionSettingsUpdated, []string{"api_writes_from", "api_writes_to"})
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase41DetailKeys)+1 {
		t.Fatalf("verify = %+v", got)
	}
}

// phase42DetailKeys maps every Phase 42 action to the detail keys the plans that
// record it must use, for the same reason as phase3DetailKeys. The five
// service_account actions are new. owner_kind is "service" only on a token row whose
// owner is a service account: a human's token rows keep their Phase 40 and 41 keys,
// so phase40DetailKeys and phase41DetailKeys are unchanged. None of the keys may
// carry a token value, its hash or its hint (Phase 40 D-14, Phase 42 D-22).
var phase42DetailKeys = map[string][]string{
	audit.ActionServiceAccountCreated:  {"username"},
	audit.ActionServiceAccountUpdated:  {"username", "fields"},
	audit.ActionServiceAccountDisabled: {"username", "ended", "paused"},
	audit.ActionServiceAccountEnabled:  {"username"},
	audit.ActionServiceAccountDeleted:  {"username", "ended", "paused", "reassigned"},
	audit.ActionTokenCreated:           {"owner_kind"},
	audit.ActionTokenRotated:           {"owner_kind"},
	audit.ActionTokenRevoked:           {"owner_kind"},
	audit.ActionTokenUsed:              {"owner_kind"},
	audit.ActionTokenExpired:           {"owner_kind"},
}

func TestEveryPhase42ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	if got := len(phase42DetailKeys); got != 10 {
		t.Fatalf("the table covers %d actions, want the 10 of the Phase 42 vocabulary", got)
	}
	if audit.TargetTypeServiceAccount != "service_account" {
		t.Errorf("TargetTypeServiceAccount = %q, want service_account", audit.TargetTypeServiceAccount)
	}
	f := newFixture(t)
	for action, keys := range phase42DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	// A secret-bearing key on a service account row is still refused: the filter covers the new actions.
	e := ent(audit.ActionServiceAccountCreated)
	e.Details = map[string]string{"username": "ci", "token_hash": "x"}
	if err := f.w.Record(context.Background(), e); !errors.Is(err, audit.ErrSecretField) {
		t.Errorf("a token_hash detail on %s: err = %v, want ErrSecretField", audit.ActionServiceAccountCreated, err)
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase42DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
}

// phase4DetailKeys maps every Phase 4 action to the detail keys the plans that
// record it must use, for the same reason as phase3DetailKeys. The union of keys
// is shared by the container actions: container, node and code always; bulk, stage,
// own, timeout and signal when the request carried them.
var phase4DetailKeys = map[string][]string{
	audit.ActionContainerStarted: {"container", "node", "code", "bulk", "stage", "own", "timeout", "signal"},
	audit.ActionContainerStopped: {"container", "node", "code", "bulk", "stage", "own", "timeout", "signal"},
	// restart and kill take the same timeout and signal as a stop; remove takes
	// force and volumes (plan 04-05).
	audit.ActionContainerRestarted: {"container", "node", "code", "bulk", "stage", "own", "timeout", "signal"},
	audit.ActionContainerKilled:    {"container", "node", "code", "bulk", "stage", "own", "signal"},
	audit.ActionContainerPaused:    {"container", "node", "code", "bulk", "stage", "own"},
	audit.ActionContainerUnpaused:  {"container", "node", "code", "bulk", "stage", "own"},
	audit.ActionContainerRemoved:   {"container", "node", "code", "bulk", "stage", "own", "force", "volumes"},
	// A network create records what was asked and where it landed; the remove of plan
	// 04-13 records the name, node and scope, and the code of a refusal. A network, secret or config
	// made or removed by a service apply also records its source, service_apply or
	// service_apply_cleanup (plan 06-26).
	audit.ActionNetworkCreated: {"name", "node", "driver", "scope", "subnet", "gateway", "internal", "attachable", "source", "overlap_override", "overlaps", "code"},
	audit.ActionNetworkRemoved: {"name", "node", "driver", "scope", "source", "code", "reason"},
	// The saved inspect of an orphaned or unused network is written before it is removed
	// (plan 10-12, D-12): its whole masked inspect document is the inspect detail.
	audit.ActionNetworkInspectSaved: {"name", "node", "source", "inspect", "masked"},
	// Keeping a network out of the orphan list, and taking it back (plan 10-12, D-11); bulk is
	// "true" when one request kept several.
	audit.ActionNetworkKept:   {"name", "node", "bulk"},
	audit.ActionNetworkUnkept: {"name", "node", "bulk"},
	// Connecting a container records the network, the container, its node and, when asked
	// for, the alias and addresses; disconnecting the first three.
	audit.ActionNetworkConnected:    {"network", "container", "node", "alias", "ipv4", "ipv6", "code"},
	audit.ActionNetworkDisconnected: {"network", "container", "node", "code"},
	// A volume create records the name, node, driver and the driver options with any
	// password-like part masked (redact.AuditOptions); the remove of plan 04-17 records
	// the name, node, whether it was part of a bulk delete, and the code.
	audit.ActionVolumeCreated: {"name", "node", "driver", "options", "code"},
	audit.ActionVolumeRemoved: {"name", "node", "driver", "bulk", "code"},
	// Opening a log stream records the container, its node, the viewer's random ID (sid)
	// and what was asked for; never any line of the log (plan 04-19, D-23, D-24). A service's
	// log records the service in place of the container, and the task and node filters
	// (plan 06-29, D-35).
	audit.ActionLogsViewed: {"container", "service", "node", "task", "sid", "since", "tail"},
	// A browser shell records that a session began and how it ended, never what was
	// typed or shown (plan 04-22, D-28): the container, its node, the session's ID
	// (sid), the command as chosen, the user and working directory (empty for the
	// container's own), then at the end the time it lasted, the exit code or that the
	// process was still running, and why it ended. owner names whose session an admin
	// ended (plan 04-25).
	audit.ActionShellOpened: {"container", "node", "sid", "command", "user", "workdir"},
	audit.ActionShellClosed: {"container", "node", "sid", "duration_ms", "exit_code", "still_running", "reason", "owner"},
	// An administrator ending someone else's shell is its own row, with the admin as the
	// actor and the session's owner named (plan 04-25, D-37).
	audit.ActionShellEnded: {"container", "node", "sid", "owner"},
}

// phase50DetailKeys maps every Phase 50 action to the detail keys the plans that
// record it must use, for the same reason as phase3DetailKeys.
var phase50DetailKeys = map[string][]string{
	audit.ActionReleaseVersionSkipped:   {"version"},
	audit.ActionReleaseVersionUnskipped: {"version"},
}

func TestEveryPhase50ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	if got := len(phase50DetailKeys); got != 2 {
		t.Fatalf("the table covers %d actions, want the 2 of the Phase 50 vocabulary", got)
	}
	f := newFixture(t)
	record := func(action string, keys []string) {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	for action, keys := range phase50DetailKeys {
		record(action, keys)
	}
	// The switch of the release check records its old and new value on settings.updated (D-19).
	record(audit.ActionSettingsUpdated, []string{"release_check_from", "release_check_to"})
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase50DetailKeys)+1 {
		t.Fatalf("verify = %+v", got)
	}
}

// phase52DetailKeys maps every Phase 52 action to the detail keys the plans that record it must use, for the same
// reason as phase3DetailKeys. The actions are named by their values, so that the test below can tell a missing or an
// extra constant apart from a test that does not compile.
var phase52DetailKeys = map[string][]string{
	"update.started":     {"update_id", "from", "to", "from_digest", "to_digest"},
	"update.completed":   {"update_id", "from", "to", "from_digest", "to_digest", "step"},
	"update.rolled_back": {"update_id", "from", "to", "from_digest", "to_digest", "step", "reason", "exit_code"},
	"update.failed":      {"update_id", "from", "to", "from_digest", "to_digest", "step", "reason", "exit_code"},
}

// The update of TierPlan itself has exactly these four actions, and none of their detail keys holds a secret word.
func TestPhase52Actions(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "audit.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var defined []string
	ast.Inspect(file, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if v, err := strconv.Unquote(lit.Value); err == nil && strings.HasPrefix(v, "update.") {
				defined = append(defined, v)
			}
		}
		return true
	})
	slices.Sort(defined)
	want := slices.Sorted(maps.Keys(phase52DetailKeys))
	if !slices.Equal(defined, want) {
		t.Errorf("audit.go defines the update actions %q, want %q", defined, want)
	}

	f := newFixture(t)
	for action, keys := range phase52DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			t.Errorf("%s: Record: %v", action, err)
		}
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase52DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
}

// phase5DetailKeys maps every Phase 5 action to the detail keys the plans that record
// it must use, for the same reason as phase3DetailKeys. A pull records one row per node:
// the normalised reference, the digest it resolved to, the node, which credential was used
// (anonymous until a credential is chosen), the code of a refusal, the layer a failure
// stopped on and the job ID as bulk (plan 05-01, D-31).
var phase5DetailKeys = map[string][]string{
	audit.ActionImagePulled: {"ref", "digest", "node", "credential", "layer", "code", "bulk"},
	// A cancel of a pull by someone other than the person who started it is its own row, with the
	// canceller as the actor, the job ID as bulk and the starter named (WR-B04).
	audit.ActionImagePullCancelled: {"ref", "bulk", "started_by"},
	// A remove or an untag records one row per node: the image's name as it was shown, the node,
	// the code of a refusal and the bulk ID (plan 05-16, D-31).
	audit.ActionImageRemoved:  {"ref", "node", "code", "bulk"},
	audit.ActionImageUntagged: {"ref", "node", "code", "bulk"},
	// A credential row names what was stored and never the secret or any part of it: the
	// name, the layer, the host and prefix, the type, the username, whether it is the Docker
	// Hub fallback and the expiry day (plan 05-05, D-31).
	audit.ActionRegistryCredentialCreated: {"name", "layer", "host", "prefix", "type", "username", "hub_fallback", "expires"},
	// An update adds the names of the fields that changed, comma-joined, the secret only as
	// the word secret (plan 05-07). A change of host also records where it pointed before and now.
	audit.ActionRegistryCredentialUpdated: {"name", "layer", "host", "prefix", "type", "username", "hub_fallback", "expires", "changed", "host_from", "host_to"},
	audit.ActionRegistryCredentialDeleted: {"name", "layer", "host", "prefix", "type", "username", "hub_fallback", "expires"},
	// A test records where it ran from (via: the server, or a node), the registry and
	// type, each step's result, the code of the first failure, the repository tried and, from
	// an environment, the node. Never the secret (plan 05-11, D-12, D-31).
	audit.ActionRegistryCredentialTested: {"name", "layer", "host", "prefix", "type", "reachable", "signed_in", "can_pull", "code", "via", "repository", "node"},
}

// phase6DetailKeys maps every Phase 6 action to the detail keys the plans that record it must
// use, for the same reason as phase3DetailKeys. A scale records one row per service: its name, the new
// replica count, the count it had, the code of a refusal, the bulk ID of a selection scaled at
// once and the node the manager answered on (plan 06-01, RES-02). A force update records the image
// the service was left with, its digest, whether it was pinned, whether it was a retry and the
// code; a rollback records the version it was asked at and the code (plan 06-08, RES-02). A remove records the name, the stack the service belonged to, whether it was
// TierPlan's agent service, whether its name was typed to confirm, and the code (plan 06-10, RES-02).
var phase6DetailKeys = map[string][]string{
	audit.ActionServiceScaled:       {"name", "replicas", "previous", "code", "bulk", "node"},
	audit.ActionServiceForceUpdated: {"name", "image", "digest", "retry", "pinned", "code"},
	audit.ActionServiceRolledBack:   {"name", "version", "code"},
	audit.ActionServiceRemoved:      {"name", "stack", "agent", "confirmed", "code"},
	// An edit records the version it was applied at, the image the service was left with and its digest,
	// whether the spec changed, how many host-escalation findings it had and the code; never a value of
	// the spec (plan 06-18, RES-03).
	audit.ActionServiceUpdated: {"name", "version", "image", "digest", "changed", "findings", "code"},
	// A create records the name, the image the service was made with and its digest, how many objects
	// were made for it and the code; never a value of the spec (plan 06-27, RES-03).
	audit.ActionServiceCreated: {"name", "image", "digest", "objects", "code"},
	// A mute or an unmute of a restart-loop alert records what was muted (kind: service or
	// container) and its name; a container's also the node it runs on. A change of the
	// threshold records the new failures and window in minutes and the ones it replaced
	// (plan 06-35, RES-13).
	audit.ActionRestartLoopMuted:                      {"name", "kind", "node"},
	audit.ActionRestartLoopUnmuted:                    {"name", "kind", "node"},
	audit.ActionEnvironmentRestartLoopSettingsChanged: {"failures", "window_minutes", "previous_failures", "previous_window_minutes"},
	// A change of the small-subnet opt-in records the new setting and the one it replaced; a save
	// of entered pools the new and the previous list, each as compact "base/size" text (plan 10-21).
	audit.ActionEnvironmentSmallSubnetsChanged: {"enabled", "mask", "previous_enabled", "previous_mask"},
	audit.ActionEnvironmentAddressPoolsSaved:   {"pools", "previous_pools"},
	// An availability or role change records the node's name, the value it had and the one asked for,
	// whether its name was typed to confirm, the warnings the change carried (comma separated) and the
	// code (plan 06-15, RES-05).
	audit.ActionNodeAvailabilityChanged: {"name", "from", "to", "confirmed", "warnings", "code"},
	audit.ActionNodeRoleChanged:         {"name", "from", "to", "confirmed", "warnings", "code"},
	// A label change records the node's name, how many labels were added, changed and removed, how
	// many services have a placement constraint the change affects and the code (plan 06-16, RES-05).
	audit.ActionNodeLabelsChanged: {"name", "added", "changed", "removed", "affected", "code"},
	// A node remove records the node's host name, the agent that was revoked with it (empty when no
	// agent ran on the node) and the code (plan 06-17, RES-05).
	audit.ActionNodeRemoved: {"hostname", "agent", "code"},
	// A secret create records the name, how many labels it has, the size of the value in bytes, where
	// the request came from (typed, file, rotate, apply or api) and the code; never the value. A
	// remove records the name and the code (plan 06-22, RES-08).
	audit.ActionSecretCreated: {"name", "labels", "size", "source", "code"},
	audit.ActionSecretRemoved: {"name", "source", "code"},
	// A config create records the name, how many labels it has, the size of the content in bytes, the
	// templating driver (none or golang), where the request came from (typed, file, rotate, apply or api)
	// and the code. A remove records the name and the code (plan 06-24, RES-08).
	audit.ActionConfigCreated: {"name", "labels", "size", "templating", "source", "code"},
	audit.ActionConfigRemoved: {"name", "source", "code"},
	// A rotate records the name of the object it replaced and of the new one, how many services it moved
	// and skipped, whether the old object was removed and the code; never a value (plan 06-28, RES-08).
	audit.ActionSecretRotated: {"from", "to", "updated", "skipped", "removed_old", "code"},
	audit.ActionConfigRotated: {"from", "to", "updated", "skipped", "removed_old", "code"},
}

func TestEveryPhase6ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase6DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase6DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"service.scaled":        audit.ActionServiceScaled,
		"service.force_updated": audit.ActionServiceForceUpdated,
		"service.rolled_back":   audit.ActionServiceRolledBack,
		"service.removed":       audit.ActionServiceRemoved,
		"service.updated":       audit.ActionServiceUpdated,
		"service.created":       audit.ActionServiceCreated,

		"restart_loop.muted":   audit.ActionRestartLoopMuted,
		"restart_loop.unmuted": audit.ActionRestartLoopUnmuted,

		"environment.restart_loop_settings_changed": audit.ActionEnvironmentRestartLoopSettingsChanged,
		"environment.small_subnets_changed":         audit.ActionEnvironmentSmallSubnetsChanged,
		"environment.address_pools_saved":           audit.ActionEnvironmentAddressPoolsSaved,

		"node.availability_changed": audit.ActionNodeAvailabilityChanged,
		"node.role_changed":         audit.ActionNodeRoleChanged,
		"node.labels_changed":       audit.ActionNodeLabelsChanged,
		"node.removed":              audit.ActionNodeRemoved,

		"secret.created": audit.ActionSecretCreated,
		"secret.removed": audit.ActionSecretRemoved,
		"config.created": audit.ActionConfigCreated,
		"config.removed": audit.ActionConfigRemoved,

		"secret.rotated": audit.ActionSecretRotated,
		"config.rotated": audit.ActionConfigRotated,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
	}
}

// phase7DetailKeys maps every Phase 7 action to the detail keys the plans that record it must use,
// for the same reason as phase3DetailKeys. A create records the stack's name and its target (swarm or
// standalone). A save of the draft records the name, the version it left and how many files and
// variables it holds, never a value (plan 07-01, STK-01, STK-05). A discard of the draft records the
// name and the version it deleted (plan 07-03, STK-05). A deploy records the name, the mode
// (deploy, update or rollback), the result (done, failed, cancelled or interrupted), the revision it
// ran, the job, how many services it touched and the code of a failure; counts of secrets and configs
// are written as objects, never as a word the audit writer refuses. A reveal of a secret value
// records the stack, the kind of value (variable) and its name, never the value (plan 07-10, STK-04). A stop
// and a start record the stack, how many services they scaled, removed or brought back, how many of those they
// recreated and the result (plan 07-26, STK-11). A removal records the stack, how many volumes it removed, how many
// of the stack's volumes it left on their hosts, whether the definition was deleted or kept, and the result (plan
// 07-27, STK-11).
var phase7DetailKeys = map[string][]string{
	audit.ActionStackCreated:        {"stack", "target"},
	audit.ActionStackDraftSaved:     {"stack", "version", "files", "vars"},
	audit.ActionStackDraftDiscarded: {"stack", "version"},
	audit.ActionStackDeployed:       {"stack", "mode", "result", "revision", "job", "services", "code", "commit"},
	audit.ActionStackStopped:        {"stack", "services", "recreated", "result"},
	audit.ActionStackStarted:        {"stack", "services", "recreated", "result"},
	audit.ActionStackRemoved:        {"stack", "volumes", "kept", "definition", "result"},
	audit.ActionStackValueRevealed:  {"stack", "kind", "name"},
}

func TestEveryPhase7ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase7DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase7DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"stack.created":         audit.ActionStackCreated,
		"stack.draft_saved":     audit.ActionStackDraftSaved,
		"stack.draft_discarded": audit.ActionStackDraftDiscarded,
		"stack.deployed":        audit.ActionStackDeployed,
		"stack.stopped":         audit.ActionStackStopped,
		"stack.started":         audit.ActionStackStarted,
		"stack.removed":         audit.ActionStackRemoved,
		"stack.value_revealed":  audit.ActionStackValueRevealed,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
	}
}

// phase8DetailKeys maps every Phase 8 action to the detail keys the plans that record it must use, for the same
// reason as phase3DetailKeys. An adoption records the stack, its target, the namespace or project it was taken from,
// how many services it has and the number of the revision it started with (plan 08-13, STK-13).
var phase8DetailKeys = map[string][]string{
	audit.ActionStackAdopted: {"stack", "target", "source", "services", "revision"},
	// Accepting what runs into the draft records the stack, the revision the draft starts from, the version of the
	// draft it saved and how many services it was rebuilt from (plan 08-24, STK-14, D-23).
	audit.ActionStackDriftAccepted: {"stack", "revision", "version", "services"},
}

func TestEveryPhase8ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase8DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase8DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"stack.adopted":        audit.ActionStackAdopted,
		"stack.drift_accepted": audit.ActionStackDriftAccepted,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
	}
}

// phase11DetailKeys maps every Phase 11 action to the detail keys the plans that record it must use, for the same
// reason as phase3DetailKeys. A finished janitor run records one summary row naming the run, what started it
// (schedule or a person), how it ended, the reason when it did not end well, how many containers, images and networks
// it removed, how many items it kept and how many failed, how many nodes it skipped because they were offline, and
// the estimated bytes freed (plan 11-03, D-16). A change of an environment's janitor policy names the fields that
// changed and the policy's new version; a change of one node's setting also names the node; a change of the instance
// defaults also names how many run records the change removed (D-15). Keeping an item out of cleanup, and taking it
// back, name its kind (container, image or network), its name, the node when it is local to one, and the bulk
// operation when there was one. Excluding a stack from the janitor, and including it again, name the stack. A change of
// the swarm task history limit names the value it replaced and the one it set (D-21).
var phase11DetailKeys = map[string][]string{
	audit.ActionJanitorCleaned:           {"run", "trigger", "outcome", "reason", "removed_containers", "removed_images", "removed_networks", "kept", "failed", "skipped_offline", "est_bytes"},
	audit.ActionJanitorPolicyChanged:     {"fields", "version"},
	audit.ActionJanitorNodePolicyChanged: {"node", "fields"},
	audit.ActionJanitorDefaultsChanged:   {"fields", "removed_runs", "version"},
	audit.ActionJanitorKept:              {"kind", "name", "node", "bulk"},
	audit.ActionJanitorUnkept:            {"kind", "name", "node", "bulk"},
	audit.ActionStackJanitorExcluded:     {"name"},
	audit.ActionStackJanitorIncluded:     {"name"},
	audit.ActionSwarmTaskHistoryChanged:  {"from", "to"},
}

func TestEveryPhase11ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase11DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if len(phase11DetailKeys) != 9 {
		t.Fatalf("phase11DetailKeys pins %d actions, want the 9 Phase 11 records", len(phase11DetailKeys))
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase11DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"janitor.cleaned":                  audit.ActionJanitorCleaned,
		"janitor.policy_changed":           audit.ActionJanitorPolicyChanged,
		"janitor.node_policy_changed":      audit.ActionJanitorNodePolicyChanged,
		"janitor.defaults_changed":         audit.ActionJanitorDefaultsChanged,
		"janitor.kept":                     audit.ActionJanitorKept,
		"janitor.unkept":                   audit.ActionJanitorUnkept,
		"stack.janitor_excluded":           audit.ActionStackJanitorExcluded,
		"stack.janitor_included":           audit.ActionStackJanitorIncluded,
		"swarm.task_history_limit_changed": audit.ActionSwarmTaskHistoryChanged,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
	}
}

// phase12DetailKeys maps every Phase 12 action to the detail keys the plans that record it must use. A change of an
// environment's image update check schedule names the fields that changed and the policy's new version; a change of the
// instance defaults names the fields and the defaults' new version (plan 12-11, D-01). Scheduled checks and Check now
// are not audited.
var phase12DetailKeys = map[string][]string{
	audit.ActionUpdatesPolicyChanged:   {"fields", "version"},
	audit.ActionUpdatesDefaultsChanged: {"fields", "version"},
	// A skip or an ignore of image updates names the workload (its kind and name), the scope, the image, the digest a
	// skip passes over and whether it was one of several (plan 12-13, D-15, D-16).
	audit.ActionImageUpdateSkipped:    {"kind", "workload", "image", "digest", "bulk"},
	audit.ActionImageUpdateUnskipped:  {"kind", "workload", "image", "bulk"},
	audit.ActionImageUpdatesIgnored:   {"kind", "workload", "scope", "image"},
	audit.ActionImageUpdatesUnignored: {"kind", "workload", "scope", "image"},
	// An update names the workload, the image, the digest it ran and the one it runs now, and for a failure the reason
	// (plan 12-15, IMG-06).
	audit.ActionImageUpdated:      {"kind", "workload", "image", "from_digest", "to_digest", "bulk"},
	audit.ActionImageUpdateFailed: {"kind", "workload", "image", "from_digest", "to_digest", "reason", "bulk"},
	// A rollback after a failed update names the same keys (plan 12-22, IMG-07).
	audit.ActionImageUpdateRolledBack: {"kind", "workload", "image", "from_digest", "to_digest", "reason", "bulk"},
	// The summary of one environment's part of a bulk update names the bulk ID and the counts (plan 12-30, D-11).
	audit.ActionImageBulkUpdated: {"bulk", "done", "total", "rolled_back", "skipped"},
}

// phase17DetailKeys maps every HTTPS action to the detail keys the plans that record it must use (Phase 17, SET-04).
// A run's outcome names the certificate's facts and whether it is served, never an error's text. A key containing a
// secret word would fail Record, so the whole table is recorded through the real Writer.
var phase17DetailKeys = map[string][]string{
	audit.ActionHTTPSAccountRegistered: {"contact", "terms_agreed", "directory", "trigger"},
	audit.ActionHTTPSAccountForgotten:  {"directory", "job"},
	audit.ActionHTTPSSettingsUpdated: {"section", "fields", "challenge_from", "challenge_to", "resolvers_from",
		"resolvers_to", "dns_credential", "profile_from", "profile_to", "hsts_from", "hsts_to", "failed_classes"},
	audit.ActionHTTPSIssueRequested: {"reused", "job", "valid_until", "refusals", "until"},
	audit.ActionHTTPSRenewRequested: {"job", "refusals", "until"},
	audit.ActionHTTPSIssued: {"trigger", "started_by", "job", "names", "issuer", "serial", "not_after", "profile",
		"challenge", "served", "cancelled"},
	audit.ActionHTTPSRenewed: {"trigger", "started_by", "job", "names", "issuer", "serial", "not_after", "profile",
		"challenge", "served", "cancelled"},
	audit.ActionHTTPSRunFailed:       {"trigger", "started_by", "job", "kind", "class", "host", "zone", "challenge"},
	audit.ActionHTTPSResumed:         {},
	audit.ActionHTTPSStopped:         {},
	audit.ActionHTTPSDNSTested:       {"provider", "names", "passed", "failed_classes", "credential_source"},
	audit.ActionHTTPSFallbackStarted: {"expired_at", "names"},
	audit.ActionHTTPSFallbackEnded:   {"names", "not_after"},
	audit.ActionHTTPSHSTSWithdrawn:   {"not_after", "source"},
	audit.ActionHTTPSHSTSRestored:    {"not_after", "source"},
}

func TestEveryPhase17ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase17DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if len(phase17DetailKeys) != 15 {
		t.Fatalf("phase17DetailKeys pins %d actions, want the 15 HTTPS actions", len(phase17DetailKeys))
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase17DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"https.account_registered": audit.ActionHTTPSAccountRegistered,
		"https.account_forgotten":  audit.ActionHTTPSAccountForgotten,
		"https.settings_updated":   audit.ActionHTTPSSettingsUpdated,
		"https.issue_requested":    audit.ActionHTTPSIssueRequested,
		"https.renew_requested":    audit.ActionHTTPSRenewRequested,
		"https.issued":             audit.ActionHTTPSIssued,
		"https.renewed":            audit.ActionHTTPSRenewed,
		"https.run_failed":         audit.ActionHTTPSRunFailed,
		"https.resumed":            audit.ActionHTTPSResumed,
		"https.stopped":            audit.ActionHTTPSStopped,
		"https.dns_tested":         audit.ActionHTTPSDNSTested,
		"https.fallback_started":   audit.ActionHTTPSFallbackStarted,
		"https.fallback_ended":     audit.ActionHTTPSFallbackEnded,
		"https.hsts_withdrawn":     audit.ActionHTTPSHSTSWithdrawn,
		"https.hsts_restored":      audit.ActionHTTPSHSTSRestored,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
	}
	if audit.SystemACME.ID != "system:acme" || audit.SystemACME.Type != audit.ActorSystem {
		t.Errorf("SystemACME = %+v", audit.SystemACME)
	}
}

// phase18DetailKeys maps every ingress action to the detail keys the plans that record it must use (Phase 18, D-26).
// The DNS token is never recorded: the state of the credential is the detail "credential" ("set" or "replaced"). A key
// containing a secret word would fail Record, so the whole table is recorded through the real Writer.
var phase18DetailKeys = map[string][]string{
	audit.ActionIngressDomainCreated:            {"suffix", "issuer", "provider", "credential", "reason"},
	audit.ActionIngressDomainCredentialReplaced: {"suffix", "credential", "reason"},
	audit.ActionIngressDomainDeleted:            {"suffix", "issuer", "certificates"},
	audit.ActionIngressHostReserved:             {"suffix", "hostname"},
	audit.ActionIngressHostUnreserved:           {"suffix", "hostname"},
	audit.ActionIngressEnabled:                  {"subnet", "image"},
	audit.ActionIngressDisabled:                 {},
	audit.ActionIngressClaimReplaced:            {"stack", "hostnames", "count"},
	audit.ActionIngressClaimReleased:            {"stack", "count"},
	audit.ActionIngressCertIssued:               {"hostname", "issuer"},
	audit.ActionIngressCertFailed:               {"hostname", "issuer", "reason"},
	audit.ActionIngressNodeEnrolled:             {"node"},
	audit.ActionIngressNodeRemoved:              {"node"},
	audit.ActionIngressVIPEnabled:               {"address", "router_id", "generation"},
	audit.ActionIngressVIPChanged:               {"address", "router_id"},
	audit.ActionIngressVIPDisabled:              {"address", "router_id", "generation"},
	audit.ActionIngressVIPHandoff:               {"node", "holder", "outcome"},
}

func TestEveryPhase18ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase18DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if len(phase18DetailKeys) != 17 {
		t.Fatalf("phase18DetailKeys pins %d actions, want the 17 ingress actions", len(phase18DetailKeys))
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase18DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"ingress.domain_created":             audit.ActionIngressDomainCreated,
		"ingress.domain_credential_replaced": audit.ActionIngressDomainCredentialReplaced,
		"ingress.domain_deleted":             audit.ActionIngressDomainDeleted,
		"ingress.host_reserved":              audit.ActionIngressHostReserved,
		"ingress.host_unreserved":            audit.ActionIngressHostUnreserved,
		"ingress.enabled":                    audit.ActionIngressEnabled,
		"ingress.disabled":                   audit.ActionIngressDisabled,
		"ingress.claim_replaced":             audit.ActionIngressClaimReplaced,
		"ingress.claim_released":             audit.ActionIngressClaimReleased,
		"ingress.cert_issued":                audit.ActionIngressCertIssued,
		"ingress.cert_failed":                audit.ActionIngressCertFailed,
		"ingress.node_enrolled":              audit.ActionIngressNodeEnrolled,
		"ingress.node_removed":               audit.ActionIngressNodeRemoved,
		"ingress.vip_enabled":                audit.ActionIngressVIPEnabled,
		"ingress.vip_changed":                audit.ActionIngressVIPChanged,
		"ingress.vip_disabled":               audit.ActionIngressVIPDisabled,
		"ingress.vip_handoff":                audit.ActionIngressVIPHandoff,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
		if strings.Count(constant, ".") != 1 {
			t.Errorf("%q must have exactly one dot so the audit page finds its label", constant)
		}
	}
}

// phase27DetailKeys pins the detail keys of the two actions Phase 27 closes the ingress list with (D-21, D-22). Neither
// holds a secret word, so the whole table is recorded through the real Writer.
var phase27DetailKeys = map[string][]string{
	audit.ActionIngressClaimed:  {"stack", "hostnames", "count"},
	audit.ActionIngressVIPMoved: {"from", "to", "reason"},
}

func TestEveryPhase27ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase27DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if len(phase27DetailKeys) != 2 {
		t.Fatalf("phase27DetailKeys pins %d actions, want the 2 Phase 27 actions", len(phase27DetailKeys))
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase27DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"ingress.claimed":   audit.ActionIngressClaimed,
		"ingress.vip_moved": audit.ActionIngressVIPMoved,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
		if strings.Count(constant, ".") != 1 {
			t.Errorf("%q must have exactly one dot so the audit page finds its label", constant)
		}
	}
}

// phase31DetailKeys pins the detail keys of the two vulnerability DB actions (D-21, T-31-10). The upstream details are
// the repository reference only. None holds a secret word, so the whole table is recorded through the real Writer.
var phase31DetailKeys = map[string][]string{
	audit.ActionVulnDBSettingsUpdated: {"interval_minutes_from", "interval_minutes_to", "rate_ceiling_mib_from",
		"rate_ceiling_mib_to", "concurrency_from", "concurrency_to", "upstream_from", "upstream_to"},
	audit.ActionVulnDBRefreshRequested: {"state"},
}

func TestEveryPhase31ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase31DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if len(phase31DetailKeys) != 2 {
		t.Fatalf("phase31DetailKeys pins %d actions, want the 2 vulnerability DB actions", len(phase31DetailKeys))
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase31DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"vulndb.settings_updated":  audit.ActionVulnDBSettingsUpdated,
		"vulndb.refresh_requested": audit.ActionVulnDBRefreshRequested,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
		if strings.Count(constant, ".") != 1 {
			t.Errorf("%q must have exactly one dot so the audit page finds its label", constant)
		}
	}
}

// phase32DetailKeys pins the documented detail keys of the five scan service actions (D-23, D-02a, T-32-07). None holds
// a secret word, so the whole table is recorded through the real Writer. The refused report matters most: its
// security-tagged row must always be written, and "key" must not appear in any of its keys (F5).
var phase32DetailKeys = map[string][]string{
	audit.ActionVulnScanPolicyChanged: {"enabled_from", "enabled_to", "schedule_from", "schedule_to",
		"schedule_preset_from", "schedule_preset_to", "share_results_from", "share_results_to", "shared_results_kept",
		"memory_bytes_from", "memory_bytes_to", "nano_cpus_from", "nano_cpus_to", "max_image_bytes_from",
		"max_image_bytes_to", "budget_seconds_from", "budget_seconds_to"},
	audit.ActionVulnScanDefaultsChanged: {"enabled_from", "enabled_to", "schedule_from", "schedule_to",
		"schedule_preset_from", "schedule_preset_to", "share_results_from", "share_results_to", "memory_bytes_from",
		"memory_bytes_to", "nano_cpus_from", "nano_cpus_to", "max_image_bytes_from", "max_image_bytes_to",
		"budget_seconds_from", "budget_seconds_to", "env_cap_from", "env_cap_to", "global_cap_from", "global_cap_to",
		"rematch_concurrency_from", "rematch_concurrency_to"},
	audit.ActionVulnScanStarted: {"scope", "image", "platform", "stack", "force", "items", "job"},
	audit.ActionVulnReportRefused: {audit.DetailTag, "agent", "node", "expected_digest", "reported_digest",
		"expected_platform", "reported_platform", "reason"},
	audit.ActionVulnResultSourceRevoked: {"agent", "results", "requeued"},
}

func TestEveryPhase32ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase32DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if action == audit.ActionVulnReportRefused {
			e.Actor = audit.SystemVulnScan
			e.Details[audit.DetailTag] = audit.TagSecurity
		}
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if len(phase32DetailKeys) != 5 {
		t.Fatalf("phase32DetailKeys pins %d actions, want the 5 scan service actions", len(phase32DetailKeys))
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase32DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"vuln.scan_policy_changed":   audit.ActionVulnScanPolicyChanged,
		"vuln.scan_defaults_changed": audit.ActionVulnScanDefaultsChanged,
		"vuln.scan_started":          audit.ActionVulnScanStarted,
		"vuln.report_refused":        audit.ActionVulnReportRefused,
		"vuln.result_source_revoked": audit.ActionVulnResultSourceRevoked,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
		if strings.Count(constant, ".") != 1 {
			t.Errorf("%q must have exactly one dot so the audit page finds its label", constant)
		}
	}
	if audit.SystemVulnScan.Type != audit.ActorSystem || audit.SystemVulnScan.ID != "system:vulnscan" {
		t.Errorf("SystemVulnScan = %+v, want the system actor system:vulnscan", audit.SystemVulnScan)
	}
}

// phase33DetailKeys pins the documented detail keys of the seven findings policy actions written in Phase 33 (D-18,
// D-15, T-33-07). None holds a secret word, so the whole table is recorded through the real Writer.
var phase33DetailKeys = map[string][]string{
	audit.ActionVulnThresholdsChanged: {"notify_min_from", "notify_min_to", "block_min_from", "block_min_to"},
	audit.ActionVulnIgnoreCreated: {"ignore_id", "scope", "vuln_id", "pkg", "repository", "category", "reason",
		"expires_at"},
	audit.ActionVulnIgnoreChanged: {"ignore_id", "scope", "vuln_id", "pkg", "repository", "category_from",
		"category_to", "reason_from", "reason_to", "expires_at_from", "expires_at_to"},
	audit.ActionVulnIgnoreRemoved: {"ignore_id", "scope", "vuln_id", "pkg", "repository", "category", "reason",
		"expires_at"},
	audit.ActionVulnIgnoreExpired: {"ignore_id", "scope", "vuln_id", "pkg", "repository", "expired_at"},
	audit.ActionVulnAlertsMuted:   {"repository"},
	audit.ActionVulnAlertsUnmuted: {"repository"},
}

func TestEveryPhase33ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase33DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if action == audit.ActionVulnIgnoreExpired {
			e.Actor = audit.SystemVulnScan
		}
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if len(phase33DetailKeys) != 7 {
		t.Fatalf("phase33DetailKeys pins %d actions, want the 7 findings policy actions", len(phase33DetailKeys))
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase33DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"vuln.thresholds_changed": audit.ActionVulnThresholdsChanged,
		"vuln.ignore_created":     audit.ActionVulnIgnoreCreated,
		"vuln.ignore_changed":     audit.ActionVulnIgnoreChanged,
		"vuln.ignore_removed":     audit.ActionVulnIgnoreRemoved,
		"vuln.ignore_expired":     audit.ActionVulnIgnoreExpired,
		"vuln.alerts_muted":       audit.ActionVulnAlertsMuted,
		"vuln.alerts_unmuted":     audit.ActionVulnAlertsUnmuted,
		// Written by the scan gate (Phase 35, D-21).
		"vuln.override_used":  audit.ActionVulnOverrideUsed,
		"vuln.block_recorded": audit.ActionVulnBlockRecorded,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
		if strings.Count(constant, ".") != 1 {
			t.Errorf("%q must have exactly one dot so the audit page finds its label", constant)
		}
	}
}

// The four virtual IP actions can never hold the VRRP key under any name (A-14, D-03, T-26-07): a detail key that is or
// contains key, secret, token or password is refused by Record and nothing is written, while the documented keys
// (address, router_id, generation, node, holder, outcome) record. The key generation is a number under "generation".
func TestVIPActionsRefuseSecretDetailKeys(t *testing.T) {
	vip := []string{
		audit.ActionIngressVIPEnabled,
		audit.ActionIngressVIPChanged,
		audit.ActionIngressVIPDisabled,
		audit.ActionIngressVIPHandoff,
	}
	refused := []string{
		"key", "Key", "vrrp_key", "keyring", "auth_key", "secret", "client_secret", "token", "join_token", "password",
		"Password", "key_generation_password",
	}
	for _, action := range vip {
		f := newFixture(t)
		for _, bad := range refused {
			e := ent(action)
			e.Details = map[string]string{"address": "x", bad: "value"}
			if err := f.w.Record(context.Background(), e); !errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s with detail key %q: err = %v, want ErrSecretField", action, bad, err)
			}
		}
		if n := f.count(t); n != 0 {
			t.Fatalf("%s: a refused entry was written (%d rows)", action, n)
		}
		e := ent(action)
		e.Details = map[string]string{}
		for _, k := range phase18DetailKeys[action] {
			e.Details[k] = "x"
		}
		if len(e.Details) == 0 {
			t.Fatalf("%s has no documented detail keys in phase18DetailKeys", action)
		}
		if err := f.w.Record(context.Background(), e); err != nil {
			t.Errorf("%s with its documented keys: %v", action, err)
		}
	}
}

// phase20DetailKeys maps every per-hostname certificate action to the detail keys the plans that record it must use
// (Phase 20, D-33). The ingress.* actions are environment-scoped; the two https.* ones are install-wide (D-37). A key
// containing a secret word would fail Record, so the whole table is recorded through the real Writer.
var phase20DetailKeys = map[string][]string{
	audit.ActionIngressCertRenewed:         {"hostname", "issuer", "basis"},
	audit.ActionIngressCertRequested:       {"hostname", "issuer"},
	audit.ActionIngressCertRetried:         {"hostname"},
	audit.ActionIngressCertUploaded:        {"hostname", "replaced", "warning"},
	audit.ActionIngressCertSwitchedToACME:  {"hostname", "issuer"},
	audit.ActionIngressCertDeleted:         {"hostname", "issuer", "source", "reason"},
	audit.ActionIngressCertMoved:           {"hostname", "from_env", "to_env", "from_domain", "to_domain", "outcome", "cause"},
	audit.ActionIngressDomainIssuerChanged: {"suffix", "issuer", "previous", "certificates", "uploads"},
	audit.ActionHTTPSIngressTermsAccepted:  {"directories"},
	audit.ActionHTTPSIngressResumed:        {"reason"},
}

func TestEveryPhase20ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase20DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
		for _, k := range keys {
			for _, word := range []string{"password", "token", "secret", "key", "cookie", "session", "csrf"} {
				if strings.Contains(k, word) {
					t.Errorf("%s: detail key %q contains the secret word %q", action, k, word)
				}
			}
		}
	}
	if len(phase20DetailKeys) != 10 {
		t.Fatalf("phase20DetailKeys pins %d actions, want the 8 ingress and 2 https ingress actions", len(phase20DetailKeys))
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase20DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"ingress.cert_renewed":          audit.ActionIngressCertRenewed,
		"ingress.cert_requested":        audit.ActionIngressCertRequested,
		"ingress.cert_retried":          audit.ActionIngressCertRetried,
		"ingress.cert_uploaded":         audit.ActionIngressCertUploaded,
		"ingress.cert_switched_to_acme": audit.ActionIngressCertSwitchedToACME,
		"ingress.cert_deleted":          audit.ActionIngressCertDeleted,
		"ingress.cert_moved":            audit.ActionIngressCertMoved,
		"ingress.domain_issuer_changed": audit.ActionIngressDomainIssuerChanged,
		"https.ingress_terms_accepted":  audit.ActionHTTPSIngressTermsAccepted,
		"https.ingress_resumed":         audit.ActionHTTPSIngressResumed,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
		if strings.Count(constant, ".") != 1 {
			t.Errorf("%q must have exactly one dot so the audit page finds its label", constant)
		}
	}
	if audit.SystemIngress.ID != "system:ingress" || audit.SystemIngress.Type != audit.ActorSystem {
		t.Errorf("SystemIngress = %+v", audit.SystemIngress)
	}
}

func TestEveryPhase12ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase12DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if len(phase12DetailKeys) != 10 {
		t.Fatalf("phase12DetailKeys pins %d actions, want the 2 update check records, the 4 skip and ignore records, the 3 update records and the bulk summary", len(phase12DetailKeys))
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase12DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"updates.policy_changed":   audit.ActionUpdatesPolicyChanged,
		"updates.defaults_changed": audit.ActionUpdatesDefaultsChanged,
		"image.update_skipped":     audit.ActionImageUpdateSkipped,
		"image.update_unskipped":   audit.ActionImageUpdateUnskipped,
		"image.updates_ignored":    audit.ActionImageUpdatesIgnored,
		"image.updates_unignored":  audit.ActionImageUpdatesUnignored,
		"image.updated":            audit.ActionImageUpdated,
		"image.update_failed":      audit.ActionImageUpdateFailed,
		"image.update_rolled_back": audit.ActionImageUpdateRolledBack,
		"image.bulk_updated":       audit.ActionImageBulkUpdated,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
	}
}

// phase9DetailKeys maps every Phase 9 action to the detail keys the plans that record it must use, for the same
// reason as phase3DetailKeys. A credential row names what was stored and never the token or the private key, nor
// any part of it: the name, the layer (instance or environment), the type (https or ssh) and the username; an
// SSH credential also its fingerprint. An update adds the names of the fields that changed, the secret only as the
// word secret (plan 09-04, GIT-01). A repository row names the repository, its layer, the host of its address
// (never the whole address), the credential it uses by name and layer, and whether it has a custom CA; an update
// adds the changed fields and, when the address moved, the host it pointed at before. A test of a saved
// repository records its host, the credential used and the code of a failure. Trusting an SSH host key records
// the repository, its layer, its host and the key's fingerprint (public material, never the key itself); trusting
// a key again also records the fingerprint it replaced (plan 09-06, D-03). Creating a stack from a repository folder
// records the stack, the repository's name, the ref and the folder (plan 09-11, GIT-02). A sync that went into error
// records the stack's name, the reason code, the fixed sentence for it and the short SHA of the head last seen
// (plan 09-15, D-16). A change of a git stack's polling records the stack and the new and the previous values (plan
// 09-18, D-14). A webhook that accepted a delivery records the stack's name and the git host's flavour; one that
// rejected a request also the fixed reason, never the signature or any part of the address (plan 09-22, D-15). Pointing
// an inline or adopted stack at a repository records the stack, the repository's name, the ref, the folder and how many
// files were kept as overlay files and how many dropped, never a path or content (plan 09-30, D-24).
var phase9DetailKeys = map[string][]string{
	audit.ActionStackCreatedFromGit:  {"stack", "repository", "ref", "folder"},
	audit.ActionStackPointedAtGit:    {"stack", "repository", "ref", "folder", "kept", "dropped"},
	audit.ActionGitCredentialCreated: {"name", "layer", "type", "username", "fingerprint"},
	audit.ActionGitCredentialUpdated: {"name", "layer", "type", "username", "fingerprint", "changed"},
	audit.ActionGitCredentialDeleted: {"name", "layer", "type", "username", "fingerprint"},
	audit.ActionGitRepoCreated:       {"name", "layer", "host", "credential", "credential_layer", "custom_ca"},
	audit.ActionGitRepoUpdated:       {"name", "layer", "host", "credential", "credential_layer", "custom_ca", "changed", "host_from"},
	audit.ActionGitRepoDeleted:       {"name", "layer", "host", "credential", "credential_layer", "custom_ca"},
	audit.ActionGitRepoTested:        {"name", "layer", "host", "credential", "credential_layer", "code"},
	audit.ActionGitHostKeyTrusted:    {"name", "layer", "host", "fingerprint"},
	audit.ActionGitHostKeyRetrusted:  {"name", "layer", "host", "fingerprint", "fingerprint_from"},
	audit.ActionGitSyncFailed:        {"stack", "reason_code", "reason", "commit"},
	audit.ActionGitUpdatesChanged:    {"stack", "poll_enabled", "poll_minutes", "poll_enabled_from", "poll_minutes_from"},
	audit.ActionGitWebhookDelivered:  {"stack", "flavour"},
	audit.ActionGitWebhookRejected:   {"stack", "flavour", "reason"},
	audit.ActionGitWebhookCreated:    {"stack", "flavour", "placement"},
	audit.ActionGitWebhookRotated:    {"stack", "flavour", "placement"},
	audit.ActionGitWebhookRemoved:    {"stack", "flavour", "placement"},

	audit.ActionGitAutoDeployEnabled:  {"stack"},
	audit.ActionGitAutoDeployDisabled: {"stack"},
	audit.ActionGitAutoDeployed:       {"stack", "commit", "trigger", "owner"},
	audit.ActionGitAutoDeployPaused:   {"stack", "reason", "revision"},
	audit.ActionGitStackDetached:      {"stack", "revision", "commit"},
	audit.ActionGitPulled:             {"stack", "repository", "ref", "folder", "commit", "version"},
	audit.ActionGitSourceChanged: {"stack", "repository", "ref_kind", "ref", "folder", "commit", "version",
		"repository_from", "ref_kind_from", "ref_from", "folder_from"},
}

func TestEveryPhase9ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase9DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase9DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"stack.created_from_git": audit.ActionStackCreatedFromGit,
		"stack.pointed_at_git":   audit.ActionStackPointedAtGit,
		"git.credential_created": audit.ActionGitCredentialCreated,
		"git.credential_updated": audit.ActionGitCredentialUpdated,
		"git.credential_deleted": audit.ActionGitCredentialDeleted,
		"git.repo_created":       audit.ActionGitRepoCreated,
		"git.repo_updated":       audit.ActionGitRepoUpdated,
		"git.repo_deleted":       audit.ActionGitRepoDeleted,
		"git.repo_tested":        audit.ActionGitRepoTested,
		"git.host_key_trusted":   audit.ActionGitHostKeyTrusted,
		"git.host_key_retrusted": audit.ActionGitHostKeyRetrusted,
		"git.sync_failed":        audit.ActionGitSyncFailed,
		"git.updates_changed":    audit.ActionGitUpdatesChanged,
		"git.webhook_delivered":  audit.ActionGitWebhookDelivered,
		"git.webhook_rejected":   audit.ActionGitWebhookRejected,
		"git.webhook_created":    audit.ActionGitWebhookCreated,
		"git.webhook_rotated":    audit.ActionGitWebhookRotated,
		"git.webhook_removed":    audit.ActionGitWebhookRemoved,

		"git.autodeploy_enabled":  audit.ActionGitAutoDeployEnabled,
		"git.autodeploy_disabled": audit.ActionGitAutoDeployDisabled,
		"git.autodeployed":        audit.ActionGitAutoDeployed,
		"git.autodeploy_paused":   audit.ActionGitAutoDeployPaused,
		"git.stack_detached":      audit.ActionGitStackDetached,
		"git.pulled":              audit.ActionGitPulled,
		"git.source_changed":      audit.ActionGitSourceChanged,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
	}
}

func TestEveryPhase5ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase5DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase5DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"image.pulled":                audit.ActionImagePulled,
		"image.pull_cancelled":        audit.ActionImagePullCancelled,
		"image.removed":               audit.ActionImageRemoved,
		"image.untagged":              audit.ActionImageUntagged,
		"registry.credential_created": audit.ActionRegistryCredentialCreated,
		"registry.credential_updated": audit.ActionRegistryCredentialUpdated,
		"registry.credential_deleted": audit.ActionRegistryCredentialDeleted,
		"registry.credential_tested":  audit.ActionRegistryCredentialTested,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
	}
}

func TestEveryPhase4ActionIsDefinedAndItsDetailKeysAreRecordable(t *testing.T) {
	f := newFixture(t)
	for action, keys := range phase4DetailKeys {
		details := make(map[string]string, len(keys))
		for _, k := range keys {
			details[k] = "x"
		}
		e := ent(action)
		e.Details = details
		if err := f.w.Record(context.Background(), e); err != nil {
			if errors.Is(err, audit.ErrSecretField) {
				t.Errorf("%s: a documented detail key trips the secret-word filter: %v", action, err)
			} else {
				t.Errorf("%s: Record: %v", action, err)
			}
		}
	}
	if got := f.verify(t); got.Broken != nil || got.Entries != len(phase4DetailKeys) {
		t.Fatalf("verify = %+v", got)
	}
	for key, constant := range map[string]string{
		"container.started": audit.ActionContainerStarted, "container.stopped": audit.ActionContainerStopped,
		"container.restarted": audit.ActionContainerRestarted, "container.killed": audit.ActionContainerKilled,
		"container.paused": audit.ActionContainerPaused, "container.unpaused": audit.ActionContainerUnpaused,
		"container.removed": audit.ActionContainerRemoved,
		"network.created":   audit.ActionNetworkCreated, "network.removed": audit.ActionNetworkRemoved,
		"network.inspect_saved": audit.ActionNetworkInspectSaved,
		"network.kept":          audit.ActionNetworkKept, "network.unkept": audit.ActionNetworkUnkept,
		"network.connected": audit.ActionNetworkConnected, "network.disconnected": audit.ActionNetworkDisconnected,
		"volume.created": audit.ActionVolumeCreated, "volume.removed": audit.ActionVolumeRemoved,
		"logs.viewed": audit.ActionLogsViewed, "logs.downloaded": audit.ActionLogsDownloaded,
		"shell.opened": audit.ActionShellOpened, "shell.closed": audit.ActionShellClosed, "shell.ended": audit.ActionShellEnded,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
	}
}

func TestPhase3ActionKeysHaveTheirDocumentedValues(t *testing.T) {
	for key, constant := range map[string]string{
		"user.created": audit.ActionUserCreated, "user.invite_regenerated": audit.ActionUserInviteRegenerated,
		"user.password_reset_completed": audit.ActionUserPasswordResetCompleted, "session.revoked": audit.ActionSessionRevoked,
		"user.sessions_revoked": audit.ActionUserSessionsRevoked, "team.member_removed": audit.ActionTeamMemberRemoved,
		"access.revoked": audit.ActionAccessRevoked, "owner.transferred": audit.ActionOwnerTransferred,
		"automation.paused": audit.ActionAutomationPaused, "automation.resumed": audit.ActionAutomationResumed, "backup.scheduled_run": audit.ActionBackupScheduledRun,
		"backup.schedule_updated": audit.ActionBackupScheduleUpdated, "audit.reanchored": audit.ActionAuditReanchored,
		"key.rotated": audit.ActionKeyRotated,
	} {
		if key != constant {
			t.Errorf("constant = %q, want %q", constant, key)
		}
	}
}

// definedActions lists the value of every Action* string constant of audit.go.
func definedActions(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "audit.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, _ := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Action") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				v, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, v)
			}
		}
	}
	return out
}

// Every action the backend writes has a label on the audit page and a place in
// its Action filter. A key the page does not know still renders, as the raw key,
// but a delegated admin reading the log should never be handed one (UI-SPEC,
// Audit log changes). The page's list is a TypeScript file, so this reads it.
func TestEveryDefinedActionIsLabelledAndFilterableOnTheAuditPage(t *testing.T) {
	actions := definedActions(t)
	if len(actions) < 60 {
		t.Fatalf("found %d Action constants, expected the whole vocabulary: the parse is wrong", len(actions))
	}

	ts, err := os.ReadFile("../../web/src/features/audit/filters.ts")
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)KNOWN_ACTIONS: readonly string\[\] = \[(.*?)\];`).FindSubmatch(ts)
	if block == nil {
		t.Fatal("KNOWN_ACTIONS not found in filters.ts")
	}
	known := map[string]bool{}
	for _, m := range regexp.MustCompile(`"([a-z_.]+)"`).FindAllSubmatch(block[1], -1) {
		known[string(m[1])] = true
	}

	raw, err := os.ReadFile("../../web/src/i18n/en/audit.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Audit struct {
			Actions map[string]map[string]string `json:"actions"`
		} `json:"audit"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}

	for _, action := range actions {
		area, name, _ := strings.Cut(action, ".")
		if !known[action] {
			t.Errorf("%s is not in KNOWN_ACTIONS (web/src/features/audit/filters.ts)", action)
		}
		if doc.Audit.Actions[area][name] == "" {
			t.Errorf("%s has no label in web/src/i18n/en/audit.json", action)
		}
	}
}
