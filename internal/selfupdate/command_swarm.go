// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

// stackSteps updates the server's service through the file of its stack.
func stackSteps(_ Install, m Manual, _ string) (Manual, error) {
	return m, nil
}

// serviceSteps updates a swarm service that was made by hand.
func serviceSteps(_ Install, m Manual, _ string) (Manual, error) {
	return m, nil
}
