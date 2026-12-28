// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"bytes"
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
)

var (
	// ErrNoLeader means the engine is a manager of a swarm that has no leader, so it can neither read nor change anything
	// of the cluster until one is there again. Nothing was decided about what was asked.
	ErrNoLeader = errors.New("dockerx: the swarm has no leader")
	// ErrNotManager means the engine refused a question about the cluster because it is not a manager of the swarm. It
	// is what an engine answers a request with; ErrNotSwarmManager is what SwarmSettings makes of the engine's info.
	ErrNotManager = errors.New("dockerx: the engine is not a manager of the swarm")
)

// serviceSpecUpdateTimeout bounds one update of a service from its raw spec.
const serviceSpecUpdateTimeout = 30 * time.Second

// ServiceSpecUpdate sends spec, byte for byte, as the new spec of the service id whose version is version. It is for a
// spec that was read from the engine and patched as raw JSON: the client's own ServiceUpdate takes the typed spec, which
// drops every field this client does not know. No registry credential goes with it, so the engine keeps the one of the
// spec. The request is sent once and never again; a service that was changed since it was read is ErrServiceChanged, and
// one that does not exist ErrServiceNotFound.
func (c *Client) ServiceSpecUpdate(ctx context.Context, id string, version uint64, spec json.RawMessage) error {
	// The client's own request code is private and takes the typed spec, so this one is made here. The version
	// negotiation is the client's, and the host is a name that is never looked up: the transport dials the engine.
	target := "http://docker/v" + c.cur().ClientVersion() + "/services/" + url.PathEscape(id) + "/update?version=" + strconv.FormatUint(version, 10)

	ctx, cancel := context.WithTimeout(ctx, serviceSpecUpdateTimeout)
	defer cancel()
	// G704: the host is a placeholder; the transport dials the engine whatever the URL says.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(spec)) //nolint:gosec // G704, see above
	if err != nil {
		return fmt.Errorf("update the service on %s: %w", c.t.Describe(), err)
	}
	req.Header.Set("Content-Type", "application/json")
	hc := &http.Client{Transport: &http.Transport{
		DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return c.t.DialContext(ctx, "", "") },
		DisableKeepAlives: true,
	}}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req) //nolint:gosec // G704, see above
	if err != nil {
		return fmt.Errorf("update the service on %s: %w", c.t.Describe(), err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxSwarmUpdateAnswer))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	msg := engineMessage(raw)
	switch {
	case strings.Contains(msg, outOfSequence):
		return fmt.Errorf("update the service on %s: %w", c.t.Describe(), ErrServiceChanged)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("update the service on %s: %w", c.t.Describe(), ErrServiceNotFound)
	}
	return fmt.Errorf("update the service on %s: %s: %s", c.t.Describe(), resp.Status, msg)
}
