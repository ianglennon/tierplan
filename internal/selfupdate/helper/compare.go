// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import "github.com/moby/moby/api/types/container"

// Difference is one setting of the new container that is not as the old one's.
type Difference struct{ Field string }

type rule struct {
	why    string
	differ func()
}

var expected = map[string]rule{}

// Compare is not written yet.
func Compare(old, created container.InspectResponse, oldImage, newImage *container.Config, dataDir string) []Difference {
	return nil
}
