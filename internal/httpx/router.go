// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package httpx builds the HTTP router and owns the one way to register an API
// operation: Register, which cannot be called without declaring who may call
// the operation (D-44, RESEARCH Pattern 1).
package httpx

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// requirementKey is the huma operation metadata key holding the Requirement.
const requirementKey = "tierplan.requirement"

// apiVersion is the constant OpenAPI info version. It is deliberately not the
// build version: the committed openapi.json must not change on every commit
// (RESEARCH Pitfall 4).
const apiVersion = "1"

// contentSecurityPolicy is strict for scripts; only style-src is relaxed
// because Radix ScrollArea and sonner inject <style> elements (RESEARCH
// Pitfall 11, D-37).
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self'; font-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'none'; " +
	"form-action 'self'; frame-ancestors 'none'"

// RouteRecord is one registered operation and what it requires.
type RouteRecord struct {
	Method string
	Path   string
	Req    rbac.Requirement
	// Exempt marks a plain route mounted with Router.Exempt. It has no
	// Requirement and is not in the OpenAPI contract. The router-walk test
	// allows only the D-47 exempt paths.
	Exempt bool
}

// Options configures New.
type Options struct {
	// Fallback serves every non-/api/ path that no registered route matched
	// (the embedded SPA). Nil means a plain 404.
	Fallback http.Handler

	// Checker answers permission questions. Nil denies every non-Public request.
	Checker *rbac.Checker
	// Authenticator resolves the caller. Nil means every caller is anonymous.
	Authenticator Authenticator
	// EnvResolver resolves {envId}. Nil means no environment exists.
	EnvResolver EnvResolver
	// Auditor records denials (D-49). Nil records nothing and is only for
	// callers that serve no requests, such as the openapi subcommand and tests.
	Auditor Auditor
	// MutationGuard vets authenticated mutations (CSRF, plan 12). Nil skips it.
	MutationGuard MutationGuard
	// TrustedProxies are the peers whose X-Forwarded-For is believed (D-39).
	TrustedProxies []netip.Prefix
	// LiveTrustedProxies is read on every request and its prefixes are trusted in addition to
	// TrustedProxies (D-06): the self network's subnet minus its gateway, which the ingress ensure
	// loop refreshes while the server runs. A peer inside it is also on the self network, which
	// PeerOnSelfNetwork reports (A-05). Nil is none, so a router built without it behaves as before.
	LiveTrustedProxies func() []netip.Prefix
	// Proxy notices a misconfigured reverse proxy from the requests it carries
	// (D-53). Nil observes nothing.
	Proxy *ProxyObserver
	// PublicOrigin returns the origin mutations must come from, read on every
	// request so it can change at runtime. Empty means "the request's own
	// origin", which is the state before setup stores a public URL (D-04).
	PublicOrigin func() string
	// BasePath returns the escaped path the server is served under, for example /tierplan; nil means
	// none. It builds the job status links (D-21) and is never read from a request.
	BasePath func() string
	// ExtraOrigins returns the origins a mutation may also come from, read on every request
	// (D-07): the route host's origin while TierPlan's own route is on, plus the agent URL's
	// whenever one is set, which the server derives from the stored claim and the stored URLs. It is never derived from a request, so no header can widen the set.
	// Each entry is compared in canonical form (lower case, default port dropped); an entry that
	// is not an absolute http(s) URL is ignored. Nil or empty is none, so the public origin alone
	// is accepted, as before.
	ExtraOrigins func() []string
	// Logger receives policy warnings and errors. Nil means slog.Default().
	Logger *slog.Logger
	// HSTS decides per request what Strict-Transport-Security carries: the whole header value, such
	// as "max-age=300", or "" to send none. The value is the caller's to decide and to keep safe
	// (D-10): the router only passes it through. Nil never sends the header.
	HSTS func(*http.Request) string
	// Hold refuses every change while TierPlan updates itself (D-10, D-12). It stands ahead of every
	// route, exempt ones included. Nil means nothing is ever held.
	Hold *Hold
}

// Router is the chi mux, the huma API and the registry of registered routes.
type Router struct {
	mux      *chi.Mux
	api      huma.API
	fallback http.Handler
	opts     Options

	mu     sync.Mutex
	routes []RouteRecord
}

// New builds a Router with request IDs, panic recovery and security headers.
// It does not use chi's RealIP middleware, which trusts forwarded headers
// unconditionally.
func New(opts Options) *Router {
	if opts.Authenticator == nil {
		opts.Authenticator = AnonymousAuthenticator{}
	}
	if opts.EnvResolver == nil {
		opts.EnvResolver = NoEnvironments{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	r := &Router{mux: chi.NewRouter(), fallback: opts.Fallback, opts: opts}

	r.mux.Use(middleware.RequestID)
	r.mux.Use(clientIP(opts.TrustedProxies, opts.LiveTrustedProxies))
	// Security headers come before the token-in-query refusal, so its 400 carries them too
	// (Referrer-Policy matters most on the response to a URL that leaked a token).
	r.mux.Use(securityHeaders(opts.HSTS))
	// The token refusal answers before the gate, and that answer has to carry the updating header too
	// (D-70), so the header is put on in front of it.
	if opts.Hold != nil {
		r.mux.Use(opts.Hold.mark)
	}
	r.mux.Use(rejectTokenInQuery)
	// The gate that holds every change (D-10) stands ahead of every route, exempt ones included, and
	// after the security headers, so that its refusal carries them.
	if opts.Hold != nil {
		r.mux.Use(opts.Hold.gate)
	}
	if opts.Proxy != nil {
		r.mux.Use(opts.Proxy.Observe)
	}
	r.mux.Use(middleware.Recoverer)
	r.mux.NotFound(r.notFound)
	r.mux.MethodNotAllowed(r.methodNotAllowed)

	cfg := huma.DefaultConfig("TierPlan API", apiVersion)
	// The reference opens with an introduction (D-12): how to send a token, what the
	// token words mean, the shape of an error, and what the document leaves out.
	cfg.Info.Description = openapiIntro
	// No unauthenticated spec, docs or schema routes, and no $schema link
	// transformer: the contract is the committed openapi.json (Pitfall 4).
	cfg.OpenAPIPath = ""
	cfg.DocsPath = ""
	cfg.SchemasPath = ""
	cfg.CreateHooks = nil
	// Two security schemes, declared once. Each operation names the ones it accepts
	// (describeTokenAccess); there is no document-wide security, so an operation that
	// is missed fails a test instead of inheriting a claim (D-02).
	cfg.Components.SecuritySchemes = securitySchemes()
	// No refusal echoes a password, a whole body or a list (T-41-30, T-41-41, T-41-52).
	cfg.Transformers = append(cfg.Transformers, redactErrorValues)
	r.api = humachi.New(r.mux, cfg)
	return r
}

// Register adds one typed operation. The Requirement is mandatory: a zero
// Requirement panics at startup. The policy middleware is attached to this
// operation only, never through a global UseMiddleware, because huma reads the
// global chain at registration time (Pitfall 5).
func Register[I, O any](r *Router, op huma.Operation, req rbac.Requirement, h func(context.Context, *I) (*O, error)) {
	checkRoute(op.Method, op.Path, req)
	describeTokenAccess(&op, req)
	if op.Metadata == nil {
		op.Metadata = map[string]any{}
	}
	op.Metadata[requirementKey] = req
	op.Middlewares = append(huma.Middlewares{r.policy(req)}, op.Middlewares...)

	r.record(RouteRecord{Method: op.Method, Path: op.Path, Req: req})

	huma.Register(r.api, op, linkJob(r, op.Method+" "+op.Path, h))
}

// Exempt mounts a plain chi route that is outside the policy seam and the
// OpenAPI contract: the health probes (D-47, D-86). It is recorded in the route
// registry flagged Exempt so the router-walk test can check it against the
// short allowed list. It still passes through the security-header middleware.
func (r *Router) Exempt(method, path string, h http.HandlerFunc) {
	r.record(RouteRecord{Method: method, Path: path, Exempt: true})
	r.mux.MethodFunc(method, path, h)
}

// AgentConnectPath is the WebSocket endpoint agents dial (D-18). The path is
// stored in every enrolled agent, so it never changes.
const AgentConnectPath = "/agent/connect"

// AgentConnect mounts the agent WebSocket endpoint. It is the only route besides
// the probes and the setup page that is outside the policy seam: the handshake
// inside it is the authentication, and an agent has no session or CSRF token.
func (r *Router) AgentConnect(h http.Handler) {
	r.Exempt(http.MethodGet, AgentConnectPath, h.ServeHTTP)
}

// IngressConnectPath is the WebSocket endpoint the TierPlan ingress proxy dials (Phase 22). The path is stored in
// every enrolled proxy, so it never changes.
const IngressConnectPath = "/ingress/connect"

// IngressConnect mounts the ingress proxy endpoint. Like /agent/connect it is outside the policy seam: the handshake
// inside it is its own authentication, and a proxy has no session or CSRF token.
func (r *Router) IngressConnect(h http.Handler) {
	r.Exempt(http.MethodGet, IngressConnectPath, h.ServeHTTP)
}

func (r *Router) record(rec RouteRecord) {
	r.mu.Lock()
	r.routes = append(r.routes, rec)
	r.mu.Unlock()
}

// Routes returns a copy of the registry of registered operations.
func (r *Router) Routes() []RouteRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]RouteRecord(nil), r.routes...)
}

// Handler is the http.Handler to serve.
func (r *Router) Handler() http.Handler { return r.mux }

// API exposes the huma API, for emitting the OpenAPI document.
func (r *Router) API() huma.API { return r.api }

func (r *Router) notFound(w http.ResponseWriter, req *http.Request) {
	if isAPIPath(req.URL.Path) || isReservedPath(req.URL.Path) || r.fallback == nil {
		writeProblem(w, http.StatusNotFound, "not found")
		return
	}
	r.fallback.ServeHTTP(w, req)
}

func (r *Router) methodNotAllowed(w http.ResponseWriter, req *http.Request) {
	if isAPIPath(req.URL.Path) {
		writeProblem(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
}

func isAPIPath(p string) bool { return p == "/api" || strings.HasPrefix(p, "/api/") }

// isReservedPath names the paths huma would serve by default (spec, docs,
// schemas) the agent endpoint's prefix and the webhook prefix. They are never SPA routes: they
// answer 404 instead of falling through to index.html, so a client probing for
// an API description gets an honest answer (T-01-02), and an agent that dials a
// wrong path under /agent is not handed the SPA.
func isReservedPath(p string) bool {
	return p == "/openapi" || strings.HasPrefix(p, "/openapi.") ||
		p == "/docs" || strings.HasPrefix(p, "/docs/") ||
		p == "/schemas" || strings.HasPrefix(p, "/schemas/") ||
		p == "/agent" || strings.HasPrefix(p, "/agent/") ||
		p == "/hooks" || strings.HasPrefix(p, "/hooks/")
}

// writeProblem writes an RFC 9457 problem body, the same shape huma emits.
func writeProblem(w http.ResponseWriter, status int, detail string) {
	writeProblemType(w, status, "", detail)
}

// writeProblemType is writeProblem with a stable machine-readable type the SPA
// maps to copy, for example origin_mismatch.
func writeProblemType(w http.ResponseWriter, status int, ptype, detail string) {
	body, _ := json.Marshal(&huma.ErrorModel{
		Type:   ptype,
		Title:  http.StatusText(status),
		Status: status,
		Detail: detail,
	})
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func securityHeaders(hsts func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			h := w.Header()
			h.Set("Content-Security-Policy", contentSecurityPolicy)
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Referrer-Policy", "no-referrer")
			// Whether to send it, and with what lifetime, is the hook's decision (D-10): it
			// answers "" for a request that did not come over TLS and for a certificate a
			// browser cannot be asked to trust for the lifetime it would be told.
			if hsts != nil {
				if v := hsts(req); v != "" {
					h.Set("Strict-Transport-Security", v)
				}
			}
			next.ServeHTTP(w, req)
		})
	}
}
