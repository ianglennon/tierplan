// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"strings"

	"github.com/ianglennon/tierplan/internal/selfupdate/routemount"
)

// stackFile stands for the path of the stack file, which no label says. Pasted as it is, the deploy finds no such file
// and changes nothing.
const stackFile = "STACK_FILE"

// stackSteps updates the server's service through the file of its stack: the person changes its image line there and
// deploys the stack again, on a manager (D-11). That the old task stops before the new one starts is set in that file,
// so the page asks for it. Nothing pulls on the manager: the node that runs the task pulls the pinned image by itself.
// The steps are written all or not at all.
func stackSteps(in Install, m Manual, image string) (Manual, error) {
	stack, stackOK := labelName(in.Stack)
	service, serviceOK := labelName(in.Service)
	if !stackOK || !serviceOK {
		return m, errUnwritable
	}
	m.Block, m.FileService = BlockUpdate, in.Service
	m.ScaleDown, m.ScaleUp = scaleCommands(service)
	m.FileService = fileService(in)
	m.Steps = []Step{
		taskBackupStep(in.Service),
		newStep(StepEditImage, "image: "+image),
		newStep(StepStackDeploy, "docker stack deploy -c "+stackFile+" "+stack),
		serviceLogsStep(service),
	}
	return m, nil
}

// fileService is the name of the server's service in the file of its stack or compose project. A stack's file names it
// without the stack's name, which docker stack deploy puts before it.
func fileService(in Install) string {
	if in.Shape == SwarmStack {
		if short, ok := strings.CutPrefix(in.Service, in.Stack+"_"); ok && short != "" {
			return short
		}
	}
	return in.Service
}

// serviceSteps updates a swarm service that was made by hand, on a manager (D-11). The old task stops before the new
// one starts, whatever the service is set to: with start-first two servers would run on one database (D-53). A mount of
// the host's route file, which newer kernels refuse, is taken off by the same command (package routemount). The steps
// are written all or not at all.
func serviceSteps(in Install, m Manual, image string) (Manual, error) {
	service, serviceOK := labelName(in.Service)
	ref, refOK := positional(image)
	if !serviceOK || !refOK {
		return m, errUnwritable
	}
	flags := "--update-order stop-first"
	// A service's container has the service's mounts as HostConfig.Mounts.
	for _, mounted := range in.doc.HostConfig.Mounts {
		if !routemount.Is(mounted.Type, mounted.Source) {
			continue
		}
		target, ok := positional(mounted.Target)
		if !ok {
			return m, errUnwritable
		}
		flags += " --mount-rm " + target
	}
	m.Block = BlockUpdate
	m.ScaleDown, m.ScaleUp = scaleCommands(service)
	m.Steps = []Step{
		taskBackupStep(in.Service),
		newStep(StepServiceUpdate, "docker service update "+flags+" --image "+ref+" "+service),
		serviceLogsStep(service),
	}
	return m, nil
}

// taskBackupStep is the backup of a swarm service, run on the node of TierPlan. A task's container gets a new name with
// every update, so the command asks for the one that is running. service is a name that labelName accepts.
func taskBackupStep(service string) Step {
	filter, _ := quote("label=" + labelSwarmServiceName + "=" + service)
	return backupStep(`"$(docker ps -q --filter ` + filter + ` --filter status=running)"`)
}

// scaleCommands stop the service, already quoted, and start it again. Swarm replaces a task that is stopped by hand.
func scaleCommands(service string) (down, up string) {
	return "docker service scale " + service + "=0", "docker service scale " + service + "=1"
}

// serviceLogsStep reads the logs of the service, already quoted, on a manager.
func serviceLogsStep(service string) Step {
	return newStep(StepLogs, "docker service logs --tail 100 "+service)
}
