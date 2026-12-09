// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"context"
	"encoding/json"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/jobs"
)

// The scan-before-switch gate (phase 35): a step between the image lookup and the first engine write that
// asks whether the images a deploy is about to switch to carry findings. The gate itself is implemented in
// internal/vulnscan; this file holds the seam the deploy and the image updates call it through, the words the
// step ends with, and the cleanup of the images a gate pulled for a deploy that then did not switch.

// ItemScan is the step of a deploy job that checks the incoming images for vulnerabilities, after the lookup
// and before anything is written (D-09). idScan is the ID prefix of the sub-step of one image.
const (
	ItemScan = "scan"
	idScan   = "scan:"
)

// The reasons a scan step does no work. It then ends done, never skipped: a job settles as done only when every
// item is done, so a skipped step would make a deploy that otherwise succeeded end partial.
const (
	// SkipNoImageChanges: every image is kept or is the one the service runs now (D-20).
	SkipNoImageChanges = "no_image_changes"
	// SkipRollback: the deploy restores a revision that ran (D-21).
	SkipRollback = "rollback"
	// SkipSystem: the deploy is of TierPlan's own proxy stack.
	SkipSystem = "system"
	// SkipScanningOff: vulnerability scanning is off for the environment (D-02).
	SkipScanningOff = "scanning_off"
	// SkipAgentNeeded: the environment cannot scan without an agent (D-03).
	SkipAgentNeeded = "agent_needed"
	// SkipGateOff: no gate is wired, so nothing is checked.
	SkipGateOff = "gate_off"
)

// The outcomes a gate answers with.
const (
	GatePassed     = "passed"
	GateWarned     = "warned"
	GateOverridden = "overridden"
	GateRefused    = "refused"
	GateCancelled  = "cancelled"
)

// The codes a deploy ends the scan step with when the gate refuses it. Nothing returns them until the blocking
// plans land: the gate is advisory and never refuses (D-26).
const (
	CodeVulnBlocked    = "vuln_blocked"
	CodeVulnUnverified = "vuln_unverified"
)

// ScanGate is what a deploy or an image update asks whether the images it is about to switch to may go. It is
// declared here and implemented in internal/vulnscan, so neither stackops nor updates imports vulnscan. Like
// Deps.Ingress it is optional: nil means no gate, and the scan step ends skipped with SkipGateOff.
type ScanGate interface {
	// Policy says whether the environment is gated, and why not when it is not.
	Policy(ctx context.Context, envID string) GatePolicy
	// Judge scans the images of the request, pulling the ones a node lacks through req.Pull, and judges them. It
	// reports its progress on r and never writes to an engine other than through req.Pull.
	Judge(ctx context.Context, req GateRequest, r *jobs.Reporter) GateVerdict
}

// GatePolicy is what the environment's policy says about the gate.
type GatePolicy struct {
	// Gated says the environment is checked. When it is not, Skip is the SkipScanningOff or SkipAgentNeeded
	// code the step ends with.
	Gated bool
	Skip  string
	// Blocking says a verdict at or above BlockMin refuses the deploy; OverrideAllowed says a person with the
	// permission may deploy it anyway with a reason.
	Blocking, OverrideAllowed bool
	BlockMin                  float64
}

// GateImage is one image a deploy is about to switch a service to.
type GateImage struct {
	// Service is the swarm service name (the compose name on a standalone host) the image is for, and Ref the
	// reference the service is then created or updated with: the digest scanned is the digest deployed.
	Service, Ref string
	// Local says Ref is the ID of an image built on the manager and no registry has.
	Local bool
	// Constraints are the service's placement constraints, which say where the image will run.
	Constraints []string
	// Platforms are the platforms of the pin as os/arch[/variant], empty when they are not known.
	Platforms []string
	// Nodes are the IDs, as WriteOnNode takes them, of the nodes the deploy has already put the image on. It is
	// empty for a swarm deploy.
	Nodes []string
}

// GateRequest is what a gate is asked to judge.
type GateRequest struct {
	EnvID string
	// Subject and SubjectKind name what is being deployed: "stack" and the stack's name.
	Subject, SubjectKind string
	Images               []GateImage
	// Pull pulls ref on the node with the credential the deploy itself would use and answers whether it did:
	// false, with no error, when the image was already there. It is bounded only by the gate's context.
	Pull func(ctx context.Context, nodeID, ref string) (pulled bool, err error)
	// Override, when not nil, is the reason a person gave to deploy images the gate would refuse.
	Override *GateOverride
	// Automatic says the deploy was not started by a person (a webhook or a schedule), so it can carry no
	// override.
	Automatic bool
	Caller    Caller
}

// GateOverride is a person's reason to deploy what the gate would refuse, and the content keys it is about.
type GateOverride struct {
	Reason string
	Keys   []string
}

// PulledImage is an image the gate pulled on a node: the ledger of what a deploy that does not switch removes
// again.
type PulledImage struct {
	NodeID, Ref string
}

// GateVerdict is the gate's answer.
type GateVerdict struct {
	// Outcome is one of the Gate constants.
	Outcome string
	// Code is CodeVulnBlocked or CodeVulnUnverified for a refusal, Image the image it is about, and Message the
	// sentence that says so.
	Code, Image, Message string
	// Keys are the content keys a refusal is about, which an override must name.
	Keys []string
	// Blocking, OverrideAllowed and Automatic are echoed from the policy and the request for the console.
	Blocking, OverrideAllowed, Automatic bool
	// Pulled is what the gate pulled, for the cleanup when the deploy does not switch.
	Pulled []PulledImage
}

// FinishScanSkip ends the scan step because it has no work, with the reason in its result. It ends done and not
// skipped: see the Skip codes.
func FinishScanSkip(r *jobs.Reporter, code string) {
	r.Finish(ItemScan, jobs.ItemDone, "", "", map[string]string{"skip": code})
}

// ScanVerdictResult is the result map of a scan step that ended with the gate's answer.
func ScanVerdictResult(v GateVerdict) map[string]string {
	out := map[string]string{"outcome": v.Outcome}
	if v.Code != "" {
		out["code"] = v.Code
	}
	if v.Image != "" {
		out["image"] = v.Image
	}
	if len(v.Keys) > 0 {
		if raw, err := json.Marshal(v.Keys); err == nil {
			out["keys"] = string(raw)
		}
	}
	out["blocking"] = boolText(v.Blocking)
	out["overrideAllowed"] = boolText(v.OverrideAllowed)
	out["automatic"] = boolText(v.Automatic)
	return out
}

// FinishScanOutcome ends the scan step done with the gate's answer. A refused verdict ends the step failed
// through the caller's own failure path, with the same result map.
func FinishScanOutcome(r *jobs.Reporter, v GateVerdict) {
	r.Finish(ItemScan, jobs.ItemDone, "", "", ScanVerdictResult(v))
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// platformText is a swarm platform as os/arch, the form the gate is given.
func platformText(p swarm.Platform) string {
	switch {
	case p.OS == "":
		return p.Architecture
	case p.Architecture == "":
		return p.OS
	}
	return p.OS + "/" + p.Architecture
}
