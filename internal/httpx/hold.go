// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// UpdatingHeader is on every answer while changes are held, plain reads included, because a page that
	// only reads never sees the refusal (D-70). Its value is 1.
	UpdatingHeader = "X-TierPlan-Updating"
	// ProblemUpdating is the problem type of the 503 that refuses a change while changes are held.
	ProblemUpdating = "updating"
	// UpdatingRetryAfter is the Retry-After of that 503: long enough to spare a server that is starting,
	// short enough for a script.
	UpdatingRetryAfter = 15 * time.Second
)

const updatingDetail = "TierPlan is being updated, so nothing was done."

// heldRead is a GET route that changes something, so it is held like any change.
type heldRead struct {
	// path is the route's pattern. A segment in braces stands for any one segment.
	path string
	// counted says that Drain waits for it. A connection that stays open is refused but never counted:
	// Drain would wait for as long as somebody keeps it.
	counted bool
}

// heldReads names every GET route that is not only a read. A new GET that writes, reaches a host or an
// outside service, or opens a connection that does either, belongs here (D-12, D-67).
var heldReads = []heldRead{
	// An agent's connection writes to the database for as long as it is open, and can start the
	// agent's own update.
	{path: AgentConnectPath},
	// An ingress node's connection does the same for the ingress.
	{path: IngressConnectPath},
	// A shell changes whatever its user types into it.
	{path: "/api/env/{envId}/shell-sessions/{sessionId}/ws"},
	// Listing refs asks the git server with the stored credential and records its use.
	{path: "/api/env/{envId}/git/repos/{repoId}/refs", counted: true},
	// Listing a tree fetches into the git mirror in the data directory and records the use.
	{path: "/api/env/{envId}/git/repos/{repoId}/tree", counted: true},
	// The readiness of an update puts questions to the engine that are no reads, and a held server has no use for an
	// answer. An update's own start makes the same checks without this route.
	{path: "/api/settings/update-readiness"},
	// The list of what an update covers asks the hosts of every environment.
	{path: "/api/settings/self-update/rollout/plan"},
}

// Hold is the one gate that keeps changes out while TierPlan updates itself. A rollback puts the
// database back as it was, which is only honest if nothing was accepted in between (D-10): a change is
// refused, never kept for later. The gate goes by the request's method and not by its route, so a route
// added later is held without anyone thinking of it (D-14).
type Hold struct {
	mu   sync.Mutex
	held bool
	// changing counts the requests in flight that change something.
	changing int
	// ended is closed when one of them ends while a Drain waits, and is nil when none waits.
	ended chan struct{}
}

// NewHold returns a gate that holds nothing until Begin.
func NewHold() *Hold { return &Hold{} }

// Begin starts holding changes. A request that was let in before it returns is counted by Drain.
func (h *Hold) Begin() { h.set(true) }

// Lift stops holding changes.
func (h *Hold) Lift() { h.set(false) }

func (h *Hold) set(held bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held = held
}

// Held reports whether changes are held. A nil Hold holds nothing.
func (h *Hold) Held() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held
}

// Drain waits until at most own requests that change something are in flight: a caller that is itself
// such a request passes 1. Open shells, agent and ingress connections and event streams are not
// counted. It returns the context's error if that ends first. It does not hold anything itself: without
// Begin before it, new changes keep arriving.
func (h *Hold) Drain(ctx context.Context, own int) error {
	for {
		h.mu.Lock()
		if h.changing <= own {
			h.mu.Unlock()
			return nil
		}
		if h.ended == nil {
			h.ended = make(chan struct{})
		}
		ended := h.ended
		h.mu.Unlock()
		select {
		case <-ended:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// enter decides about one request and counts it in one step, so that none can slip between Begin and
// the Drain that follows. A request that changes something is let in only when nothing is held.
func (h *Hold) enter(counted bool) (held bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if counted && !h.held {
		h.changing++
	}
	return h.held
}

func (h *Hold) leave() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.changing--
	if h.ended != nil {
		close(h.ended)
		h.ended = nil
	}
}

// gate refuses, with 503 updating and before anything reads it, every request that changes something
// while changes are held. It writes no audit row, since the database may be thrown away.
func (h *Hold) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		changes, counted := classify(r)
		held := h.enter(counted)
		if held {
			w.Header().Set(UpdatingHeader, "1")
			if changes {
				w.Header().Set("Retry-After", strconv.Itoa(int(UpdatingRetryAfter/time.Second)))
				writeProblemType(w, http.StatusServiceUnavailable, ProblemUpdating, updatingDetail)
				return
			}
		} else if counted {
			defer h.leave()
		}
		next.ServeHTTP(w, r)
	})
}

// mark puts the header on the answers that are given before the gate is reached.
func (h *Hold) mark(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.Held() {
			w.Header().Set(UpdatingHeader, "1")
		}
		next.ServeHTTP(w, r)
	})
}

// classify says whether a request changes something and, if so, whether Drain waits for it.
func classify(r *http.Request) (changes, counted bool) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		return true, true
	}
	// The path chi routes on: the escaped one where the request has one, so that an encoded slash
	// inside an ID does not turn a named read into some other path.
	path := r.URL.RawPath
	if path == "" {
		path = r.URL.Path
	}
	for _, read := range heldReads {
		if matchesRoute(read.path, path) {
			return true, read.counted
		}
	}
	return false, false
}

func matchesRoute(pattern, path string) bool {
	for {
		want, patternRest, patternMore := strings.Cut(pattern, "/")
		got, pathRest, pathMore := strings.Cut(path, "/")
		if patternMore != pathMore || (want != got && !strings.HasPrefix(want, "{")) {
			return false
		}
		if !patternMore {
			return true
		}
		pattern, path = patternRest, pathRest
	}
}
