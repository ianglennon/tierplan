// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stacks

import (
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
)

// CodeHiddenValue is a compose file that holds Hidden where a value of a volume driver option belongs: a file copied
// from what a reader without secrets.reveal was shown.
const CodeHiddenValue = "hidden_value"

// hiddenOptionProblems reports each volume driver option that holds Hidden, as a blocking error at the option. A volume
// driver is given its options as they are written, so the deploy would create the volume with the sentinel for a
// password, or find a volume of that name with other options and make it again. The message names the option and the
// volume, never a value.
func hiddenOptionProblems(project *types.Project, idx *PositionIndex) Problems {
	var out Problems
	for _, key := range sortedKeys(project.Volumes) {
		options := project.Volumes[key].DriverOpts
		for _, name := range sortedKeys(options) {
			if !strings.Contains(options[name], Hidden) {
				continue
			}
			path := "volumes." + key + ".driver_opts." + name
			node, file := idx.locateAny(path, "volumes."+key)
			line, col, endLine, endCol := at(node)
			out = append(out, Problem{
				Severity: SeverityError, Code: CodeHiddenValue, File: file, Key: path,
				Line: line, Col: col, EndLine: endLine, EndCol: endCol,
				Message: "The driver option " + name + " of volume " + key + " holds " + Hidden +
					", which TierPlan shows in place of a value it withholds. Type the real value. If the volume exists already, " +
					"a user who may reveal secrets reads its options on the volume’s page.",
			})
		}
	}
	return out
}
