// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/stacks/convert"
	"github.com/ianglennon/tierplan/internal/stacks/rebuild"
)

// The items of a swarm deploy job, in order.
const (
	ItemCheck    = "check"
	ItemLookup   = "lookup"
	ItemNetworks = "networks"
	ItemObjects  = "objects"
	ItemServices = "services"
	ItemCleanup  = "cleanup"
)

// DeployItems returns the items of a swarm deploy job in the order they run, for the caller that
// starts the job.
func DeployItems() []string {
	return []string{ItemCheck, ItemLookup, ItemScan, ItemNetworks, ItemObjects, ItemServices, ItemCleanup}
}

// The codes a swarm deploy ends a failed item with. Each has a sentence in codeMessages; the
// manager's own words are never put in a job.
const (
	CodeHostReadOnly      = "host_read_only"
	CodeAgentPolicyDenied = "agent_policy_denied"
	// CodeAgentHostPolicy is a refusal the agent words as host policy (host access the agent does not
	// allow). It is the API's wire code for the same refusal (services.go codeAgentHostPolicy), so the
	// stack screens and the services and volumes screens read it alike.
	CodeAgentHostPolicy    = "agent_host_policy"
	CodeNoManagerConnected = "no_manager_connected"
	CodeServiceRejected    = "service_rejected"
	CodeServiceChanged     = "service_changed"
	CodeServiceNameTaken   = "service_name_taken"
	CodeNetworkConflict    = "network_conflict"
	CodeNetworkFailed      = "network_failed"
	// CodeNetworkNotAllocated is a network the swarm accepted and never gave an address range (UAT G-10-8).
	CodeNetworkNotAllocated = "network_not_allocated"
	CodeExternalMissing     = "external_missing"
	CodeExternalNotSwarm    = "external_not_swarm"
	CodeObjectInvalid       = "object_invalid"
	CodeObjectFailed        = "object_failed"
	CodeObjectNameTaken     = "object_name_taken"
	CodeStackInvalid        = "stack_invalid"
	CodeNameClash           = "stack_name_clash"
	CodeRegistryUnresolved  = "registry_unresolved"
	CodeEngineError         = "engine_error"
	CodeCancelled           = "cancelled"
	CodeNotRun              = "not_run"
	CodeConvergeTimeout     = "converge_timeout"
	CodeTasksFailed         = "tasks_failed"
	CodeNetworkFull         = "network_full"
	CodeUpdateStopped       = "update_stopped"
	CodePolicyUnavailable   = "policy_unavailable"
)

var codeMessages = map[string]string{
	CodeHostReadOnly:        "This host is read-only, so TierPlan cannot change it.",
	CodeAgentPolicyDenied:   "The agent refused the request.",
	CodeAgentHostPolicy:     "The host's agent doesn't let TierPlan deploy with host access, such as a bind mount outside /srv, /mnt and /media. Its owner can allow it by setting TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES=true on the agent.",
	CodeNoManagerConnected:  "No manager of this swarm is connected to TierPlan.",
	CodeServiceRejected:     "The swarm rejected the service.",
	CodeServiceChanged:      "The service was changed by someone else while the deploy ran.",
	CodeServiceNameTaken:    "The swarm already has a service of that name.",
	CodeNetworkConflict:     "The swarm already has a network of that name that this stack does not own.",
	CodeNetworkFailed:       "The swarm could not create the network.",
	CodeNetworkNotAllocated: "The swarm didn't give a network of the stack an address range, so TierPlan removed it again. Its subnet probably overlaps another swarm network, or the swarm's address pools are full.",
	CodeExternalMissing:     "A network, secret or config the stack names as external does not exist.",
	CodeExternalNotSwarm:    "A network the stack names as external is not a swarm network.",
	CodeObjectInvalid:       "A secret or config of the stack has no usable content.",
	CodeObjectFailed:        "The swarm could not create a secret or config.",
	CodeObjectNameTaken:     "The swarm already has a secret or config of that name that this stack does not own.",
	CodeStackInvalid:        "The stack could not be converted for the swarm.",
	CodeNameClash:           "A stack of that name already exists on this environment that TierPlan does not manage.",
	CodeRegistryUnresolved:  "The registry credential for an image could not be read.",
	CodeImageUnresolved:     "An image could not be looked up to pin it to a digest.",
	CodeRegistryUnreachable: "A registry could not be reached to pin an image.",
	CodeEngineError:         "The engine could not complete the request.",
	CodeCancelled:           "The deploy was cancelled.",
	CodeNotRun:              "Not run because an earlier step failed.",
	CodeConvergeTimeout:     "The service didn't settle in time. Docker may still finish it.",
	CodeUpdateStopped:       "The swarm stopped the update of the service.",
	CodeTasksFailed:         "The service's tasks stopped and the swarm will not start them again.",
	CodeNetworkFull:         "A network of the service has no free addresses, so the swarm cannot start all of its tasks.",
	CodeNeedsAdmin:          "The stack uses host access that needs Admin.",
	CodePolicyUnavailable:   "The host-access policy could not be applied, so nothing was deployed.",
	CodeNoFreeSubnet:        "A network of the stack can't get a small subnet: no block of the size chosen for this environment is free. Free up space, or choose a smaller size in this environment's settings.",
	CodePinsInvalid:         "The images in the request don't match what the deploy would use. Review the stack again.",
	CodeIngressRefused:      "A hostname this stack asks for is taken or not allowed. Nothing was changed.",
	CodeVulnBlocked:         "An image has vulnerabilities at or above the blocking threshold, so nothing was changed.",
	CodeVulnUnverified:      "TierPlan couldn't check an image for vulnerabilities, so nothing was changed.",
}

// CodeMessage is the sentence for a deploy code, empty for a code it does not know. A pull failure code
// (pull_denied, image_not_found, rate_limited ...) has the sentence of Phase 5's pulls (PullMessages).
func CodeMessage(code string) string {
	if m, ok := codeMessages[code]; ok {
		return m
	}
	return PullMessages[code]
}

// SwarmDeployInput is a stack to deploy to a swarm: the environment, the stack, the loaded compose
// project with the files and variables its secrets and configs are read from, and who asks.
type SwarmDeployInput struct {
	EnvID string
	Stack Stack
	// Project is the stack's compose file as stacks.Deployable (the check pipeline) produced it,
	// with env_file resolved and build stripped. The deploy converts it twice:
	// once for the networks and the list of services, and again for the services after the
	// secrets and configs exist, so that they name the objects it created.
	Project *composetypes.Project
	// Files and Vars are the stack's working copy: where a secret or config reads its content.
	Files stacks.FileSet
	Vars  map[string]string
	// Copy is the working copy the project was loaded from. The host-access policy is judged on it
	// again, for Caller, before the deploy writes anything.
	Copy   stacks.WorkingCopy
	Caller Caller
	// Masker hides the stack's secret values in every text a remote system sent that the deploy puts
	// in its job: an item's Detail and the output log. The zero Masker hides nothing.
	Masker stacks.Masker
	// Pins is where the pins of the stack's last good revision are read from and where this
	// deploy's are stored, on the revision RevisionID. Nil means neither: the images are still
	// pinned, and a service the engine lacks is looked up again.
	Pins       PinStore
	RevisionID string
	// Update, when not nil, is an update of the images (D-16): the services in it, by compose
	// name or swarm name, are looked up again even though their text did not change, and every
	// other service keeps the digest it runs.
	Update map[string]bool
	// Reviewed, when not nil, are the images a review chose, by swarm service name: the deploy uses
	// exactly these digests, after checking each against what it would decide itself (ReviewedPins), and
	// asks no registry to choose or change a digest. The platforms of a looked-up image are the ones its review found,
	// asked of the registry again, once, only when the server no longer holds them (Deps.Platforms; an answer of none is
	// held too), and a registry that cannot answer then stops the deploy (accepted 2026-10-27). Nil means the deploy
	// looks the images up itself.
	Reviewed map[string]string
	// Rollback says the deploy restores a revision that ran: Reviewed are that revision's own pins, by
	// swarm service name, and are used as they are. They are not compared with what the swarm runs now
	// (the point is to move it back), and no registry is asked for anything (STK-07, T-07-93).
	Rollback bool
	// RestoredPlatforms, for a Rollback, is the revision's own record of the platforms its services ran with, by swarm
	// service name (Snapshot.Platforms). They are sent as they are and no registry is asked. A service the record
	// says nothing for keeps the platforms the swarm runs when it runs the same image (G-08-4, T-08-101).
	RestoredPlatforms map[string][]swarm.Platform
	// Subnets is where the subnets of the stack's last good revision are read from and where this deploy's are
	// stored, on the revision RevisionID (D-20). Nil means neither.
	Subnets SubnetStore
	// RestoredSubnets, for a Rollback, is the revision's own record of the subnets its networks were given
	// (Snapshot.Subnets): a network the rollback has to create again takes its recorded subnet while that is
	// still free, else the next free block.
	RestoredSubnets map[string]string
	// Ingress, when not nil, is how the deploy stores the stack's hostname claims (D-15): at the end of the check item,
	// before the engine is touched, and put back as the last good revision declared them when the deploy does not end
	// well (D-16). Nil writes and reverts nothing (D-17).
	Ingress *ClaimWrite
	// Automatic is set only by the server, for a deploy no person started (a poll or a webhook of a git stack). The gate
	// then never honours an override (D-19). A request cannot set it: it is not read from one.
	Automatic bool
	// VulnOverride is the reasoned override a person sent with the deploy, for the gate to judge again at the lock (D-14,
	// D-15). It is nil for an automatic deploy and for one that sent none, and is kept nowhere (RESEARCH Pitfall 6).
	VulnOverride *GateOverride
	// OnDone, when set, is called once with the result before the job's last item is finished,
	// so a job that reads as finished has already been recorded by the caller.
	OnDone func(DeployResult)
}

// DeployResult is what a deploy did, as far as it got. FailedService and Code are empty when it
// succeeded. A cancelled deploy has Code CodeCancelled.
type DeployResult struct {
	// Networks and Services count the networks and services created; Updated counts the
	// services that were updated in place.
	Networks, Services, Updated int
	// CreatedNetworks and CreatedObjects name what this deploy created: networks, and secrets and
	// configs by their hashed names. RemovedServices names the services the file no longer
	// declares that were removed, RemovedObjects the secrets and configs it replaced that were
	// removed, and LeftInPlace the replaced ones that could not be removed.
	CreatedNetworks, CreatedObjects, RemovedServices, RemovedObjects, LeftInPlace []string
	// Total is how many services the stack declares, Updated and Services how many of them the swarm
	// accepted before the deploy ended. A deploy that stopped reads "{Updated+Services} of {Total}".
	Total int
	// CleanedUp names the networks, secrets and configs this deploy created and removed again because
	// it stopped before any service used them. LeftInPlace, for a deploy that stopped, names those it
	// created that stay: a service uses them, or they could not be removed.
	CleanedUp []string
	// FailedService names the service, network, secret or config the failure is about.
	FailedService, Code string
	// Wrote says the deploy may have changed a service on the engine: a swarm service was created or updated, or a write of
	// one failed with an answer that may have been lost, or a standalone host's Compose up was handed to the host. A deploy that
	// failed before that, or whose write the engine refused, left every service as it was, so an automatic rollback of an image
	// update has nothing to put back (plan 12-23, D-12).
	Wrote bool
	// Pins are the images the services were deployed with, by swarm service name, and Problems
	// what the lookup found: a blocking problem for each image it could not pin, a warning for
	// each local image.
	Pins     map[string]Pin
	Problems stacks.Problems
	// ClaimsRevertFailed says the deploy failed and the hostname claims it had stored could not be put back, so they
	// are still held (WR-11). It is not a failure code: the deploy's own Code stands.
	ClaimsRevertFailed bool
	// RefusalMessage is the sentence of the vulnerability gate's refusal when the deploy ended at the scan step with
	// CodeVulnBlocked or CodeVulnUnverified, and empty otherwise.
	RefusalMessage string
}

// DeployFailure is how a deploy that ended failed: the service, network, secret or config the failure is about, its
// code, and for a refusal by the vulnerability gate the sentence that says what was found. A git stack's sync state
// words an automatic deploy's failure from it.
type DeployFailure struct {
	Service, Code, Message string
}

// PinStore keeps the digests a stack ran with. Repo is the one implementation.
type PinStore interface {
	// GoodPins is what the stack's newest good revision ran, by swarm service name.
	GoodPins(ctx context.Context, stackID string) (map[string]stacks.LivePin, error)
	// SetPins stores the pinned reference of each service on a revision.
	SetPins(ctx context.Context, snapshotID string, pins map[string]string) error
	// SetPlatforms stores on a revision the platforms each service was sent with, by swarm service name, so a roll
	// back can send them again without a registry (P7 D-14, T-07-93). A service sent none is left out.
	SetPlatforms(ctx context.Context, snapshotID string, platforms map[string][]swarm.Platform) error
}

var _ PinStore = Repo{}

// OK reports whether the deploy ended without a failure.
func (r DeployResult) OK() bool { return r.Code == "" }

// NeedsRestore reports whether the deploy failed after it changed a service and not because a person stopped it: the stack may
// be half on the new version, which an image update restores by itself (IMG-07, D-12). A cancelled deploy is the person's call, and
// one that failed before any write left the stack as it was.
func (r DeployResult) NeedsRestore() bool { return !r.OK() && r.Code != CodeCancelled && r.Wrote }

// DeploySwarm creates the stack's networks, secrets, configs and services on the swarm, once each
// and in order, reporting through r on the items of DeployItems. It reads what the stack already
// owns from a manager (one read), creates each missing network, creates the secrets and configs
// whose content is new, then creates or updates each service with the registry credential chosen
// for its image, and last removes the services the file no longer declares and the secrets and
// configs the deploy replaced. It stops at the first failure and ends the item that failed with a
// code; items after it end cancelled with CodeNotRun. Every write goes through
// Aggregator.WriteOnManager and is never retried (P2 D-42).
//
// An external network, secret or config must already exist and is never created, changed or
// removed. Nothing is removed before the last item, after every service was created or updated, so
// a deploy that stops earlier leaves the old services and objects where they are (D-07).
//
// A write that has begun is finished even if the job is cancelled: the cancel is looked for between
// writes, so a service is never left half written and no write is repeated. When the deploy stops,
// by a failure or a cancel, nothing is rolled back and nothing is retried; the networks, secrets and
// configs it created that no service uses are removed again (cleanupCreated).
//
// The last item is finished only after in.OnDone returns.
func (d Deps) DeploySwarm(ctx context.Context, in SwarmDeployInput, r *jobs.Reporter) (res DeployResult) {
	prog := newProgress(r, in.Masker)
	final := itemEnd{state: jobs.ItemDone}
	// detail is the engine's own words about the failure, set by the step that has them before it
	// fails; failWith puts them on the item that failed and in the output.
	var detail string
	// claims says whether this deploy stored the stack's claims (and what the stack held before), so a deploy that does not
	// end well puts them back.
	var claims claimWrite
	// gatePulled is what the vulnerability gate pulled on the nodes, so a deploy that stops before it switches removes
	// those images again (GATE-06).
	var gatePulled []PulledImage
	defer func() {
		// The claims go back first, with the operation lock still held: a hostname only the failed revision asked for
		// is free for the next deploy the moment the lock is let go (D-16, D-45).
		if claims.Written && !res.OK() {
			if err := d.revertClaims(ctx, in.EnvID, in.Stack.ID, in.Ingress.Actor, in.Ingress.CanView, claims.Prior); err != nil {
				noteClaimsRevertFailed(&res, prog, &final)
			}
		}
		// A deploy that stopped before it switched anything leaves no image the gate pulled for it. One it did not pull
		// before, or that a container uses, is never touched; a removal that fails is said on the cleanup item and
		// changes neither the code nor the state of the deploy (D-18). The cleanup item says what was removed
		// (scanPulledRemoved) and what stayed (scanPulledLeft).
		if len(gatePulled) > 0 && !res.OK() && !res.Wrote {
			removed, left := d.removeGatePulls(ctx, in.EnvID, gatePulled)
			if final.result == nil {
				final.result = map[string]string{}
			}
			maps.Copy(final.result, ScanPulledResult(removed, left, d.nodeNamer(ctx, in.EnvID)))
		}
		if in.OnDone != nil {
			in.OnDone(res)
		}
		r.Finish(ItemCleanup, final.state, final.code, final.message, final.result)
	}()
	// fail ends the item that failed with its code and the items after it as not run. The last
	// item is held in final, to be finished after OnDone.
	failWith := func(item, code, name, message string) DeployResult {
		if message == "" {
			message = CodeMessage(code)
		}
		res.Code, res.FailedService = code, name
		state := jobs.ItemFailed
		cancelled := code == CodeCancelled
		if cancelled {
			state = jobs.ItemCancelled
			detail = ""
		}
		// The network, secret, config or service the failure is about ends with its code and the
		// engine's words; with none of those to name, the words go on the step. The lookup names a
		// service it could not pin, which no step of the swarm has yet.
		matched := item != ItemCheck && item != ItemLookup && item != ItemScan && prog.failed(item, name, state, code, message, detail)
		if !matched && detail != "" {
			prog.detail(item, detail)
			prog.line("Failed: " + detail)
		}
		// Whatever follows was not run: skipped after a failure, cancelled after a cancel.
		later := itemEnd{state: jobs.ItemSkipped, code: CodeNotRun, message: CodeMessage(CodeNotRun)}
		if cancelled {
			later.state = jobs.ItemCancelled
		}
		for _, id := range DeployItems() {
			var end itemEnd
			switch {
			case id == item:
				end = itemEnd{state: state, code: code, message: message}
			case order(id) > order(item):
				end = later
			default:
				continue // finished before the failure
			}
			if id == ItemCleanup {
				final = end
			} else {
				r.Finish(id, end.state, end.code, end.message, nil)
			}
		}
		prog.rest(later.state, later.code, later.message)
		// What this deploy created and no service uses goes again; nothing else is touched, and no
		// service is put back (D-14).
		d.cleanupCreated(ctx, in.EnvID, in.Stack, &res, prog)
		return res
	}
	fail := func(item, code, name string) DeployResult { return failWith(item, code, name, "") }
	// failErr fails an item whose cause is an error from the engine, whose words the item keeps.
	failErr := func(item, code, name string, err error) DeployResult {
		detail = engineWords(err)
		return fail(item, code, name)
	}
	// failStep ends the item that failed with the code and name a step reported.
	failStep := func(item string, err error) DeployResult {
		code, name := stepOf(ctx, err)
		return failErr(item, code, name, err)
	}

	// 1. Check: resolve the secrets and configs, plan the conversion and read what the stack
	// owns, once, from a manager.
	r.Update(ItemCheck, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	objs, err := stacks.ResolveObjects(in.Project, in.Files, in.Vars)
	if err != nil {
		var oe *stacks.ObjectError
		name := ""
		if errors.As(err, &oe) {
			name = oe.Name
		}
		d.log().Warn("a stack's secret or config could not be resolved", "environment", in.EnvID, "stack", in.Stack.Name, "object", name, "error", err)
		return fail(ItemCheck, CodeObjectInvalid, name)
	}
	planned, err := convert.Convert(in.Project, convert.Options{StackName: in.Stack.Name, StackID: in.Stack.ID, Objects: plannedRefs(in.Stack.Name, objs)})
	if err != nil {
		d.log().Warn("a stack could not be converted for a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", convertLogText(err, in.Copy))
		return fail(ItemCheck, CodeStackInvalid, "")
	}
	res.Total = len(planned.Services)
	// The host-access policy is judged again here, for the person who asked, on the values this deploy
	// will send and before it writes anything: the request was judged some time ago, and a grant can
	// be gone since. A stack that cannot be judged is not an allowed one (T-07-86).
	pol, perr := d.Policy(ctx, in.Caller, in.EnvID, in.Copy, planned)
	switch {
	case perr != nil:
		if !errors.Is(perr, ErrNoPolicy) {
			d.log().Error("the host-access policy could not be applied to a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", perr)
		}
		return fail(ItemCheck, CodePolicyUnavailable, "")
	case pol.Refused:
		detail = policyWords(pol)
		return fail(ItemCheck, CodeNeedsAdmin, "")
	}
	extSecrets, extConfigs := hasExternalObject(objs, stacks.KindSecret), hasExternalObject(objs, stacks.KindConfig)
	owned, err := d.readLive(ctx, in.EnvID, in.Stack.Name, liveWant{allNetworks: hasExternal(planned), allSecrets: extSecrets, allConfigs: extConfigs})
	if err != nil {
		d.log().Warn("could not read a stack's objects before a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
		return failErr(ItemCheck, codeOf(ctx, err), "", err)
	}
	existingNets, allNets, existingSvcs, live := owned.Networks, owned.AllNetworks, owned.Services, owned.Objects
	if own := OwnershipOf(in.Stack); clash(own, existingNets, existingSvcs, live) {
		return fail(ItemCheck, CodeNameClash, "")
	}
	// The whole picture of what is about to happen goes into the job now: the networks and objects
	// that will be created and the services that will be deployed, all waiting, so the console
	// shows them before the first one starts.
	liveNets := existingNets
	if hasExternal(planned) {
		liveNets = allNets
	}
	// Small stack subnets (D-20): the networks this deploy is about to create get a block of the size the
	// environment chose, decided under the allocation lock, which is held until they exist. Off, or with
	// nothing new to create, this changes nothing.
	recorded := in.RestoredSubnets
	if !in.Rollback && in.Subnets != nil {
		var serr error
		if recorded, serr = in.Subnets.GoodSubnets(ctx, in.Stack.ID); serr != nil {
			d.log().Warn("could not read the subnets of a stack's last good revision", "environment", in.EnvID, "stack", in.Stack.Name, "error", serr)
		}
	}
	subnets, serr := d.planSmallSubnets(ctx, in.EnvID, planned.Networks, liveNets, recorded, true)
	defer subnets.Release()
	if serr != nil {
		d.log().Warn("could not plan the subnets of a stack's new networks", "environment", in.EnvID, "stack", in.Stack.Name, "error", serr)
		code := CodeEngineError
		if errors.Is(serr, envs.ErrNoManager) {
			code = CodeNoManagerConnected
		}
		return failErr(ItemCheck, code, "", serr)
	}
	if len(subnets.Missing) > 0 {
		return failWith(ItemCheck, CodeNoFreeSubnet, subnets.Missing[0], subnets.Message(subnets.Missing[0]))
	}
	if len(subnets.ByKey) > 0 {
		if planned, err = convert.Convert(in.Project, convert.Options{StackName: in.Stack.Name, StackID: in.Stack.ID, Objects: plannedRefs(in.Stack.Name, objs), Subnets: subnets.ByKey}); err != nil {
			d.log().Warn("a stack could not be converted for a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", convertLogText(err, in.Copy))
			return fail(ItemCheck, CodeStackInvalid, "")
		}
	}
	for _, n := range planned.Networks {
		if _, found := findNetwork(liveNets, n.Name); !n.External && !found {
			prog.addNetwork(n.Name)
		}
	}
	for _, o := range objs {
		if o.External {
			continue
		}
		if full, _ := stacks.ObjectName(in.Stack.Name, o.Name, o.Content); !hasObject(live, o.Kind, full) {
			prog.addObject(o.Kind, o.Name, full)
		}
	}
	for _, sp := range planned.Services {
		prog.addService(sp)
	}
	// The claims are stored last of all, under the lock and after every check passed, so a refusal leaves the engine
	// and everything else as it was (D-15).
	if ctx.Err() != nil {
		return fail(ItemCheck, CodeCancelled, "")
	}
	written, cerr := d.writeClaims(ctx, in.EnvID, in.Stack.ID, in.Ingress)
	switch {
	case cerr != nil:
		d.log().Error("a stack's hostname claims could not be stored before a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", cerr)
		return failWith(ItemCheck, CodePolicyUnavailable, "", "The hostnames of the stack could not be checked, so nothing was deployed.")
	case written.Refused:
		return failWith(ItemCheck, CodeIngressRefused, "", in.Masker.Mask(CodeMessage(CodeIngressRefused)+" "+written.Reason))
	}
	claims = written
	r.Finish(ItemCheck, jobs.ItemDone, "", "", nil)

	// 2. Look up images: decide which image each service is sent with. A service that runs the
	// text it is deployed with keeps the digest it runs and needs no registry; a new service or
	// a changed text is looked up through a manager and deployed as tag@sha256 (D-15).
	r.Update(ItemLookup, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	byName := make(map[string]dockerx.ServiceDetail, len(existingSvcs))
	for _, s := range existingSvcs {
		byName[s.Name] = s
	}
	// A service the swarm lost keeps what the stack's last good revision ran for the same text
	// (A7); a stack with no stored pins simply has none to fall back to.
	var stored map[string]stacks.LivePin
	if in.Pins != nil {
		var err error
		if stored, err = in.Pins.GoodPins(ctx, in.Stack.ID); err != nil {
			d.log().Warn("could not read the pins of a stack's last good revision", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
		}
	}
	var pinned PinOutcome
	if in.Rollback {
		pins, err := RestoredPins(planned.Services, in.Reviewed)
		var invalid *PinsInvalidError
		if errors.As(err, &invalid) {
			return fail(ItemLookup, CodePinsInvalid, invalid.Service)
		}
		// A rollback sends its revision's own record; a pin that record says nothing for takes the last good revision's
		// record for its digest, else the running service's (G-08-4).
		pinned = PinOutcome{Pins: withStoredPlatforms(pins, in.RestoredPlatforms)}
		storedPlatforms(pinned.Pins, stored)
		carryPlatforms(pinned.Pins, byName)
	} else if in.Reviewed != nil {
		pins, err := d.ReviewedPins(ctx, in.EnvID, planned.Services, byName, stored, in.Update, in.Reviewed)
		var invalid *PinsInvalidError
		switch {
		case errors.As(err, &invalid):
			return fail(ItemLookup, CodePinsInvalid, invalid.Service)
		case err != nil:
			return fail(ItemLookup, codeOf(ctx, err), "")
		}
		// The review's order: a digest the stack's last good revision recorded platforms for is sent those; a digest the
		// swarm already runs has its platforms there; only the rest are read from the memo or the registry.
		pinPlatforms(pins, stored, byName)
		if code, name, msg := d.reviewedPlatforms(ctx, in.EnvID, swarmItems(planned.Services), pins, d.clusterReader(in.EnvID)); code != "" {
			return failWith(ItemLookup, code, name, msg)
		}
		pinned = PinOutcome{Pins: pins}
	} else {
		pinned = d.ResolvePins(ctx, in.EnvID, planned.Services, byName, stored, in.Update)
		// A service keeps the platforms of the image it runs; they belong to the image, so a pin that names another one
		// borrows none (G-08-4, T-08-97). What the last good revision recorded for the digest comes first (T-08-111),
		// as in the review.
		pinPlatforms(pinned.Pins, stored, byName)
	}
	res.Pins, res.Problems = pinned.Pins, placeProblems(in.Files, pinned.Problems)
	if pinned.Blocked() {
		msg := ""
		if isImageFailure(pinned.Code) {
			// The sentence names the registry and the service; it holds nothing the registry said.
			if first, ok := firstError(pinned.Problems); ok {
				msg = first.Message
			}
		}
		return failWith(ItemLookup, pinned.Code, pinned.FailedService, msg)
	}
	if in.Pins != nil && in.RevisionID != "" {
		if err := in.Pins.SetPins(ctx, in.RevisionID, pinned.Refs()); err != nil {
			d.log().Error("could not store the pins of a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
		}
		if err := in.Pins.SetPlatforms(ctx, in.RevisionID, pinned.Platforms()); err != nil {
			d.log().Error("could not store the platforms of a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
		}
	}
	r.Finish(ItemLookup, jobs.ItemDone, "", "", map[string]string{"images": strconv.Itoa(len(pinned.Pins))})

	// 2b. Scan: ask the vulnerability gate about the images whose digest changes, before anything is written. A refusal
	// ends the deploy here through the ordinary failure path, so no network, secret, config or service is written (D-17);
	// a cancel at the gate takes the ordinary cancel path.
	var scanCancelled bool
	var scanRefused *GateVerdict
	gatePulled, scanRefused, scanCancelled = d.swarmScanStep(ctx, in, r, pinned, planned, byName)
	if scanCancelled {
		return fail(ItemScan, CodeCancelled, "")
	}
	if scanRefused != nil {
		res.RefusalMessage = scanRefused.Message
		return failWith(ItemScan, scanRefused.Code, scanRefused.Service, scanRefused.Message)
	}

	// 3. Networks: create each one the stack uses that does not exist yet, and check that the
	// external ones are there.
	r.Update(ItemNetworks, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	if d.subnetPlanHook != nil {
		d.subnetPlanHook()
	}
	createdNets, err := d.ensureNetworks(ctx, in.EnvID, in.Stack, planned.Networks, liveNets, prog, &subnets)
	res.Networks, res.CreatedNetworks = len(createdNets), createdNets
	// The networks exist now (or the deploy stops): the block is no longer only a plan.
	subnets.Release()
	if err != nil {
		return failStep(ItemNetworks, err)
	}
	if in.Subnets != nil && in.RevisionID != "" {
		if rec := subnetsToRecord(recorded, liveNets, subnets.ByName); len(rec) > 0 {
			if err := in.Subnets.SetSubnets(ctx, in.RevisionID, rec); err != nil {
				d.log().Error("could not store the subnets of a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
			}
		}
	}
	r.Finish(ItemNetworks, jobs.ItemDone, "", "", nil)

	// 4. Objects: the secrets and configs, created under their hashed names or found.
	r.Update(ItemObjects, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	refs, created, err := d.ensureObjects(ctx, in.EnvID, in.Stack, objs, live, prog)
	res.CreatedObjects = created
	if err != nil {
		return failStep(ItemObjects, err)
	}
	r.Finish(ItemObjects, jobs.ItemDone, "", "", nil)

	// 5. Services: convert again with the objects that now exist, update the services that exist at
	// the version just read and create the rest.
	r.Update(ItemServices, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	plan, err := convert.Convert(in.Project, convert.Options{StackName: in.Stack.Name, StackID: in.Stack.ID, Objects: refs, Subnets: subnets.ByKey})
	if err != nil {
		d.log().Warn("a stack could not be converted for a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", convertLogText(err, in.Copy))
		return fail(ItemServices, CodeStackInvalid, "")
	}
	r.Update(ItemServices, func(it *jobs.Item) { it.Unit, it.Total = "services", int64(len(plan.Services)) })
	var writes []serviceWrite
	for i, sp := range plan.Services {
		if ctx.Err() != nil {
			return fail(ItemServices, CodeCancelled, sp.Name)
		}
		existing, update := byName[sp.Name]
		prog.start(idService + sp.Name)
		// The image is the pinned one, never the text; an update keeps the counter that makes
		// the swarm replace tasks, so a redeploy that changed nothing replaces nothing.
		if p, ok := pinned.Pins[sp.Name]; ok {
			sp.Spec = withPin(sp.Spec, p)
		}
		if update {
			sp.Spec.TaskTemplate.ForceUpdate = liveForceUpdate(existing.Spec)
		}
		raw, err := json.Marshal(sp.Spec)
		if err != nil {
			return fail(ItemServices, CodeServiceRejected, sp.Name)
		}
		auth, err := d.authFor(ctx, in.EnvID, sp.ImageAsWritten)
		if err != nil {
			d.log().Error("could not resolve the registry credential of a stack service", "environment", in.EnvID, "stack", in.Stack.Name, "service", sp.Name, "error", err)
			return fail(ItemServices, CodeRegistryUnresolved, sp.Name)
		}
		serviceID := existing.ID
		err = d.write(ctx, in.EnvID, func(wctx context.Context, c *dockerx.Client) error {
			if update {
				_, e := c.ServiceUpdate(wctx, existing.ID, existing.Version, raw, auth)
				return e
			}
			id, _, e := c.ServiceCreate(wctx, raw, auth)
			serviceID = id
			return e
		})
		if err != nil {
			d.log().Warn("could not write a stack service", "environment", in.EnvID, "stack", in.Stack.Name, "service", sp.Name, "update", update, "error", err)
			// A write whose answer was lost may have happened (dockerx.ServiceUpdate): only a refusal leaves the service as it was.
			if !writeRefused(err) {
				res.Wrote = true
			}
			return failErr(ItemServices, codeOf(ctx, err), sp.Name, err)
		}
		action := "created"
		res.Wrote = true
		var prior *dockerx.ServiceUpdateStatus
		if update {
			res.Updated++
			action = "updated"
			prior = existing.UpdateStatus
		} else {
			res.Services++
		}
		prog.line(strings.ToUpper(action[:1]) + action[1:] + " service " + sp.Name)
		// The swarm took the spec; the row goes on working until its tasks run.
		prog.accept(sp.Name, action)
		writes = append(writes, serviceWrite{name: sp.Name, id: serviceID, action: action, prior: prior, job: isJob(sp)})
		r.Update(ItemServices, func(it *jobs.Item) { it.Current = int64(i + 1) })
	}

	// A service is done when it converges, not when the swarm took it: wait for every service that
	// was written, a few at a time. The first that did not settle, in the file's order, is where the
	// deploy stopped; the others have their own answer on their rows.
	for _, v := range d.awaitServices(ctx, in.EnvID, writes, prog) {
		switch {
		case v.err == nil:
		case errors.Is(v.err, ErrConvergeTimeout):
			return fail(ItemServices, CodeConvergeTimeout, v.name)
		case errors.Is(v.err, ErrUpdateStopped):
			return fail(ItemServices, CodeUpdateStopped, v.name)
		case errors.Is(v.err, ErrTasksExhausted):
			return fail(ItemServices, CodeTasksFailed, v.name)
		case errors.Is(v.err, ErrNetworkFull):
			return fail(ItemServices, CodeNetworkFull, v.name)
		case ctx.Err() != nil:
			return fail(ItemServices, CodeCancelled, "")
		default:
			return fail(ItemServices, CodeEngineError, v.name)
		}
	}
	r.Finish(ItemServices, jobs.ItemDone, "", "", map[string]string{
		"services": strconv.Itoa(res.Services), "updated": strconv.Itoa(res.Updated),
	})

	// 6. Cleanup: every service now uses the new objects, so the ones they replaced can go.
	r.Update(ItemCleanup, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	if ctx.Err() != nil {
		return fail(ItemCleanup, CodeCancelled, "")
	}
	declared := make(map[string]bool, len(plan.Services))
	for _, sp := range plan.Services {
		declared[sp.Name] = true
	}
	res.RemovedServices, err = d.pruneServices(ctx, in.EnvID, in.Stack, declared, existingSvcs, prog)
	if err != nil {
		return failStep(ItemCleanup, err)
	}
	removed, left, err := d.removeReplacedObjects(ctx, in.EnvID, in.Stack, refs, prog)
	res.RemovedObjects, res.LeftInPlace = removed, left
	if err != nil {
		return failErr(ItemCleanup, codeOf(ctx, err), "", err)
	}
	final = itemEnd{state: jobs.ItemDone, result: map[string]string{
		"networks": strconv.Itoa(res.Networks), "objects": strconv.Itoa(len(res.CreatedObjects)),
		"removedServices": strconv.Itoa(len(res.RemovedServices)),
		"removedObjects":  strconv.Itoa(len(res.RemovedObjects)), "leftInPlace": strconv.Itoa(len(res.LeftInPlace)),
	}}
	return res
}

// digestOfRef is the digest an image reference names, empty when it names none.
func digestOfRef(ref string) string {
	if i := strings.LastIndex(ref, "@"); i >= 0 {
		return ref[i+1:]
	}
	return ""
}

// sameImageNow reports whether a service that runs the image running is already on the pin: both name the same digest, or
// the pin names none (an image ID) and the references are equal.
func sameImageNow(ref, running string) bool {
	if running == "" {
		return false
	}
	if d := digestOfRef(ref); d != "" {
		return d == digestOfRef(running)
	}
	return ref == running
}

// swarmGateImages are the images of a swarm deploy the gate is asked about (D-20): the pins whose action is not PinKeep and
// whose digest is not the one the service runs now, and every service the swarm does not run yet. They are in service-name
// order, each with the reference the service is then written with.
func swarmGateImages(pins map[string]Pin, planned convert.Plan, running map[string]dockerx.ServiceDetail) []GateImage {
	constraints := make(map[string][]string, len(planned.Services))
	for _, sp := range planned.Services {
		if pl := sp.Spec.TaskTemplate.Placement; pl != nil && len(pl.Constraints) > 0 {
			constraints[sp.Name] = slices.Clone(pl.Constraints)
		}
	}
	names := make([]string, 0, len(pins))
	for name := range pins {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []GateImage
	for _, name := range names {
		p := pins[name]
		if p.Action == stacks.PinKeep || p.Ref == "" {
			continue
		}
		if live, ok := running[name]; ok && sameImageNow(p.Ref, live.Image) {
			continue
		}
		img := GateImage{Service: name, Ref: p.Ref, Local: p.Action == stacks.PinLocal, Constraints: constraints[name]}
		for _, pl := range p.Platforms {
			img.Platforms = append(img.Platforms, platformText(pl))
		}
		out = append(out, img)
	}
	return out
}

// swarmScanStep is the scan step of a swarm deploy: it runs after the lookup has pinned every image and before the first
// network, secret, config or service is written. The exemptions are decided here and from the call path alone (D-21): a
// rollback is exempt because the server sets SwarmDeployInput.Rollback, and nothing a client sends reaches it. Every step that
// does no work ends done with the reason as its result, never skipped, because a job settles as done only when every item is.
//
// It returns what the gate pulled, for the cleanup when the deploy then does not switch, the verdict when the gate refused (the
// scan item then holds the refusal's result and the caller ends the deploy through its failure path, D-17), and whether the
// deploy was cancelled at the gate. With blocking off the gate never refuses (D-26).
func (d Deps) swarmScanStep(ctx context.Context, in SwarmDeployInput, r *jobs.Reporter, pinned PinOutcome, planned convert.Plan, running map[string]dockerx.ServiceDetail) (pulled []PulledImage, refused *GateVerdict, cancelled bool) {
	r.Update(ItemScan, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	if in.Rollback {
		FinishScanSkip(r, SkipRollback)
		return nil, nil, false
	}
	if d.Scan == nil {
		FinishScanSkip(r, SkipGateOff)
		return nil, nil, false
	}
	if pol := d.Scan.Policy(ctx, in.EnvID); !pol.Gated {
		skip := pol.Skip
		if skip == "" {
			skip = SkipScanningOff
		}
		FinishScanSkip(r, skip)
		return nil, nil, false
	}
	images := swarmGateImages(pinned.Pins, planned, running)
	if len(images) == 0 {
		FinishScanSkip(r, SkipNoImageChanges)
		return nil, nil, false
	}
	v := d.Scan.Judge(ctx, GateRequest{
		EnvID: in.EnvID, Subject: in.Stack.Name, SubjectKind: "stack", Images: images,
		Pull: d.gatePull(in.EnvID), Caller: in.Caller, Automatic: in.Automatic, Override: in.VulnOverride,
	}, r)
	if v.Outcome == GateCancelled || ctx.Err() != nil {
		return v.Pulled, nil, true
	}
	if v.Outcome == GateRefused {
		holdRefusal(r, v)
		return v.Pulled, &v, false
	}
	FinishScanOutcome(r, v)
	return v.Pulled, nil, false
}

// holdRefusal puts a refused verdict's result on the scan item, which the caller then ends failed through its own failure
// path: the refused keys, blocking, overrideAllowed and automatic are there for the console to offer the override (D-16).
// Finish with no result keeps it.
func holdRefusal(r *jobs.Reporter, v GateVerdict) {
	res := ScanVerdictResult(v)
	r.Update(ItemScan, func(it *jobs.Item) { it.Result = res })
}

// policyWords says what the policy refused, for the check step that failed: each setting and where it
// is, as the refusal of the request words it.
func policyWords(pol PolicyResult) string {
	if len(pol.Entries) == 0 {
		return "The compose file can't be checked for host access."
	}
	parts := make([]string, 0, len(pol.Entries))
	for _, e := range pol.Entries {
		parts = append(parts, e.Text+" at "+e.File+":"+strconv.Itoa(e.Line))
	}
	return strings.Join(parts, "; ")
}

// engineWords are the words of an error from the engine, for the item that failed: what the manager
// said when it refused a spec, else the error's own text. They are masked and cleaned by the job before
// anyone sees them, never put in a log line of the server's and never in an item's Message.
func engineWords(err error) string {
	if err == nil {
		return ""
	}
	var se *stepError
	if errors.As(err, &se) {
		err = se.err
	}
	var rejected *dockerx.SpecRejectedError
	if errors.As(err, &rejected) {
		return trimDaemon(rejected.Message)
	}
	// The wrapping says which host the call went to; the browser is told what the engine said.
	for {
		inner := errors.Unwrap(err)
		if inner == nil {
			return trimDaemon(err.Error())
		}
		err = inner
	}
}

// trimDaemon drops the prefix the engine's client puts before a daemon's answer: the console says
// Docker said it already.
func trimDaemon(s string) string { return strings.TrimPrefix(s, "Error response from daemon: ") }

// firstError is the first blocking problem of a list.
func firstError(ps stacks.Problems) (stacks.Problem, bool) {
	for _, p := range ps {
		if p.Severity == stacks.SeverityError {
			return p, true
		}
	}
	return stacks.Problem{}, false
}

// isJob reports whether a service runs to its end (a replicated or global job) rather than staying
// up.
func isJob(sp convert.ServicePlan) bool {
	return sp.Spec.Mode.ReplicatedJob != nil || sp.Spec.Mode.GlobalJob != nil
}

// liveForceUpdate is the force-update counter of a service's spec as the swarm holds it, zero
// when the spec does not say.
func liveForceUpdate(spec json.RawMessage) uint64 {
	var s struct {
		TaskTemplate struct{ ForceUpdate uint64 }
	}
	if json.Unmarshal(spec, &s) != nil {
		return 0
	}
	return s.TaskTemplate.ForceUpdate
}

// itemEnd is how an item will be finished.
type itemEnd struct {
	state, code, message string
	result               map[string]string
}

func order(item string) int {
	for i, id := range DeployItems() {
		if id == item {
			return i
		}
	}
	return len(DeployItems())
}

// authFor chooses the registry credential an image is sent with, "" for none or no resolver.
func (d Deps) authFor(ctx context.Context, envID, image string) (string, error) {
	if d.Resolver == nil {
		return "", nil
	}
	ref, err := registry.ParseRef(image)
	if err != nil {
		// The engine will reject an unparsable reference with its own words; there is no
		// credential to choose for it.
		return "", nil //nolint:nilerr // see above
	}
	header, _, err := d.Resolver.AuthFor(ctx, envID, ref)
	return header, err
}

// clash reports whether the swarm holds an object under this stack's namespace that another
// stack, or none of TierPlan's, owns: a stack of that name that TierPlan does not manage (D-12).
// objects are the secrets and configs the deploy read; only those under the namespace count.
//
// What is foreign is decided by the Ownership predicate (plan 08-16, D-16): a network or service the stack owns is
// not, and neither is a network, secret or config an adopted stack recorded when it was adopted, whatever
// tierplan.stack.id it carries. A managed stack is judged by its own ID alone, as before.
func clash(own Ownership, nets []dockerx.NetworkRow, svcs []dockerx.ServiceDetail, objects []objectRow) bool {
	for _, n := range nets {
		if !own.OwnsNetwork(n.Name, n.Labels) && !own.Knows(rebuild.KindNetwork, n.Name) {
			return true
		}
	}
	for _, s := range svcs {
		if !own.OwnsWorkload(s.Labels) {
			return true
		}
	}
	for _, o := range objects {
		if o.Labels[stacks.LabelSwarmNamespace] == own.Name && !own.OwnsObject(o.Labels) && !own.Knows(string(o.Kind), o.Name) {
			return true
		}
	}
	return false
}

// hasObject reports whether the swarm already holds a secret or config of the kind under that name.
func hasObject(rows []objectRow, kind stacks.ObjectKind, name string) bool {
	_, ok := findObject(rows, kind, name)
	return ok
}

func hasExternal(p convert.Plan) bool {
	for _, n := range p.Networks {
		if n.External {
			return true
		}
	}
	return false
}

// codeOf classifies the error of one engine call into a deploy code. An agent refusal is
// agent_host_policy when the agent words it as host policy, else agent_policy_denied.
func codeOf(ctx context.Context, err error) string {
	err = envs.ClassifyDockerError(err)
	var denied *envs.AgentPolicyDeniedError
	var rejected *dockerx.SpecRejectedError
	switch {
	case ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		return CodeCancelled
	case errors.Is(err, envs.ErrHostReadOnly):
		return CodeHostReadOnly
	case errors.Is(err, envs.ErrNodeUnavailable):
		return CodeNoManagerConnected
	case errors.As(err, &denied):
		if denied.HostPolicy {
			return CodeAgentHostPolicy
		}
		return CodeAgentPolicyDenied
	case errors.Is(err, dockerx.ErrServiceChanged):
		return CodeServiceChanged
	case errors.Is(err, dockerx.ErrServiceNameTaken):
		return CodeServiceNameTaken
	case errors.As(err, &rejected), errors.Is(err, dockerx.ErrServiceSpecInvalid):
		return CodeServiceRejected
	}
	return CodeEngineError
}

// writeRefused reports whether err says a write to the engine was refused and changed nothing: it never reached the engine (no
// manager to send it to, a read-only host, a spec that does not decode), or the engine or the node's agent answered that it would
// not take it. Any other error is an answer that may have been lost (a dropped connection, a timeout), and the write may have
// happened.
func writeRefused(err error) bool {
	err = envs.ClassifyDockerError(err)
	var denied *envs.AgentPolicyDeniedError
	var rejected *dockerx.SpecRejectedError
	switch {
	case errors.Is(err, envs.ErrHostReadOnly), errors.Is(err, envs.ErrNodeUnavailable),
		errors.As(err, &denied), errors.As(err, &rejected),
		errors.Is(err, dockerx.ErrServiceChanged), errors.Is(err, dockerx.ErrServiceNotFound),
		errors.Is(err, dockerx.ErrServiceNameTaken), errors.Is(err, dockerx.ErrServiceSpecInvalid):
		return true
	}
	return false
}

// isConflict reports whether a network create was refused because the name exists.
func isConflict(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "already exists") || strings.Contains(text, "conflict")
}
