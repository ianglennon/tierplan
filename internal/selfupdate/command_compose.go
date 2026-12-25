// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

// composeSteps replaces the server's service of a compose project.
func composeSteps(_ Install, m Manual, _ string) (Manual, error) {
	return m, nil
}
