// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/stacks/convert"
)

// The items of a standalone deploy job, in order. The check, lookup, services and cleanup items are the
// swarm deploy's (ItemCheck and the others); the networks and volumes the Compose SDK creates are added to
// their groups once the deploy knows which are missing.
const (
	// ItemVolumes is the group of the volumes a standalone deploy creates.
	ItemVolumes = "volumes"

	idVolume          = "volume:"
	idContainer       = "container:"
	idRemoveContainer = "remove-container:"
)

// StandaloneDeployItems are the items of a standalone deploy job in the order they run.
func StandaloneDeployItems() []string {
	return []string{ItemCheck, ItemLookup, ItemScan, ItemNetworks, ItemVolumes, ItemServices, ItemCleanup}
}

// StandaloneItemSpecs are the items a standalone deploy job starts with, in run order, with the words the
// console shows (UI-SPEC, Deploy console, "Steps (standalone)"). The networks, volumes, services and
// containers are added while the job runs, once they are known.
func StandaloneItemSpecs() []jobs.ItemSpec {
	return []jobs.ItemSpec{
		{ID: ItemCheck, Label: "Check the stack", Kind: KindStep},
		{ID: ItemLookup, Label: "Look up images", Kind: KindStep},
		{ID: ItemScan, Label: "Check for vulnerabilities", Kind: KindStep},
		{ID: ItemNetworks, Label: "Networks", Kind: KindGroup},
		{ID: ItemVolumes, Label: "Volumes", Kind: KindGroup},
		{ID: ItemServices, Label: "Deploy services", Kind: KindStep},
		{ID: ItemCleanup, Label: "Remove containers no longer in the stack", Kind: KindStep},
	}
}

// standaloneOrder is where a step is in the run: ItemPull sits between the lookup and the scan, and the scan before the
// networks (the gate runs on images the pre-pull has put on the host and before the up creates anything).
func standaloneOrder(item string) int {
	order := []string{ItemCheck, ItemLookup, ItemPull, ItemScan, ItemNetworks, ItemVolumes, ItemServices, ItemCleanup}
	for i, id := range order {
		if id == item {
			return i
		}
	}
	return len(order)
}

// StandaloneDeployInput is a stack to deploy to a standalone host: the environment and the node of its one
// engine, the stack, the working copy the check and the deploy read, and who asks.
type StandaloneDeployInput struct {
	EnvID string
	// NodeID is the node the stack deploys to: the environment's one node, by the ID the write is routed
	// by (the environment's own ID for the server's local socket, the agent's otherwise).
	NodeID string
	Stack  Stack
	Copy   stacks.WorkingCopy
	// Reviewed, when not nil, are the images a review chose, by service name: the deploy uses exactly
	// these after checking each against what it would decide itself, and makes no registry lookup.
	Reviewed map[string]string
	// Update, when not nil, is an update of the images (D-16): the services in it are looked up again
	// even though their text did not change.
	Update map[string]bool
	// Rollback says the deploy restores a revision that ran: Reviewed are that revision's own pins, by service
	// name in the compose file, and are used as they are (RestoredStandalonePins). They are not compared with
	// what the host runs now, which a reviewed deploy does and which would refuse an older digest (the point is
	// to move the host back), and no registry is asked for anything (STK-08, T-08-18).
	Rollback bool
	// Pins is where the pins of the stack's last good revision are read from and where this deploy's are
	// stored, on the revision RevisionID. Nil means neither.
	Pins       PinStore
	RevisionID string
	// Subnets is where the subnets of the stack's last good revision are read from and where this deploy's are
	// stored, on the revision RevisionID. Nil means neither: no network of the stack is given a subnet.
	Subnets SubnetStore
	// RestoredSubnets, for a Rollback, is the revision's own record of the subnets its networks were given
	// (Snapshot.Subnets), used in place of the last good revision's.
	RestoredSubnets map[string]string
	Caller          Caller
	// IngressPolicy is the policy the deploy's caller judged the stack with, so the job's check refuses what the
	// request refused (D-18). It is nil for the automatic roll back after a failed image update, which puts back
	// what ran and must not be refused for a name reserved since.
	IngressPolicy *stacks.IngressPolicy
	// Masker hides the stack's secret values in every text a remote system sent that the deploy puts in
	// its job.
	Masker stacks.Masker
	// Ingress, when not nil, is how the deploy stores the stack's hostname claims, and puts them back when it does not
	// end well, exactly as a swarm deploy does (D-13, D-15, D-16). Nil writes and reverts nothing (D-17).
	Ingress *ClaimWrite
	// Automatic is set only by the server, for a deploy no person started (a poll or a webhook of a git stack). The gate
	// then never honours an override (D-19). A request cannot set it: it is not read from one.
	Automatic bool
	// VulnOverride is the reasoned override a person sent with the deploy, for the gate to judge again at the lock (D-14,
	// D-15). It is nil for an automatic deploy and for one that sent none, and is kept nowhere (RESEARCH Pitfall 6).
	VulnOverride *GateOverride
	// OnDone, when set, is called once with the result before the job's last item is finished.
	OnDone func(DeployResult)
}

// DeployStandalone brings the stack up on a standalone host with the Compose SDK, reporting through r on the
// items of StandaloneDeployItems (STK-02, D-13, D-17). It checks the stack again, for the person who asks and
// on the values it will send (the request was judged some time ago and the operation lock is held now), reads
// what the host holds under the stack's Compose project, pins every image the way a swarm deploy does (a
// service that runs the text it is deployed with keeps its digest, a new or changed text is looked up on the
// host with the stored credential), prepares the project (stacks.PrepareStandalone) and runs the SDK's up:
// containers created, those whose configuration changed recreated, the others left alone, those of services
// the file no longer declares removed, and a wait until they run. The SDK's progress events are put in the job
// for display and decide nothing: the result is the error the SDK returned. It stops at the first failure,
// rolls nothing back and retries nothing.
//
// The write goes through Aggregator.WriteOnNode, so a read-only host is refused before the SDK is built, and
// it runs on the job's context: a cancel stops the SDK where it is.
//
// The last item is finished only after in.OnDone returns.
func (d Deps) DeployStandalone(ctx context.Context, in StandaloneDeployInput, r *jobs.Reporter) (res DeployResult) {
	// claims says whether this deploy stored the stack's claims (and what the stack held before), so a deploy that does not
	// end well puts them back.
	var claims claimWrite
	j := newStandaloneJob(r, in.Masker, &res)
	prog := j.prog
	fail, failWith, failErr := j.fail, j.failWith, j.failErr
	defer func() {
		// First, with the operation lock still held: a hostname only the failed revision asked for is free at once (D-16).
		if claims.Written && !res.OK() {
			if err := d.revertClaims(ctx, in.EnvID, in.Stack.ID, in.Ingress.Actor, in.Ingress.CanView, claims.Prior); err != nil {
				noteClaimsRevertFailed(&res, prog, &j.final)
			}
		}
		// A deploy that stopped before its up left no image the pre-pull put on the host for it: the images it pulled
		// that the host lacked before are removed again, without force, never one the host had or one a container
		// uses. A removal that fails is said on the cleanup item and changes neither the code nor the state of the
		// deploy (GATE-06, D-18). A deploy whose up ran keeps them: the containers use them.
		if len(j.pulled) > 0 && !res.OK() && !res.Wrote {
			removed, left := d.removeGatePulls(ctx, in.EnvID, j.pulled)
			if j.final.result == nil {
				j.final.result = map[string]string{}
			}
			maps.Copy(j.final.result, ScanPulledResult(removed, left, d.nodeNamer(ctx, in.EnvID)))
		}
		if in.OnDone != nil {
			in.OnDone(res)
		}
		j.finishLast()
	}()

	// 1. Check: the stack again, the host-access policy for the caller, the objects, and what the host holds.
	r.Update(ItemCheck, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	// A host its owner made read-only is the first thing to learn: nothing is asked of it or of a registry.
	if err := d.writable(ctx, in.EnvID, in.NodeID); err != nil {
		if errors.Is(err, envs.ErrHostReadOnly) {
			return fail(ItemCheck, CodeHostReadOnly, "")
		}
		d.log().Warn("a standalone host could not be written to before a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
		return failErr(ItemCheck, codeOf(ctx, err), "", err)
	}
	// The job decides the attachment itself, under the operation lock it holds, so every caller of a standalone deploy (a
	// deploy, a git deploy, an update of the images, a roll back, a restore, the automatic roll back of a failed update)
	// attaches a routed service alike, and a switch flipped since the request was judged is read as it is now (D-16).
	attach, aerr := d.attachFor(ctx, in.EnvID, stacks.TargetStandalone)
	if aerr != nil {
		attach = nil
	}
	checked := stacks.Check(ctx, stacks.CheckInput{Name: in.Stack.Name, Target: stacks.TargetStandalone, Copy: in.Copy, IngressPolicy: in.IngressPolicy, Ingress: attach})
	if checked.Loaded == nil || checked.Problems.Errors() > 0 {
		d.log().Warn("a standalone stack no longer passes its check at deploy time", "environment", in.EnvID, "stack", in.Stack.Name)
		return fail(ItemCheck, CodeStackInvalid, "")
	}
	// A switch that cannot be read refuses a stack with a routed service: it would be deployed off the bridge, or on a
	// network that is not there. A stack with none does not need the answer and goes on unattached.
	if aerr != nil && len(stacks.RoutedServices(checked.Loaded.Project, stacks.TargetStandalone)) > 0 {
		d.log().Warn("whether ingress is on could not be read before a standalone deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", aerr)
		return failWith(ItemCheck, CodePolicyUnavailable, "", "Whether ingress is on could not be read, so nothing was deployed.")
	}
	project := checked.Loaded.Project
	files, vars := stacks.NewFileSet(in.Copy.Files), stacks.ObjectVars(in.Copy)
	objs, err := stacks.ResolveObjectsFor(stacks.TargetStandalone, project, files, vars)
	if err != nil {
		var oe *stacks.ObjectError
		name := ""
		if errors.As(err, &oe) {
			name = oe.Name
		}
		d.log().Warn("a standalone stack's secret or config could not be resolved", "environment", in.EnvID, "stack", in.Stack.Name, "object", name, "error", err)
		return fail(ItemCheck, CodeObjectInvalid, name)
	}
	res.Total = len(project.Services)
	// The host-access policy is judged again, for the person who asked, before anything is written: a grant
	// can be gone since the request was made. A stack that cannot be judged is not an allowed one (T-07-86).
	pol, perr := d.Policy(ctx, in.Caller, in.EnvID, in.Copy, convert.Plan{})
	switch {
	case perr != nil:
		if !errors.Is(perr, ErrNoPolicy) {
			d.log().Error("the host-access policy could not be applied to a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", perr)
		}
		return fail(ItemCheck, CodePolicyUnavailable, "")
	case pol.Refused:
		j.detail = policyWords(pol)
		return fail(ItemCheck, CodeNeedsAdmin, "")
	}
	live, err := d.readStandalone(ctx, in.EnvID, in.NodeID, in.Stack.Name)
	if err != nil {
		d.log().Warn("could not read a standalone host before a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
		return failErr(ItemCheck, codeOf(ctx, err), "", err)
	}
	if foreignLive(live, OwnershipOf(in.Stack)) {
		return fail(ItemCheck, CodeNameClash, "")
	}
	// Small stack subnets (D-20, D-22): a network the stack records a subnet for is given exactly that subnet on
	// every deploy, so the Compose SDK never sees it change and never recreates it; a network about to be created
	// gets a block of the size the environment chose, decided under the allocation lock, which is held until the
	// up has returned. The compose file is never rewritten, only the project handed to the SDK. Off, with no record,
	// this changes nothing.
	var recorded map[string]string
	if in.Subnets != nil {
		recorded = in.RestoredSubnets
		if !in.Rollback {
			var serr error
			if recorded, serr = in.Subnets.GoodSubnets(ctx, in.Stack.ID); serr != nil {
				d.log().Warn("could not read the subnets of a stack's last good revision", "environment", in.EnvID, "stack", in.Stack.Name, "error", serr)
			}
		}
	}
	subnets, serr := d.planStandaloneSubnets(ctx, in.EnvID, project, live, recorded, true)
	defer subnets.Release()
	if serr != nil {
		d.log().Warn("could not plan the subnets of a standalone stack's new networks", "environment", in.EnvID, "stack", in.Stack.Name, "error", serr)
		return failErr(ItemCheck, codeOf(ctx, serr), "", serr)
	}
	if len(subnets.Missing) > 0 {
		return failWith(ItemCheck, CodeNoFreeSubnet, subnets.Missing[0], subnets.Message(subnets.Missing[0]))
	}
	applyProjectSubnets(project, subnets)
	// The claims are stored last of all, under the lock and after every check passed, so a refusal leaves the host as
	// it was (D-15).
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

	// 2. Look up images: decide which image each service is sent with (D-15, D-17). A service that runs the
	// text it is deployed with keeps the digest it runs and needs no registry.
	r.Update(ItemLookup, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	items := standaloneItems(project)
	var stored map[string]stacks.LivePin
	if in.Pins != nil {
		var perr error
		if stored, perr = in.Pins.GoodPins(ctx, in.Stack.ID); perr != nil {
			d.log().Warn("could not read the pins of a stack's last good revision", "environment", in.EnvID, "stack", in.Stack.Name, "error", perr)
		}
	}
	read := d.nodeReader(in.EnvID, in.NodeID)
	var pinned PinOutcome
	if in.Rollback {
		pins, err := RestoredStandalonePins(project, in.Reviewed)
		var invalid *PinsInvalidError
		if errors.As(err, &invalid) {
			return fail(ItemLookup, CodePinsInvalid, invalid.Service)
		}
		pinned = PinOutcome{Pins: pins}
	} else if in.Reviewed != nil {
		pins, err := d.reviewedPins(ctx, in.EnvID, items, standaloneLivePins(live.Containers), stored, in.Update, in.Reviewed, read)
		var invalid *PinsInvalidError
		switch {
		case errors.As(err, &invalid):
			return fail(ItemLookup, CodePinsInvalid, invalid.Service)
		case err != nil:
			return fail(ItemLookup, codeOf(ctx, err), "")
		}
		pinned = PinOutcome{Pins: pins}
	} else {
		pinned = d.resolvePins(ctx, in.EnvID, items, standaloneLivePins(live.Containers), stored, in.Update, read)
	}
	res.Pins, res.Problems = pinned.Pins, placeProblems(files, pinned.Problems)
	if pinned.Blocked() {
		msg := ""
		if isImageFailure(pinned.Code) {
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
	}
	if err := stacks.PrepareStandalone(project, in.Stack.ID, standalonePins(items, pinned), objs); err != nil {
		d.log().Warn("a standalone stack could not be prepared for a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
		return fail(ItemLookup, CodeStackInvalid, "")
	}
	diff, err := diffStandalone(project, live.Containers)
	if err != nil {
		d.log().Warn("could not hash a standalone stack's services", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
		return fail(ItemLookup, CodeStackInvalid, "")
	}
	// The SDK compares labels, and a container changed by hand keeps them: the services the review lists as
	// changed with a hash that matches are the ones the up is told to recreate, and the services a recreate
	// carries with it are named from the same comparison.
	if len(live.Containers) > 0 {
		err = d.Aggregator.OnNode(ctx, in.EnvID, in.NodeID, func(c *dockerx.Client) error {
			cmp, e := compareStandalone(ctx, c, project, live.Containers, nil, stacks.NewMasker(nil, nil))
			diff.Forced = cmp.forced()
			for _, row := range cmp.Carried {
				if row.Change == stacks.ChangeRecreated {
					diff.Carried = append(diff.Carried, row.Name)
				}
			}
			return e
		})
		if err != nil {
			d.log().Warn("could not compare a standalone stack with its host before a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
			return failErr(ItemLookup, codeOf(ctx, err), "", err)
		}
	}
	// The gate's exemption is decided here, from the call path: a roll back restores a revision that ran. Nothing a request
	// sends reaches it (D-21).
	scanSkip := ""
	if in.Rollback {
		scanSkip = SkipRollback
	}
	return d.standaloneTail(ctx, j, standaloneTail{
		EnvID: in.EnvID, NodeID: in.NodeID, Name: in.Stack.Name,
		Project: project, Live: live, Diff: diff, Pinned: pinned, Pins: standalonePins(items, pinned),
		Scan: standaloneScan{Skip: scanSkip, Subject: in.Stack.Name, Caller: in.Caller, Automatic: in.Automatic, Override: in.VulnOverride},
		Cleanup: func(created []string) {
			d.cleanupStandalone(ctx, in.EnvID, in.NodeID, in.Stack, live.Containers, created, &res, prog)
		},
		AfterUp: func(upErr error) {
			// The networks exist now, or the up stopped where it did: the blocks are no longer only a plan, and what the
			// revision records is what the host holds, however the up ended.
			subnets.Release()
			d.recordStandaloneSubnets(context.WithoutCancel(ctx), in, recorded, subnets, upErr == nil)
		},
	})
}

// standaloneJob is the failure machinery of a standalone deploy job, shared by DeployStandalone and DeploySystem: the
// reporter and the progress rows, the result being built, what the last item ends with (held until the caller's
// OnDone has returned), the engine's words for the failure, the SDK's events and what to clean up when the deploy stops.
type standaloneJob struct {
	r    *jobs.Reporter
	prog *progress
	res  *DeployResult
	// final is how the job's last item ends, held to be finished after the caller's OnDone.
	final itemEnd
	// detail is the engine's words for the failure being reported, already masked when shown.
	detail string
	events *composeEvents
	// cleanup, once the SDK's up has begun, removes what it left behind when the deploy stops.
	cleanup func()
	// pulled is every image the deploy put on the host before its up that the host lacked: the pre-pull's ledger and
	// what the gate pulled. DeployStandalone removes them when the deploy stops before the up (GATE-06).
	pulled []PulledImage
}

func newStandaloneJob(r *jobs.Reporter, m stacks.Masker, res *DeployResult) *standaloneJob {
	return &standaloneJob{r: r, prog: newProgress(r, m), res: res, final: itemEnd{state: jobs.ItemDone}}
}

// finishLast ends the job's last item, which the deploy holds back until its OnDone has run.
func (j *standaloneJob) finishLast() {
	j.r.Finish(ItemCleanup, j.final.state, j.final.code, j.final.message, j.final.result)
}

// failWith ends the item that failed with its code and the items after it as not run. The row of the
// network, volume or service the failure is about ends with the engine's words; with none to name, the
// step does. The last item is held in final, to be finished after OnDone.
func (j *standaloneJob) failWith(item, code, name, message string) DeployResult {
	res, r, prog := j.res, j.r, j.prog
	if message == "" {
		message = CodeMessage(code)
	}
	res.Code, res.FailedService = code, name
	state := jobs.ItemFailed
	cancelled := code == CodeCancelled
	if cancelled {
		state = jobs.ItemCancelled
		j.detail = ""
	}
	if j.events != nil && !cancelled {
		j.events.endFailedRows()
	}
	matched := item != ItemCheck && item != ItemLookup && item != ItemScan && prog.failed(item, name, state, code, message, j.detail)
	if !matched && j.detail != "" {
		prog.detail(item, j.detail)
		prog.line("Failed: " + j.detail)
	}
	later := itemEnd{state: jobs.ItemSkipped, code: CodeNotRun, message: CodeMessage(CodeNotRun)}
	if cancelled {
		later.state = jobs.ItemCancelled
	}
	for _, id := range StandaloneDeployItems() {
		var end itemEnd
		switch {
		case id == item:
			end = itemEnd{state: state, code: code, message: message}
		case standaloneOrder(id) > standaloneOrder(item):
			end = later
		case id == ItemNetworks || id == ItemVolumes:
			// A group runs through the SDK's up, which failed on something else: it ends as its
			// children did (r.Finish changes nothing for a group that has already ended).
			if gs := prog.groupState(id); gs == jobs.ItemDone {
				end = itemEnd{state: gs}
			} else {
				end = later
			}
		default:
			continue // finished before the failure
		}
		if id == ItemCleanup {
			j.final = end
		} else {
			r.Finish(id, end.state, end.code, end.message, nil)
		}
	}
	prog.rest(later.state, later.code, later.message)
	// What this deploy created and never started, and the networks nothing uses, go again; nothing else
	// is touched, no volume is removed and nothing is put back (D-14, D-20).
	if j.cleanup != nil {
		j.cleanup()
	}
	return *res
}

func (j *standaloneJob) fail(item, code, name string) DeployResult {
	return j.failWith(item, code, name, "")
}

func (j *standaloneJob) failErr(item, code, name string, err error) DeployResult {
	j.detail = engineWords(err)
	return j.fail(item, code, name)
}

// standaloneTail is what the shared tail of a standalone deploy needs, once the head (the check, and for a stack the
// objects, the policy and the claims) has decided what to send.
type standaloneTail struct {
	EnvID, NodeID string
	// Name is the Compose project, for the logs and for reading the host again.
	Name    string
	Project *types.Project
	Live    standaloneLive
	Diff    standaloneDiff
	// Pinned is the outcome of the lookup and Pins the reference each service is prepared with.
	Pinned PinOutcome
	Pins   map[string]string
	// NoWait has the up return once the containers are started, without waiting for them to run or be healthy.
	NoWait bool
	// Cleanup removes what the up left when it stops: the networks it created are named.
	Cleanup func(created []string)
	// AfterUp is called with the up's outcome as soon as it has returned, whether it worked or not.
	AfterUp func(err error)
	// Mask, when set, hides the project's secret values in what is logged of the up's error. The job's text is masked by
	// its progress already.
	Mask func(string) string
	// Scan is how the scan-before-switch gate treats this deploy. The call path decides it, never a request: see
	// standaloneScan.
	Scan standaloneScan
}

// standaloneScan is what the call path says about the gate for a standalone deploy (D-21). Skip is the exemption: the
// code the scan step ends with when the deploy is never checked, empty for a deploy that is. DeployStandalone sets
// SkipRollback for a roll back and DeploySystem sets SkipSystem; nothing a client sends is read into it. Subject is the
// stack's name and Caller who asks, for the gate.
type standaloneScan struct {
	Skip      string
	Subject   string
	Caller    Caller
	Automatic bool
	// Override is the person's reasoned override, passed to the gate as it was sent.
	Override *GateOverride
}

// standaloneTail runs the end of a standalone deploy: the rows of what will be created, the pre-pull of the
// images, the SDK's up through WriteOnNode, cleanup when it fails, and the job's closing items.
func (d Deps) standaloneTail(ctx context.Context, j *standaloneJob, t standaloneTail) DeployResult {
	project, live, diff, pinned := t.Project, t.Live, t.Diff, t.Pinned
	res, r, prog := j.res, j.r, j.prog
	netNames, volNames := missingNetworks(project, live.Networks), missingVolumes(project, live.Volumes)
	for _, n := range netNames {
		prog.addNetwork(n)
	}
	for _, v := range volNames {
		prog.addVolume(v)
	}
	expected := map[string]int{}
	images := map[string][]string{}
	for _, name := range project.ServiceNames() {
		svc := project.Services[name]
		expected[name] = max(1, svc.GetScale())
		images[svc.Image] = append(images[svc.Image], name)
		prog.addStandaloneService(name)
	}
	// The containers of services the file no longer declares are removed by the up: each is a step under
	// the cleanup step, waiting until the SDK says it is removing it.
	orphans := map[string]bool{}
	for _, c := range live.Containers {
		if slices.Contains(diff.Removed, c.Service) {
			orphans[c.Name] = true
		}
	}
	for _, name := range sortedKeys(orphans) {
		prog.addRemoveContainer(name)
	}
	r.Finish(ItemLookup, jobs.ItemDone, "", "", map[string]string{"images": strconv.Itoa(len(pinned.Pins))})

	// 2b. Pull the images the services that will be created or recreated need and the host lacks, with the
	// stored credential. A service whose container stays is not pulled for: its image text did not change,
	// and a deploy never moves it (STK-09). The SDK finds the images on the host and needs no credential.
	pulled, err := d.prePull(ctx, t.EnvID, t.NodeID, pullPins(project, diff, t.Pins), r)
	j.pulled = append(j.pulled, pulled...)
	if err != nil {
		var pe *prePullError
		if !errors.As(err, &pe) {
			return j.failErr(ItemPull, codeOf(ctx, err), "", err)
		}
		return j.fail(ItemPull, pe.Code, pe.Service)
	}

	// 2c. Scan: ask the vulnerability gate about the images the up will switch to, which the pre-pull has put on the host and
	// no container uses yet. A refusal ends the deploy here through the ordinary failure path, before the up, so nothing is
	// created, and the deferred end removes the pre-pull's images (D-17, D-18); a cancel at the gate takes the ordinary
	// cancel path.
	gatePulled, refused, cancelled := d.standaloneScanStep(ctx, t, r)
	j.pulled = append(j.pulled, gatePulled...)
	if cancelled {
		return j.fail(ItemScan, CodeCancelled, "")
	}
	if refused != nil {
		res.RefusalMessage = refused.Message
		return j.failWith(ItemScan, refused.Code, refused.Service, refused.Message)
	}

	// 3. The SDK's up creates the networks and volumes, then the services, in one call. The networks and
	// volumes items end with it, the services as the events and the containers left say.
	if ctx.Err() != nil {
		return j.fail(ItemNetworks, CodeCancelled, "")
	}
	r.Update(ItemNetworks, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	r.Update(ItemVolumes, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	r.Update(ItemServices, func(it *jobs.Item) {
		it.State, it.Unit, it.Total = jobs.ItemRunning, "services", int64(len(project.Services))
	})
	events := newComposeEvents(prog, expected, images, orphans)
	j.events = events
	for _, name := range project.ServiceNames() {
		events.startService(name)
	}
	timeout := d.ConvergeTimeout
	if timeout <= 0 {
		timeout = DefaultConvergeTimeout
	}
	j.cleanup = func() { t.Cleanup(netNames) }
	if d.subnetPlanHook != nil {
		d.subnetPlanHook()
	}
	// The SDK's up may change containers as soon as it begins, so a deploy that fails once up is called may have written. A
	// host that cannot be reached or is read-only now is refused before the callback runs: nothing was sent, nothing changed.
	err = d.Aggregator.WriteOnNode(ctx, t.EnvID, t.NodeID, func(c *dockerx.Client) error {
		res.Wrote = true
		return d.up(ctx, c, project, dockerx.ComposeUpOptions{WaitTimeout: timeout, ForceRecreate: diff.Forced, NoWait: t.NoWait}, events.on)
	})
	// The networks exist now, or the up stopped where it did: the blocks are no longer only a plan, and what the
	// revision records is what the host holds, however the up ended.
	t.AfterUp(err)
	if err != nil {
		var logged any = err
		if t.Mask != nil {
			logged = t.Mask(err.Error())
		}
		d.log().Warn("the Compose SDK's up failed", "environment", t.EnvID, "stack", t.Name, "error", logged)
		kind, name := events.firstFailure()
		item := ItemServices
		switch kind {
		case dockerx.ComposeKindNetwork:
			item = ItemNetworks
		case dockerx.ComposeKindVolume:
			item = ItemVolumes
		}
		if name == "" || kind == dockerx.ComposeKindImage {
			name = ""
		}
		return j.failErr(item, codeOf(ctx, err), name, err)
	}

	j.cleanup = nil

	// 4. Done: the networks and volumes exist, every service was brought to what the file says. What the
	// SDK changed is known from the hashes read before it ran.
	res.Networks, res.CreatedNetworks = len(netNames), netNames
	res.Services, res.Updated = len(diff.Added), len(diff.recreated())
	res.RemovedServices = diff.Removed
	after, aerr := d.readStandalone(ctx, t.EnvID, t.NodeID, t.Name)
	if aerr != nil {
		d.log().Warn("could not read a standalone host after a deploy", "environment", t.EnvID, "stack", t.Name, "error", aerr)
	}
	for _, n := range netNames {
		prog.done(idNetwork+n, nil)
	}
	for _, v := range volNames {
		prog.done(idVolume+v, nil)
	}
	r.Finish(ItemNetworks, jobs.ItemDone, "", "", nil)
	r.Finish(ItemVolumes, jobs.ItemDone, "", "", nil)
	for _, name := range project.ServiceNames() {
		events.finishService(name, standaloneAction(diff, name), after.Containers)
	}
	for _, name := range sortedKeys(orphans) {
		prog.done(idRemoveContainer+name, nil)
	}
	r.Finish(ItemServices, jobs.ItemDone, "", "", map[string]string{
		"services": strconv.Itoa(res.Services), "updated": strconv.Itoa(res.Updated),
	})
	j.final = itemEnd{state: jobs.ItemDone, result: map[string]string{
		"networks": strconv.Itoa(res.Networks), "volumes": strconv.Itoa(len(volNames)),
		"removedServices": strconv.Itoa(len(diff.Removed)),
	}}
	return *res
}

// recordStandaloneSubnets stores on the deploy's revision the subnets its networks have: those the plan chose and
// those a revision recorded before for networks the host still holds, as the host has them now. When the up failed, a
// network the plan chose that the host does not hold (the up stopped before it) is not recorded. Without a store or a
// revision, nothing is stored.
func (d Deps) recordStandaloneSubnets(ctx context.Context, in StandaloneDeployInput, recorded map[string]string, plan SubnetPlan, upSucceeded bool) {
	if in.Subnets == nil || in.RevisionID == "" || (len(plan.ByName) == 0 && len(recorded) == 0) {
		return
	}
	after, err := d.readStandalone(ctx, in.EnvID, in.NodeID, in.Stack.Name)
	if err != nil {
		d.log().Warn("could not read a standalone host to record the subnets of a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
		return
	}
	chosen := map[string]string{}
	for name, subnet := range plan.ByName {
		if _, held := findNetwork(after.Networks, name); held || upSucceeded {
			chosen[name] = subnet
		}
	}
	if rec := subnetsToRecord(recorded, after.Networks, chosen); len(rec) > 0 {
		if err := in.Subnets.SetSubnets(ctx, in.RevisionID, rec); err != nil {
			d.log().Error("could not store the subnets of a deploy", "environment", in.EnvID, "stack", in.Stack.Name, "error", err)
		}
	}
}

// pullPins are the references of the services whose containers the up creates or recreates: the added and
// the changed ones, by service name.
func pullPins(p *types.Project, diff standaloneDiff, pins map[string]string) map[string]string {
	out := map[string]string{}
	for _, n := range slices.Concat(diff.Added, diff.Changed) {
		if ref, ok := pins[n]; ok && p.Services[n].Image != "" {
			out[n] = ref
		}
	}
	return out
}

// standaloneAction is what a deploy did to a service: created when it had no container, updated when its
// containers were recreated (its hash differed, it was forced, or a service it shares a namespace or volumes
// with was recreated), unchanged when the SDK left them alone.
func standaloneAction(diff standaloneDiff, name string) string {
	if slices.Contains(diff.Added, name) {
		return "created"
	}
	if slices.Contains(diff.Changed, name) || slices.Contains(diff.Forced, name) || slices.Contains(diff.Carried, name) {
		return "updated"
	}
	return "unchanged"
}

// foreignLive reports whether the host holds a container, network or volume under the stack's Compose
// project that the stack does not own: a Compose project of that name that TierPlan does not manage (D-12). A
// container is the stack's own, one the host CLI added to its project, or foreign (SplitProject): the CLI's has no
// tierplan.stack.id and counts only beside a container the stack owns of the same service, so a stack scaled with
// `docker compose up --scale` is no name clash, while another stack's container, a same-named project the stack holds
// nothing of, or a service the stack runs nothing of, still is (G-08-6, WR-03, P7 D-12). An adopted stack owns the containers of its project that carry no ID of its own until
// its first deploy, and the networks and volumes recorded when it was adopted for good (D-11, D-18), so a project it
// took over is no clash.
func foreignLive(live standaloneLive, own Ownership) bool {
	if _, _, foreign := SplitProject(own, live.Containers, func(c dockerx.ComposeContainer) map[string]string { return c.Labels }); len(foreign) > 0 {
		return true
	}
	for _, n := range live.Networks {
		if own.foreignNetwork(n.Name, n.Labels) {
			return true
		}
	}
	for _, v := range live.Volumes {
		if own.foreignVolume(v.Name, v.Labels) {
			return true
		}
	}
	return false
}

// composeEvents receives the Compose SDK's progress events of one deploy, one at a time, and turns them into
// the rows of the job: the network and volume steps, the rows of the containers under their service, the
// service row that summarises its containers, and the steps that remove a container the file no longer
// declares. It remembers the first event that failed, which names the service, network or volume a failed up
// was about (the SDK's error does not). The events are for display: nothing here decides whether the deploy
// worked.
type composeEvents struct {
	prog *progress
	// expected is how many containers each service must have, images the services that use each image
	// reference (to show a pull), orphans the containers the up removes.
	expected map[string]int
	images   map[string][]string
	orphans  map[string]bool

	mu         sync.Mutex
	failedKind string
	failedName string
	// states is the last state word of each container of each service, by service then container name.
	states map[string]map[string]string
	// pulling are the services an image they use is being pulled for.
	pulling map[string]bool
}

func newComposeEvents(prog *progress, expected map[string]int, images map[string][]string, orphans map[string]bool) *composeEvents {
	return &composeEvents{
		prog: prog, expected: expected, images: images, orphans: orphans,
		states: map[string]map[string]string{}, pulling: map[string]bool{},
	}
}

// startService marks a service row as working, counting its containers.
func (e *composeEvents) startService(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	total := int64(max(1, e.expected[name]))
	e.prog.r.Update(idService+name, func(it *jobs.Item) {
		it.State, it.Unit, it.Total = jobs.ItemRunning, "containers", total
	})
}

func (e *composeEvents) on(ev dockerx.ComposeEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ev.Failed && e.failedKind == "" {
		e.failedKind, e.failedName = ev.Kind, ev.Name
		if ev.Service != "" {
			e.failedName = ev.Service
		}
	}
	switch ev.Kind {
	case dockerx.ComposeKindNetwork:
		e.simple(idNetwork+ev.Name, ev)
	case dockerx.ComposeKindVolume:
		e.simple(idVolume+ev.Name, ev)
	case dockerx.ComposeKindImage:
		for _, svc := range e.images[ev.Name] {
			e.pulling[svc] = !ev.Done && !ev.Failed
			e.publish(svc)
		}
	case dockerx.ComposeKindContainer:
		if e.orphans[ev.Name] {
			e.simple(idRemoveContainer+ev.Name, ev)
		} else if ev.Service != "" && e.expected[ev.Service] > 0 {
			e.container(ev)
		}
	}
	e.prog.line(composeLine(ev))
}

func (e *composeEvents) firstFailure() (kind, name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.failedKind, e.failedName
}

// simple moves a network, volume or removal step with an event: working while the SDK is at it, done when it
// says the step is done (a removal is done only when it says Removed, since it stops the container first).
// A step the event is not for (a network that already exists has none) is left alone, as the reporter does
// for an item it does not have. Its failure is put on the step by the deploy that stops.
func (e *composeEvents) simple(id string, ev dockerx.ComposeEvent) {
	switch {
	case ev.Failed:
	case ev.Done && (!strings.HasPrefix(id, idRemoveContainer) || ev.Status == "Removed"):
		e.prog.done(id, nil)
	default:
		e.prog.start(id)
	}
}

// container moves the row of a container with an event and then publishes its service.
func (e *composeEvents) container(ev dockerx.ComposeEvent) {
	id, word := idContainer+ev.Name, stateWord(ev.Status)
	e.prog.addContainer(id, ev.Name, ev.Service)
	row := e.states[ev.Service]
	if row == nil {
		row = map[string]string{}
		e.states[ev.Service] = row
	}
	if ev.Failed {
		row[ev.Name] = "failed"
		detail := jobs.Clean(ev.Text, e.prog.mask)
		// The row keeps working until the deploy ends: an event is not the answer, and a deploy the SDK
		// reports as done is not failed because one of its events was worded as an error.
		e.prog.r.Update(id, func(it *jobs.Item) {
			it.State, it.Result, it.Detail = jobs.ItemRunning, map[string]string{"state": "failed"}, detail
		})
	} else {
		row[ev.Name] = word
		e.prog.r.Update(id, func(it *jobs.Item) { it.State, it.Result = jobs.ItemRunning, map[string]string{"state": word} })
	}
	e.publish(ev.Service)
}

// endFailedRows ends the rows of the containers an event reported as failed, failed, for a deploy that the
// SDK's answer says failed.
func (e *composeEvents) endFailedRows() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, row := range e.states {
		for name, word := range row {
			if word == "failed" {
				id := idContainer + name
				e.prog.r.Finish(id, jobs.ItemFailed, CodeEngineError, CodeMessage(CodeEngineError), map[string]string{"state": "failed"})
				e.prog.setEnded(id, jobs.ItemFailed)
			}
		}
	}
}

// stateWord is the word a container row shows for the SDK's status: the status in lower case, with the two
// group events of a recreate worded as an action.
func stateWord(status string) string {
	w := strings.ToLower(strings.TrimSpace(status))
	if w == "recreate" {
		return "recreating"
	}
	return w
}

// stage ranks a state word by how far a container has come: 0 for a word that is not part of coming up (a
// container removed or stopped on the way), 1 creating, 2 starting, 3 running, 4 healthy. A failed container
// is -1.
func stage(word string) int {
	switch word {
	case "creating", "created", "recreating", "waiting":
		return 1
	case "starting":
		return 2
	case "started", "running", "recreated", "restarted":
		return 3
	case "healthy":
		return 4
	case "failed":
		return -1
	}
	return 0
}

// summary is the phase of a service, how many of its containers run and how many it has or must have, from
// the last words of its containers.
func (e *composeEvents) summary(svc string) (phase string, running, total int) {
	lowest := 99
	for _, word := range e.states[svc] {
		st := stage(word)
		switch st {
		case -1:
			phase = "failed"
			total++
		case 0:
		default:
			total++
			lowest = min(lowest, st)
			if st >= 3 {
				running++
			}
		}
	}
	total = max(total, e.expected[svc])
	if phase == "" {
		phase = map[int]string{1: "creating", 2: "starting", 3: "running", 4: "healthy"}[lowest]
	}
	if phase == "" {
		phase = "creating"
	}
	return phase, running, total
}

// publish puts the summary of a service on its row.
func (e *composeEvents) publish(svc string) {
	phase, running, total := e.summary(svc)
	if e.pulling[svc] && phase == "creating" {
		phase = "pulling"
	}
	e.prog.r.Update(idService+svc, func(it *jobs.Item) {
		it.Current, it.Total, it.Unit = int64(running), int64(total), "containers"
		it.Result = map[string]string{"phase": phase}
	})
}

// finishService ends the row of a service the SDK brought up, and the rows of its containers. What the host
// holds now (final) is the truth about each container it lists; a container the host does not list keeps the
// last word the SDK gave it. A service the SDK left alone has no events, so its rows come from the host.
func (e *composeEvents) finishService(name, action string, final []dockerx.ComposeContainer) {
	e.mu.Lock()
	defer e.mu.Unlock()
	row := e.states[name]
	if row == nil {
		row = map[string]string{}
		e.states[name] = row
	}
	for _, c := range final {
		if c.Service != name {
			continue
		}
		word := c.State
		if c.Health == "healthy" {
			word = "healthy"
		}
		row[c.Name] = word
	}
	names := make([]string, 0, len(row))
	for n, word := range row {
		// A container whose last word is not part of coming up is not shown, except one an event
		// reported as failed that the host does not hold: the deploy worked, and the row says what the
		// SDK said.
		if stage(word) != 0 {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		e.prog.addContainer(idContainer+n, n, name)
		e.prog.r.Finish(idContainer+n, jobs.ItemDone, "", "", map[string]string{"state": row[n]})
		e.prog.setEnded(idContainer+n, jobs.ItemDone)
	}
	// A container the SDK removed on the way (the surplus one of a scale-down) was given its row by its first
	// event, so the row is ended like the others, reading the word the SDK last gave it. Left running it would
	// be reported as interrupted when the job ends, and a deploy that worked would read partial.
	for n, word := range row {
		id := idContainer + n
		if stage(word) == 0 && e.prog.has(id) {
			e.prog.r.Finish(id, jobs.ItemDone, "", "", map[string]string{"state": word})
			e.prog.setEnded(id, jobs.ItemDone)
		}
	}
	phase, running, total := e.summary(name)
	e.prog.serviceDone(name, action, phase, running, total)
}

// composeLine is one line of the output for an SDK event: its status and what it is about, and the SDK's
// words when it has more to say.
func composeLine(ev dockerx.ComposeEvent) string {
	var b strings.Builder
	if ev.Status != "" {
		b.WriteString(ev.Status)
	}
	if ev.Kind != "" {
		b.WriteString(" " + ev.Kind + " " + ev.Name)
	}
	if ev.Text != "" && ev.Text != ev.Status {
		b.WriteString(": " + ev.Text)
	}
	return strings.TrimSpace(b.String())
}

// addVolume adds the step that creates a volume.
func (p *progress) addVolume(name string) {
	p.add(jobs.ItemSpec{ID: idVolume + name, Label: "Create volume " + name, Parent: ItemVolumes, Kind: KindStep}, name, "volume")
}

// addStandaloneService adds the row of a service of a standalone stack.
func (p *progress) addStandaloneService(name string) {
	p.add(jobs.ItemSpec{ID: idService + name, Label: name, Parent: ItemServices, Kind: KindService}, name, "service")
}

// addRemoveContainer adds the step that removes a container of a service the file no longer declares.
func (p *progress) addRemoveContainer(name string) {
	p.add(jobs.ItemSpec{ID: idRemoveContainer + name, Label: "Remove container " + name, Parent: ItemCleanup, Kind: KindStep}, name, "container")
}

// addContainer adds the row of a container under its service, once. A container the SDK names that the job
// has no row for yet gets one when the first event about it arrives.
func (p *progress) addContainer(id, name, service string) {
	if p == nil {
		return
	}
	if p.has(id) {
		return
	}
	p.add(jobs.ItemSpec{ID: id, Label: name, Parent: idService + service, Kind: KindContainer}, name, "container")
}

// has says whether the job has a row with this ID.
func (p *progress) has(id string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.ContainsFunc(p.added, func(a addedItem) bool { return a.id == id })
}

// serviceDone ends the row of a service that the SDK brought up: done, with what was done to it, the phase
// its containers ended in and how many of them run.
func (p *progress) serviceDone(name, action, phase string, running, total int) {
	if p == nil {
		return
	}
	id := idService + name
	p.r.Update(id, func(it *jobs.Item) {
		it.Current, it.Total, it.Unit = int64(running), int64(total), "containers"
	})
	p.r.Finish(id, jobs.ItemDone, "", "", map[string]string{
		"action": action, "settled": "true", "phase": phase,
		"running": strconv.Itoa(running), "desired": strconv.Itoa(total),
	})
	p.setEnded(id, jobs.ItemDone)
	p.line("Service " + name + " is running")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// standaloneScanStep is the scan step of a standalone deploy: it runs after the pre-pull has put the incoming images on the host
// and before the SDK's up creates anything. The exemptions are decided in this order and from the call path alone (D-21):
// the deploy's own (SkipRollback, SkipSystem), no gate wired, an environment that is not gated, and nothing incoming. Every
// step that does no work ends done with the reason as its result, never skipped, because a job settles as done only when
// every item is.
//
// It returns what the gate pulled, for the cleanup when the deploy then does not reach its up, the verdict when the gate refused
// (the scan item then holds the refusal's result and the caller ends the deploy through its failure path, D-17), and whether the
// deploy was cancelled at the gate. With blocking off the gate never refuses (D-26).
func (d Deps) standaloneScanStep(ctx context.Context, t standaloneTail, r *jobs.Reporter) (pulled []PulledImage, refused *GateVerdict, cancelled bool) {
	r.Update(ItemScan, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	if t.Scan.Skip != "" {
		FinishScanSkip(r, t.Scan.Skip)
		return nil, nil, false
	}
	if d.Scan == nil {
		FinishScanSkip(r, SkipGateOff)
		return nil, nil, false
	}
	if pol := d.Scan.Policy(ctx, t.EnvID); !pol.Gated {
		skip := pol.Skip
		if skip == "" {
			skip = SkipScanningOff
		}
		FinishScanSkip(r, skip)
		return nil, nil, false
	}
	images := standaloneGateImages(t)
	if len(images) == 0 {
		FinishScanSkip(r, SkipNoImageChanges)
		return nil, nil, false
	}
	v := d.Scan.Judge(ctx, GateRequest{
		EnvID: t.EnvID, Subject: t.Scan.Subject, SubjectKind: "stack", Images: images,
		Pull: d.gatePull(t.EnvID), Caller: t.Scan.Caller, Automatic: t.Scan.Automatic, Override: t.Scan.Override,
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

// standaloneGateImages are the images of a standalone deploy the gate is asked about (D-20): the services whose pinned image
// differs from the image their running container runs, and the services the host does not run yet. A service whose
// container the up leaves alone, or whose image is the one it runs, is not sent. One image is sent once, whatever number of
// services share it, in service-name order. Each carries the node the pre-pull put it on and the reference the up then uses,
// so the digest scanned is the digest deployed.
func standaloneGateImages(t standaloneTail) []GateImage {
	running := standaloneCurrent(t.Live.Containers)
	seen := map[string]bool{}
	var out []GateImage
	for _, name := range t.Project.ServiceNames() {
		ref := t.Pins[name]
		if ref == "" || t.Project.Services[name].Image == "" || seen[ref] {
			continue
		}
		if run, ok := running[name]; ok && (standaloneAction(t.Diff, name) == "unchanged" || sameImageNow(ref, run)) {
			continue
		}
		seen[ref] = true
		pin := t.Pinned.Pins[name]
		img := GateImage{Service: name, Ref: ref, Local: pin.Action == stacks.PinLocal || imageIDRe.MatchString(ref), Nodes: []string{t.NodeID}}
		for _, pl := range pin.Platforms {
			img.Platforms = append(img.Platforms, platformText(pl))
		}
		out = append(out, img)
	}
	return out
}
