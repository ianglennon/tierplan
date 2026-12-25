// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import "github.com/ianglennon/tierplan/internal/dockerx"

// runStep is the docker run command that makes the server's container again from another image.
type runStep struct {
	Command                              string
	MissingEnv, MissingOptions, Networks []string
}

// runCommand writes the command.
func runCommand(_ []byte, _ dockerx.ImageConfig, _ dataMount, _ string) (runStep, error) {
	return runStep{}, nil
}

// hostOptions is the docker run option of the engine's host config fields.
var hostOptions = map[string]string{}
