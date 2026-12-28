// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package selfupdatewire is the files through which two versions of TierPlan talk while one replaces the other, and
// the names an older version relies on besides them. The files lie in the folder Dir of the data directory. The old
// server writes the plan, the helper (a container from the old image) does the replacing and says how it went, and the
// new server says that it is up.
//
// Frozen (D-24, D-66): from v0.5.0 on a server is updated by a helper of the version before it, so both sides of every
// file are of different versions by design. Do not change field names, types or meanings, and do not remove or rename
// anything here. Only optional fields may be added. A reader ignores a field it does not know and refuses another v.
// Reasons are a closed list: a reader takes one it does not know as unknown, and it does the same with a step. The
// golden files in testdata pin the bytes (frozen_test.go); a test that needs a golden file to change is a test that
// found a break.
//
// No file holds the value of an environment variable, a password, a token or a key: the helper reads the old
// container's settings from the engine. A plan names a plain container by Server alone, and a swarm service, of a stack
// or made by hand, by the block Server.Service besides.
//
// The package is the standard library only, so that every part of TierPlan can use it.
package selfupdatewire

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Version is the v of every file.
const Version = 1

// The folder in the data directory and the files in it. The folder is 0700 and its files are 0600.
const (
	Dir = "selfupdate"

	PlanFile    = "plan.json"
	ClaimFile   = "claim.json"
	JournalFile = "journal.json"
	ReadyFile   = "ready.json"
	ResultFile  = "result.json"
	// FailedLogFile is plain text: the last lines of the version that failed.
	FailedLogFile = "failed.log"
	// RolledBackFile survives the next update.
	RolledBackFile = "rolled-back.json"
)

// What lies in the data directory besides the folder, which the helper of an older version also relies on: the lock
// that a server holds, the database and the folder of its snapshots.
const (
	LockFile     = ".tierplan.lock"
	DatabaseFile = "tierplan.db"
	BackupsDir   = "backups"
)

// How one version runs another: the program in the image, the hidden command that is the helper with the two variables
// it is given (a newer server starts a lost helper again from the old image, D-22), and the command whose exit code
// says whether the server answers.
const (
	Binary        = "/usr/local/bin/tierplan"
	HelperCommand = "update-helper"
	HealthCommand = "healthcheck"
	EnvDockerHost = "DOCKER_HOST"
	EnvDataDir    = "TIERPLAN_DATA_DIR"
)

// Party is who acted: the helper or a server.
type Party string

// The two parties.
const (
	PartyHelper Party = "helper"
	PartyServer Party = "server"
)

// Step is what the helper is about to do, written before it does it.
type Step string

// The steps forward, and after them the steps of the way back.
const (
	StepClaim      Step = "claim"
	StepRestartOff Step = "restart_off"
	StepStopped    Step = "stopped"
	StepRenamed    Step = "renamed"
	StepCreated    Step = "created"
	StepConnected  Step = "connected"
	StepCompared   Step = "compared"
	StepStarted    Step = "started"
	StepObserving  Step = "observing"
	StepUpdated    Step = "updated"

	StepLogsSaved  Step = "logs_saved"
	StepNewRemoved Step = "new_removed"
	StepDBRestored Step = "db_restored"
	StepOldRenamed Step = "old_renamed"
	StepOldPolicy  Step = "old_policy"
	StepOldStarted Step = "old_started"
	StepOldWatched Step = "old_watched"
)

// Outcome is how an update ended.
type Outcome string

// The outcomes.
const (
	OutcomeUpdated    Outcome = "updated"
	OutcomeRolledBack Outcome = "rolled_back"
	OutcomeFailed     Outcome = "failed"
)

// Reason is why an update did not end as updated. The list is closed.
type Reason string

// The reasons.
const (
	ReasonSnapshotFailed  Reason = "snapshot_failed"
	ReasonHelperUnclaimed Reason = "helper_unclaimed"
	ReasonServerStopped   Reason = "server_stopped"
	ReasonStopFailed      Reason = "stop_failed"
	ReasonCreateFailed    Reason = "create_failed"
	ReasonConnectFailed   Reason = "connect_failed"
	ReasonConfigDiffers   Reason = "config_differs"
	ReasonStartFailed     Reason = "start_failed"
	ReasonExited          Reason = "exited"
	ReasonRestarted       Reason = "restarted"
	ReasonUnhealthy       Reason = "unhealthy"
	ReasonReadyTimeout    Reason = "ready_timeout"
	ReasonRestoreFailed   Reason = "restore_failed"
	ReasonOldUnhealthy    Reason = "old_unhealthy"
	ReasonStateChanged    Reason = "state_changed"
)

// Release is one of the two versions of an update.
type Release struct {
	Version string `json:"version"`
	// Image is the reference the version's image has: of the new one the repository, tag and verified digest.
	Image   string `json:"image"`
	ImageID string `json:"imageId"`
	Digest  string `json:"digest"`
}

// RestartPolicy is a container's restart policy as the engine names it.
type RestartPolicy struct {
	Name              string `json:"name"`
	MaximumRetryCount int    `json:"maximumRetryCount"`
}

// Network is one network of the server's container, with the MAC address somebody chose for it, empty when the engine
// chose it. It is recorded before the stop, since a stopped container no longer shows it (D-60).
type Network struct {
	Name       string `json:"name"`
	MacAddress string `json:"macAddress"`
}

// Server is what the helper is told of the container it replaces. Everything else it reads from the engine.
type Server struct {
	ContainerID        string        `json:"containerId"`
	Name               string        `json:"name"`
	RestartPolicy      RestartPolicy `json:"restartPolicy"`
	StopTimeoutSeconds int           `json:"stopTimeoutSeconds"`
	// DataDir and SocketPath are the data directory and the Docker socket, as paths inside the container.
	DataDir    string    `json:"dataDir"`
	SocketPath string    `json:"socketPath"`
	Networks   []Network `json:"networks"`
	// Service is the swarm service whose task the server is, nil for a server that is not one.
	Service *Service `json:"service,omitempty"`
}

// Service is the swarm service that runs the server. The helper updates the service and not the container, and the way
// back writes the image and the update settings again (D-06, D-51). Of the service's spec nothing else is in the file,
// and no other value of it may be added.
type Service struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// NodeID is the swarm node the server ran on. The data is there.
	NodeID string `json:"nodeId"`
	// Image is the image of the spec, as it was written there, and Replicas the replica count of the spec.
	Image    string `json:"image"`
	Replicas uint64 `json:"replicas"`
	// UpdateSettings are those of the spec, nil for a spec that had none.
	UpdateSettings *UpdateSettings `json:"updateSettings,omitempty"`
	// Fingerprint is a digest of the names that the rest of the spec is made of, by which a change of the service by
	// someone else is told. It is made of no value. Empty when the server that wrote the plan made none.
	Fingerprint string `json:"fingerprint,omitempty"`
	// DataSource is the volume's name, or the path on the node, of what is mounted as the data directory.
	DataSource string `json:"dataSource"`
}

// UpdateSettings are the three update settings of a service that a self-update writes.
type UpdateSettings struct {
	Parallelism   uint64 `json:"parallelism"`
	FailureAction string `json:"failureAction"`
	Order         string `json:"order"`
}

// Actor is who started the update.
type Actor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Plan is plan.json: what is to be done. The old server writes it once.
type Plan struct {
	V         int       `json:"v"`
	UpdateID  string    `json:"updateId"`
	CreatedAt time.Time `json:"createdAt"`
	From      Release   `json:"from"`
	To        Release   `json:"to"`
	Server    Server    `json:"server"`
	// Snapshot is the file name, inside BackupsDir, of the database as it was before the update. A reader takes the
	// base name only.
	Snapshot      string `json:"snapshot"`
	DatabaseBytes int64  `json:"databaseBytes"`
	// ReadyLimitSeconds is how long the new server may take to say that it is ready, and SoakSeconds how long it must
	// then run without a fault.
	ReadyLimitSeconds int    `json:"readyLimitSeconds"`
	SoakSeconds       int    `json:"soakSeconds"`
	JobID             string `json:"jobId"`
	Actor             Actor  `json:"actor"`
}

// Claim is claim.json: who carries the update out. It is made so that it has one winner.
type Claim struct {
	V        int       `json:"v"`
	UpdateID string    `json:"updateId"`
	By       Party     `json:"by"`
	At       time.Time `json:"at"`
}

// Journal is journal.json: where the helper stands. Only the helper writes it.
type Journal struct {
	V              int    `json:"v"`
	UpdateID       string `json:"updateId"`
	Step           Step   `json:"step"`
	NewContainerID string `json:"newContainerId"`
	// StartedAt and RestartCount are the new container's start time and restart count when it was first seen running,
	// which the probation compares with.
	StartedAt    time.Time `json:"startedAt,omitzero"`
	RestartCount int       `json:"restartCount"`
	// BootID tells one boot of the host from another.
	BootID       string `json:"bootId"`
	ResumeStarts int    `json:"resumeStarts"`
	// RestoreState is how far the putting back of the snapshot has come.
	RestoreState string `json:"restoreState"`
	Reason       Reason `json:"reason"`
	ExitCode     *int   `json:"exitCode"`
	// BeatAt is the helper's last sign of life.
	BeatAt time.Time `json:"beatAt,omitzero"`
}

// Ready is ready.json: the server that is being observed says that it is up. An older helper reads what a newer
// server wrote.
type Ready struct {
	V           int       `json:"v"`
	UpdateID    string    `json:"updateId"`
	ContainerID string    `json:"containerId"`
	Version     string    `json:"version"`
	At          time.Time `json:"at"`
}

// Result is result.json: how the update ended. It stands on its own, so that telling the outcome never needs the plan.
type Result struct {
	V        int     `json:"v"`
	UpdateID string  `json:"updateId"`
	Outcome  Outcome `json:"outcome"`
	// By is who ended the update. A helper that wakes up late has to know that a server did (D-74).
	By     Party   `json:"by"`
	Step   Step    `json:"step"`
	Reason Reason  `json:"reason"`
	From   Release `json:"from"`
	To     Release `json:"to"`
	// NothingChanged says that the server, its container and its data are as before the update was started, and
	// DataRestored that the snapshot was put back. When neither is known to be so, both are false.
	NothingChanged bool      `json:"nothingChanged"`
	DataRestored   bool      `json:"dataRestored"`
	ExitCode       *int      `json:"exitCode"`
	JobID          string    `json:"jobId"`
	Actor          Actor     `json:"actor"`
	StartedAt      time.Time `json:"startedAt"`
	FinishedAt     time.Time `json:"finishedAt"`
	// DeliveredAt is when a server wrote the outcome into its database; zero until then.
	DeliveredAt time.Time `json:"deliveredAt,omitzero"`
	// Service says that the update was of a swarm service. Without it the outcome is that of a plain container.
	Service bool `json:"service,omitempty"`
	// Snapshot is the file name, inside BackupsDir, of the database as it was before the update. The helper names it
	// only when the outcome is failed, something was changed and the data was not put back. A reader takes the base name.
	Snapshot string `json:"snapshot,omitempty"`
	// SettingsNotRestored says that the update settings the way back wrote over could not be written again. It can turn
	// true after the result was first written, since they are written after it.
	SettingsNotRestored bool `json:"settingsNotRestored,omitempty"`
	// TaskError is what swarm said of the task that failed, at most 1 KiB of it, with what is secret blotted out.
	TaskError string `json:"taskError,omitempty"`
}

// RolledBackVersion is one version that was rolled back.
type RolledBackVersion struct {
	Version string    `json:"version"`
	Digest  string    `json:"digest"`
	At      time.Time `json:"at"`
	Reason  Reason    `json:"reason"`
}

// RolledBack is rolled-back.json: the versions that were rolled back. UpdateID is of the update that wrote it last.
type RolledBack struct {
	V        int                 `json:"v"`
	UpdateID string              `json:"updateId"`
	Versions []RolledBackVersion `json:"versions"`
}

// ErrVersion is a file whose v is not Version.
var ErrVersion = errors.New("the file is of a version that this TierPlan does not read")

// decode reads one file. The v is looked at first, so that a file of another version is told as that and not as the
// first field that does not fit.
func decode[T any](raw []byte) (T, error) {
	var out, none T
	var head struct {
		V int `json:"v"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return none, fmt.Errorf("read a self-update file: %w", err)
	}
	if head.V != Version {
		return none, fmt.Errorf("%w (v %d, want %d)", ErrVersion, head.V, Version)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return none, fmt.Errorf("read a self-update file: %w", err)
	}
	return out, nil
}

// DecodePlan reads plan.json.
func DecodePlan(raw []byte) (Plan, error) { return decode[Plan](raw) }

// DecodeClaim reads claim.json.
func DecodeClaim(raw []byte) (Claim, error) { return decode[Claim](raw) }

// DecodeJournal reads journal.json.
func DecodeJournal(raw []byte) (Journal, error) { return decode[Journal](raw) }

// DecodeReady reads ready.json.
func DecodeReady(raw []byte) (Ready, error) { return decode[Ready](raw) }

// DecodeResult reads result.json.
func DecodeResult(raw []byte) (Result, error) { return decode[Result](raw) }

// DecodeRolledBack reads rolled-back.json.
func DecodeRolledBack(raw []byte) (RolledBack, error) { return decode[RolledBack](raw) }
