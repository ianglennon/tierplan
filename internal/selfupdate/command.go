// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"github.com/ianglennon/tierplan/internal/release"
)

// StepKind says what one manual step is for. The caller words it (D-08).
type StepKind string

// The kinds, a closed list. Each step has one command, except restore, which is done on the page of the new install.
const (
	// StepBackup writes a backup to a file beside the person who runs it.
	StepBackup StepKind = "backup"
	// The docker run steps, in the order in which they are run. restart_off keeps the old container, which stays as
	// the way back, from starting again on the same data (D-38).
	StepPull       StepKind = "pull"
	StepStop       StepKind = "stop"
	StepRestartOff StepKind = "restart_off"
	StepRename     StepKind = "rename"
	StepRun        StepKind = "run"
	StepConnect    StepKind = "connect"
	StepLogs       StepKind = "logs"
	// The steps of a compose project, a stack and a swarm service.
	StepEditImage     StepKind = "edit_image"
	StepComposePull   StepKind = "compose_pull"
	StepComposeUp     StepKind = "compose_up"
	StepStackDeploy   StepKind = "stack_deploy"
	StepServiceUpdate StepKind = "service_update"
	// The steps of an install whose data would not carry over.
	StepNewInstall StepKind = "new_install"
	StepRestore    StepKind = "restore"
	// StepImageRef is the image to move to, for an install that no steps are written for.
	StepImageRef StepKind = "image_ref"
)

// Step is one manual step.
type Step struct {
	Kind StepKind
	// Command is what is copied: a command for a POSIX shell, or a line for a file. It is empty for StepRestore.
	Command string
	// Network is the network a StepConnect connects.
	Network string
	// Files are the files a StepEditImage was read from, never nil.
	Files []string
}

// Block says which kind of steps an install gets.
type Block string

// The blocks.
const (
	// BlockUpdate replaces the server's container and keeps its data.
	BlockUpdate Block = "update"
	// BlockFreshInstall is for an install whose data a new container would not have: it saves the data and restores it
	// into a new install, and has no step that stops, renames, recreates or updates anything (D-37).
	BlockFreshInstall Block = "fresh_install"
	// BlockImageOnly names the image and nothing else.
	BlockImageOnly Block = "image_only"
)

// Manual is how to update this install by hand. No step removes a container. It has no field for the value of an
// environment variable, and gets none (D-12). A field that does not apply is empty, and no slice is nil.
type Manual struct {
	// Version is the release the steps move to, with its v, and Skipped says that an admin passed it over (D-10).
	Version string
	Skipped bool
	Block   Block
	Steps   []Step
	// OldName is what the old container is renamed to and RestartPolicy the policy it has, as docker takes it: both of
	// the docker run steps only.
	OldName, RestartPolicy string
	// MissingEnv and MissingOptions are the names of what the command of StepRun lacks (D-12).
	MissingEnv, MissingOptions []string
	// DataDir is the data directory, and FileService the service's name in the person's own compose or stack file.
	DataDir, FileService string
}

// manualFor writes the steps of an install.
func manualFor(Install, release.Target, string) (Manual, error) {
	return Manual{}, nil
}
