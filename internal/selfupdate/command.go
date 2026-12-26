// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"errors"
	"slices"
	"strings"
	"unicode"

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
	// ScaleDown and ScaleUp stop the service and start it again on the way back to the old version, on a manager: of a
	// swarm service only. They are no steps, because the database snapshot is restored between them.
	ScaleDown, ScaleUp string
	// MissingEnv and MissingOptions are the names of what the command of StepRun lacks (D-12).
	MissingEnv, MissingOptions []string
	// DataDir is the data directory, and FileService the service's name in the person's own compose or stack file.
	DataDir, FileService string
}

// manualFor writes the steps that move in to the image of target, which must have one. It chooses the block first and
// the steps second. The error says why an install that has steps of its own gets the image alone.
func manualFor(in Install, target release.Target, running string) (Manual, error) {
	image := target.Image()
	m := Manual{
		Version: target.Version, Skipped: target.Skipped, Block: BlockImageOnly,
		Steps: []Step{newStep(StepImageRef, image)}, MissingEnv: []string{}, MissingOptions: []string{},
	}
	// Before any shape is looked at, so that a shape that is added later cannot miss it.
	if losesData(in) {
		return freshInstall(in, m, image)
	}
	// A volume that could not be read can be a tmpfs, which is emptied when its last container stops, and on a swarm it
	// can be an anonymous one, which a new container does not get. So no shape gets a step that stops or recreates the
	// container.
	if unknownVolume(in) {
		return m, nil
	}
	switch in.Shape {
	case DockerRun:
		return dockerRunSteps(in, m, image, running)
	case Compose:
		return composeSteps(in, m, image)
	case SwarmStack:
		return stackSteps(in, m, image)
	case SwarmService:
		return serviceSteps(in, m, image)
	case Unmanaged, Unreadable:
		// No steps of their own are written for these.
	}
	return m, nil
}

// unknownVolume reports whether the data is on a volume that could not be read.
func unknownVolume(in Install) bool { return in.data.Kind == mountVolume && !in.data.AnonymousKnown }

// losesData reports whether a new container would not have the data of the server's one, by the reasons of its
// capability (D-37). An anonymous volume is lost on a swarm only: docker run can mount it by its name.
func losesData(in Install) bool {
	swarmShape := in.Shape == SwarmStack || in.Shape == SwarmService
	return slices.ContainsFunc(in.Capability.Reasons, func(r CapabilityReason) bool {
		if r.Code == CodeDataAnonymous {
			return swarmShape
		}
		return r.Code == CodeDataNotMounted || r.Code == CodeDataTmpfs || r.Code == CodeAutoRemove
	})
}

var errUnwritable = errors.New("a name of the install or the image cannot be written into a command")

// newStep is a step of one command, with no files.
func newStep(kind StepKind, command string) Step {
	return Step{Kind: kind, Command: command, Files: []string{}}
}

// standalone is a container's name as an argument that stands alone in a command.
func standalone(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	return positional(name)
}

// labelName is standalone for a name that a label or the container gives. No container, project, stack or service has
// a name with a control character, and quote would write a newline through.
func labelName(name string) (string, bool) {
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", false
	}
	return standalone(name)
}

// backupStep writes the backup of the container name, already quoted, to a file where the command is run. The
// passphrase is typed or read from a file in the container, and is never part of the command.
func backupStep(name string) Step {
	return newStep(StepBackup, "docker exec -i "+name+" tierplan backup --out - > tierplan-backup.tierplan")
}

// freshInstall saves the data and restores it into a new install: nothing here touches the server's container.
func freshInstall(in Install, m Manual, image string) (Manual, error) {
	name, ok := standalone(in.Container)
	if !ok {
		return m, errUnwritable
	}
	m.Block = BlockFreshInstall
	m.Steps = []Step{backupStep(name), newStep(StepNewInstall, image), newStep(StepRestore, "")}
	return m, nil
}

// dockerRunSteps replaces a container that docker run made. The old one is stopped, kept from starting again and
// renamed, never removed, so that each step can be undone (D-11, D-38). Its new name has the version it runs, so that
// a second update does not collide with it (D-53). The steps are written all or not at all.
func dockerRunSteps(in Install, m Manual, image, running string) (Manual, error) {
	oldName := in.Container + "-" + running
	name, nameOK := standalone(in.Container)
	old, oldOK := standalone(oldName)
	ref, refOK := positional(image)
	if !nameOK || !oldOK || !refOK {
		return m, errUnwritable
	}
	run, err := runCommand(in.raw, in.image, in.data, image)
	if err != nil {
		return m, err
	}
	// runCommand has refused a document without a host configuration.
	policy := restartValue(in.doc.HostConfig.RestartPolicy)

	steps := []Step{backupStep(name), newStep(StepPull, "docker pull "+ref), newStep(StepStop, "docker stop "+name)}
	if policy != noRestart {
		steps = append(steps, newStep(StepRestartOff, "docker update --restart="+noRestart+" "+name))
	}
	steps = append(steps, newStep(StepRename, "docker rename "+name+" "+old), newStep(StepRun, run.Command))
	for _, network := range run.Networks {
		// runCommand returns only networks that can be written this way.
		quoted, _ := positional(network)
		step := newStep(StepConnect, "docker network connect "+quoted+" "+name)
		step.Network = network
		steps = append(steps, step)
	}
	steps = append(steps, newStep(StepLogs, "docker logs --tail 100 "+name))

	m.Block, m.Steps = BlockUpdate, steps
	m.OldName, m.RestartPolicy = oldName, policy
	m.MissingEnv, m.MissingOptions = run.MissingEnv, run.MissingOptions
	return m, nil
}
