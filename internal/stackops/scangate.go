// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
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

// The codes a deploy ends the scan step with when the gate refuses it. The gate returns them only for an environment
// that blocks (D-26): while blocking is off it is advisory and never refuses.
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
	// Code is CodeVulnBlocked or CodeVulnUnverified for a refusal, Image the image it is about, Service the service
	// (GateImage.Service) that image is for, and Message the sentence that says so.
	Code, Image, Service, Message string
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

// gatePull is the pull the gate is handed (GateRequest.Pull): it pulls an image the node lacks with the credential
// the deploy itself chooses for that image, through WriteOnNode, and answers true only when the image was absent on
// that node before. It is bounded by the gate's context alone. The registry header stays inside the shared pull
// helper: it is in no job item, output line, log line or GateRequest field (T-35-03).
func (d Deps) gatePull(envID string) func(ctx context.Context, nodeID, ref string) (bool, error) {
	return func(ctx context.Context, nodeID, ref string) (bool, error) {
		if ref == "" || imageIDRe.MatchString(ref) {
			return false, nil // a local image's ID is not a registry's
		}
		present := true
		if err := d.nodeReader(envID, nodeID)(ctx, func(c *dockerx.Client) error {
			_, _, err := c.ImageDetail(ctx, ref)
			switch {
			case err == nil:
			case dockerx.IsNotFound(err):
				present = false
			default:
				return err
			}
			return nil
		}); err != nil {
			return false, err
		}
		if present {
			return false, nil
		}
		target, err := d.pullTargetOf(ctx, envID, ref)
		if err != nil {
			// The error names the credential by ID and holds no value.
			d.log().Error("could not resolve the registry credential of an image the gate pulls", "environment", envID, "image", ref, "error", err)
			return false, err
		}
		if _, err := d.pullImage(ctx, envID, nodeID, target, nil); err != nil {
			return false, err
		}
		return true, nil
	}
}

// removeGatePulls removes the images the gate pulled for a deploy that stopped before it switched (GATE-06, D-18).
func (d Deps) removeGatePulls(ctx context.Context, envID string, pulled []PulledImage) (removed int, left []PulledImage) {
	return RemovePulled(ctx, d.Aggregator, envID, pulled, d.log())
}

// RemovePulled removes each image of the ledger on its node, without force, so an image a container uses is
// refused by the engine and stays. It only ever touches an entry of pulled, which are the images the gate reported
// absent before it pulled them, and it runs under a context that outlives a cancelled job so a cancelled deploy
// still cleans up. An image already gone counts as removed; a refusal or any other error leaves the entry in left
// and is logged, and changes nothing else.
func RemovePulled(ctx context.Context, agg *envs.Aggregator, envID string, pulled []PulledImage, log *slog.Logger) (removed int, left []PulledImage) {
	if len(pulled) == 0 {
		return 0, nil
	}
	if log == nil {
		log = slog.Default()
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	for _, p := range pulled {
		err := agg.WriteOnNode(rctx, envID, p.NodeID, func(c *dockerx.Client) error {
			det, _, e := c.ImageDetail(rctx, p.Ref)
			if e != nil {
				return e
			}
			// Only the name the pull added goes. An image that has other names was there before the pull (loaded,
			// built, or pulled under another tag): it keeps them and stays, with only the pulled name off it.
			mine := pulledName(p.Ref)
			for _, n := range slices.Concat(det.RepoTags, det.RepoDigests) {
				if !noName(n) && pulledName(n) != mine {
					return untagPulled(rctx, c, det.ID, mine)
				}
			}
			return c.ImageRemove(rctx, det.ID, []string{mine})
		})
		if err == nil || dockerx.IsNotFound(err) {
			removed++
			continue
		}
		left = append(left, p)
		log.Warn("could not remove an image the vulnerability check pulled", "environment", envID, "node", p.NodeID, "image", p.Ref, "error", err)
	}
	return removed, left
}

// untagPulled takes the one name the pull added off the image id and leaves the image and its other names, but refuses, as
// removing the image would, when a container uses the image: nothing is taken off an image that is in use.
func untagPulled(ctx context.Context, c *dockerx.Client, id, name string) error {
	users, err := c.ImageUsers(ctx, id)
	if err != nil {
		return err
	}
	if len(users) > 0 {
		return cerrdefs.ErrConflict.WithMessage("image is being used by container " + users[0])
	}
	_, err = c.ImageUntag(ctx, name)
	return err
}

// pulledName is the name a pull of ref puts on an image. A digest reference names the digest alone, repo@digest: the
// tag is only how it was written, and an engine drops it. A tag reference names repo:tag. A name that does not parse
// stands as it is.
func pulledName(ref string) string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ref
	}
	if c, ok := named.(reference.Canonical); ok {
		if d, err := reference.WithDigest(reference.TrimNamed(c), c.Digest()); err == nil {
			return d.String()
		}
		return ref
	}
	return reference.TagNameOnly(named).String()
}

// noName says an engine's word for "no name" ("<none>:<none>", "<none>@<none>") is not a name an image has.
func noName(n string) bool { return strings.HasPrefix(n, "<none>") }

// ScanPulledResult is how the cleanup item says what became of the images a gate pulled: how many were removed,
// and the ones that stayed, each as its image and the node's name (the node's ID when the name is unknown).
func ScanPulledResult(removed int, left []PulledImage, nodeName func(string) string) map[string]string {
	out := map[string]string{"scanPulledRemoved": strconv.Itoa(removed)}
	if len(left) == 0 {
		return out
	}
	type stayed struct {
		Image string `json:"image"`
		Node  string `json:"node"`
	}
	rows := make([]stayed, 0, len(left))
	for _, p := range left {
		node := p.NodeID
		if nodeName != nil {
			if name := nodeName(p.NodeID); name != "" {
				node = name
			}
		}
		rows = append(rows, stayed{Image: shownImage(p.Ref), Node: node})
	}
	if raw, err := json.Marshal(rows); err == nil {
		out["scanPulledLeft"] = string(raw)
	}
	return out
}

// nodeNamer maps a node ID, as WriteOnNode takes it, to the node's name, for the cleanup's words. A node it cannot
// name answers "".
func (d Deps) nodeNamer(ctx context.Context, envID string) func(string) string {
	if d.Aggregator == nil {
		return nil
	}
	targets, err := d.Aggregator.SwarmNodeTargets(context.WithoutCancel(ctx), envID)
	if err != nil {
		return nil
	}
	return NodeNameOf(targets)
}

// NodeNameOf maps a node ID as WriteOnNode takes it, which is what a PulledImage holds, to the node's name. targets are keyed
// by swarm node ID, as SwarmNodeTargets answers them, so the map is turned round; an ID it does not know has no name.
func NodeNameOf(targets map[string]envs.NodeRef) func(string) string {
	names := make(map[string]string, len(targets))
	for _, ref := range targets {
		names[ref.ID] = ref.Name
	}
	return func(id string) string { return names[id] }
}
