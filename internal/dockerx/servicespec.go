// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errhttp"
)

var (
	// ErrNoLeader means the engine is a manager of a swarm that has no leader, so it can neither read nor change anything
	// of the cluster until one is there again. Nothing was decided about what was asked.
	ErrNoLeader = errors.New("dockerx: the swarm has no leader")
	// ErrNotManager means the engine refused a question about the cluster because it is not a manager of the swarm. It
	// is what an engine answers a request with; ErrNotSwarmManager is what SwarmSettings makes of the engine's info.
	ErrNotManager = errors.New("dockerx: the engine is not a manager of the swarm")
)

// maxEngineMessage is how much of an engine's message an error of a service write holds, in characters.
const maxEngineMessage = 300

// notManagerMarker is in the message of the 503 an engine that is no manager answers every cluster question with.
const notManagerMarker = "not a swarm manager"

// clusterSentinel is what an engine's message says of the swarm that was asked: ErrNoLeader, ErrNotManager, or nil when
// it says neither. It is the one place where the two are read from a message.
func clusterSentinel(message string) error {
	switch {
	case strings.Contains(message, quorumLossMarker):
		return ErrNoLeader
	case strings.Contains(message, notManagerMarker):
		return ErrNotManager
	}
	return nil
}

// answerError is an error with a text of its own that is each of the errors it stands for.
type answerError struct {
	text string
	is   []error
}

func (e *answerError) Error() string   { return e.text }
func (e *answerError) Unwrap() []error { return e.is }

// ofCluster gives err, an error of the engine's client, the sentinel that its message means. The text and what else err
// is stay as they are.
func ofCluster(err error) error {
	if kind := clusterSentinel(err.Error()); kind != nil {
		return &answerError{text: err.Error(), is: []error{err, kind}}
	}
	return err
}

// serviceSpecUpdateTimeout bounds one update of a service from its raw spec.
const serviceSpecUpdateTimeout = 30 * time.Second

// LimitServiceSpecUpdate gives ServiceSpecUpdate of c another limit than serviceSpecUpdateTimeout, from its next call
// on. Tests use it, to reach the limit without waiting for it.
func LimitServiceSpecUpdate(c *Client, d time.Duration) { c.specLimit.Store(int64(d)) }

// ServiceSpecUpdate sends spec, byte for byte, as the new spec of the service id whose version is version. It is for a
// spec that was read from the engine and patched as raw JSON: the client's own ServiceUpdate takes the typed spec, which
// drops every field this client does not know. With a service that cannot exist it also asks whether this write would
// be let through (D-56). No registry credential goes with it, so the engine keeps the one of the spec. The request is
// sent once and never again. It speaks the API version the client has agreed on with the engine, so the caller has read
// something from it, or written to it, before.
//
// What became of it:
//   - nil: the engine took the spec;
//   - ErrServiceChanged: the service is at another version by now, and nothing was changed;
//   - ErrServiceNotFound, which IsNotFound reports too: there is no such service;
//   - ErrNoLeader, ErrNotManager: the engine can decide nothing about the cluster;
//   - a refusal of the class of its status: IsMethodNotAllowed, or what cerrdefs tells apart (400 an argument it calls
//     wrong, 403 a permission that is missing);
//   - IsUnreachable, or the context's error: no answer arrived, so the spec may or may not have been taken.
//
// The error names the service and, of an answer, the engine's own message, cut and without control characters. Nothing
// else of an answer is handed on: what stands in the engine's place may quote the request, and a spec holds secrets.
func (c *Client) ServiceSpecUpdate(ctx context.Context, id string, version uint64, spec json.RawMessage) error {
	what := "update the service " + id + " on " + c.t.Describe()
	// The client's own request code is private and takes the typed spec, so this one is made here. The version
	// negotiation is the client's, and the host is a name that is never looked up: the transport dials the engine.
	target := "http://docker/v" + c.cur().ClientVersion() + "/services/" + url.PathEscape(id) + "/update?version=" + strconv.FormatUint(version, 10)

	// The caller's context is kept apart: that the limit here has run out is the engine giving no answer, not the end of
	// the caller's wait.
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(time.Duration(c.specLimit.Load()), serviceSpecUpdateTimeout))
	defer cancel()
	// G704: the host is a placeholder; the transport dials the engine whatever the URL says.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(spec)) //nolint:gosec // G704, see above
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	req.Header.Set("Content-Type", "application/json")
	hc := &http.Client{Transport: &http.Transport{
		DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return c.t.DialContext(ctx, "", "") },
		DisableKeepAlives: true,
	}}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req) //nolint:gosec // G704, see above
	if err != nil {
		if caller.Err() == nil {
			err = &answerError{text: err.Error(), is: []error{err, cerrdefs.ErrUnavailable}}
		}
		return fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxSwarmUpdateAnswer))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return serviceSpecRefusal(what, resp.StatusCode, raw)
}

// serviceSpecRefusal is the error of an answer that is no success to the write that what names.
func serviceSpecRefusal(what string, status int, raw []byte) error {
	var answer struct {
		Message string `json:"message"`
	}
	// A body that is not the engine's JSON error is not the engine's message.
	_ = json.Unmarshal(raw, &answer)

	var is []error
	switch {
	case strings.Contains(answer.Message, outOfSequence):
		is = []error{ErrServiceChanged}
	case status == http.StatusNotFound:
		is = []error{ErrServiceNotFound, cerrdefs.ErrNotFound}
	default:
		is = []error{errhttp.ToNative(status)}
		if kind := clusterSentinel(answer.Message); kind != nil {
			is = append(is, kind)
		}
	}
	text := fmt.Sprintf("%s: %d %s", what, status, http.StatusText(status))
	if msg := oneLine(answer.Message, maxEngineMessage); msg != "" {
		text += ": " + msg
	}
	return &answerError{text: text, is: is}
}

// oneLine is s without its control characters and cut at most characters.
func oneLine(s string, most int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > most {
		return string(r[:most])
	}
	return s
}
