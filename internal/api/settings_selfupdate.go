// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"path/filepath"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// problemSelfUpdateUnavailable is the 409 of a server that has nothing to read its own install with.
const problemSelfUpdateUnavailable = "self_update_unavailable"

// SelfInstallNodeBody is the swarm node the server runs on.
type SelfInstallNodeBody struct {
	Name string `json:"name" doc:"The node's host name"`
	Role string `json:"role" doc:"The node's role in the swarm: manager or worker, or unknown when the node is not an active member"`
}

// InstallReasonBody is one reason why the install cannot be updated in one click, as a code with the values its
// sentence needs. A value the code does not use is empty.
type InstallReasonBody struct {
	Code string `json:"code" doc:"unmanaged, swarm_worker, swarm_replicas, swarm_not_pinned, other_user, auto_remove, data_not_mounted, data_tmpfs, data_anonymous or data_not_local"`
	Node string `json:"node" doc:"The swarm node's host name, for swarm_worker and swarm_not_pinned"`
	Dir  string `json:"dir" doc:"The configured data directory, for auto_remove, data_not_mounted, data_tmpfs, data_anonymous and data_not_local"`
	Path string `json:"path" doc:"The Docker socket, for unmanaged when there is no socket"`
}

// InstallCapabilityBody is whether the install can be updated in one click, and why not.
type InstallCapabilityBody struct {
	Verdict string              `json:"verdict" doc:"yes, no, or unknown when no reason against it is known but not everything could be read"`
	Reasons []InstallReasonBody `json:"reasons" nullable:"false" doc:"Every reason that applies, in a fixed order; empty unless the verdict is no"`
	Partial bool                `json:"partial" doc:"True when something could not be read, so that there may be more reasons"`
}

// ManualStepBody is one manual step. A field the kind does not use is empty.
type ManualStepBody struct {
	Kind    string   `json:"kind" doc:"backup, pull, stop, restart_off, rename, run, connect, logs, edit_image, compose_pull, compose_up, stack_deploy, service_update, new_install, restore or image_ref"`
	Command string   `json:"command" doc:"What is copied: a command for a POSIX shell, already quoted, or a line for a file; empty for restore"`
	Network string   `json:"network" doc:"The network that a connect step connects"`
	Files   []string `json:"files" nullable:"false" doc:"The files an edit_image step was read from"`
}

// ManualBody is how to update this install by hand to the offered release. No step removes a container, and no field
// holds the value of an environment variable (D-12).
type ManualBody struct {
	Version        string           `json:"version" doc:"The release the steps move to, with its v"`
	Skipped        bool             `json:"skipped" doc:"True when an admin skipped this version"`
	Block          string           `json:"block" doc:"update; fresh_install when a new container would not have the data, so that no step touches the old one; or image_only"`
	Steps          []ManualStepBody `json:"steps" nullable:"false" doc:"The steps in the order in which they are run"`
	OldName        string           `json:"oldName" doc:"What the docker run steps rename the old container to"`
	RestartPolicy  string           `json:"restartPolicy" doc:"The restart policy the container has, as docker run takes it, no when it has none; of the docker run steps only"`
	ScaleDown      string           `json:"scaleDown" doc:"Stops the swarm service before a database snapshot is restored: a command for a POSIX shell, already quoted; empty outside swarm"`
	ScaleUp        string           `json:"scaleUp" doc:"Starts the swarm service again after that, as scaleDown"`
	MissingEnv     []string         `json:"missingEnv" nullable:"false" doc:"The names of the environment variables that the run step needs a value for"`
	MissingOptions []string         `json:"missingOptions" nullable:"false" doc:"Everything else that the run step does not write"`
	DataDir        string           `json:"dataDir" doc:"The configured data directory"`
	FileService    string           `json:"fileService" doc:"The service's name in the compose or stack file; empty when no step edits one"`
}

// SelfInstallBody is how this TierPlan was installed. A field that does not apply to the shape is empty. It has no
// field for the value of an environment variable of the server's container (D-12).
type SelfInstallBody struct {
	Shape      string                        `json:"shape" doc:"How TierPlan was installed: swarm_stack, swarm_service, compose, docker_run, unmanaged or unreadable"`
	Reason     string                        `json:"reason" doc:"Why the shape is unmanaged (not_in_container, no_socket or container_unknown) or unreadable (engine_unreachable, socket_refused or read_failed); empty for every other shape"`
	SocketPath string                        `json:"socketPath" doc:"The Docker socket the server is configured to read its own host through"`
	Stack      string                        `json:"stack" doc:"The swarm stack; empty outside a stack"`
	Project    string                        `json:"project" doc:"The compose project; empty outside compose"`
	Service    string                        `json:"service" doc:"The swarm or compose service; empty for a plain container"`
	Container  string                        `json:"container" doc:"The name of the server's container, without a leading slash"`
	Node       Nullable[SelfInstallNodeBody] `json:"node" doc:"The swarm node the server runs on; null outside a swarm"`
	ProjectDir string                        `json:"projectDir" doc:"The directory the compose project was started from, on the host it was started on; empty outside compose"`
	Image      string                        `json:"image" doc:"The image reference the container was started from, as it was asked for"`
	Capability InstallCapabilityBody         `json:"capability" doc:"Whether this install can be updated in one click; it is about the install, not about this moment"`
	Manual     Nullable[ManualBody]          `json:"manual" doc:"How to update this install by hand; null while there is no release to name"`
	NoCommand  string                        `json:"noCommand" doc:"Why manual is null: up_to_date, none_offered, check_off, not_release, other_source, never_checked, never_succeeded or release_unreadable; empty when manual is there"`
	// FileImage does not depend on the release on offer or on the release check (D-32).
	FileImage Nullable[FileImageBody] `json:"fileImage" doc:"What the compose or stack file named when it was last applied; TierPlan never opens the file. Null for an install that has no file, and while an update of TierPlan is unfinished"`
}

// SelfInstallOutput wraps SelfInstallBody for huma.
type SelfInstallOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         SelfInstallBody
}

// ReadinessTargetBody is the release the readiness checks are about.
type ReadinessTargetBody struct {
	Version string `json:"version" doc:"The release to move to, with its v"`
	Skipped bool   `json:"skipped" doc:"True when an admin skipped this version"`
	Image   string `json:"image" doc:"The reference of the release's server image, with its tag and verified digest; empty while the release is not verified"`
	// RolledBack is a warning and not a check: the same release can be started again.
	RolledBack Nullable[ReadinessRolledBackBody] `json:"rolledBack" doc:"That an update to this version was rolled back here before, when and why; null when none was, and when that cannot be read"`
}

// ReadinessRolledBackBody is that a version was rolled back.
type ReadinessRolledBackBody struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason" doc:"As reason of the last update, or unknown for one that this version does not know"`
}

// ReadinessBusyBody is how much of one kind of work is in progress. It has no field for the name of an environment, a
// stack or a person, and gets none: who may read this may not be allowed to see them (D-20).
type ReadinessBusyBody struct {
	Kind  string `json:"kind" doc:"job, operation_lock, restore, backup, acme_order or agent_update. One task can be counted as a job and as an operation_lock"`
	Count int    `json:"count" doc:"How many of the kind are in progress, at least 1; a pending restore is one"`
}

// ReadinessCheckBody is the outcome of one readiness check. A field that the reason does not use is empty or 0.
type ReadinessCheckBody struct {
	ID      string              `json:"id" doc:"socket, swarm, space, idle, verified or pulled; swarm is a check of a swarm service only, and not of one on a worker"`
	State   string              `json:"state" doc:"passed, failed, or unknown when the check could not be made, which is never passed"`
	Reason  string              `json:"reason" doc:"Why the check did not pass; empty when it passed. socket: socket_denied, changes_refused, socket_missing or engine_no_answer. swarm: no_quorum, node_not_ready, node_not_active, update_running, spec_not_running (the server's own task does not run what the service now names) or engine_no_answer. space: not_enough_space or unreadable. idle: busy or unreadable. verified: not_verified, no_release or release_unreadable. pulled: not_pulled, not_verified, no_release, release_unreadable, engine_no_answer or unreadable. pulled is unknown with not_verified when the release is not verified: it is not looked for, and there is no command"`
	Free    int64               `json:"free" doc:"Bytes that are free on the volume of the data directory, for not_enough_space"`
	Needed  int64               `json:"needed" doc:"Bytes that are needed there, three times the database with its write-ahead log, for not_enough_space"`
	Dir     string              `json:"dir" doc:"The data directory, for not_enough_space"`
	Path    string              `json:"path" doc:"Where the Docker socket was looked for, for socket_missing"`
	Node    string              `json:"node" doc:"The swarm node on which the image has to be pulled, for not_pulled in a swarm, or on which swarm would place no new task, for node_not_ready and node_not_active"`
	Service string              `json:"service" doc:"The swarm service, for update_running and spec_not_running"`
	Command string              `json:"command" doc:"The docker pull command of the verified release, for not_pulled"`
	Busy    []ReadinessBusyBody `json:"busy" nullable:"false" doc:"What is in progress, for busy; empty otherwise"`
}

// ReadinessBody is whether an update of this TierPlan could start at the moment it was read (SELF-02).
type ReadinessBody struct {
	Capability string                        `json:"capability" doc:"Whether this install can be updated in one click at all: yes, no or unknown. It is the verdict of GET /api/settings/install, read with the checks, so that the two cannot disagree"`
	Target     Nullable[ReadinessTargetBody] `json:"target" doc:"The release the checks are about; null when there is none to move to or it could not be read"`
	NoTarget   string                        `json:"noTarget" doc:"Why there is no release to move to: up_to_date, none_offered, check_off, not_release, other_source, never_checked or never_succeeded. Empty when there is one, and when it could not be read, which the verified check then says with release_unreadable"`
	Checks     []ReadinessCheckBody          `json:"checks" nullable:"false" doc:"Every check of the install, the passed ones too, in the order socket, swarm, space, idle, verified, pulled; swarm is there for a swarm service on a manager, and for one whose node could not be read"`
	// Confirmation ties a start to the release the person saw.
	Confirmation string `json:"confirmation" doc:"What POST /api/settings/self-update/start takes to start the update to target; it changes with the version and the digest. Empty when target is null or the release could not be read again"`
	// Shape and FileAfter are what the dialog words itself by, read with the confirmation so that the two belong together.
	Shape     string        `json:"shape" doc:"How TierPlan was installed, as shape of GET /api/settings/install: swarm_stack, swarm_service, compose, docker_run, unmanaged or unreadable"`
	FileAfter FileAfterBody `json:"fileAfter" doc:"What the compose or stack file will name once the server runs the version of target"`
}

// ReadinessOutput wraps ReadinessBody for huma.
type ReadinessOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         ReadinessBody
}

// SelfUpdateLastBody is how the last update of TierPlan itself ended, from its result. It has no text of a log.
type SelfUpdateLastBody struct {
	UpdateID       string    `json:"updateId" doc:"The update's ID"`
	Outcome        string    `json:"outcome" doc:"updated, rolled_back or failed"`
	NothingChanged bool      `json:"nothingChanged" doc:"True when the server, its container and its data are as before the update was started. False also when that is not known"`
	DataRestored   bool      `json:"dataRestored" doc:"True when the database from just before the update was put back. False also when that is not known"`
	Reason         string    `json:"reason" doc:"Why the outcome is not updated; empty for updated. snapshot_failed, helper_unclaimed, server_stopped, stop_failed, create_failed, connect_failed, config_differs, start_failed, exited, restarted, unhealthy, ready_timeout, restore_failed, old_unhealthy, state_changed, or unknown for one that this version does not know"`
	From           string    `json:"from" doc:"The version before the update, with its v"`
	To             string    `json:"to" doc:"The version the update was to, with its v"`
	StartedBy      *string   `json:"startedBy" nullable:"true" doc:"The user name of who started the update; null when the files of the update do not name one"`
	StartedAt      time.Time `json:"startedAt"`
	FinishedAt     time.Time `json:"finishedAt"`
	ExitCode       *int      `json:"exitCode" nullable:"true" doc:"The exit code of the version that failed; null when there is none"`
	HasLog         bool      `json:"hasLog" doc:"True when GET /api/settings/self-update/log has lines of the log of the version that failed or what swarm said of its task; false while another update runs"`
	Service        bool      `json:"service" doc:"True when the update was of a swarm service. False for a plain container, and when the files of the update do not say"`
	// Snapshot is what a person needs who has to put the data back by hand.
	Snapshot            string `json:"snapshot" doc:"The file name, in the backups folder of the data directory, of the database as it was before the update. Given only when the outcome is failed, something was changed and the database was not put back; empty otherwise"`
	SettingsNotRestored bool   `json:"settingsNotRestored" doc:"True when the service's update settings, which the rollback had written over, could not be written again. It can turn true after the outcome is first read. False otherwise"`
}

// SelfUpdateRunningBody is an update that has begun and has not ended.
type SelfUpdateRunningBody struct {
	UpdateID  string    `json:"updateId" doc:"The update's ID"`
	From      string    `json:"from" doc:"The version before the update, with its v"`
	To        string    `json:"to" doc:"The version the update is to, with its v"`
	StartedAt time.Time `json:"startedAt"`
	StartedBy *string   `json:"startedBy" nullable:"true" doc:"The user name of who started the update; null when the files of the update do not name one"`
}

// SelfUpdateDownloadBody is the download of the release on offer that runs or ran last.
type SelfUpdateDownloadBody struct {
	JobID   string `json:"jobId" doc:"The download's job; GET /api/jobs/{jobId} says how far it is and why it failed"`
	Version string `json:"version" doc:"The version that is downloaded, with its v"`
	State   string `json:"state" enum:"running,done,partial,failed,cancelled,interrupted" doc:"The job's state"`
}

// SelfUpdateProgressBody is that an update is on record, and how far it has come, in the few words that the button, the
// dialog and the waiting page go by. GET /api/settings/self-update/rollout has the rest.
type SelfUpdateProgressBody struct {
	State   string `json:"state" doc:"server (TierPlan's own update is under way), running, halted (stopped at a failure and waiting for an admin), done, ended (by an admin), failed (at the server step) or superseded (closed because TierPlan moved to another version). A reader must accept words it does not know"`
	HasRows bool   `json:"hasRows" doc:"True when the update has listed what it works on beside the server, so that there is something to follow"`
	To      string `json:"to" doc:"The version the update is to, with its v"`
}

// SelfUpdateBody is the state of updates of TierPlan itself.
type SelfUpdateBody struct {
	Button     string                          `json:"button" enum:"show,hidden" doc:"Whether there is a button that starts an update: show; hidden when the install cannot be updated, when that is not known, and while an update runs"`
	InProgress Nullable[SelfUpdateRunningBody] `json:"inProgress" doc:"The update that has begun and has not ended; null when none runs"`
	Last       Nullable[SelfUpdateLastBody]    `json:"last" doc:"How the last update ended; null when no update has ended on this server"`
	// Download is what a page that is loaded again finds the download by.
	Download Nullable[SelfUpdateDownloadBody] `json:"download" doc:"The download of the release on offer that runs or ran last; null when there is none, and while an update runs"`
	// Progress is left out, and not null, for whoever may not start an update: that there is one is not told to them.
	Progress *SelfUpdateProgressBody `json:"progress,omitempty" doc:"The update of what TierPlan runs that goes on, or else the latest one on record. Left out when none is on record or it cannot be read, and for everyone who does not hold self_update.manage, an instance admin's permission"`
}

// SelfUpdateOutput wraps SelfUpdateBody for huma.
type SelfUpdateOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         SelfUpdateBody
}

// reasonUnknown is what is told of a reason that this version does not know.
const reasonUnknown = "unknown"

// knownReason is r as the API tells it.
func knownReason(r selfupdatewire.Reason) string {
	switch r {
	case "", selfupdatewire.ReasonSnapshotFailed, selfupdatewire.ReasonHelperUnclaimed, selfupdatewire.ReasonServerStopped,
		selfupdatewire.ReasonStopFailed, selfupdatewire.ReasonCreateFailed, selfupdatewire.ReasonConnectFailed,
		selfupdatewire.ReasonConfigDiffers, selfupdatewire.ReasonStartFailed, selfupdatewire.ReasonExited,
		selfupdatewire.ReasonRestarted, selfupdatewire.ReasonUnhealthy, selfupdatewire.ReasonReadyTimeout,
		selfupdatewire.ReasonRestoreFailed, selfupdatewire.ReasonOldUnhealthy, selfupdatewire.ReasonStateChanged:
		return string(r)
	}
	return reasonUnknown
}

// The values of button.
const (
	buttonShow   = "show"
	buttonHidden = "hidden"
)

// selfUpdateProgress is the field progress for the caller of ctx: nil without a rollout on record, and nil for a caller
// who may not update TierPlan, who is told nothing of one (D-31). It reads the database alone. A rollout that cannot be read is logged and left out, as
// in the bell: the state of the server's own update stands without it.
func selfUpdateProgress(ctx context.Context, d SettingsDeps) (*SelfUpdateProgressBody, error) {
	if d.Access.Checker == nil {
		return nil, nil
	}
	may := d.Access.Checker.Check(ctx, httpx.PrincipalFrom(ctx), rbac.Requirement{Perm: rbac.PermSelfUpdateManage, Scope: rbac.ScopeGlobal}, "")
	if may.Err != nil || !may.Allowed {
		return nil, may.Err
	}
	v, err := rollout.NewStore(d.Store).Current(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.Log.Error("could not read the rollout, so the state of updates leaves it out", "error", err)
		}
		return nil, nil
	}
	if v == nil {
		return nil, nil
	}
	return &SelfUpdateProgressBody{State: string(v.Run.State), HasRows: v.Total > 0, To: v.Run.ToVersion}, nil
}

// selfUpdateState is what the state route tells: the update that runs, or else the button, and how the last one ended.
// A file that cannot be read is an error, so that it is never told as "no update".
func selfUpdateState(ctx context.Context, d SettingsDeps) (SelfUpdateBody, error) {
	b := SelfUpdateBody{Button: buttonHidden}
	running, err := runningUpdate(d)
	if err != nil {
		return b, err
	}
	if running != nil {
		// The engine is not asked: a page that waits for the update reads this again and again.
		b.InProgress = Some(*running)
	} else {
		b.Button = updateButton(ctx, d.SelfUpdate)
		b.Download = lastDownload(ctx, d)
	}
	res, there, err := d.UpdateFiles.ReadResult()
	if err != nil || !there {
		return b, err
	}
	// While the next update runs the log route gives nothing, so there is none to say of.
	hasLog := false
	if running == nil {
		log, err := failedLog(d, res)
		if err != nil {
			return b, err
		}
		hasLog = log.there()
	}
	// The bell says the same of the outcome, by the same rule.
	s := outcome.SummaryOf(res)
	b.Last = Some(SelfUpdateLastBody{
		UpdateID: s.UpdateID, Outcome: string(s.Outcome), NothingChanged: s.NothingChanged, DataRestored: s.DataRestored,
		Reason: knownReason(res.Reason), From: s.From, To: s.To, StartedBy: nameOrNull(s.StartedBy),
		StartedAt: res.StartedAt, FinishedAt: s.FinishedAt, ExitCode: res.ExitCode, HasLog: hasLog,
		Service: res.Service, Snapshot: snapshotToTell(res.Snapshot, s), SettingsNotRestored: res.SettingsNotRestored,
	})
	return b, nil
}

// snapshotToTell is the name of the snapshot a result names, where a person has a use for it: the update failed, and the
// database from before it was not put back. A name from the file is taken by its base, and one that is none is left out.
func snapshotToTell(name string, s outcome.Summary) string {
	if s.Outcome != selfupdatewire.OutcomeFailed || s.DataRestored || s.NothingChanged {
		return ""
	}
	switch base := filepath.Base(name); base {
	case ".", "..", string(filepath.Separator):
		return ""
	default:
		return base
	}
}

// lastDownload is the download of the release on offer. One that cannot be read is told as none, which costs nothing:
// a request for a download is given the one that runs.
func lastDownload(ctx context.Context, d SettingsDeps) Nullable[SelfUpdateDownloadBody] {
	var none Nullable[SelfUpdateDownloadBody]
	if d.UpdateDownloads == nil {
		return none
	}
	last, there, err := d.UpdateDownloads.LastDownload(ctx)
	if err != nil {
		d.Log.Warn("cannot tell whether the release on offer is being downloaded", "error", err)
		return none
	}
	if !there {
		return none
	}
	return Some(SelfUpdateDownloadBody{JobID: last.JobID, Version: last.Version, State: last.State})
}

// updateButton judges the install: there is a button where the capability's verdict is yes, whatever the shape (D-02).
func updateButton(ctx context.Context, s *selfupdate.Service) string {
	if s == nil || s.Install(ctx).Capability.Verdict != selfupdate.Yes {
		return buttonHidden
	}
	return buttonShow
}

// runningUpdate is the update that has begun and has not ended, or nil: the one this process started, which no file
// says until the server has closed, or else the one of the plan's file while there is no result of it.
func runningUpdate(d SettingsDeps) (*SelfUpdateRunningBody, error) {
	var plan selfupdatewire.Plan
	begun := false
	if d.UpdateDriver != nil {
		plan, begun = d.UpdateDriver.Pending()
	}
	if !begun {
		var there bool
		var err error
		if d.UpdateFiles == nil {
			return nil, nil
		}
		if plan, there, err = d.UpdateFiles.ReadPlan(); err != nil || !there {
			return nil, err
		}
		res, there, err := d.UpdateFiles.ReadResult()
		if err != nil || (there && res.UpdateID == plan.UpdateID) {
			return nil, err
		}
	}
	return &SelfUpdateRunningBody{
		UpdateID: plan.UpdateID, From: plan.From.Version, To: plan.To.Version,
		StartedAt: plan.CreatedAt, StartedBy: nameOrNull(plan.Actor.Name),
	}, nil
}

// nameOrNull is name, or null for a person that the files of an update do not name.
func nameOrNull(name string) *string {
	if name == "" {
		return nil
	}
	return &name
}

// describeTarget adds to the checked release what only the release itself and the files of earlier updates say: the
// image, the value a start is confirmed with, and that the version was rolled back before. It reads what is stored and
// asks nobody. A release that has changed since the checks, or cannot be read, gets none of it: the verified check says
// what is wrong with it, and a start needs the value.
func describeTarget(ctx context.Context, d SettingsDeps, b *ReadinessBody) {
	if b.Target.V == nil || d.Releases == nil {
		return
	}
	target, err := d.Releases.Target(ctx)
	if err != nil {
		d.Log.Warn("cannot read the release the readiness checks are about", "error", err)
		return
	}
	if target.Version != b.Target.V.Version {
		return
	}
	b.Target.V.Image, b.Confirmation = target.Image(), driver.Confirmation(target)
	if d.UpdateFiles == nil {
		return
	}
	list, _, err := d.UpdateFiles.ReadRolledBack()
	if err != nil {
		d.Log.Warn("cannot read which versions were rolled back", "error", err)
		return
	}
	for _, v := range list.Versions {
		if v.Version == target.Version {
			b.Target.V.RolledBack = Some(ReadinessRolledBackBody{At: v.At, Reason: knownReason(v.Reason)})
		}
	}
}

// RegisterSelfUpdateSettings registers GET /api/settings/install, how this TierPlan was installed (SELF-01),
// GET /api/settings/update-readiness, whether an update could start (SELF-02), and GET /api/settings/self-update, the
// button, the update that runs and how the last one ended (SELF-05, SELF-09). All need a global settings permission, which no token ever holds (D-28), and all
// read only, so they write no audit entry (D-27). With no self-update service or folder in the dependencies the routes
// are there all the same, so that the document is complete, and answer 409.
func RegisterSelfUpdateSettings(r *httpx.Router, d SettingsDeps) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	registerSelfUpdateNotice(r, d)
	registerSelfUpdateRollout(r, d)
	registerSelfUpdateRolloutPlan(r, d)
	registerSelfUpdateRolloutActions(r, d)
	unavailable := func() error {
		return httpx.Problem(http.StatusConflict, problemSelfUpdateUnavailable, "This server cannot read how it was installed.")
	}
	httpx.Register(r, huma.Operation{
		OperationID: "getInstall",
		Method:      http.MethodGet,
		Path:        "/api/settings/install",
		Summary:     "Get how this TierPlan was installed",
		Description: "The shape of the install, read from the server's own container through its own Docker socket at each request, with the names and the image reference of that container, " +
			"whether such an install can be updated in one click or every reason why not, and the steps to update it by hand to the offered release, or why there are none. " +
			"For a compose project and a swarm stack it also says, from labels alone, what image the file named when it was last applied, with the line and the commands that make it name the version that runs; nothing of that while an update is unfinished. " +
			"A read that fails is not an error: the shape is unreadable and reason says why. No value of an environment variable of the container is part of the answer. " +
			"409 " + problemSelfUpdateUnavailable + " when the server cannot read its own install. Needs settings.read; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*SelfInstallOutput, error) {
		if d.SelfUpdate == nil {
			return nil, unavailable()
		}
		in := d.SelfUpdate.Install(ctx)
		b := SelfInstallBody{
			Shape: string(in.Shape), Reason: string(in.Reason), SocketPath: in.SocketPath,
			Stack: in.Stack, Project: in.Project, Service: in.Service, Container: in.Container,
			ProjectDir: in.ProjectDir, Image: in.Image, NoCommand: string(in.NoCommand),
			Capability: InstallCapabilityBody{
				Verdict: string(in.Capability.Verdict), Reasons: []InstallReasonBody{}, Partial: in.Capability.Partial,
			},
		}
		for _, r := range in.Capability.Reasons {
			b.Capability.Reasons = append(b.Capability.Reasons, InstallReasonBody{Code: string(r.Code), Node: r.Node, Dir: r.Dir, Path: r.Path})
		}
		if in.Node != nil {
			b.Node = Some(SelfInstallNodeBody{Name: in.Node.Name, Role: in.Node.Role})
		}
		if in.Manual != nil {
			b.Manual = Some(manualBody(*in.Manual))
		}
		// An update is looked for after the labels are read, so that one that began meanwhile is seen.
		// What is read during an update is between two states: it is neither told nor kept for the bell.
		if in.FileImage == nil || !updateUnfinished(d) {
			d.FileFacts.Saw(in)
			b.FileImage = fileImageBody(in.FileImage)
		}
		return &SelfInstallOutput{CacheControl: "no-store", Body: b}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "getUpdateReadiness",
		Method:      http.MethodGet,
		Path:        "/api/settings/update-readiness",
		Summary:     "Get whether an update of TierPlan could start",
		Description: "The checks of this install, made at each request: the Docker socket takes the changes an update of its shape makes; for a swarm service on a manager, the swarm can carry the update out now; there is room for a snapshot of the database, no work is in progress that an update would interrupt, " +
			"a release is offered and verified, and its image is on the engine under the verified digest. Every check is listed with its state, with the release they are about and whether this install can be updated in one click at all. " +
			"A check that could not be made is unknown, not an error. Work in progress is told as kinds and counts, never with an environment, a stack or a person. " +
			"It also says how TierPlan was installed, and what a compose or stack file will name once the server runs the release. " +
			"With a release to move to the answer also holds its image, the confirmation value that starts the update to it, and whether an update to that version was rolled back here before. " +
			"An answer is true for the moment it was read only. The request changes nothing on a host. " +
			"409 " + problemSelfUpdateUnavailable + " when the server cannot read its own install. 503 updating while changes are held for an update. Needs settings.read; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*ReadinessOutput, error) {
		if d.SelfUpdate == nil {
			return nil, unavailable()
		}
		body := readinessBody(d.SelfUpdate.Preflight(ctx))
		describeTarget(ctx, d, &body)
		return &ReadinessOutput{CacheControl: "no-store", Body: body}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "getSelfUpdate",
		Method:      http.MethodGet,
		Path:        "/api/settings/self-update",
		Summary:     "Get the state of updates of TierPlan",
		Description: "Whether there is a button that starts a one-click update, the update that runs, how the last one ended: the versions, who started it and when, why it did not work and whether anything was changed or the data put back; and the download of the release on offer. " +
			"inProgress is null when no update runs, last when none has ended here, and download when the release on offer has not been downloaded and is not being downloaded. A server that holds every change for an update answers this too. " +
			"progress says whether an update of the proxies and agents is on record, how it stands, whether there is anything to follow and which version it is to. It is left out when there is none or it cannot be read, and for everyone who does not hold self_update.manage, an instance admin's permission. " +
			"The answer holds no line of a log. The request reads only. " +
			"409 " + problemSelfUpdateUnavailable + " when the server cannot read its own install. Needs settings.read; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*SelfUpdateOutput, error) {
		if d.UpdateFiles == nil {
			return nil, unavailable()
		}
		body, err := selfUpdateState(ctx, d)
		if err == nil {
			body.Progress, err = selfUpdateProgress(ctx, d)
		}
		if err != nil {
			d.Log.Error("settings request failed", "step", "read the state of updates", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		return &SelfUpdateOutput{CacheControl: "no-store", Body: body}, nil
	})
}

func readinessBody(p selfupdate.Preflight) ReadinessBody {
	b := ReadinessBody{
		Capability: string(p.Capability.Verdict), NoTarget: string(p.NoTarget),
		Shape: string(p.Shape), FileAfter: fileAfterBody(p.FileAfter),
	}
	if p.Target != nil {
		b.Target = Some(ReadinessTargetBody{Version: p.Target.Version, Skipped: p.Target.Skipped})
	}
	b.Checks = readinessChecks(p.Checks)
	return b
}

// readinessChecks is the checks as the API tells them, of the readiness answer and of a start that was refused.
func readinessChecks(checks []selfupdate.Check) []ReadinessCheckBody {
	out := []ReadinessCheckBody{}
	for _, c := range checks {
		check := ReadinessCheckBody{
			ID: string(c.ID), State: string(c.State), Reason: string(c.Reason),
			Free: int64(min(c.Free, math.MaxInt64)), Needed: int64(min(c.Needed, math.MaxInt64)), //nolint:gosec // bounded just before
			Dir: c.Dir, Path: c.Path, Node: c.Node, Service: c.Service, Command: c.Command, Busy: []ReadinessBusyBody{},
		}
		for _, busy := range c.Busy {
			check.Busy = append(check.Busy, ReadinessBusyBody{Kind: string(busy.Kind), Count: busy.Count})
		}
		out = append(out, check)
	}
	return out
}

func manualBody(m selfupdate.Manual) ManualBody {
	b := ManualBody{
		Version: m.Version, Skipped: m.Skipped, Block: string(m.Block), Steps: []ManualStepBody{},
		OldName: m.OldName, RestartPolicy: m.RestartPolicy, ScaleDown: m.ScaleDown, ScaleUp: m.ScaleUp, MissingEnv: m.MissingEnv, MissingOptions: m.MissingOptions,
		DataDir: m.DataDir, FileService: m.FileService,
	}
	for _, s := range m.Steps {
		b.Steps = append(b.Steps, ManualStepBody{Kind: string(s.Kind), Command: s.Command, Network: s.Network, Files: s.Files})
	}
	return b
}
