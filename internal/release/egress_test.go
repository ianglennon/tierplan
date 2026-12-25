// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/regclient/regclient/types/errs"
	"github.com/theupdateframework/go-tuf/v2/metadata/config"

	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// roundTripFunc is a base transport written as a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// answer is a response to req with no body.
func answer(req *http.Request, status int, header http.Header) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: header, Body: http.NoBody, Request: req,
	}
}

// newTestService is the service of a v0.3.0 release build over base. It has no database.
func newTestService(base http.RoundTripper, enabled func() bool) *Service {
	return New(Options{
		Version: "v0.3.0", SourceURL: repositoryURL, Transport: base, Enabled: enabled,
		Log: slog.New(slog.DiscardHandler),
	})
}

// newTestStore is a migrated database of the test's own.
func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	return storetest.New(t)
}

// get makes a GET with the check's client and closes the answer.
func get(t *testing.T, client *http.Client, target string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(testsupport.Context(t), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

// TestEgressWholeCheck runs a whole round, from the tags to the four bundles and the release notes,
// through the recorder: what leaves the server goes to the four hosts, with one User-Agent and the
// headers of the list, though a ghcr.io sign-in is saved both in TierPlan and in a Docker
// configuration (D-06, D-07). The trusted root is fetched from a mirror made here.
func TestEgressWholeCheck(t *testing.T) {
	const password = "saved-sign-in"
	docker := t.TempDir()
	auth := base64.StdEncoding.EncodeToString([]byte("someone:" + password))
	if err := os.WriteFile(filepath.Join(docker, "config.json"), []byte(`{"auths":{"ghcr.io":{"auth":"`+auth+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", docker)

	st := newTestStore(t)
	if err := st.Q.InsertRegistryCredential(testsupport.Context(t), sqlc.InsertRegistryCredentialParams{
		ID: "0198c0de-0000-7000-8000-000000000001", Name: "ghcr", Type: "generic", Host: "ghcr.io",
		Username: "someone", SecretSealed: password, SecretLast4: "g-in",
	}); err != nil {
		t.Fatal(err)
	}

	registry := releasetest.NewRegistry()
	registry.Notes("v0.4.0", http.StatusOK, "What changed")
	mirror := releasetest.NewTUF(releasetest.TrustedRoot(), time.Now().Add(24*time.Hour))
	recorder := releasetest.NewRecorder(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == trustRootHost {
			return mirror.RoundTrip(req)
		}
		return registry.RoundTrip(req)
	}))
	var outcome Outcome
	s := New(Options{
		Store: st, DataDir: t.TempDir(), Version: "v0.3.0", SourceURL: repositoryURL, Transport: recorder,
		EmbeddedRoot: releasetest.TrustedRoot(), Log: slog.New(slog.DiscardHandler),
		Ended: func(o Outcome) { outcome = o },
	})
	trust, ok := s.trust.(*tufTrust)
	if !ok {
		t.Fatal("the trusted root is not loaded by TUF")
	}
	trust.anchor = mirror.Root()
	s.round(testsupport.Context(t))
	if outcome.Offer != "v0.4.0" || outcome.Err != nil {
		t.Fatalf("the round offers %q with %v, want v0.4.0", outcome.Offer, outcome.Err)
	}

	recorder.Check(t, "v0.3.0")
	if got, want := recorder.Hosts(), []string{notesHost, registryHost, blobHost, trustRootHost}; !slices.Equal(got, want) {
		t.Errorf("hosts asked: %v, want %v", got, want)
	}
	var github []string
	for _, req := range recorder.Requests() {
		if req.Host == notesHost {
			github = append(github, req.Method+" "+req.Path)
		}
	}
	if want := []string{"GET /repos/ianglennon/tierplan/releases/tags/v0.4.0"}; !slices.Equal(github, want) {
		t.Errorf("GitHub was asked %v, want %v", github, want)
	}
	if !slices.ContainsFunc(recorder.Requests(), func(req releasetest.Recorded) bool {
		return req.Host == trustRootHost && strings.HasPrefix(req.Path, "/targets/")
	}) {
		t.Error("the trusted root was not taken from the mirror")
	}
	blobs := 0
	for _, req := range recorder.Requests() {
		if req.Host == blobHost {
			blobs++
		}
		if req.Path == "/token" && req.Header.Get("Authorization") != "" {
			t.Errorf("the token is asked for with a sign-in: %s", req.Path)
		}
		for _, values := range req.Header {
			if joined := strings.Join(values, " "); strings.Contains(joined, password) || strings.Contains(joined, auth) {
				t.Errorf("%s%s carries the saved sign-in", req.Host, req.Path)
			}
		}
	}
	// Two referrers of each of the four images, each with its bundle.
	if blobs < len(Images) {
		t.Errorf("%d requests to the blob host, want at least one for each image", blobs)
	}
}

// fakeTB keeps what Check reports.
type fakeTB struct{ failures []string }

func (f *fakeTB) Helper() {}

func (f *fakeTB) Errorf(format string, args ...any) {
	f.failures = append(f.failures, fmt.Sprintf(format, args...))
}

// TestRecorderNamesTheHostAndTheHeader holds the recorder to failing on a request it was not told
// of, and to saying which host and which header.
func TestRecorderNamesTheHostAndTheHeader(t *testing.T) {
	recorder := releasetest.NewRecorder(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return answer(req, http.StatusOK, nil), nil
	}))
	for target, header := range map[string]string{
		"https://ghcr.io/v2/":      "X-Instance-Id",
		"https://api.github.com/x": "Authorization",
		"https://example.com/":     "Accept",
	} {
		req, err := http.NewRequestWithContext(testsupport.Context(t), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("User-Agent", "tierplan/v0.3.0")
		req.Header.Set(header, "Bearer x")
		res, err := recorder.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	var report fakeTB
	recorder.Check(&report, "v0.3.0")
	all := strings.Join(report.failures, "\n")
	for _, want := range []string{
		"the host ghcr.io was sent the header X-Instance-Id",
		"the host api.github.com was sent the header Authorization",
		`may not ask the host "example.com"`,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("the recorder does not say %q; it says:\n%s", want, all)
		}
	}
	if len(report.failures) != 3 {
		t.Errorf("%d failures, want 3:\n%s", len(report.failures), all)
	}
}

// TestEgressRefuses is the guard's rule for where a request may go and what it may carry, each row
// with the client the check uses, so that a redirect is judged too.
func TestEgressRefuses(t *testing.T) {
	// base answers 200, or what location says, and keeps what reached it.
	type reached struct {
		url, host string
		header    http.Header
	}
	base := func(seen *[]reached, location func(*url.URL) string) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			*seen = append(*seen, reached{req.URL.String(), req.Host, req.Header.Clone()})
			if location != nil {
				if to := location(req.URL); to != "" {
					return answer(req, http.StatusTemporaryRedirect, http.Header{"Location": {to}}), nil
				}
			}
			return answer(req, http.StatusOK, nil), nil
		})
	}

	t.Run("where a request may not go", func(t *testing.T) {
		for _, target := range []string{
			"http://ghcr.io/v2/",
			"https://example.com/",
			"https://ghcr.io.example.com/",
			"https://ghcr.io:8443/",
			"https://ghcr.io../",
			"https://someone:secret@ghcr.io/",
			"https://140.82.121.34/",
			"https://[::1]/",
		} {
			var seen []reached
			s := newTestService(base(&seen, nil), nil)
			err := get(t, s.client, target)
			if !errors.Is(err, ErrRefused) || errors.Is(err, ErrOff) {
				t.Errorf("%s: %v, want ErrRefused", target, err)
			}
			if len(seen) != 0 {
				t.Errorf("%s reached the network", target)
			}
		}
	})

	t.Run("an allowed name is sent as the constant", func(t *testing.T) {
		for _, target := range []string{"https://ghcr.io./v2/", "https://GHCR.IO/v2/", "https://ghcr.io:443/v2/", "https://Ghcr.Io.:443/v2/"} {
			var seen []reached
			s := newTestService(base(&seen, nil), nil)
			if err := get(t, s.client, target); err != nil {
				t.Errorf("%s: %v", target, err)
				continue
			}
			if len(seen) != 1 || seen[0].url != "https://ghcr.io/v2/" || seen[0].host != "" {
				t.Errorf("%s was sent as %+v, want https://ghcr.io/v2/", target, seen)
			}
		}
	})

	t.Run("a Host of its own is not sent", func(t *testing.T) {
		var seen []reached
		s := newTestService(base(&seen, nil), nil)
		req, err := http.NewRequestWithContext(testsupport.Context(t), http.MethodGet, "https://ghcr.io/v2/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "example.com"
		res, err := s.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if seen[0].host != "" {
			t.Errorf("sent with the Host %q", seen[0].host)
		}
	})

	t.Run("nothing but GET and HEAD without a body", func(t *testing.T) {
		for _, tc := range []struct{ method, body string }{{http.MethodPost, "words"}, {http.MethodGet, "words"}, {http.MethodDelete, ""}} {
			var seen []reached
			s := newTestService(base(&seen, nil), nil)
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			req, err := http.NewRequestWithContext(testsupport.Context(t), tc.method, "https://ghcr.io/v2/", body)
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.client.Do(req)
			if err == nil {
				_ = res.Body.Close()
			}
			if !errors.Is(err, ErrRefused) || len(seen) != 0 {
				t.Errorf("%s with %q: %v, %d sent; want ErrRefused and nothing", tc.method, tc.body, err, len(seen))
			}
		}
	})

	t.Run("a redirect", func(t *testing.T) {
		for _, to := range []string{"https://example.com/x", "http://ghcr.io/x", "https://169.254.169.254/latest", "https://ghcr.io:5000/x"} {
			var seen []reached
			s := newTestService(base(&seen, func(u *url.URL) string {
				if u.Path == "/start" {
					return to
				}
				return ""
			}), nil)
			err := get(t, s.client, "https://ghcr.io/start")
			if !errors.Is(err, ErrRefused) {
				t.Errorf("redirect to %s: %v, want ErrRefused", to, err)
			}
			if len(seen) != 1 {
				t.Errorf("redirect to %s was followed: %+v", to, seen)
			}
		}
	})

	t.Run("five redirects and no more", func(t *testing.T) {
		for hops, refused := range map[int]bool{maxRedirects: false, maxRedirects + 1: true} {
			var seen []reached
			s := newTestService(base(&seen, func(*url.URL) string {
				if len(seen) <= hops {
					return fmt.Sprintf("/hop/%d", len(seen))
				}
				return ""
			}), nil)
			err := get(t, s.client, "https://ghcr.io/start")
			if errors.Is(err, ErrRefused) != refused || (!refused && err != nil) {
				t.Errorf("%d redirects: %v, refused want %v", hops, err, refused)
			}
			if len(seen) != maxRedirects+1 {
				t.Errorf("%d redirects: %d requests sent, want %d", hops, len(seen), maxRedirects+1)
			}
		}
	})

	t.Run("no Referer on the next hop", func(t *testing.T) {
		var seen []reached
		s := newTestService(base(&seen, func(u *url.URL) string {
			if u.Host == registryHost {
				return "https://" + blobHost + "/x"
			}
			return ""
		}), nil)
		if err := get(t, s.client, "https://ghcr.io/start"); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 2 || seen[1].header.Get("Referer") != "" {
			t.Errorf("sent: %+v", seen)
		}
	})

	t.Run("a cookie is neither kept nor sent", func(t *testing.T) {
		var seen []reached
		s := newTestService(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			seen = append(seen, reached{req.URL.String(), req.Host, req.Header.Clone()})
			return answer(req, http.StatusOK, http.Header{"Set-Cookie": {"id=this-install; Path=/; Secure"}}), nil
		}), nil)
		if s.client.Jar != nil {
			t.Error("the client has a cookie jar")
		}
		for range 2 {
			if err := get(t, s.client, "https://ghcr.io/v2/"); err != nil {
				t.Fatal(err)
			}
		}
		if len(seen) != 2 || seen[1].header.Get("Cookie") != "" {
			t.Errorf("sent: %+v", seen)
		}
	})

	t.Run("no header but those of the list", func(t *testing.T) {
		for _, tc := range []struct {
			host, authorization, kept string
		}{
			{registryHost, "Bearer anonymous", "Bearer anonymous"},
			{registryHost, "Basic c29tZW9uZTpzZWNyZXQ=", ""},
			{blobHost, "Bearer anonymous", ""},
			{notesHost, "Bearer anonymous", ""},
			{trustRootHost, "Bearer anonymous", ""},
		} {
			var seen []reached
			s := newTestService(base(&seen, nil), nil)
			req, err := http.NewRequestWithContext(testsupport.Context(t), http.MethodGet, "https://"+tc.host+"/x", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept", "application/json")
			req.Header.Set("Authorization", tc.authorization)
			req.Header.Set("Cookie", "id=1")
			req.Header.Set("X-Instance-Id", "this-install")
			req.Header.Set("Proxy-Authorization", "Basic x")
			req.Header["x-environments"] = []string{"7"} // a name that Set would not have written
			res, err := s.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			want := http.Header{"Accept": {"application/json"}, "User-Agent": {"tierplan/v0.3.0"}}
			if tc.kept != "" {
				want.Set("Authorization", tc.kept)
			}
			if len(seen) != 1 || !reflect.DeepEqual(seen[0].header, want) {
				t.Errorf("%s with %q was sent %v, want %v", tc.host, tc.authorization, seen, want)
			}
		}
	})

	t.Run("off", func(t *testing.T) {
		var seen []reached
		var on atomic.Bool
		s := newTestService(base(&seen, nil), on.Load)
		for _, target := range []string{"https://ghcr.io/v2/", "https://example.com/"} {
			err := get(t, s.client, target)
			if !errors.Is(err, ErrOff) || errors.Is(err, ErrRefused) {
				t.Errorf("%s while off: %v, want ErrOff", target, err)
			}
		}
		if len(seen) != 0 || s.guard.OffRefusals() != 2 {
			t.Errorf("%d sent and %d refused while off, want 0 and 2", len(seen), s.guard.OffRefusals())
		}
	})
}

// TestEgressProxy holds what a proxy of the operator's is told. The CONNECT is the one request the
// guard does not see, so the production transport itself has to name TierPlan there.
func TestEgressProxy(t *testing.T) {
	production, ok := newTestService(nil, nil).guard.base.(*http.Transport)
	if !ok {
		t.Fatal("the production base is no http.Transport")
	}
	if reflect.ValueOf(production.Proxy).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() {
		t.Error("the production base does not take the proxy from the environment")
	}
	if production.MaxResponseHeaderBytes != maxResponseHeaderBytes {
		t.Errorf("an answer's header may be %d bytes, want %d", production.MaxResponseHeaderBytes, maxResponseHeaderBytes)
	}
	if production == http.DefaultTransport {
		t.Error("the production base is Go's shared transport, not a copy")
	}

	type connect struct {
		method, host string
		header       http.Header
	}
	seen := make(chan connect, 4)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- connect{r.Method, r.Host, r.Header.Clone()}
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	address, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	// The environment is read once in a process, so the test sets the proxy on the transport.
	base := newBase("tierplan/v0.3.0")
	base.Proxy = http.ProxyURL(address)
	t.Cleanup(base.CloseIdleConnections)
	s := newTestService(base, nil)

	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://ghcr.io/v2/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := s.client.Do(req); err == nil {
		_ = res.Body.Close()
		t.Fatal("the request passed a proxy that answers 502")
	}
	got := testsupport.Await(t, "the CONNECT at the proxy", seen)
	if got.method != http.MethodConnect || got.host != "ghcr.io:443" {
		t.Errorf("the proxy was sent %s %s, want CONNECT ghcr.io:443", got.method, got.host)
	}
	if want := (http.Header{"User-Agent": {"tierplan/v0.3.0"}}); !reflect.DeepEqual(got.header, want) {
		t.Errorf("the CONNECT carries %v, want %v", got.header, want)
	}
}

// TestEgressRateLimited holds the guard to leaving a host alone after a 403 or a 429 until the time
// the answer named, and to handing the answer itself to the caller (D-08).
func TestEgressRateLimited(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var asked []string
			clock := newTestClock()
			s := New(Options{
				Version: "v0.3.0", SourceURL: repositoryURL, Clock: clock, Log: slog.New(slog.DiscardHandler),
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					asked = append(asked, req.URL.Host)
					if len(asked) == 1 {
						return answer(req, status, http.Header{"Retry-After": {"120"}}), nil
					}
					return answer(req, http.StatusOK, nil), nil
				}),
			})
			// The answer comes back with its status, and without the time, which the library that
			// made the request would otherwise sleep for.
			req, err := http.NewRequestWithContext(testsupport.Context(t), http.MethodGet, "https://ghcr.io/v2/", nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != status || res.Header.Get("Retry-After") != "" {
				t.Errorf("answered %d with Retry-After %q, want %d and none", res.StatusCode, res.Header.Get("Retry-After"), status)
			}

			until := clock.Now().Add(2 * time.Minute)
			clock.advance(2*time.Minute - time.Nanosecond)
			err = get(t, s.client, "https://ghcr.io/v2/")
			if !errors.Is(err, ErrRateLimited) || errors.Is(err, ErrRefused) || errors.Is(err, ErrOff) {
				t.Errorf("while blocked: %v, want ErrRateLimited", err)
			}
			if err == nil || !strings.Contains(err.Error(), "ghcr.io until "+until.Format(time.RFC3339)) {
				t.Errorf("the refusal does not name the host and the time: %v", err)
			}
			if err := get(t, s.client, "https://api.github.com/x"); err != nil {
				t.Errorf("another host while ghcr.io is blocked: %v", err)
			}
			if want := []string{registryHost, notesHost}; !slices.Equal(asked, want) {
				t.Fatalf("asked %v, want %v", asked, want)
			}

			clock.advance(time.Nanosecond)
			if err := get(t, s.client, "https://ghcr.io/v2/"); err != nil {
				t.Errorf("at the end of the block: %v", err)
			}
			if len(asked) != 3 {
				t.Errorf("asked %v, want a third request at the end of the block", asked)
			}
		})
	}
}

// rounds is a service of a v0.3.0 build with a database and a clock that stands still, whose round
// is run by the test.
func rounds(t *testing.T, clock *testClock, base http.RoundTripper) (*Service, *Outcome) {
	t.Helper()
	outcome := &Outcome{}
	s := New(Options{
		Store: newTestStore(t), Version: "v0.3.0", SourceURL: repositoryURL, Transport: base, Clock: clock,
		EmbeddedRoot: releasetest.TrustedRoot(), Log: slog.New(slog.DiscardHandler),
		Ended: func(o Outcome) { *outcome = o },
	})
	return s, outcome
}

// TestEgressTokenRefusedBlocksOnce is a registry that refuses the token: the round stops there, and
// the next rounds ask nothing until the hour is over.
func TestEgressTokenRefusedBlocksOnce(t *testing.T) {
	registry := releasetest.NewRegistry()
	var asked []string
	clock := newTestClock()
	s, outcome := rounds(t, clock, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		asked = append(asked, req.URL.Path)
		if req.URL.Path == "/token" {
			return answer(req, http.StatusForbidden, nil), nil
		}
		return registry.RoundTrip(req)
	}))

	s.round(testsupport.Context(t))
	// The tags, which ask for a token, and the token.
	want := []string{"/v2/ianglennon/tierplan/tags/list", "/token"}
	if !slices.Equal(asked, want) {
		t.Fatalf("asked %v, want %v", asked, want)
	}
	if outcome.Err == nil || outcome.Code == "" {
		t.Fatalf("the round did not fail: %+v", outcome)
	}

	clock.advance(time.Hour - time.Nanosecond)
	s.round(testsupport.Context(t))
	if !slices.Equal(asked, want) {
		t.Errorf("a round within the hour asked %v", asked[len(want):])
	}
	if !errors.Is(outcome.Err, ErrRateLimited) {
		t.Errorf("a round within the hour failed with %v, want ErrRateLimited", outcome.Err)
	}

	clock.advance(time.Nanosecond)
	s.round(testsupport.Context(t))
	if want = append(want, want...); !slices.Equal(asked, want) {
		t.Errorf("asked %v, want %v after the hour", asked, want)
	}
}

// TestEgressNoWaiting holds regclient to not waiting inside a round: an answer that names a time
// ends the round at once. The round's context would end a wait, and it is then found ended.
func TestEgressNoWaiting(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			asked := 0
			s, outcome := rounds(t, newTestClock(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
				asked++
				return answer(req, status, http.Header{"Retry-After": {"3600"}}), nil
			}))
			ctx := testsupport.Context(t)
			s.round(ctx)
			if ctx.Err() != nil {
				t.Fatalf("the round waited until its context ended: %v", ctx.Err())
			}
			if asked != 1 || outcome.Cancelled || outcome.Err == nil {
				t.Errorf("%d requests and %+v, want one and a failed round", asked, outcome)
			}
			if status == http.StatusTooManyRequests && !errors.Is(outcome.Err, errs.ErrHTTPRateLimit) {
				t.Errorf("the round failed with %v, want the registry's rate limit", outcome.Err)
			}
		})
	}
}

// TestEgressTokenLimitIsCounted is a 429 from the token endpoint, which regclient reports as
// unauthorized, as it does a 403: the guard's count tells the two apart.
func TestEgressTokenLimitIsCounted(t *testing.T) {
	for status, limits := range map[int]uint64{http.StatusTooManyRequests: 1, http.StatusForbidden: 0} {
		registry := releasetest.NewRegistry()
		s, outcome := rounds(t, newTestClock(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/token" {
				return answer(req, status, nil), nil
			}
			return registry.RoundTrip(req)
		}))
		s.round(testsupport.Context(t))
		if !errors.Is(outcome.Err, errs.ErrHTTPUnauthorized) || errors.Is(outcome.Err, errs.ErrHTTPRateLimit) {
			t.Errorf("%d for the token: the round failed with %v; regclient has changed what it says", status, outcome.Err)
		}
		if got := s.guard.LimitAnswers(); got != limits {
			t.Errorf("%d for the token: %d limit answers, want %d", status, got, limits)
		}
	}
}

// endless is a body that does not end, and counts what was read of it.
type endless struct{ read int64 }

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	e.read += int64(len(p))
	return len(p), nil
}

// TestEgressAnswerWithoutEnd: an answer that does not end fails the round as one that cannot be read,
// and little more than the limit of it is read. regclient reads both of these without a limit.
func TestEgressAnswerWithoutEnd(t *testing.T) {
	for path, begins := range map[string]string{
		"/v2/ianglennon/tierplan/tags/list": `{"tags":["`,
		"/token":                            `{"token":"`,
	} {
		t.Run(path, func(t *testing.T) {
			registry := releasetest.NewRegistry()
			body := &endless{}
			s, outcome := rounds(t, newTestClock(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
				res, err := registry.RoundTrip(req)
				if err == nil && res.StatusCode == http.StatusOK && req.URL.Path == path {
					res.Header.Del("Content-Length")
					res.ContentLength = -1
					// It ends far past the limit, so that a missing one fails the test and not the machine.
					res.Body = io.NopCloser(io.MultiReader(strings.NewReader(begins), io.LimitReader(body, 8*maxAnswerBytes)))
				}
				return res, err
			}))
			s.round(testsupport.Context(t))
			if outcome.Code != CodeUnexpectedAnswer || !errors.Is(outcome.Err, errAnswerTooLarge) {
				t.Errorf("round: %+v, want %s for an answer that is too large", *outcome, CodeUnexpectedAnswer)
			}
			if body.read == 0 || body.read > 2*maxAnswerBytes {
				t.Errorf("%d bytes were read, want some and about %d at most", body.read, maxAnswerBytes)
			}
		})
	}
}

// TestEgressAnswerLimit is where the limit lies: what comes out of a packed answer is counted, one of
// just that size is whole, and every reader with a limit of its own stops before it.
func TestEgressAnswerLimit(t *testing.T) {
	for name, limit := range map[string]int64{
		"a manifest": manifestPullMax, "a bundle": maxBundle, "release notes": maxNotesResponse,
		"the mirror's metadata": func() int64 {
			c, err := config.New("https://"+trustRootHost, nil)
			if err != nil {
				t.Fatal(err)
			}
			return max(c.RootMaxLength, c.TimestampMaxLength, c.SnapshotMaxLength, c.TargetsMaxLength)
		}(),
	} {
		if limit >= maxAnswerBytes {
			t.Errorf("%s may be %d bytes, and an answer only %d", name, limit, maxAnswerBytes)
		}
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size := int64(maxAnswerBytes)
		if r.URL.Path == "/more" {
			size++
		}
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("Accept-Encoding is %q, want gzip", r.Header.Get("Accept-Encoding"))
		}
		w.Header().Set("Content-Encoding", "gzip")
		packed := gzip.NewWriter(w)
		_, _ = io.CopyN(packed, &endless{}, size)
		_ = packed.Close()
	}))
	t.Cleanup(server.Close)
	base, ok := server.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatal("the test server's client has no http.Transport")
	}
	base.TLSClientConfig.ServerName = "example.com" // the name in the certificate of httptest
	base.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	s := newTestService(base, nil)
	for path, want := range map[string]error{"/just": nil, "/more": errAnswerTooLarge} {
		req, err := http.NewRequestWithContext(testsupport.Context(t), http.MethodGet, "https://ghcr.io"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		// One that a library sets itself does not get round the count.
		req.Header.Set("Accept-Encoding", "identity")
		res, err := s.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if n != maxAnswerBytes || !errors.Is(err, want) {
			t.Errorf("%s: %d bytes and %v, want %d and %v", path, n, err, maxAnswerBytes, want)
		}
	}
}
