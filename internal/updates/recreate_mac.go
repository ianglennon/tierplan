// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates

import "github.com/moby/moby/api/types/container"

// ChosenMACs are the MAC addresses of a container's networks that somebody chose, by network name.
func ChosenMACs(in container.InspectResponse) map[string]string {
	return nil
}

// WithMACs is a copy of in with these MAC addresses, by network name.
func WithMACs(in container.InspectResponse, macs map[string]string) container.InspectResponse {
	return in
}
