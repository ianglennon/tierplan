// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
)

// The hosts the release check talks to (D-05). They are constants: no setting adds one.
const (
	registryHost = "ghcr.io"
	// blobHost is where ghcr.io sends every request for a blob on to.
	blobHost      = "pkg-containers.githubusercontent.com"
	notesHost     = "api.github.com"
	trustRootHost = "tuf-repo-cdn.sigstore.dev"
)

// Hosts are the only hosts a Guard lets a request go to.
var Hosts = [...]string{registryHost, blobHost, notesHost, trustRootHost}

// The two ways a Guard refuses a request. They are two errors because they mean two things: a
// request the check may never make, and no request at all for now.
var (
	// ErrRefused is a request that is not HTTPS to one of Hosts.
	ErrRefused = errors.New("the release check may not make this request")
	// ErrOff is any request while the check is off.
	ErrOff = errors.New("the release check is off")
)

const (
	// maxRedirects is how many redirects one request of the check follows.
	maxRedirects = 5
	// maxResponseHeaderBytes bounds the header of an answer.
	maxResponseHeaderBytes = 64 << 10
)

// newBase is the transport the check makes its requests with on a server.
func newBase(string) *http.Transport {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	return t.Clone()
}

// Guard is the transport every request of the release check goes through, a redirect like any
// other, so that what leaves the server is what is written here (D-06, D-07): HTTPS to one of
// Hosts, with TierPlan's User-Agent, no Referer and no cookie, and nothing while the check is off.
// Make it with NewGuard.
type Guard struct {
	base      http.RoundTripper
	userAgent string
	enabled   func() bool
	off       atomic.Uint64
}

// NewGuard guards base for TierPlan version. enabled says whether the check is on and is asked
// before every request.
func NewGuard(base http.RoundTripper, version string, enabled func() bool) *Guard {
	return &Guard{base: base, userAgent: "tierplan/" + version, enabled: enabled}
}

// OffRefusals is how many requests were refused with ErrOff so far. A caller that reads it before
// and after its work knows whether the check was off during it, whatever error the library that
// made the request turned the refusal into.
func (g *Guard) OffRefusals() uint64 { return g.off.Load() }

// RoundTrip is http.RoundTripper's.
func (g *Guard) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := g.allow(req); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	out := req.Clone(req.Context())
	if out.Header == nil {
		out.Header = http.Header{}
	}
	out.Header.Set("User-Agent", g.userAgent)
	// Go names the page a redirect came from. The blob host has no need of it (D-40).
	out.Header.Del("Referer")
	out.Header.Del("Cookie")
	return g.base.RoundTrip(out)
}

// allow says why req may not be made, or nil when it may.
func (g *Guard) allow(req *http.Request) error {
	if !g.enabled() {
		g.off.Add(1)
		return ErrOff
	}
	u := req.URL
	if u.Scheme != "https" || !slices.Contains(Hosts[:], u.Hostname()) || (u.Port() != "" && u.Port() != "443") {
		return fmt.Errorf("%w: %s://%s", ErrRefused, u.Scheme, u.Host)
	}
	return nil
}
