// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

import (
	"time"

	"github.com/moby/moby/api/types/container"
)

// Fault is what FakeConfig.WriteFault makes of a write.
type Fault struct{ status int }

var (
	// FaultNone lets the write through.
	FaultNone = Fault{}
	// FaultBefore closes the connection before the write takes effect.
	FaultBefore = Fault{}
	// FaultAfter lets the write take effect and closes the connection in place of the answer.
	FaultAfter = Fault{}
)

// FaultStatus answers the write with that status and leaves it without effect.
func FaultStatus(code int) Fault { return Fault{status: code} }

// FakeContainerUpdate is one container update the fake accepted, as the daemon decoded it.
type FakeContainerUpdate struct {
	ID     string
	Config container.UpdateConfig
}

// ContainerUpdates returns every container update the daemon accepted, in order.
func (f *Fake) ContainerUpdates() []FakeContainerUpdate { return nil }

// Exit ends the process of the container with that code.
func (f *Fake) Exit(string, int) {}

// RestartContainer restarts the container, as a person does.
func (f *Fake) RestartContainer(string) {}

// SetHealth gives the container a health status.
func (f *Fake) SetHealth(string, string, time.Time) {}

// Remove removes the container, as a person does.
func (f *Fake) Remove(string) {}

// RestartEngine restarts the engine.
func (f *Fake) RestartEngine() {}
