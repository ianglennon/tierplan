// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import "github.com/moby/moby/api/types/container"

// ownDataMount says whether the inspected container can be this process.
func ownDataMount(string, string, container.InspectResponse) (same bool, own, theirs string) {
	return true, "", ""
}
