// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package driver

import (
	"context"
	"errors"
	"time"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Request is one start of an update. It names no version and no image: what runs is what is offered.
type Request struct {
	// Actor is the person who asked.
	Actor selfupdatewire.Actor
	// Confirmation is what Confirmation gave for the offer the person saw.
	Confirmation string
	// IP and UserAgent are the client's, for the audit row of the start.
	IP, UserAgent string
	// Own is how many requests that change something carry this start: 1 for a route, 0 for a call of its own.
	Own int
}

// Started is an update that has begun.
type Started struct {
	UpdateID, JobID string
	// GiveUpAfter is how long the page may wait for the update to end.
	GiveUpAfter time.Duration
}

// Start starts the update to what is offered.
func (d *Driver) Start(context.Context, Request) (Started, error) {
	return Started{}, errors.New("not yet")
}

// giveUpAfter is how long the page may wait for the update of plan to end.
func giveUpAfter(selfupdatewire.Plan, time.Duration) time.Duration { return 0 }
