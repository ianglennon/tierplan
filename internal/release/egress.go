// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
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

// The ways a Guard refuses a request. They are errors of their own because they mean different
// things: a request the check may never make, no request at all for now, and none to one host for
// a time.
var (
	// ErrRefused is a request that a Guard never passes on: one that is not an HTTPS GET or HEAD
	// without a body to one of Hosts. The error names the host, and asking again changes nothing.
	ErrRefused = errors.New("the release check may not make this request")
	// ErrOff is any request while the check is off.
	ErrOff = errors.New("the release check is off")
	// ErrRateLimited is a request to a host that asked to be left alone.
	ErrRateLimited = errors.New("the release check was asked to wait")
)

// errAnswerTooLarge is what reading an answer past maxAnswerBytes gives.
var errAnswerTooLarge = errors.New("the answer is too large")

const (
	// maxRedirects is how many redirects one request of the check follows. ghcr.io sends a blob
	// on once.
	maxRedirects = 5
	// maxResponseHeaderBytes bounds the header of an answer.
	maxResponseHeaderBytes = 64 << 10
	// maxAnswerBytes is the most that is read of the body of any answer, counted as it is after
	// unpacking. Whatever reads one has a smaller limit of its own (the largest is
	// manifestPullMax), apart from regclient, which reads the tag list, the referrers and the
	// token without one.
	maxAnswerBytes = 16 << 20
)

// sentHeaders are the only headers of a request that a Guard passes on. Beside them the transport
// writes what HTTP itself needs, and Accept-Encoding: gzip. That one is left to it, because it then
// unpacks the answer too and maxAnswerBytes counts what comes out. Range is not one of them, so a
// read cut short is not resumed: the round fails and a later one reads again.
var sentHeaders = [...]string{"Accept", "Authorization", "User-Agent"}

// userAgentOf is all a request says about the server it comes from (D-07).
func userAgentOf(version string) string { return "tierplan/" + version }

// newBase is the transport the check makes its requests with on a server: Go's default one, which
// takes the proxy from the environment (HTTPS_PROXY, NO_PROXY), with userAgent on the CONNECT it
// sends a proxy, where Go would otherwise name itself. A proxy opens no other host, since the Guard
// has judged the request before. registry.EgressPolicy, for hosts that users type, takes no proxy
// and is not used here (D-07).
func newBase(userAgent string) *http.Transport {
	t := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if d, ok := http.DefaultTransport.(*http.Transport); ok {
		t = d.Clone()
	}
	t.ProxyConnectHeader = http.Header{"User-Agent": {userAgent}}
	t.MaxResponseHeaderBytes = maxResponseHeaderBytes
	return t
}

// Guard is the transport every request of the release check goes through, so that what leaves the
// server is what is written here (D-06, D-07): a GET or a HEAD without a body, over HTTPS, to one of
// Hosts on port 443, carrying TierPlan's User-Agent and no header but those of sentHeaders, and
// nothing while the check is off. A redirect comes through it like any other request, so one rule
// covers every hop. After a 403 or a 429 it sends a host nothing until the time the answer named
// (D-08). Of an answer it hands on no more than maxAnswerBytes. Make it with NewGuard, one for a
// server, and use it with newClient.
type Guard struct {
	base      http.RoundTripper
	userAgent string
	enabled   func() bool
	off       atomic.Uint64
	limited   atomic.Uint64
	failed    atomic.Uint64
	blocks    *backoff
}

// NewGuard guards base for TierPlan version. enabled says whether the check is on and is asked
// before every request. clock is what a block is timed by.
func NewGuard(base http.RoundTripper, version string, enabled func() bool, clock Clock) *Guard {
	return &Guard{base: base, userAgent: userAgentOf(version), enabled: enabled, blocks: newBackoff(clock)}
}

// unswitched is g without the check's switch, for what a person asked for (D-62; see FetchEvidence
// for how little that is); enabled says whether there is to be any request at all. It asks the same hosts under the same rules, and a host
// that asked to be left alone is left alone by both. Its counts are its own, so that nothing it meets
// is taken for a round's.
func (g *Guard) unswitched(enabled func() bool) *Guard {
	return &Guard{base: g.base, userAgent: g.userAgent, enabled: enabled, blocks: g.blocks}
}

// newClient is the client of the check. It has no cookie jar.
func newClient(g *Guard) *http.Client {
	return &http.Client{Transport: g, Timeout: requestTimeout, CheckRedirect: checkRedirect}
}

// checkRedirect ends a chain of redirects. Where one of them leads is the Guard's to judge.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return fmt.Errorf("%w: more than %d redirects, the last to %s", ErrRefused, maxRedirects, req.URL.Host)
	}
	return nil
}

// OffRefusals is how many requests were refused with ErrOff so far. A caller that reads it before
// and after its work knows whether the check was off during it, whatever error the library that
// made the request turned the refusal into.
func (g *Guard) OffRefusals() uint64 { return g.off.Load() }

// LimitAnswers is how many answers of the registry were a 429 so far. A caller that reads it before
// and after its work knows of a limit that the library that made the request reports as something
// else: regclient calls a 429 from the token endpoint unauthorized, as it does a 403. An answer of
// another host is not counted: a failed request to sigstore's mirror does not fail a round.
func (g *Guard) LimitAnswers() uint64 { return g.limited.Load() }

// FailureAnswers is LimitAnswers for a 5xx, which regclient reports the same way from the token
// endpoint, and as no more than an unexpected status from any other.
func (g *Guard) FailureAnswers() uint64 { return g.failed.Load() }

// RoundTrip is http.RoundTripper's.
func (g *Guard) RoundTrip(req *http.Request) (*http.Response, error) {
	host, err := g.allow(req)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	out := req.Clone(req.Context())
	// What is sent is the constant, however the caller or a redirect wrote it.
	out.URL.Host, out.Host, out.Trailer = host, "", nil
	out.Header = g.header(host, req.Header)
	res, err := g.base.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	if host == registryHost || host == blobHost {
		switch {
		case res.StatusCode == http.StatusTooManyRequests:
			g.limited.Add(1)
		case res.StatusCode >= http.StatusInternalServerError:
			g.failed.Add(1)
		}
	}
	g.blocks.Note(host, res)
	// regclient sleeps for as long as this header says before it gives up, also for a status it
	// does not ask again for, and no option turns that off. The time is noted above; the status is
	// handed on as it came.
	res.Header.Del("Retry-After")
	if res.Body != nil && res.Body != http.NoBody {
		res.Body = &cappedBody{ReadCloser: res.Body, left: maxAnswerBytes}
	}
	return res, nil
}

// cappedBody gives the first left bytes of a body, and errAnswerTooLarge when there are more.
type cappedBody struct {
	io.ReadCloser
	left int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, errAnswerTooLarge
	}
	// One byte past what is left tells a body of just that size from a larger one.
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.ReadCloser.Read(p)
	if int64(n) > b.left {
		n, err = int(b.left), errAnswerTooLarge
		b.left = -1
		return n, err
	}
	b.left -= int64(n)
	return n, err
}

// header is what of h is sent to host. It is made anew from the list, so that whatever else a
// library or Go's client added, a Referer or a cookie say, stays here (D-40). Authorization is the
// anonymous token ghcr.io hands out, and it goes there and nowhere else; a user name and password
// is not sent at all.
func (g *Guard) header(host string, h http.Header) http.Header {
	out := http.Header{}
	for _, name := range sentHeaders {
		if values := h.Values(name); len(values) > 0 {
			out[name] = slices.Clone(values)
		}
	}
	if host != registryHost || !strings.HasPrefix(out.Get("Authorization"), "Bearer ") {
		out.Del("Authorization")
	}
	out.Set("User-Agent", g.userAgent)
	return out
}

// allow is the one of Hosts that req goes to, or why it may not be made.
func (g *Guard) allow(req *http.Request) (string, error) {
	if !g.enabled() {
		g.off.Add(1)
		return "", ErrOff
	}
	u := req.URL
	// A name may be written with capitals or with the dot that ends a full name.
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	switch {
	case u.Scheme != "https" || u.Opaque != "" || u.User != nil,
		!slices.Contains(Hosts[:], host),
		u.Port() != "" && u.Port() != "443",
		req.Method != "" && req.Method != http.MethodGet && req.Method != http.MethodHead,
		req.Body != nil && req.Body != http.NoBody:
		return "", fmt.Errorf("%w: %s %s://%s", ErrRefused, req.Method, u.Scheme, u.Host)
	}
	if g.blocks.Blocked(host) {
		return "", fmt.Errorf("%w: %s until %s", ErrRateLimited, host, g.blocks.Until(host).UTC().Format(time.RFC3339))
	}
	return host, nil
}
