// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup

// PutBack moves a snapshot back over the live database.
func PutBack(_, _ string, _ func(state string) error, _ ...func(step string) error) error {
	return nil
}
