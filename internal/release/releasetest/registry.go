// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package releasetest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	registryHost = "ghcr.io"
	// blobHost is where GHCR sends every blob request on to.
	blobHost = "pkg-containers.githubusercontent.com"
	// notesHost is GitHub's API, which the release notes are read from, and notesPath the path of one
	// release there, before its version.
	notesHost = "api.github.com"
	notesPath = "/repos/ianglennon/tierplan/releases/tags/"
	// registryToken is the anonymous token the registry hands out and then asks for.
	registryToken = "releasetest"
)

// Request is one request the registry was sent, as it was sent.
type Request struct {
	Method string
	Host   string
	Path   string
	Header http.Header
}

// Registry is an offline GHCR that serves the fixtures. It is an http.RoundTripper, so a test hands
// it to the release check as its transport and no request reaches a network. It answers as GHCR
// does: an anonymous bearer token, the tag list, manifests, 404 for the referrers API, the fallback
// tag sha256-<hex> that holds the referrers instead, and a redirect for every blob. It is GitHub too,
// for the notes of the releases Notes was told of. A request for any other host answers 404, and is
// recorded like the rest. It is safe for concurrent use.
type Registry struct {
	mu       sync.Mutex
	refs     map[string]map[string]string
	added    map[string][]byte
	omitted  map[string]bool
	notes    map[string]note
	requests []Request
	status   int
	held     *hold
}

// note is what GitHub says of one release.
type note struct {
	status int
	text   string
}

type hold struct {
	skip    int
	arrived chan struct{}
	release chan struct{}
}

// NewRegistry is a registry with every image of every fixture version.
func NewRegistry() *Registry {
	return &Registry{refs: Refs(), added: map[string][]byte{}, omitted: map[string]bool{}, notes: map[string]note{}}
}

// Omit leaves out repository's image of version: its tag is still listed, and its manifest is not
// there.
func (r *Registry) Omit(repository, version string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.omitted[repository+":"+strings.TrimPrefix(version, "v")] = true
}

// Point moves repository's tag to digest, which may be an object of another repository: the
// registry serves objects by their digest alone, as a registry that was written to would.
func (r *Registry) Point(repository, tag, digest string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refs[repository][tag] = digest
}

// Notes sets what GitHub answers for the release version (v0.4.0): status, and with 200 a release
// whose notes are text. A 403 says that no request is left, as GitHub does at its limit. A version
// that Notes was never told of answers 404, as one GitHub does not know.
func (r *Registry) Notes(version string, status int, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notes[version] = note{status: status, text: text}
}

// Fail makes every request from now on answer with status; 0 ends that.
func (r *Registry) Fail(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status = status
}

// Hold makes one request wait: the one that comes after the next skip requests, so 0 is the next.
// arrived is closed when that request has come in, and it is answered when release is called or its
// context ends. No other request is held. release may be called more than once.
func (r *Registry) Hold(skip int) (arrived <-chan struct{}, release func()) {
	h := &hold{skip: skip, arrived: make(chan struct{}), release: make(chan struct{})}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held = h
	return h.arrived, sync.OnceFunc(func() { close(h.release) })
}

// Pad puts n referrers that carry no signature bundle in front of the referrers of repository's
// image of version.
func (r *Registry) Pad(repository, version string, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	index := r.refs[repository][strings.TrimPrefix(version, "v")]
	fallback := strings.Replace(index, ":", "-", 1)
	raw, ok := Object(r.refs[repository][fallback])
	if !ok {
		panic("releasetest: no referrers of " + repository + " " + version)
	}
	var referrers map[string]any
	if err := json.Unmarshal(raw, &referrers); err != nil {
		panic(fmt.Sprintf("releasetest: referrers of %s: %v", repository, err))
	}
	real, _ := referrers["manifests"].([]any)
	var padded []any
	for i := range n {
		manifest := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
			`"config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},`+
			`"layers":[],"annotations":{"padding":"%d"}}`, i)
		padded = append(padded, map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"digest":    r.add(manifest),
			"size":      len(manifest),
		})
	}
	referrers["manifests"] = append(padded, real...)
	out, err := json.Marshal(referrers)
	if err != nil {
		panic(fmt.Sprintf("releasetest: referrers of %s: %v", repository, err))
	}
	r.refs[repository][fallback] = r.add(out)
}

// add keeps a made-up object under its own digest. The caller holds the lock.
func (r *Registry) add(object []byte) string {
	sum := sha256.Sum256(object)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	r.added[digest] = object
	return digest
}

// Requests are the requests so far, oldest first.
func (r *Registry) Requests() []Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

// RoundTrip records the request and answers it.
func (r *Registry) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	r.mu.Lock()
	r.requests = append(r.requests, Request{Method: req.Method, Host: req.URL.Host, Path: req.URL.Path, Header: req.Header.Clone()})
	held := r.held
	switch {
	case held == nil:
	case held.skip > 0:
		held.skip--
		held = nil
	default:
		r.held = nil
	}
	r.mu.Unlock()
	if held != nil {
		close(held.arrived)
		select {
		case <-held.release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.status != 0:
		return respond(req, r.status, nil, nil), nil
	case req.URL.Host == blobHost:
		if body, ok := r.object(strings.TrimPrefix(req.URL.Path, "/ghcr1/blobs/")); ok {
			return respond(req, http.StatusOK, http.Header{"Content-Type": {"application/octet-stream"}}, body), nil
		}
	case req.URL.Host == registryHost:
		return r.answer(req), nil
	case req.URL.Host == notesHost:
		return r.release(req), nil
	}
	return respond(req, http.StatusNotFound, nil, nil), nil
}

// release is what GitHub says of one release. The caller holds the lock.
func (r *Registry) release(req *http.Request) *http.Response {
	version, ok := strings.CutPrefix(req.URL.Path, notesPath)
	said, known := r.notes[version]
	if !ok || !known {
		return respond(req, http.StatusNotFound, nil, nil)
	}
	switch {
	case said.status == http.StatusForbidden:
		return respond(req, said.status, http.Header{"X-Ratelimit-Remaining": {"0"}}, nil)
	case said.status != http.StatusOK:
		return respond(req, said.status, nil, nil)
	}
	body, err := json.Marshal(map[string]any{"tag_name": version, "body": said.text})
	if err != nil {
		panic(fmt.Sprintf("releasetest: the notes of %s: %v", version, err))
	}
	return respond(req, http.StatusOK, http.Header{"Content-Type": {"application/json"}}, body)
}

// answer is what ghcr.io says. The caller holds the lock.
func (r *Registry) answer(req *http.Request) *http.Response {
	jsonType := http.Header{"Content-Type": {"application/json"}}
	if req.URL.Path == "/token" {
		return respond(req, http.StatusOK, jsonType, []byte(`{"token":"`+registryToken+`"}`))
	}
	// /v2/<owner>/<name>/<kind>/<what>
	parts := strings.Split(strings.TrimPrefix(req.URL.Path, "/v2/"), "/")
	if len(parts) != 4 {
		return respond(req, http.StatusNotFound, nil, nil)
	}
	name, kind, what := parts[0]+"/"+parts[1], parts[2], parts[3]
	if req.Header.Get("Authorization") != "Bearer "+registryToken {
		return respond(req, http.StatusUnauthorized, http.Header{"Www-Authenticate": {
			`Bearer realm="https://` + registryHost + `/token",service="` + registryHost + `",scope="repository:` + name + `:pull"`,
		}}, nil)
	}
	repository := registryHost + "/" + name
	refs := r.refs[repository]
	switch {
	case kind == "tags" && what == "list" && refs != nil:
		tags := make([]string, 0, len(refs))
		for tag := range refs {
			tags = append(tags, tag)
		}
		slices.Sort(tags)
		body, err := json.Marshal(map[string]any{"name": name, "tags": tags})
		if err != nil {
			panic(fmt.Sprintf("releasetest: tags of %s: %v", repository, err))
		}
		return respond(req, http.StatusOK, jsonType, body)
	case kind == "manifests":
		digest := what
		if !strings.Contains(what, ":") {
			digest = refs[what]
			if r.omitted[repository+":"+what] {
				digest = ""
			}
		}
		body, ok := r.object(digest)
		if !ok {
			return respond(req, http.StatusNotFound, jsonType, []byte(`{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`))
		}
		var manifest struct {
			MediaType string `json:"mediaType"`
		}
		if err := json.Unmarshal(body, &manifest); err != nil {
			panic(fmt.Sprintf("releasetest: %s: %v", digest, err))
		}
		return respond(req, http.StatusOK, http.Header{"Content-Type": {manifest.MediaType}, "Docker-Content-Digest": {digest}}, body)
	case kind == "blobs":
		return respond(req, http.StatusTemporaryRedirect, http.Header{"Location": {"https://" + blobHost + "/ghcr1/blobs/" + what + "?sig=releasetest"}}, nil)
	}
	// The referrers API among them: GHCR has none.
	return respond(req, http.StatusNotFound, nil, nil)
}

// object is a fixture object or a made-up one. The caller holds the lock.
func (r *Registry) object(digest string) ([]byte, bool) {
	if b, ok := r.added[digest]; ok {
		return b, true
	}
	return Object(digest)
}

// respond is a response to req. A HEAD gets the headers of the body and not the body.
func respond(req *http.Request, status int, header http.Header, body []byte) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	header.Set("Content-Length", strconv.Itoa(len(body)))
	res := &http.Response{
		Status:     strconv.Itoa(status) + " " + http.StatusText(status),
		StatusCode: status,
		Proto:      "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:        header,
		ContentLength: int64(len(body)),
		Body:          io.NopCloser(bytes.NewReader(body)),
		Request:       req,
	}
	if req.Method == http.MethodHead {
		res.Body = http.NoBody
	}
	return res
}
