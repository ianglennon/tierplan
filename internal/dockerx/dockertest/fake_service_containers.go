// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

// ServiceOutcome is how the task of an image behaves in a followed service.
type ServiceOutcome int

const (
	// TaskRuns is a task whose container starts and stays.
	TaskRuns ServiceOutcome = iota
	// TaskExits is a task whose process ends at once.
	TaskExits
	// TaskExitsWhenReady is a task whose process runs, and ends once swarm has had it running for a while.
	TaskExitsWhenReady
	// TaskRejected is a task the node refuses: it has an error and no container.
	TaskRejected
	// TaskPending is a task that no node takes: it has an error, no node and no container.
	TaskPending
)

// ServiceImage is how the tasks of one image behave.
type ServiceImage struct {
	Outcome ServiceOutcome
	// ExitCode is what a process that ends gives; 0 means 1.
	ExitCode int
	// Err is the text of a rejected or a pending task.
	Err string
}

// ServiceContainer is the container of one task of a followed service.
type ServiceContainer struct{ TaskID, ContainerID, Image string }

// ServiceContainers says how a followed service behaves.
type ServiceContainers struct {
	Images          map[string]ServiceImage
	GracefulRestart bool
	OnStart, OnStop func(ServiceContainer)
}

// RunServiceContainers turns the configured service into one that is followed.
func (f *Fake) RunServiceContainers(service string, options ServiceContainers) {}

// StepService lets one of the waits of swarm end.
func (f *Fake) StepService(service string) {}

// HoldServiceStops keeps the containers of the service that swarm would stop.
func (f *Fake) HoldServiceStops(service string) {}

// LetServiceStops lets the held stops happen.
func (f *Fake) LetServiceStops(service string) {}

// RegainQuorum gives the swarm its leader back.
func (f *Fake) RegainQuorum() {}
