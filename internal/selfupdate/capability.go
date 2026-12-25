// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

// Verdict says whether an install can be updated in one click.
type Verdict string

// The verdicts. Unknown means that no reason against it is known, but that not everything could be read.
const (
	Yes     Verdict = "yes"
	No      Verdict = "no"
	Unknown Verdict = "unknown"
)

// CapabilityCode names one reason why an install cannot be updated in one click.
type CapabilityCode string

// The codes, a closed list (D-07, D-08). The caller words them.
const (
	CodeUnmanaged      CapabilityCode = "unmanaged"
	CodeSwarmWorker    CapabilityCode = "swarm_worker"
	CodeSwarmReplicas  CapabilityCode = "swarm_replicas"
	CodeSwarmNotPinned CapabilityCode = "swarm_not_pinned"
	CodeAutoRemove     CapabilityCode = "auto_remove"
	CodeDataNotMounted CapabilityCode = "data_not_mounted"
	CodeDataTmpfs      CapabilityCode = "data_tmpfs"
	CodeDataAnonymous  CapabilityCode = "data_anonymous"
)

// CapabilityCodes are all the codes, in the order in which reasons are given.
var CapabilityCodes = []CapabilityCode{
	CodeUnmanaged, CodeSwarmWorker, CodeSwarmReplicas, CodeSwarmNotPinned, CodeAutoRemove,
	CodeDataNotMounted, CodeDataTmpfs, CodeDataAnonymous,
}

// CapabilityReason is one reason, with the values its sentence needs. A value the code does not use is empty.
type CapabilityReason struct {
	Code CapabilityCode
	// Node is the swarm node's name, Dir the configured data directory and Path the Docker socket.
	Node, Dir, Path string
}

// Capability says whether an install can be updated in one click, and why not.
type Capability struct {
	Verdict Verdict
	// Reasons is every reason that applies, never nil.
	Reasons []CapabilityReason
	// Partial is true when something could not be read, so that there may be more reasons.
	Partial bool
}
