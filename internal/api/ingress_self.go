// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// TierPlan's own route over the typed API (Phase 28, SELF-01, D-17, D-11): an instance Admin previews switching it on in an
// environment, switches it on, previews switching it off and switches it off, the two switches as jobs. Every operation needs
// ingress.manage on the environment and, past that gate, an instance Admin, because the route changes which origins and proxy
// addresses TierPlan trusts install-wide. Switching it off is never refused because of the route's state or the environment's
// health (D-11).

// The problem codes of the self route operations.
const (
	problemInstanceAdminRequired = "instance_admin_required"
	problemSelfRouteNotOn        = "self_route_not_on"
)

const (
	instanceAdminRequiredText = "Only an instance admin can switch TierPlan's own route, because it changes which origins and proxy addresses TierPlan trusts."
	selfRouteNotOnText        = "TierPlan's own route is not on."
	selfRouteGateText         = "Needs ingress.manage on the environment and an instance admin."
)

// The paths of the self route operations.
const (
	selfRoutePath           = "/api/env/{envId}/ingress/self"
	selfRoutePreviewPath    = "/api/env/{envId}/ingress/self/preview"
	selfRouteOffPreviewPath = "/api/env/{envId}/ingress/self/off/preview"
)

// IngressSelfRouteRequest is the body of the preview and the switch-on.
type IngressSelfRouteRequest struct {
	Hostname string `json:"hostname" maxLength:"253" doc:"The hostname TierPlan is to be served on, under one of the environment's registered domains, for example tierplan.apps.example.org"`
}

// IngressSelfRouteInput is the path and the body of the preview and the switch-on.
type IngressSelfRouteInput struct {
	EnvironmentPathInput
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      IngressSelfRouteRequest
}

// IngressSelfRouteOffInput is the path of the switch-off, with the user agent its audit row records.
type IngressSelfRouteOffInput struct {
	EnvironmentPathInput
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
}

// IngressSelfRouteStartInput is the input of the switch-on: the preview's, and the wait.
type IngressSelfRouteStartInput struct {
	IngressSelfRouteInput
	JobStartParams
	IdempotencyParams
}

// IngressSelfRouteOffStartInput is the input of the switch-off: the path, the user agent and the wait.
type IngressSelfRouteOffStartInput struct {
	IngressSelfRouteOffInput
	JobStartParams
	IdempotencyParams
}

// IngressSelfSnippetBody is the next step that puts TierPlan's swarm service on the self network.
type IngressSelfSnippetBody struct {
	Kind string `json:"kind" enum:"stack_file,service_update" doc:"stack_file is lines to add to TierPlan's stack file; service_update is a docker service update command"`
	Text string `json:"text" doc:"The lines or the command, with TierPlan's service name filled in. Show it as sent"`
}

// IngressSelfRouteItemBody is one item of a self route preview.
type IngressSelfRouteItemBody struct {
	Code    string                  `json:"code" doc:"The item: self_hostname, self_certificate, self_network, self_origin and self_carve_out for a switch-on; self_origin_removed and self_network_removed for a switch-off"`
	State   string                  `json:"state" enum:"ok,warning,refused" doc:"ok passes; warning tells you something and lets the switch go on; refused stops the switch-on"`
	Message string                  `json:"message" doc:"The server's sentence. Show it as sent"`
	Reason  string                  `json:"reason,omitempty" doc:"The stable code of a warning or a refusal, for example host_taken, vip_ingress_off, self_route_not_here or self_not_attached; absent when the item passed"`
	Snippet *IngressSelfSnippetBody `json:"snippet,omitempty" doc:"On the self_network item of a swarm service that is not on the tierplan-self network: the next step that puts it there"`
}

// IngressSelfRoutePreviewBody is the answer to a preview of switching TierPlan's own route on or off.
type IngressSelfRoutePreviewBody struct {
	Items         []IngressSelfRouteItemBody `json:"items" doc:"The items in order. Any item whose state is refused stops the switch-on; the switch-off has none"`
	Host          string                     `json:"host" doc:"The hostname as judged, lower-cased; for a switch-off, the hostname of the route that is on"`
	DirectAddress string                     `json:"directAddress" doc:"The address that keeps reaching TierPlan whatever the route does; empty when that is the page's own origin"`
}

// IngressSelfRoutePreviewOutput wraps IngressSelfRoutePreviewBody for huma.
type IngressSelfRoutePreviewOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         IngressSelfRoutePreviewBody
}

// IngressSelfRouteStartBody is the answer to the switch-on and the switch-off: the job that does it.
type IngressSelfRouteStartBody struct {
	httpx.JobLink
	JobOutcome
	JobID string `json:"jobId" doc:"The job: read it at GET /api/env/{envId}/ingress/jobs/{jobId} or follow its stream"`
}

// IngressSelfRouteStartOutput wraps IngressSelfRouteStartBody for huma.
type IngressSelfRouteStartOutput struct {
	httpx.JobLocation
	JobReplay
	Status       int
	CacheControl string `header:"Cache-Control"`
	Body         IngressSelfRouteStartBody
}

// ingressSelfRoutePreviewBody maps the deployer's preview to the body.
func ingressSelfRoutePreviewBody(pv ingressdeploy.SelfRoutePreview) IngressSelfRoutePreviewBody {
	body := IngressSelfRoutePreviewBody{Items: make([]IngressSelfRouteItemBody, 0, len(pv.Items)), Host: pv.Host, DirectAddress: pv.Direct}
	for _, it := range pv.Items {
		ib := IngressSelfRouteItemBody{Code: it.Code, State: it.State, Message: it.Message, Reason: it.Reason}
		if it.Snippet != nil {
			ib.Snippet = &IngressSelfSnippetBody{Kind: it.Snippet.Kind, Text: it.Snippet.Text}
		}
		body.Items = append(body.Items, ib)
	}
	return body
}

// RegisterIngressSelfRoute registers the preview, the switch-on, the switch-off preview and the switch-off of TierPlan's own
// route. Each needs ingress.manage on the environment and an instance Admin.
func RegisterIngressSelfRoute(r *httpx.Router, d IngressDeployDeps) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	unavailable := func() error {
		return httpx.Problem(http.StatusServiceUnavailable, problemIngressUnavailable, "Ingress is not available on this server.")
	}
	// adminGate refuses, after the policy and before the request is parsed, a caller who holds ingress.manage but is not an
	// instance Admin, audited as permission.denied like the policy's own refusals.
	adminGate := huma.Middlewares{r.InstanceAdminGate(problemInstanceAdminRequired, instanceAdminRequiredText)}
	// gate answers 401 to a caller who is not signed in and 503 when the deployer is not wired. It returns the principal.
	gate := func(ctx context.Context) (*rbac.Principal, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if d.Service == nil {
			return nil, unavailable()
		}
		return p, nil
	}
	fail := func(ctx context.Context, what string, err error) error {
		var locked *ingressdeploy.LockedError
		switch {
		case errors.As(err, &locked):
			name := ""
			if env := httpx.EnvFrom(ctx); env != nil {
				name = env.Name
			}
			return operationLocked(name, locked.Holder)
		case errors.Is(err, jobs.ErrTooMany):
			return ingressTooManyJobs()
		case errors.Is(err, jobs.ErrNotRecorded):
			// The hub has logged it, and it is no fault of the route (D-08).
			return jobNotRecorded()
		case errors.Is(err, ingressdeploy.ErrSelfRouteNotEnabled):
			return httpx.Problem(http.StatusConflict, problemSelfRouteNotOn, selfRouteNotOnText)
		case errors.Is(err, envs.ErrNotFound):
			return httpx.Problem(http.StatusNotFound, problemEnvironmentNotFound, "environment not found")
		}
		d.Log.Error("TierPlan's own route request failed", "step", what, "error", err)
		return huma.Error500InternalServerError("internal error")
	}
	request := func(b IngressSelfRouteRequest) ingressdeploy.SelfRouteRequest {
		return ingressdeploy.SelfRouteRequest{Hostname: strings.TrimSpace(b.Hostname)}
	}

	httpx.Register(r, huma.Operation{
		OperationID: "previewIngressSelfRoute",
		Method:      http.MethodPost,
		Path:        selfRoutePreviewPath,
		Summary:     "Preview switching TierPlan's own route on",
		Description: "Says what serving TierPlan itself on the hostname through this environment's ingress would do, and what would stop it, and writes nothing: no claim, no network, no certificate. " +
			"The answer is 200 whether or not anything refuses. items are, in order, self_hostname (the name, judged by the rules every claim is judged by), self_certificate, " +
			"self_network (whether TierPlan is, or will be, on the tierplan-self network, with the next step as snippet for a swarm service that is not), self_origin (the origin TierPlan will also accept) " +
			"and, when TierPlan's own certificate renews over HTTP-01, self_carve_out. Each item has a state (ok, warning or refused), the server's sentence and, for a warning or a refusal, its stable reason. " +
			"Any refused item stops the switch-on. directAddress is the address that keeps reaching TierPlan whatever the route does, empty for the page's own origin. " +
			"Answered with Cache-Control no-store. " + selfRouteGateText + " A caller who holds ingress.manage but is not an instance admin is refused 403 " + problemInstanceAdminRequired +
			" and the refusal is audited as permission.denied.",
		Tags:        []string{"ingress"},
		Middlewares: adminGate,
	}, rbac.Require(rbac.PermIngressManage), func(ctx context.Context, in *IngressSelfRouteInput) (*IngressSelfRoutePreviewOutput, error) {
		if _, err := gate(ctx); err != nil {
			return nil, err
		}
		pv, err := d.Service.PreviewSelfRoute(ctx, in.EnvID, request(in.Body))
		if err != nil {
			return nil, fail(ctx, "preview TierPlan's own route", err)
		}
		return &IngressSelfRoutePreviewOutput{CacheControl: "no-store", Body: ingressSelfRoutePreviewBody(pv)}, nil
	})

	registerStart(r, d.Starts, huma.Operation{
		OperationID: "enableIngressSelfRoute",
		Method:      http.MethodPost,
		Path:        selfRoutePath,
		Summary:     "Switch TierPlan's own route on",
		Description: "Takes the environment's operation lock and answers 202 with a job's ID at once. The job (ingress_self_route_enable) runs the preview's checks again as its first item, self_check, " +
			"and a refusal ends it there with the refusing item's reason as the code (for example host_taken, vip_ingress_off, self_route_already_on or self_route_not_here) before anything is written. " +
			"Otherwise self_claim stores the hostname for TierPlan with its audit entry (ingress.self_route_enabled), and self_network waits for the ingress to report the tierplan-self network. " +
			"The job ends done once the claim is stored, even when the route is not served yet. Follow it at GET /api/env/{envId}/ingress/jobs/{jobId} or its stream. " +
			"409 " + problemOperationLocked + " while another operation holds the environment, naming it. " + selfRouteGateText +
			" A caller who holds ingress.manage but is not an instance admin is refused 403 " + problemInstanceAdminRequired + " and the refusal is audited as permission.denied." +
			" " + ingressJobCapNote,
		DefaultStatus: http.StatusAccepted,
		Tags:          []string{"ingress"},
		Middlewares:   adminGate,
	}, rbac.Require(rbac.PermIngressManage), func(ctx context.Context, in *IngressSelfRouteStartInput) (*IngressSelfRouteStartOutput, error) {
		p, err := gate(ctx)
		if err != nil {
			return nil, err
		}
		// The job writes its audit rows after this request ends, so the client's address and user agent go with it (28-UAT 7).
		by := ingressdeploy.Requester{IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent}
		id, err := d.Service.EnableSelfRoute(ctx, p.AuditActor(), stackJobOwner(p), in.EnvID, request(in.Body), by)
		if err != nil {
			return nil, fail(ctx, "switch TierPlan's own route on", err)
		}
		return &IngressSelfRouteStartOutput{CacheControl: "no-store", Body: IngressSelfRouteStartBody{JobID: id}}, nil
	})
	httpx.Register(r, huma.Operation{
		OperationID: "previewIngressSelfRouteOff",
		Method:      http.MethodPost,
		Path:        selfRouteOffPreviewPath,
		Summary:     "Preview switching TierPlan's own route off",
		Description: "Says what switching TierPlan's own route off in this environment would do, and writes nothing. items are self_origin_removed (the origin TierPlan stops accepting) " +
			"and self_network_removed (whether the tierplan-self network goes, or stays for TierPlan's own HTTP-01 challenges), each with state ok and the server's sentence; host is the route's hostname " +
			"and directAddress the address that keeps reaching TierPlan, empty for the page's own origin. It never refuses because of the route's state or the environment's health: " +
			"an environment that cannot be read only leaves where TierPlan runs unknown. 409 " + problemSelfRouteNotOn + " when TierPlan's own route is not on in this environment. " +
			"Answered with Cache-Control no-store. " + selfRouteGateText + " A caller who holds ingress.manage but is not an instance admin is refused 403 " + problemInstanceAdminRequired +
			" and the refusal is audited as permission.denied.",
		Tags:        []string{"ingress"},
		Middlewares: adminGate,
	}, rbac.Require(rbac.PermIngressManage), func(ctx context.Context, in *EnvironmentPathInput) (*IngressSelfRoutePreviewOutput, error) {
		if _, err := gate(ctx); err != nil {
			return nil, err
		}
		pv, err := d.Service.PreviewSelfRouteOff(ctx, in.EnvID)
		if err != nil {
			return nil, fail(ctx, "preview switching TierPlan's own route off", err)
		}
		return &IngressSelfRoutePreviewOutput{CacheControl: "no-store", Body: ingressSelfRoutePreviewBody(pv)}, nil
	})

	registerStart(r, d.Starts, huma.Operation{
		OperationID: "disableIngressSelfRoute",
		Method:      http.MethodDelete,
		Path:        selfRoutePath,
		Summary:     "Switch TierPlan's own route off",
		Description: "Answers 202 with a job's ID at once. The job (ingress_self_route_disable) waits up to 30 seconds for the environment's operation lock, which a stack operation may hold, then releases the hostname, with the lock or without it, with its audit entry " +
			"(ingress.self_route_disabled) as self_release, then reports from the ingress's next pass whether the tierplan-self network was removed or kept (self_network). " +
			"No state of the route, the engine, the certificate or the environment stops it: TierPlan stays reachable on its direct address. Follow the job at GET /api/env/{envId}/ingress/jobs/{jobId} or its stream. " +
			"409 " + problemSelfRouteNotOn + " when TierPlan's own route is not on in this environment; another operation holding the environment never refuses it. " +
			selfRouteGateText + " A caller who holds ingress.manage but is not an instance admin is refused 403 " + problemInstanceAdminRequired + " and the refusal is audited as permission.denied." +
			" " + ingressJobCapNote,
		DefaultStatus: http.StatusAccepted,
		Tags:          []string{"ingress"},
		Middlewares:   adminGate,
	}, rbac.Require(rbac.PermIngressManage), func(ctx context.Context, in *IngressSelfRouteOffStartInput) (*IngressSelfRouteStartOutput, error) {
		p, err := gate(ctx)
		if err != nil {
			return nil, err
		}
		by := ingressdeploy.Requester{IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent}
		id, err := d.Service.DisableSelfRoute(ctx, p.AuditActor(), stackJobOwner(p), in.EnvID, by)
		if err != nil {
			return nil, fail(ctx, "switch TierPlan's own route off", err)
		}
		return &IngressSelfRouteStartOutput{CacheControl: "no-store", Body: IngressSelfRouteStartBody{JobID: id}}, nil
	})
}
