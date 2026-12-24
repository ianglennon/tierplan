// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/redact"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/swarmops"
)

// A service create or edit from the Services page that switches the image to a new digest, in an environment the scan gate
// checks (phase 35, Gap 1, GATE-01), runs as a job: the route makes the synchronous attempt it always made, and when the
// attempt reaches the gate's seam before it has written anything it hands the write to a job. The job holds the environment's
// operation lock, resolves the image once, asks the gate about that exact pinned reference and writes it. The route never waits
// for the gate inside the request, which may take up to vulnscan.GateBudget.

const (
	// serviceJobKind is the kind of the job of a gated service create or edit.
	serviceJobKind = "service_write"

	// The modes of a service job.
	serviceModeCreate = "create"
	serviceModeEdit   = "edit"

	// The keys of a service job's meta. None of them holds a spec, an object, a value or a reason.
	metaServiceMode = "mode"
	metaServiceName = "service"
	metaServiceID   = "serviceId"
	metaServiceBy   = "by"

	// The items of a service job: the scan is stackops.ItemScan.
	itemServiceImage = "image"
	itemServiceWrite = "service"

	// serviceStageStart is the item a failure ends before the gate has been reached: the write's own refusals (the service
	// changed, an object is missing, the caller may not make it) are the write's, and only a lookup that could not resolve the
	// image fails the image item.
	serviceStageStart = itemServiceWrite

	problemServiceJobNotFound = "service_job_not_found"
	// problemJobPastScan is the 409 of a cancel that came when the scan was over: the write is being made and is never cut short.
	problemJobPastScan = "job_past_scan"

	// serviceResultProblem is the key of an item's result that holds the problem of a failed write as JSON.
	serviceResultProblem = "problem"
	// serviceResultBody is the key of the finished service item's result that holds what a synchronous write answers, as JSON.
	serviceResultBody = "body"
)

// errServiceScanNeeded is what the gate's seam answers in the route's synchronous attempt: the write would switch the image in
// an environment the gate checks, and nothing has been written. The route then hands the write to a job.
var errServiceScanNeeded = errors.New("api: the service write switches the image and the gate asks first")

// serviceGateRefused is the error the job's scan step returns when the gate refused the image: it carries the verdict, whose
// code, sentence and refused keys the failed scan item keeps (D-17).
type serviceGateRefused struct{ verdict stackops.GateVerdict }

func (e *serviceGateRefused) Error() string {
	return "api: the gate refused the service write: " + e.verdict.Code
}

// errServiceScanCancelled is what the scan step returns when a person cancelled the job, or the server is stopping, before the
// gate let the write go on. Both end the scan item cancelled, as the job hub ends an unfinished item on either; the item's
// message says which (serviceScanCancelMessage).
var errServiceScanCancelled = errors.New("api: the scan of the service write was cancelled")

// errServiceJobPanicked is what a job that panicked fails with.
var errServiceJobPanicked = errors.New("api: the service write job panicked")

// serviceWritten is what a write did, as far as it got, for either mode.
type serviceWritten struct {
	serviceID, name string
	// changed is true when an edit's spec differed from the service's current one.
	changed bool
	swarmops.Outcome
}

// serviceWrite is a create or an edit to run as a job: the mode, the write to run, and how its audit row reads.
type serviceWrite struct {
	mode string
	// name is the service's name: the one an edit is about, the one a create asks for. It names the lock's holder.
	name string
	// serviceID is what the request called the service: an edit's path value, empty for a create.
	serviceID string
	userAgent string
	// objects are the staged objects of the write. The job owns them and clears their values when it ends.
	objects []swarmops.StagedObject
	// override is the person's reasoned override, held here and in no job meta, item or result: it goes to the gate, which
	// audits it as vuln.override_used (D-15).
	override *stackops.GateOverride
	// run sends the write once from a manager's client.
	run func(ctx context.Context, sd swarmops.Deps, c *dockerx.Client) (serviceWritten, error)
	// action is the audit action of the mode (audit.ActionServiceCreated for a create, audit.ActionServiceUpdated for an edit),
	// which the job writes once when the write ends, and details the row's details for a code.
	action  string
	details func(o serviceWritten, code string) map[string]string
	// problem words the error of the write as the synchronous route does.
	problem func(ctx context.Context, d ServicesDeps, envID string, err error) (string, error)
}

// asked is what the audit row names the service by when the write made none: an edit's path value, a create's name.
func (w *serviceWrite) asked(o serviceWritten) string {
	if w.mode == serviceModeEdit {
		return w.serviceID
	}
	if o.name == "" {
		return "(unnamed)"
	}
	return o.name
}

// serviceWriteBody is the result a job keeps for a finished write, whichever the mode: what a create answers.
func serviceWriteBody(o serviceWritten) ServiceCreateBody {
	return ServiceCreateBody{
		ID: o.serviceID, Name: o.name, Image: o.Image.Ref, Digest: o.Image.Digest, Pinned: o.Image.Pinned, Warnings: nonNil(o.Warnings),
		Steps: stepBodies(o.Steps), Cleanup: ServiceCleanupBody{Removed: objectBodies(o.Cleanup.Removed), NotRemoved: objectBodies(o.Cleanup.NotRemoved)},
	}
}

// gatedServiceDeps sets the seam of the synchronous attempt on sd when the environment is checked, and says so. The seam stops
// the attempt before it writes, with errServiceScanNeeded. An environment that is checked but cannot run a job is refused: a
// write is never made ungated.
func gatedServiceDeps(ctx context.Context, d ServicesDeps, envID string, sd *swarmops.Deps) (gated bool, err error) {
	if d.Scan == nil || !d.Scan.Policy(ctx, envID).Gated {
		return false, nil
	}
	if d.Jobs == nil || d.Locks == nil {
		d.Log.Error("an environment is checked for vulnerabilities but the service routes cannot run a job", "environment", envID)
		return false, huma.Error500InternalServerError("internal error")
	}
	sd.Gate = func(context.Context, swarmops.ImageSwitch) error { return errServiceScanNeeded }
	return true, nil
}

// serviceWriteRun is one running service job.
type serviceWriteRun struct {
	d     ServicesDeps
	p     *rbac.Principal
	envID string
	w     *serviceWrite
	// reqCtx is the request's context without its cancellation: the audit rows and the dependencies of the write keep the
	// caller's address.
	reqCtx context.Context
	r      *jobs.Reporter
	jctx   context.Context

	release func()
	ready   chan struct{}

	// stage is the item the write has reached: it names the item a failure ends.
	stage string
	// ledger is what the gate pulled on the nodes: what its verdict says it pulled, and what its pull callback did, which is known
	// even when the gate never answers. ledgerMu guards it, as the gate may pull on several nodes at once.
	ledgerMu sync.Mutex
	ledger   []stackops.PulledImage
	// scanned is true once the scan step ended with a verdict that lets the write go on.
	scanned bool
	// unlockAllocation frees the allocation lock the write holds for its staged subnets.
	unlockAllocation func()

	endOnce sync.Once
	// settled is set once the job's audit row is written: a panic after that has nothing left to clean up, and the hub settles the
	// items that did not end.
	settled atomic.Bool
}

// startServiceWrite takes the environment's operation lock, starts the job of the write and answers its ID. The lock is the
// job's from then on: it frees it before the job reads as finished. A held environment is 409, as for a stack operation.
func startServiceWrite(ctx context.Context, d ServicesDeps, p *rbac.Principal, envID string, w *serviceWrite) (string, error) {
	envName := envID
	if env := httpx.EnvFrom(ctx); env != nil {
		envName = env.Name
	}
	release, held, ok := d.Locks.TryAcquire(envID, stackops.Holder{
		Kind: stackops.HolderKindServiceWrite, Workload: w.name, By: p.Name, Started: time.Now().UTC(),
	})
	if !ok {
		return "", operationLocked(envName, held)
	}
	run := &serviceWriteRun{d: d, p: p, envID: envID, w: w, reqCtx: context.WithoutCancel(ctx), release: release, ready: make(chan struct{}), stage: serviceStageStart}
	meta := map[string]string{metaServiceMode: w.mode, metaServiceName: w.name, metaServiceBy: p.Name}
	if w.serviceID != "" {
		meta[metaServiceID] = w.serviceID
	}
	verb := "Update"
	if w.mode == serviceModeCreate {
		verb = "Create"
	}
	job, err := d.Jobs.StartFor(ctx, jobs.Spec{
		Kind: serviceJobKind, EnvID: envID, Owner: stackJobOwner(p), Meta: meta,
		Items: []jobs.ItemSpec{
			{ID: itemServiceImage, Label: "Look up the image", Kind: stackops.KindStep},
			{ID: stackops.ItemScan, Label: "Check for vulnerabilities", Kind: stackops.KindStep},
			{ID: itemServiceWrite, Label: verb + " the service", Kind: stackops.KindStep},
		},
	}, run.run)
	switch {
	case errors.Is(err, jobs.ErrTooMany):
		run.end()
		return "", httpx.TooManyJobs(problemTooManyDeploys, "You already have 5 jobs running. Wait for one to finish.")
	case errors.Is(err, jobs.ErrNotRecorded):
		// The hub has logged it. The start helper words the answer (D-08).
		run.end()
		return "", httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Service changes are not available right now.")
	case err != nil:
		run.end()
		d.Log.Error("could not start the job of a service write", "environment", envID, "service", w.name, "error", err)
		return "", huma.Error500InternalServerError("internal error")
	}
	// The job owns the lock now, and the holder can name it.
	d.Locks.Attach(envID, job.ID)
	close(run.ready)
	return job.ID, nil
}

// end frees what the job holds: the operation lock, the allocation lock and the values of the staged objects. It is safe to
// call again. The job calls it before it ends its last item, so the lock is free before the job reads as finished.
func (j *serviceWriteRun) end() {
	j.endOnce.Do(func() {
		if j.unlockAllocation != nil {
			j.unlockAllocation()
		}
		for _, o := range j.w.objects {
			clear(o.Data)
		}
		if j.release != nil {
			j.release()
		}
	})
}

// run is the job: the write, with the scan step at the gate's seam, then its audit row and the ending of the last item.
func (j *serviceWriteRun) run(jctx context.Context, r *jobs.Reporter) {
	defer j.end()
	j.r, j.jctx = r, jctx
	select {
	case <-j.ready:
	case <-jctx.Done():
		return
	}
	// Nobody is left to ask who cancelled once the job has ended and been audited.
	defer j.d.cancels.forget(r.JobID())
	r.Update(itemServiceImage, func(it *jobs.Item) { it.State = jobs.ItemRunning })

	// A panic anywhere below ends the job as any other failure does: what the gate pulled is removed, the items end and one audit
	// row is written, before the lock is freed. It is logged and not raised again: the hub would only log it and settle a job whose
	// items have all ended.
	var out serviceWritten
	defer func() {
		if v := recover(); v != nil {
			j.d.Log.Error("a service job panicked", "job", r.JobID(), "environment", j.envID, "service", j.w.name, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
			if !j.settled.Load() {
				j.fail(out, errServiceJobPanicked)
			}
		}
	}()

	// Only the scan runs under the job's own context, so a cancel can never cut a write half way. What comes before the gate (the
	// reads and the image's lookup) has the time a synchronous write has, and does not depend on the gate's own 15 minutes: the
	// write itself starts its own clock, of a write timeout, once the gate has let go (swarmops.Deps.WriteBudget), however long the
	// lookup and the scan took. It keeps running when the job is cancelled.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(jctx), writeTimeout)
	defer cancel()
	sd := applyDeps(j.reqCtx, j.d, j.p, j.envID, j.w.userAgent)
	sd.Gate = j.scanStep
	sd.WriteBudget = writeTimeout
	err := j.d.Aggregator.WriteOnManager(wctx, j.envID, func(c *dockerx.Client) error {
		var e error
		out, e = j.w.run(wctx, sd, c)
		return e
	})
	if j.unlockAllocation != nil {
		j.unlockAllocation()
		j.unlockAllocation = nil
	}
	if err != nil {
		j.fail(out, err)
		return
	}
	if !j.scanned {
		// The tag now resolves to the digest the service runs: nothing was switched, so nothing was asked.
		r.Finish(itemServiceImage, jobs.ItemDone, "", "", map[string]string{"ref": out.Image.Ref})
		stackops.FinishScanSkip(r, stackops.SkipNoImageChanges)
	}
	refreshClusters(j.reqCtx, j.d, j.envID)
	auditServiceAction(j.reqCtx, j.d, j.p, j.envID, j.w.userAgent, j.w.action, out.serviceID, j.w.asked(out), j.w.details(out, actionDone), actionDone)
	j.settled.Store(true)
	result := map[string]string{"serviceId": out.serviceID}
	body := serviceWriteBody(out)
	putJSON(result, serviceResultBody, body)
	stored := maps.Clone(result)
	putJSON(stored, serviceResultBody, storedWriteBody(body, storedMask(out)))
	r.StoreResult(itemServiceWrite, stored)
	// The lock is free before the job reads as finished.
	j.end()
	r.Finish(itemServiceWrite, jobs.ItemDone, "", "", result)
}

// scanStep is the job's scan step, called by the write at the gate's seam: the image is resolved and nothing is written. It
// ends the image item, asks the gate about the exact reference the write will send, and answers nil when the write may go on.
func (j *serviceWriteRun) scanStep(_ context.Context, sw swarmops.ImageSwitch) error {
	r := j.r
	r.Finish(itemServiceImage, jobs.ItemDone, "", "", map[string]string{"ref": sw.Ref})
	j.stage = stackops.ItemScan
	r.Update(stackops.ItemScan, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	// finish ends the scan item once the write may go on; until then it stays running, for a failure to end.
	var finish func()
	switch pol := j.policy(); {
	case j.d.Scan == nil:
		finish = func() { stackops.FinishScanSkip(r, stackops.SkipGateOff) }
	case !pol.Gated:
		skip := pol.Skip
		if skip == "" {
			skip = stackops.SkipScanningOff
		}
		finish = func() { stackops.FinishScanSkip(r, skip) }
	default:
		v := j.d.Scan.Judge(j.jctx, stackops.GateRequest{
			EnvID: j.envID, Subject: sw.Service, SubjectKind: "service",
			Images: []stackops.GateImage{{Service: sw.Service, Ref: sw.Ref, Constraints: sw.Constraints, Platforms: sw.Platforms}},
			Pull:   j.pull(sw), Override: j.w.override, Caller: stackops.Caller{Principal: j.p, Actor: j.p.Name, AuditActor: j.p.AuditActor()},
		}, r)
		j.addPulled(v.Pulled...)
		letGo := v.Outcome == stackops.GatePassed || v.Outcome == stackops.GateWarned || v.Outcome == stackops.GateOverridden
		switch {
		case v.Outcome == stackops.GateRefused:
			return &serviceGateRefused{verdict: v}
		case !letGo || j.jctx.Err() != nil:
			return errServiceScanCancelled
		}
		finish = func() { stackops.FinishScanOutcome(r, v) }
	}
	// A cancel that came while the environment was found not to be checked (or the gate was off) stops the job as it does one that
	// came during the scan: the write has not begun, so nothing is left to undo.
	if j.jctx.Err() != nil {
		return errServiceScanCancelled
	}
	// The staged networks with a subnet are checked and made under the allocation lock, which is never held while the gate
	// scans: it is taken here, after the verdict, and the subnets are checked again against what the swarm holds now.
	j.unlockAllocation = lockStagedSubnets(j.d, j.envID, j.w.objects)
	if err := stagedOverlapGate(j.reqCtx, j.d, j.envID, j.w.objects); err != nil {
		return err
	}
	// The last place a cancel is honoured: from the next line on the scan item is over, and a cancel is answered 409 job_past_scan.
	if j.jctx.Err() != nil {
		return errServiceScanCancelled
	}
	finish()
	j.scanned = true
	j.stage = itemServiceWrite
	r.Update(itemServiceWrite, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	return nil
}

// policy is what the gate says about the environment now, the zero policy when there is no gate.
func (j *serviceWriteRun) policy() stackops.GatePolicy {
	if j.d.Scan == nil {
		return stackops.GatePolicy{}
	}
	return j.d.Scan.Policy(j.jctx, j.envID)
}

// pull is the pull the gate is handed for an image no node holds: it asks the node the gate chose whether it has the image and
// pulls it with the credential the write's lookup chose when it does not, answering true only when the node lacked it. The
// header is read here and nowhere else: it is in no item, output line, log line, result or request field.
func (j *serviceWriteRun) pull(sw swarmops.ImageSwitch) func(ctx context.Context, nodeID, ref string) (bool, error) {
	return func(ctx context.Context, nodeID, ref string) (bool, error) {
		if ref != sw.Ref {
			return false, nil // the gate is only ever asked for the image of this write
		}
		absent := false
		err := j.d.Aggregator.WriteOnNode(ctx, j.envID, nodeID, func(c *dockerx.Client) error {
			if _, _, e := c.ImageDetail(ctx, ref); dockerx.IsNotFound(e) {
				absent = true
			}
			if !absent {
				return nil
			}
			_, e := c.ImagePull(ctx, ref, dockerx.PullOptions{EncodedAuth: sw.Auth}, nil)
			return e
		})
		if err != nil {
			return false, err
		}
		if absent {
			j.addPulled(stackops.PulledImage{NodeID: nodeID, Ref: ref})
		}
		return absent, nil
	}
}

// addPulled puts images the gate pulled in the ledger, each node and reference once.
func (j *serviceWriteRun) addPulled(images ...stackops.PulledImage) {
	j.ledgerMu.Lock()
	defer j.ledgerMu.Unlock()
	for _, img := range images {
		if !slices.Contains(j.ledger, img) {
			j.ledger = append(j.ledger, img)
		}
	}
}

// pulled is what the gate pulled so far, as a copy.
func (j *serviceWriteRun) pulled() []stackops.PulledImage {
	j.ledgerMu.Lock()
	defer j.ledgerMu.Unlock()
	return slices.Clone(j.ledger)
}

// fail ends the job after a write that did not go through, in the one way every ending shares: the images the gate pulled are
// removed again before the lock is freed (a write that never reached the service keeps nothing), the failed item says why, the
// items after it are skipped, and one audit row records the attempt. A refusal ends the scan item with the verdict's code,
// sentence and result; a cancel ends it cancelled; any other error ends the item the write had reached with the code and the
// problem the synchronous route answers.
func (j *serviceWriteRun) fail(out serviceWritten, err error) {
	var (
		code, message string
		failed        = serviceFailedItem(j.stage, err)
		state         = jobs.ItemFailed
		result        map[string]string
		refusal       *serviceGateRefused
		// worded is the problem of the failure, when it has one.
		worded *ServiceJobProblemBody
	)
	switch {
	case errors.As(err, &refusal):
		code, message = refusal.verdict.Code, refusal.verdict.Message
		result = stackops.ScanVerdictResult(refusal.verdict)
	case errors.Is(err, errServiceScanCancelled):
		code, message, state = jobs.CodeCancelled, serviceScanCancelMessage(j.jctx), jobs.ItemCancelled
	default:
		var problem error
		var hm *huma.ErrorModel
		if j.stage == stackops.ItemScan && errors.As(err, &hm) {
			// The recheck of the staged subnets answers the problem the synchronous route answers, as it is.
			code, problem = hm.Type, hm
		} else {
			code, problem = j.w.problem(j.reqCtx, j.d, j.envID, err)
		}
		problem = withCleanup(problem, j.verb(), out.name, out.Cleanup)
		message = serviceFailureSentence(code, j.w.mode)
		result = map[string]string{}
		pb := problemBody(problem)
		worded = &pb
		putJSON(result, serviceResultProblem, pb)
	}

	// Before the lock is freed, so no other operation meets the images being removed.
	if ledger := j.pulled(); len(ledger) > 0 {
		removed, left := stackops.RemovePulled(j.reqCtx, j.d.Aggregator, j.envID, ledger, j.d.Log)
		result = mergeStringMaps(result, stackops.ScanPulledResult(removed, left, j.nodeNames()))
	}
	cancelledBy := j.d.cancels.take(j.r.JobID())
	if j.w.mode != serviceModeEdit || code != codeServiceNotFound {
		details := j.w.details(out, code)
		if code == jobs.CodeCancelled && cancelledBy != "" && cancelledBy != j.p.Name {
			// Someone else with services.control stopped the change: the row says so, as a stack deploy's does.
			details["cancelledBy"] = cancelledBy
		}
		auditServiceAction(j.reqCtx, j.d, j.p, j.envID, j.w.userAgent, j.w.action, out.serviceID, j.w.asked(out), details, code)
	}
	j.settled.Store(true)
	if worded != nil {
		stored := maps.Clone(result)
		putJSON(stored, serviceResultProblem, storedProblem(*worded, storedMask(out)))
		j.r.StoreResult(failed, stored)
	}
	// The lock is free before the job reads as finished.
	j.end()
	reached := false
	for _, id := range []string{itemServiceImage, stackops.ItemScan, itemServiceWrite} {
		switch {
		case id == failed:
			reached = true
			j.r.Finish(id, state, code, message, result)
		case !reached && id == itemServiceImage && out.Image.Ref != "":
			j.r.Finish(id, jobs.ItemDone, "", "", map[string]string{"ref": out.Image.Ref})
		default:
			j.r.Finish(id, jobs.ItemSkipped, stackops.CodeNotRun, "", nil)
		}
	}
}

// serviceScanCancelMessage is the sentence of a scan item a cancel ended: a server that is stopping (the job's context ended
// with jobs.ErrHubClosed as its cause, which only jobs.Hub.Close sets) and a person's cancel both leave the write unstarted, and
// the sentence tells which one it was.
func serviceScanCancelMessage(ctx context.Context) string {
	if jobs.Closing(ctx) {
		return "TierPlan stopped while the image was being checked. Nothing was changed."
	}
	return "Cancelled while the image was being checked. Nothing was changed."
}

// serviceFailedItem is the item a failure ends, given the stage the job had reached: the scan item for a refusal, a cancel and the
// recheck of the subnets (which stage names), the image item only for an image the lookup could not resolve, and otherwise the
// item the job was on. A refusal that comes before the gate (the service changed, an object is missing) is the write's, not the
// lookup's: the image item reads done when the image was pinned.
func serviceFailedItem(stage string, err error) string {
	var (
		refusal *serviceGateRefused
		unres   *swarmops.ImageUnresolvedError
	)
	switch {
	case errors.As(err, &refusal), errors.Is(err, errServiceScanCancelled):
		return stackops.ItemScan
	case errors.As(err, &unres):
		return itemServiceImage
	}
	return stage
}

// verb is how the problem of a failed write words what was attempted.
func (j *serviceWriteRun) verb() string {
	if j.w.mode == serviceModeCreate {
		return "create"
	}
	return "update"
}

// nodeNames maps a node's ID, as WriteOnNode takes it, to its name for the result of the cleanup, nil when the swarm cannot be asked.
func (j *serviceWriteRun) nodeNames() func(string) string {
	targets, err := j.d.Aggregator.SwarmNodeTargets(context.WithoutCancel(j.reqCtx), j.envID)
	if err != nil {
		return nil
	}
	names := make(map[string]string, len(targets))
	for _, ref := range targets {
		names[ref.ID] = ref.Name
	}
	return func(id string) string { return names[id] }
}

// serviceFailureSentence is the item's own sentence for a failed write: the sentence of a code the deploys share, else one that
// names what was attempted. It never holds Docker's words or a value of the spec; the problem has the detail.
func serviceFailureSentence(code, mode string) string {
	if m := stackops.CodeMessage(code); m != "" {
		return m
	}
	if mode == serviceModeCreate {
		return "The service could not be created."
	}
	return "The service could not be updated."
}

// mergeStringMaps is a with the entries of b added; a is not changed.
func mergeStringMaps(a, b map[string]string) map[string]string {
	out := make(map[string]string, len(a)+len(b))
	maps.Copy(out, a)
	maps.Copy(out, b)
	return out
}

// problemBody is the problem a failed write answers, as the job's GET body shows it.
func problemBody(problem error) ServiceJobProblemBody {
	m, ok := problem.(*huma.ErrorModel)
	if !ok {
		return ServiceJobProblemBody{Status: http.StatusInternalServerError, Type: "about:blank", Detail: "internal error"}
	}
	out := ServiceJobProblemBody{Status: m.Status, Type: m.Type, Detail: m.Detail}
	for _, e := range m.Errors {
		if e != nil {
			out.Errors = append(out.Errors, ServiceJobProblemError{Location: e.Location, Message: e.Message})
		}
	}
	return out
}

// storedMask hides what a kept copy of a write's result may not hold, whoever started the write: the result the hub holds shows
// Docker's words as they are to a starter with secrets.reveal, but the record outlives the job by days and that permission may
// be gone by then (D-47).
func storedMask(out serviceWritten) func(string) string {
	if out.Mask != nil {
		return out.Mask
	}
	return redact.MaskTokens
}

// storedProblem is b as the record keeps it. The texts are masked before they are encoded, since a value can read differently
// as JSON.
func storedProblem(b ServiceJobProblemBody, mask func(string) string) ServiceJobProblemBody {
	b.Detail = mask(b.Detail)
	b.Errors = slices.Clone(b.Errors)
	for i := range b.Errors {
		b.Errors[i].Message = mask(b.Errors[i].Message)
	}
	return b
}

// storedWriteBody is b as the record keeps it: only its warnings hold Docker's words.
func storedWriteBody(b ServiceCreateBody, mask func(string) string) ServiceCreateBody {
	b.Warnings = slices.Clone(b.Warnings)
	for i := range b.Warnings {
		b.Warnings[i] = mask(b.Warnings[i])
	}
	return b
}

// putJSON sets key to v as JSON, and removes it when v cannot be encoded.
func putJSON(m map[string]string, key string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		delete(m, key)
		return
	}
	m[key] = string(raw)
}

// ServiceJobPathInput is the path of a job of a service write.
type ServiceJobPathInput struct {
	EnvironmentPathInput
	JobID string `path:"jobId" doc:"The job ID the create or apply answered with"`
}

// ServiceJobProblemError is one entry of a failed write's problem: where it is and what it says.
type ServiceJobProblemError struct {
	Location string `json:"location" doc:"What the entry is about: reason, removed, notRemoved, a spec path or a field"`
	Message  string `json:"message" doc:"The entry: for removed and notRemoved, kind:name of an object the write made and then removed or could not remove"`
}

// ServiceJobProblemBody is the problem a failed write answers, which the synchronous route would have answered with.
type ServiceJobProblemBody struct {
	Status int                      `json:"status" doc:"The HTTP status the synchronous route would have answered with"`
	Type   string                   `json:"type" doc:"The problem's code, as the audit row records it"`
	Detail string                   `json:"detail" doc:"The sentence of the problem, with what was removed again"`
	Errors []ServiceJobProblemError `json:"errors,omitempty" doc:"The reason on its own and the objects removed or left, as the synchronous problem lists them"`
}

// ServiceJobBody is the job of a service create or edit that the gate checks first, as the page shows it.
type ServiceJobBody struct {
	ID         string                 `json:"id" doc:"The job ID"`
	Mode       string                 `json:"mode" enum:"create,edit" doc:"create for a new service, edit for an update of one"`
	Service    string                 `json:"service" doc:"The service's name"`
	ServiceID  string                 `json:"serviceId,omitempty" doc:"Left out until known: the service's ID. An edit has it from the start, a create once the service is made"`
	StartedBy  string                 `json:"startedBy" doc:"Who started the write, as a name"`
	State      string                 `json:"state" enum:"running,done,partial,failed,cancelled" doc:"running until every step has ended, then done when every step is. A write that is stopped after its image was looked up (refused by the gate, cancelled, or failed) reads partial, not failed or cancelled, because the image step is done: the reason is the code of the scan or service step (vuln_blocked, vuln_unverified, cancelled, or the write's own code)"`
	CreatedAt  string                 `json:"createdAt" doc:"When the job started, RFC 3339 UTC"`
	FinishedAt string                 `json:"finishedAt" doc:"When the job ended, RFC 3339 UTC, empty while it runs"`
	Items      []StackJobItemBody     `json:"items" doc:"The steps, in order: image (the tag resolved to a digest), scan (the vulnerability check, with one sub-step scan:<image> for each image checked) and service (the write)"`
	Output     []StackJobOutputLine   `json:"output" doc:"The output log, oldest first"`
	Problem    *ServiceJobProblemBody `json:"problem,omitempty" doc:"Left out unless a step failed for a reason other than the gate: the problem the synchronous route would have answered, with the objects the write made and removed again. Only the person who started the job is shown it"`
	Result     *ServiceCreateBody     `json:"result,omitempty" doc:"Left out until the write is done: what a synchronous write answers, as a create answers it (for an edit, id and name are the service's). Its warnings are only the starter's: another reader gets an empty list"`
}

// ServiceJobOutput wraps ServiceJobBody for huma.
type ServiceJobOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         ServiceJobBody
}

// serviceJobBody is a job of a service write as the route shows it. full says the reader is the person who started the job: only
// that person is shown Docker's words (the problem's detail and errors, the warnings, and the item results that hold them). Any
// other reader holds services.control but not necessarily secrets.reveal, which the write was judged on, so they get the states,
// codes and sentences of the items and nothing the scrub would have kept from the starter alone.
func serviceJobBody(j jobs.Job, output []jobs.Output, full bool) ServiceJobBody {
	b := ServiceJobBody{
		ID: j.ID, Mode: j.Meta[metaServiceMode], Service: j.Meta[metaServiceName], ServiceID: j.Meta[metaServiceID], StartedBy: j.Meta[metaServiceBy],
		State: j.State, CreatedAt: rfc3339(j.CreatedAt), FinishedAt: rfc3339(j.FinishedAt),
		Items: make([]StackJobItemBody, 0, len(j.Items)), Output: make([]StackJobOutputLine, 0, len(output)),
	}
	for _, it := range j.Items {
		item := stackJobItemBody(it)
		if full {
			if raw := it.Result[serviceResultProblem]; raw != "" && b.Problem == nil {
				var pb ServiceJobProblemBody
				if json.Unmarshal([]byte(raw), &pb) == nil {
					b.Problem = &pb
				}
			}
		} else {
			item.Result = withoutKeys(item.Result, serviceResultProblem, serviceResultBody)
		}
		b.Items = append(b.Items, item)
		if it.ID != itemServiceWrite {
			continue
		}
		if id := it.Result["serviceId"]; id != "" {
			b.ServiceID = id
		}
		var res ServiceCreateBody
		if raw := it.Result[serviceResultBody]; raw != "" && json.Unmarshal([]byte(raw), &res) == nil {
			if !full {
				res.Warnings = []string{}
			}
			b.Result = &res
		}
	}
	for _, o := range output {
		b.Output = append(b.Output, stackJobOutputLine(o))
	}
	return b
}

// withoutKeys is m without the keys, as a copy; m is not changed.
func withoutKeys(m map[string]string, keys ...string) map[string]string {
	out := make(map[string]string, len(m))
	maps.Copy(out, m)
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// serviceJobVisible reports whether the caller may follow the job: it must be a service write of this environment, and the
// caller must have started it or hold services.control on the environment. Anything else is the same 404 as a job that is gone.
func serviceJobVisible(ctx context.Context, d ServicesDeps, p *rbac.Principal, envID string, job jobs.Job) bool {
	if job.Kind != serviceJobKind || job.EnvID != envID {
		return false
	}
	if job.Owner == stackJobOwner(p) {
		return true
	}
	if d.Checker == nil {
		return false
	}
	dec := d.Checker.Check(ctx, p, rbac.Requirement{Perm: rbac.PermServicesControl, Scope: rbac.ScopeEnvironment}, envID)
	return dec.Err == nil && dec.Allowed
}

// serviceJobGone is the 404 of a job the caller may not follow or that has left the server's history.
func serviceJobGone() error {
	return httpx.Problem(http.StatusNotFound, problemServiceJobNotFound,
		"This service change is no longer being followed. Jobs are kept for a while after they end.")
}

// ServiceJobCancelBody is the answer to a cancel: the scan is being stopped.
type ServiceJobCancelBody struct {
	JobID string `json:"jobId" doc:"The job whose scan is being stopped: follow it at GET .../service-jobs/{jobId} until it ends"`
}

// ServiceJobCancelOutput wraps ServiceJobCancelBody for huma.
type ServiceJobCancelOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         ServiceJobCancelBody
}

// scanIsOpen reports whether the job's scan step has yet to end: it is waiting for the image's lookup or the gate is checking.
// A cancel stops nothing after that.
func scanIsOpen(job jobs.Job) bool {
	for _, it := range job.Items {
		if it.ID == stackops.ItemScan {
			return it.State == jobs.ItemWaiting || it.State == jobs.ItemRunning
		}
	}
	return false
}

// registerServiceJobs mounts the read and cancel routes of a service write's job.
func registerServiceJobs(r *httpx.Router, d ServicesDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "getServiceJob", Method: http.MethodGet, Path: "/api/env/{envId}/service-jobs/{jobId}",
		Summary: "A service write's job",
		Description: "The job of a service create or edit that switches the image to a new digest in an environment checked for vulnerabilities (POST /api/env/{envId}/services and .../apply answer 202 with its ID): " +
			"its image, scan and service steps, the gate's sub-step for each image checked, the output, and, once the write is done, the result a synchronous write answers. " +
			"The person who started the job, or anyone with services.control on the environment, may read it. Only the person who started it is shown Docker's own words: " +
			"to any other reader problem is left out, result.warnings is empty, and the problem and body entries of an item's result are left out, so they see the states, codes and sentences of the steps. " +
			"A job that is not a service write of this environment, one the caller may not read, and one that has left the server's history are all 404 service_job_not_found. " +
			"503 jobs_unavailable when the server runs no jobs.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *ServiceJobPathInput) (*ServiceJobOutput, error) {
			p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
			if p == nil || env == nil {
				return nil, huma.Error500InternalServerError("internal error")
			}
			if d.Jobs == nil {
				return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Service changes are not available right now.")
			}
			job, ok := d.Jobs.Get(in.JobID)
			if !ok || !serviceJobVisible(ctx, d, p, env.ID, job) {
				return nil, serviceJobGone()
			}
			return &ServiceJobOutput{CacheControl: "no-store", Body: serviceJobBody(job, outputOf(d.Jobs, job.ID), job.Owner == stackJobOwner(p))}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "cancelServiceJob", Method: http.MethodPost, Path: "/api/env/{envId}/service-jobs/{jobId}/cancel",
		Summary: "Cancel a service write's scan",
		Description: "Stops the scan of a service create or edit that is waiting on the vulnerability check and answers 202 at once; follow the job until it ends. " +
			"The person who started the job, or anyone with services.control on the environment, may cancel it; anyone else gets 404 " + problemServiceJobNotFound + ", as does a job of another environment, of another kind or one that is gone. " +
			"A cancel only stops the scan: nothing is written, and the images the check pulled are removed again. Once the gate has let the write go on, the write is not cut short, and a cancel that comes then is refused with 409 " + problemJobPastScan + " (the check is over and the change is being made) and changes nothing. " +
			"A job that has ended answers 409 " + problemJobFinished + " and nothing changes, so cancelling twice is safe. A cancel is a change and is never retried. " +
			"A job stopped by someone other than the person who started it is audited with cancelledBy, the canceller's name. " +
			"503 jobs_unavailable when the server runs no jobs.",
		Tags: []string{"environments"}, DefaultStatus: http.StatusAccepted,
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *ServiceJobPathInput) (*ServiceJobCancelOutput, error) {
			p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
			if p == nil || env == nil {
				return nil, huma.Error500InternalServerError("internal error")
			}
			if d.Jobs == nil {
				return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Service changes are not available right now.")
			}
			// The same rule as the job's GET: anyone it does not allow gets the 404 of a job that is gone.
			job, ok := d.Jobs.Get(in.JobID)
			if !ok || !serviceJobVisible(ctx, d, p, env.ID, job) {
				return nil, serviceJobGone()
			}
			// Once the scan is over the write is made and never cut short, so a cancel could change nothing: it is refused rather
			// than answered 202 and left to look as if it had worked.
			if job.State == jobs.JobRunning && !scanIsOpen(job) {
				return nil, httpx.Problem(http.StatusConflict, problemJobPastScan, "The check is over and the change is being made, so it can't be stopped now.")
			}
			// Who cancelled is noted first: the job can end, and be audited, the moment it is cancelled.
			d.cancels.note(in.JobID, p.Name)
			switch err := d.Jobs.Cancel(in.JobID); {
			case errors.Is(err, jobs.ErrFinished):
				d.cancels.forget(in.JobID)
				return nil, httpx.Problem(http.StatusConflict, problemJobFinished, "This service change has already ended.")
			case errors.Is(err, jobs.ErrNotFound):
				d.cancels.forget(in.JobID)
				return nil, serviceJobGone()
			case err != nil:
				d.cancels.forget(in.JobID)
				d.Log.Error("could not cancel a service write", "job", in.JobID, "error", err)
				return nil, huma.Error500InternalServerError("internal error")
			}
			return &ServiceJobCancelOutput{CacheControl: "no-store", Body: ServiceJobCancelBody{JobID: in.JobID}}, nil
		})
}
