// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/redact"
	"github.com/ianglennon/tierplan/internal/swarmops"
)

// ServiceCreateReviewRequest is the body of the create review route.
type ServiceCreateReviewRequest struct {
	Spec SpecJSON `json:"spec" doc:"The full service spec to create, as Docker states it (Name, Labels, TaskTemplate, Mode, ...), decoded strictly: an unknown field is 422 spec_invalid. A <hidden> placeholder stands for nothing in a new service and is 422 placeholder_unmatched"`
}

// ServiceCreateRequest is the body of the create route: the spec and the objects it names that do
// not exist yet.
type ServiceCreateRequest struct {
	ServiceCreateReviewRequest
	Objects []ServiceStagedObject `json:"objects,omitempty" doc:"The networks, secrets and configs the spec names by name that do not exist yet, with the values to make them from, exactly as for an apply. At most 16 (else 422 too_many_objects). Each is created before the service, and every one is removed again if the service cannot be created"`
	// VulnOverride is a person's reasoned override of a vulnerability refusal of this one write (D-14), as the deploy and
	// update routes take it. It is request scoped: it goes to the gate and is kept nowhere else.
	VulnOverride *VulnOverrideBody `json:"vulnOverride,omitempty" required:"false" doc:"Left out unless a person overrides a vulnerability refusal of this one write: why they accept the risk and the content keys the refusal named. Needs vulns.override on the environment and an environment that allows overrides; refused before anything is read, staged or made with 403 vuln_override_forbidden, 409 vuln_override_not_allowed, 422 vuln_override_reason or 422 vuln_override_keys. The gate judges it again when the write holds the lock, and it is stored nowhere: not in the job, its items or the service.created row. An override sent with a write the gate does not check (the environment is not checked) is checked as above but not used"`
}

// ServiceCreateReviewInput is the path and body of the create review route.
type ServiceCreateReviewInput struct {
	EnvironmentPathInput
	Body ServiceCreateReviewRequest
}

// ServiceCreateInput is the path and body of the create route.
type ServiceCreateInput struct {
	EnvironmentPathInput
	JobStartParams
	IdempotencyParams
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      ServiceCreateRequest
}

// ServiceCreateBody is what a create made.
type ServiceCreateBody struct {
	httpx.JobLink
	JobOutcome
	JobID    string                 `json:"jobId,omitempty" doc:"Left out unless set. Set, with the answer 202, when the image is checked for vulnerabilities first: the create then runs as a job to follow at GET /api/env/{envId}/service-jobs/{jobId}, nothing has been made yet, id is empty, image, digest and pinned say what the job will create, and steps and cleanup are empty"`
	ID       string                 `json:"id" doc:"The ID the swarm gave the new service; empty while a job has yet to make it"`
	Name     string                 `json:"name" doc:"The service's name"`
	Image    string                 `json:"image" doc:"The image the service was created with: tag@sha256:digest when the tag was resolved"`
	Digest   string                 `json:"digest" doc:"The digest the image is pinned to; empty when it names none"`
	Pinned   bool                   `json:"pinned" doc:"True when TierPlan resolved the tag and wrote the digest into the spec"`
	Warnings []string               `json:"warnings" doc:"The manager's warnings about the creation, scrubbed of masked values; empty when there are none"`
	Steps    []ServiceApplyStepBody `json:"steps" doc:"The steps of the create in order: the image, each object created, the service"`
	Cleanup  ServiceCleanupBody     `json:"cleanup" doc:"Empty after a successful create. A failed create answers a problem whose errors carry the same lists"`
}

// ServiceCreateOutput wraps ServiceCreateBody for huma: 201 for a service made at once, 202 for a create that runs as a job
// because the image is checked for vulnerabilities first. Never cached.
type ServiceCreateOutput struct {
	httpx.JobLocation
	JobReplay
	Status       int
	CacheControl string `header:"Cache-Control"`
	Body         ServiceCreateBody
}

// registerServiceCreate mounts the create review and create routes.
func registerServiceCreate(r *httpx.Router, d ServicesDeps) {
	const problems = "Problems, all before anything is created: 409 service_name_taken for a name a service has; 422 image_required for no image; 422 name_invalid for a name that is not 1 to 63 letters, numbers, dot, dash or underscore; " +
		"422 spec_invalid (the decoder's message) for a spec that does not decode strictly into a swarm service spec, or for a secret reference whose SecretName is not the name of the secret its SecretID points at; 422 placeholder_unmatched for a <hidden> in the spec; 422 stack_label_reserved for a com.docker.stack. label; " +
		"422 image_unresolved when the tag cannot be resolved to a digest (a new service is never created unpinned); 409 not_a_swarm for a standalone host; " +
		"403 privileged_service, with each finding in errors, when the caller is below env Admin and the spec asks for host access. "
	httpx.Register(r, huma.Operation{
		OperationID: "reviewServiceCreate", Method: http.MethodPost, Path: "/api/env/{envId}/services/review",
		Summary: "Review a new service",
		Description: "Judges the full spec of a service that does not exist yet and answers what a create would do, without changing Docker. " +
			"The image is required and is resolved to its digest through the manager with the stored registry credential (a failed lookup is imageError, and the spec stays unpinned), and the host-escalation policy runs on the decoded spec a create would forward. " +
			"The answer is the normalised spec (masked for a caller without secrets.reveal), the image, the findings, whether the caller may have them (allowed) and the networks, secrets and configs the spec names that do not exist (missing). " +
			"version is 0 and changed is true. " + problems +
			"Needs services.manage (Env Admin) on the environment. A review is not audited.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermServicesManage, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *ServiceCreateReviewInput) (*ServiceReviewOutput, error) {
			p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
			if p == nil || env == nil {
				return nil, huma.Error500InternalServerError("internal error")
			}
			body, err := reviewServiceCreate(ctx, d, p, env.ID, in)
			if err != nil {
				return nil, err
			}
			return &ServiceReviewOutput{CacheControl: "no-store", Body: body}, nil
		})

	registerStart(r, d.Starts, huma.Operation{
		OperationID: "createService", Method: http.MethodPost, Path: "/api/env/{envId}/services",
		Summary: "Create a service",
		Description: "Creates one standalone service from a full spec, once and never retried; the tasks start in the swarm, so the answer is 201. " +
			"The spec is decoded strictly, the host-escalation policy runs on the whole of it, the image is required and resolved to its digest (a failed lookup is 422 image_unresolved and nothing is created), and one create is sent with the registry credential and without the engine's own registry lookup. " +
			"The networks, secrets and configs in objects are created first, networks then secrets then configs, their IDs are written into the spec's references, and then the service is created; each is audited as network.created, secret.created or config.created with source service_apply, never with a value. " +
			"If the service cannot be created, every object this request made is removed again in reverse order (audited with source service_apply_cleanup); the problem's detail says so and its errors carry the reason on its own (location reason) and the objects as removed and notRemoved, each as kind:name. " +
			"A staged network is read back after its create until the swarm has allocated it: one still not allocated after about 20 seconds is removed again by its ID, the objects made before it are removed as for any failed object create, no service is created or updated and the answer is 422 network_not_allocated naming the network; the audit log holds network.created with code not_allocated (source service_apply) and network.removed with source allocation_check, and the step of that network carries the code not_allocated. " +
			"Also 422 objects_missing for a network, secret or config the spec names that does not exist and was not sent in objects, 422 spec_rejected, with Docker's words, for a spec Docker refuses, 422 too_many_objects for more than 16 objects, 422 object_duplicate for the same kind and name twice, the name, value, labels, templating and subnet problems of the secrets, configs and networks routes for a bad object, 409 name_taken when an object's name exists already, and 403 object_permission, before anything is created, for a caller without networks.manage, secrets.manage or configs.manage for a kind it would create. " + problems +
			"No answer, error or audit row carries a value of the environment, the command line, the health check, the log options or the volume driver options for a caller without secrets.reveal, or the value of a staged secret or config. " +
			"A create the gate refused (vuln_blocked or vuln_unverified) can be sent again with vulnOverride, a reason and the refused keys. It is checked before anything is read, staged or written, in this order: 403 vuln_override_forbidden without vulns.override on the environment, 409 vuln_override_not_allowed where overrides are off or no gate is wired, 422 vuln_override_reason for a blank reason or one over 500 characters once trimmed, 422 vuln_override_keys for no key, more than 200 or one that does not parse. The gate judges the override again when the write holds the lock and audits it as vuln.override_used; the reason is kept nowhere else. " +
			"Needs services.manage (Env Admin) on the environment. Every attempt is audited as service.created, with result failure and the code when it was refused. " +
			"A spec that sets the label tierplan.component, on the service or on its container, is refused 422 ingress_component_label before anything is created: the label is TierPlan's own for its ingress objects. " +
			"In an environment checked for vulnerabilities (scanning on, with an agent where one is needed), a create answers 202 with jobId and nothing made yet: it runs as a job to follow at GET /api/env/{envId}/service-jobs/{jobId}, which holds the environment's operation lock (409 when another operation holds it, 429 too_many_deploys at the limit of running jobs), resolves the image once, has it checked for vulnerabilities and then makes the objects and the service with that same pinned reference; the job writes the service.created row. Every refusal above that is read before anything is made is still answered here. An environment that is not checked and a server with no gate answer 201 as before, with no jobId. " +
			"At most 5 jobs of one user run at once, and at most 3 for one API token (429 too_many_deploys with Retry-After; the detail says when the limit is the token's). " +
			"503 jobs_unavailable with Retry-After when the job cannot be recorded, and nothing is made. " +
			"wait only matters when the answer carries a jobId: a create that needs no job answers 201 at once, as without wait.",
		Tags: []string{"environments"}, DefaultStatus: http.StatusCreated, MaxBodyBytes: maxApplyBody,
		Responses: map[string]*huma.Response{
			"202": {
				Description: "The image is checked for vulnerabilities first: the create runs as a job (jobId)",
				Headers:     createServiceAcceptedHeaders(),
				Content: map[string]*huma.MediaType{"application/json": {
					Schema: r.API().OpenAPI().Components.Schemas.Schema(reflect.TypeFor[ServiceCreateBody](), true, "ServiceCreateBody"),
				}},
			},
			// Two success answers make huma leave out the default error answer it adds for one, so it is stated here.
			"default": {
				Description: "Error",
				Content: map[string]*huma.MediaType{"application/problem+json": {
					Schema: r.API().OpenAPI().Components.Schemas.Schema(reflect.TypeFor[huma.ErrorModel](), true, "ErrorModel"),
				}},
			},
		},
	}, rbac.Requirement{Perm: rbac.PermServicesManage, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *ServiceCreateInput) (*ServiceCreateOutput, error) {
			p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
			if p == nil || env == nil {
				return nil, huma.Error500InternalServerError("internal error")
			}
			body, err := createService(ctx, d, p, env.ID, in)
			if err != nil {
				return nil, err
			}
			status := http.StatusCreated
			if body.JobID != "" {
				status = http.StatusAccepted
			}
			return &ServiceCreateOutput{Status: status, CacheControl: "no-store", Body: body}, nil
		})
}

// reviewServiceCreate judges a new service's spec inside one cluster read: it only reads, so a read
// that has to be run again on another manager is safe.
func reviewServiceCreate(ctx context.Context, d ServicesDeps, p *rbac.Principal, envID string, in *ServiceCreateReviewInput) (ServiceReviewBody, error) {
	if _, sets := specSetsComponentLabel(in.Body.Spec); sets {
		return ServiceReviewBody{}, componentLabelError()
	}
	if err := requireSwarm(ctx, d, envID); err != nil {
		return ServiceReviewBody{}, err
	}
	caller := swarmops.Caller{Principal: p, Reveal: redact.CanReveal(ctx, d.Checker, p, envID)}
	hp := swarmops.HostPolicy{ManagerAllowsPrivileged: true}
	if mp, err := d.Clusters.ManagerPolicy(ctx, envID); err == nil && mp.Known {
		hp = swarmops.HostPolicy{ManagerAllowsPrivileged: mp.PrivilegedServices, ReadOnly: mp.ReadOnly}
	}
	readCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	var res swarmops.ReviewResult
	err := d.Clusters.ClusterRead(readCtx, envID, func(c *dockerx.Client) error {
		var e error
		res, e = swarmops.ReviewCreate(readCtx, swarmopsDeps(d), swarmops.CreateInput{
			EnvID: envID, Client: c, Spec: json.RawMessage(in.Body.Spec), Caller: caller, HostPolicy: hp,
		})
		return e
	})
	if err != nil {
		_, problem := serviceWriteProblem(ctx, d, envID, problemCreateFailed, err)
		return ServiceReviewBody{}, problem
	}
	return reviewBody(d, envID, res)
}

// createService makes one service. The write is sent and seen through, so a browser that goes away
// while it runs does not turn a service that was made into a failure.
func createService(ctx context.Context, d ServicesDeps, p *rbac.Principal, envID string, in *ServiceCreateInput) (ServiceCreateBody, error) {
	if name, sets := specSetsComponentLabel(in.Body.Spec); sets {
		// Refused before anything is staged or sent, and audited like every other refused create.
		if name == "" {
			name = "(unnamed)"
		}
		auditServiceAction(ctx, d, p, envID, in.UserAgent, audit.ActionServiceCreated, "", name,
			map[string]string{"name": name, "image": "", "digest": "", "objects": "0", "code": problemIngressComponentLabel}, problemIngressComponentLabel)
		return ServiceCreateBody{}, componentLabelError()
	}
	// An override the API could never honour is refused before anything is staged, judged, made or started (D-15). The gate
	// checks it again when the write holds the lock.
	if err := checkVulnOverride(ctx, d.Checker, d.Scan, p, envID, in.Body.VulnOverride); err != nil {
		return ServiceCreateBody{}, err
	}
	objects, err := stagedObjects(in.Body.Objects)
	if err != nil {
		return ServiceCreateBody{}, err
	}
	// The values of the staged objects are cleared when the route is done with them, unless a job took them over.
	handedOff := false
	defer func() {
		if handedOff {
			return
		}
		for _, o := range objects {
			clear(o.Data)
		}
	}()
	if err := requireSwarm(ctx, d, envID); err != nil {
		return ServiceCreateBody{}, err
	}
	defer lockStagedSubnets(d, envID, objects)()
	if err := stagedOverlapGate(ctx, d, envID, objects); err != nil {
		return ServiceCreateBody{}, err
	}
	caller := swarmops.Caller{Principal: p, Reveal: redact.CanReveal(ctx, d.Checker, p, envID)}
	// The objects and the service are several writes with no lock, counted while they run (D-19).
	defer d.Inflight.Begin()()
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	sd := applyDeps(writeCtx, d, p, envID, in.UserAgent)
	gated, err := gatedServiceDeps(ctx, d, envID, &sd)
	if err != nil {
		return ServiceCreateBody{}, err
	}
	run := func(ctx context.Context, sd swarmops.Deps, c *dockerx.Client) (serviceWritten, error) {
		res, e := swarmops.Create(ctx, sd, swarmops.CreateInput{
			EnvID: envID, Client: c, Spec: json.RawMessage(in.Body.Spec), Caller: caller, Objects: objects,
		})
		return serviceWritten{serviceID: res.ServiceID, name: res.Name, Outcome: res.Outcome}, e
	}
	w := &serviceWrite{
		mode: serviceModeCreate, userAgent: in.UserAgent, objects: objects, run: run, override: in.Body.VulnOverride.gate(),
		action: audit.ActionServiceCreated, problem: func(ctx context.Context, d ServicesDeps, envID string, err error) (string, error) {
			return serviceWriteProblem(ctx, d, envID, problemCreateFailed, err)
		},
		details: func(o serviceWritten, code string) map[string]string {
			made := 0
			for _, s := range o.Steps {
				if s.Step == swarmops.StepObject && s.State == swarmops.StepDone {
					made++
				}
			}
			return map[string]string{"name": o.name, "image": o.Image.Ref, "digest": o.Image.Digest, "objects": strconv.Itoa(made), "code": code}
		},
	}
	var res serviceWritten
	err = d.Aggregator.WriteOnManager(writeCtx, envID, func(c *dockerx.Client) error {
		var e error
		res, e = w.run(writeCtx, sd, c)
		return e
	})
	if gated && errors.Is(err, errServiceScanNeeded) {
		// The create would switch the service to an image the gate checks, and nothing was made: a job runs it, and the staged
		// values are the job's from now on.
		w.name = res.name
		jobID, jerr := startServiceWrite(ctx, d, p, envID, w)
		if jerr != nil {
			return ServiceCreateBody{}, jerr
		}
		handedOff = true
		return ServiceCreateBody{
			JobID: jobID, Name: res.name, Image: res.Image.Ref, Digest: res.Image.Digest, Pinned: res.Image.Pinned, Warnings: []string{},
			Steps: []ServiceApplyStepBody{}, Cleanup: ServiceCleanupBody{Removed: []ServiceObjectBody{}, NotRemoved: []ServiceObjectBody{}},
		}, nil
	}
	if err != nil {
		code, problem := serviceWriteProblem(ctx, d, envID, problemCreateFailed, err)
		// A failed create has no ID: its row is about the name that was asked for.
		auditServiceAction(ctx, d, p, envID, in.UserAgent, audit.ActionServiceCreated, res.serviceID, w.asked(res), w.details(res, code), code)
		return ServiceCreateBody{}, withCleanup(problem, "create", res.name, res.Cleanup)
	}
	refreshClusters(ctx, d, envID)
	auditServiceAction(ctx, d, p, envID, in.UserAgent, audit.ActionServiceCreated, res.serviceID, w.asked(res), w.details(res, actionDone), actionDone)
	return serviceWriteBody(res), nil
}

// createServiceAcceptedHeaders are the headers of createService's hand-added 202 response: Cache-Control, and the
// status link (Location and Retry-After) that the answer carries when it starts a job (D-03).
func createServiceAcceptedHeaders() map[string]*huma.Param {
	h := httpx.JobLinkHeaders()
	h["Cache-Control"] = &huma.Param{Schema: &huma.Schema{Type: "string"}}
	return h
}
