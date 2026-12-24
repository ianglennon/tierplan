// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package releasetest

import (
	"net/http"
	"slices"
	"strings"
	"sync"
)

// sent is, per host the release check may talk to, the only header names a request to it may
// carry. It is written here a second time and not taken from the guard, so that one more header
// there fails a test here. A host that is not a key of it may not be asked at all.
var sent = map[string][]string{
	registryHost:                {"Accept", "Accept-Encoding", "Authorization", "User-Agent"},
	blobHost:                    {"Accept", "Accept-Encoding", "User-Agent"},
	"api.github.com":            {"Accept", "Accept-Encoding", "User-Agent"},
	"tuf-repo-cdn.sigstore.dev": {"Accept", "Accept-Encoding", "User-Agent"},
}

// Recorded is one request a Recorder passed on.
type Recorded struct {
	Method string
	Scheme string
	// Host is the host of the URL, with its port when it names one.
	Host string
	Path string
	// Header is what the request carried, names and values.
	Header http.Header
	// Body says that the request had a body, and UserInfo that its URL named a user.
	Body     bool
	UserInfo bool
}

// Recorder keeps every request made through it and says, when asked, which of them the release
// check may not send. It goes where the network would be, behind the check's guard. It is safe for
// concurrent use.
type Recorder struct {
	base     http.RoundTripper
	mu       sync.Mutex
	requests []Recorded
}

// NewRecorder records what goes to base.
func NewRecorder(base http.RoundTripper) *Recorder { return &Recorder{base: base} }

// RoundTrip records the request and passes it on.
func (r *Recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Host
	if req.Host != "" && req.Host != host {
		host = req.Host // what the Host header would say
	}
	r.mu.Lock()
	r.requests = append(r.requests, Recorded{
		Method: req.Method, Scheme: req.URL.Scheme, Host: host, Path: req.URL.Path,
		Header: req.Header.Clone(),
		Body:   req.Body != nil && req.Body != http.NoBody, UserInfo: req.URL.User != nil,
	})
	r.mu.Unlock()
	return r.base.RoundTrip(req)
}

// Requests are the requests so far, oldest first.
func (r *Recorder) Requests() []Recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

// Hosts are the hosts that were asked, sorted. Check says whether each was one that may be; which
// of those a test expects to see is for the test to say.
func (r *Recorder) Hosts() []string {
	var hosts []string
	for _, req := range r.Requests() {
		if !slices.Contains(hosts, req.Host) {
			hosts = append(hosts, req.Host)
		}
	}
	slices.Sort(hosts)
	return hosts
}

// TB is what Check reports to. A *testing.T is one.
type TB interface {
	Helper()
	Errorf(format string, args ...any)
}

// Check fails t for every request that was not one the check of a server running version may send:
// an HTTPS GET or HEAD without a body to one of the four hosts, carrying no header name but those
// listed for that host, exactly one User-Agent, tierplan/<version>, and as Authorization a bearer
// token.
func (r *Recorder) Check(t TB, version string) {
	t.Helper()
	agent := "tierplan/" + version
	for _, req := range r.Requests() {
		what := req.Method + " " + req.Scheme + "://" + req.Host + req.Path
		allowed, known := sent[req.Host]
		if !known {
			t.Errorf("%s: the release check may not ask the host %q", what, req.Host)
			continue
		}
		if req.Scheme != "https" {
			t.Errorf("%s: the host %s was asked without https", what, req.Host)
		}
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			t.Errorf("%s: the host %s was sent a %s", what, req.Host, req.Method)
		}
		if req.Body || req.UserInfo {
			t.Errorf("%s: the host %s was sent a body or a user name", what, req.Host)
		}
		for name, values := range req.Header {
			if !slices.Contains(allowed, name) {
				t.Errorf("%s: the host %s was sent the header %s, which is not on the list (%q)", what, req.Host, name, values)
			}
		}
		if values := req.Header["User-Agent"]; len(values) != 1 || values[0] != agent {
			t.Errorf("%s: the host %s was sent the header User-Agent with %q, want %q alone", what, req.Host, values, agent)
		}
		if value := req.Header.Get("Authorization"); value != "" && !strings.HasPrefix(value, "Bearer ") {
			t.Errorf("%s: the host %s was sent the header Authorization with something that is no bearer token", what, req.Host)
		}
	}
}
