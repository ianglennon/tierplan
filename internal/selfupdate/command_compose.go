// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"slices"
	"strings"
	"unicode"
)

// labelComposeEnvFile is the label compose puts on a container with the files it was given with --env-file, as
// absolute paths, comma-separated. A .env file that compose found by itself is not in it.
const labelComposeEnvFile = "com.docker.compose.project.environment_file"

// composeGuard stands where the --env-file options go when the label does not say which they are (runGuard).
const composeGuard = `"${COMPLETE_THIS_COMMAND:?add the --env-file options you use for this project, then delete this line}"`

// composeSteps replaces the server's service of a compose project: the person changes its image line in their own file,
// and compose pulls and recreates that service and leaves the rest of the project alone (D-11). Without --no-deps
// compose would also start, and could recreate, what the service depends on. The steps are written all or not at all.
func composeSteps(in Install, m Manual, image string) (Manual, error) {
	name, nameOK := labelName(in.Container)
	project, projectOK := labelName(in.Project)
	service, serviceOK := labelName(in.Service)
	if !nameOK || !projectOK || !serviceOK {
		return m, errUnwritable
	}

	// -p is always there: without it compose takes the folder's name, and a project that was named otherwise would be
	// started a second time beside the first.
	before, after, files := []string{"-p " + project}, []string{}, []string{}
	// A comma can separate two files or be part of a path, so with one no path is named (D-43). The commands are then
	// the ones to run in the folder that holds the file, where compose finds an override file by itself as well.
	folder, folderOK := hostPath(in.ProjectDir)
	file, fileOK := hostPath(in.configFiles)
	if folderOK && fileOK && !strings.Contains(in.configFiles, ",") {
		before = append(before, "--project-directory "+folder)
		after, files = []string{"-f " + file}, []string{in.configFiles}
	}

	// Without its environment file compose puts empty strings in the place of the variables and recreates TierPlan
	// with them. So the file is written when the label is certain, and the commands that change something are stopped
	// when it is not.
	var reading, changing []string
	space := " "
	if label := in.doc.Config.Labels[labelComposeEnvFile]; label != "" {
		if envFile, ok := hostPath(label); ok && !strings.Contains(label, ",") {
			reading = []string{"--env-file " + envFile}
			changing = reading
		} else {
			// The guard is a line of its own, to be deleted, so the command has one option per line.
			changing, space = []string{composeGuard}, " \\\n  "
		}
	}
	compose := func(envFile []string, space, verb string) string {
		words := slices.Concat([]string{"docker compose"}, before, envFile, after, []string{verb + " " + service})
		return strings.Join(words, space)
	}

	edit := newStep(StepEditImage, "image: "+image)
	edit.Files = files
	m.Block, m.FileService = BlockUpdate, in.Service
	m.Steps = []Step{
		backupStep(name), edit,
		newStep(StepComposePull, compose(changing, space, "pull")),
		newStep(StepComposeUp, compose(changing, space, "up -d --no-deps")),
		newStep(StepLogs, compose(reading, " ", "logs --tail 100")),
	}
	return m, nil
}

// hostPath is a path of a label as an argument, when it leaves no doubt what is meant: an absolute path without a
// control character, which quote can write.
func hostPath(path string) (string, bool) {
	if !strings.HasPrefix(path, "/") || strings.ContainsFunc(path, unicode.IsControl) {
		return "", false
	}
	return quote(path)
}
