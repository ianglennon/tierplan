// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// changeTries is how often a change that the engine refuses is tried.
const changeTries = 5

// standing is where an update stands for a helper that starts.
type standing struct {
	// next is the step to go on with.
	next selfupdatewire.Step
	// res is the result of this update, nil when there is none.
	res *selfupdatewire.Result
}

func (r *run) resume(context.Context) (standing, error) { return standing{}, nil }
