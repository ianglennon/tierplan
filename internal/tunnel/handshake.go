// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/proto/authn"
	"github.com/ianglennon/tierplan/proto/wire"
)

// maxCertBytes bounds a certificate in a hello. A real one is under 1 KiB; the
// handshake read limit is the outer bound, this keeps parsing cheap.
const maxCertBytes = 8 << 10

// joinTokenPrefix starts every join token: tpjt_<environment ID>_<secret>. The
// agents package makes them; the hub only reads the environment ID out of a
// refused one, to say where the refusal happened.
const joinTokenPrefix = "tpjt_"

// detailSelfNetworkPeer is what an agent that reached TierPlan through its own ingress route is told.
const detailSelfNetworkPeer = "Agents connect to TierPlan directly, never through its ingress route. Point the agent at the agent URL."

// peerInfo is what the handler knows about the connection that the signed
// handshake must agree with.
type peerInfo struct {
	ip string
	// tls is the connection state when TierPlan terminates TLS itself.
	tls *tls.ConnectionState
	// trusted is true when the peer is a proxy in TIERPLAN_TRUSTED_PROXIES.
	trusted bool
	// aud is the host[:port] the agent must have addressed.
	aud string
	// sentAt is when the challenge was sent and recvAt when the answer arrived,
	// on the server's clock; the agent's clock is measured against their midpoint.
	sentAt, recvAt time.Time
}

// accepted is a handshake the verifier let through.
type accepted struct {
	AgentID, EnvID string
	// Cert is the certificate issued to an agent that enrolled, empty for hello.
	Cert         []byte
	AgentVersion string
	Facts        wire.Facts
	IP           string
	// ClockOffset is how far the agent's clock is ahead of the server's.
	ClockOffset time.Duration
	// URLs is the address list the welcome carried, so the session can tell the
	// agent when it has changed before the control stream opened.
	URLs []string
}

// handshake runs the challenge, auth and welcome exchange. It sends a refuse
// message and closes the connection itself when the agent is turned away, and
// then reports false.
func (h *Hub) handshake(ctx context.Context, c *websocket.Conn, r *http.Request, aud string) (accepted, bool) {
	ip := clientAddr(r)

	serverNonce := make([]byte, nonceLen)
	if _, err := rand.Read(serverNonce); err != nil {
		h.log.Error("generate a handshake nonce", "error", err)
		h.refuse(ctx, c, wire.RefuseInternal, "the server could not start the handshake")
		return accepted{}, false
	}
	sentAt := h.now()
	if err := writeJSON(ctx, c, wire.Challenge{
		T: wire.TypeChallenge, Proto: wire.ProtoVersion, Nonce: serverNonce, TS: sentAt.UnixMilli(),
		ServerVersion: h.serverVersion,
	}); err != nil {
		return accepted{}, false
	}

	// The read of the auth has a shorter limit than the handshake: a client that
	// upgrades and stays silent would otherwise pin one of the handshake slots for
	// the whole handshake timeout for the price of one connection attempt (T-02-24).
	// Only this read is bounded. Verification, which can wait on the database, and
	// the welcome stay under the caller's context.
	rctx, rcancel := context.WithTimeout(ctx, h.firstFrame)
	typ, data, err := c.Read(rctx)
	rcancel()
	recvAt := h.now()
	if err != nil {
		h.log.Info("agent handshake did not complete", "ip", ip, "error", err)
		return accepted{}, false
	}
	if typ != websocket.MessageText {
		h.turnAway(ctx, c, ip, "", "", wire.ReasonAuthRejected, "a handshake message must be a text frame", "not_text")
		return accepted{}, false
	}
	var a wire.Auth
	if err := json.Unmarshal(data, &a); err != nil || a.T != wire.TypeAuth {
		h.turnAway(ctx, c, ip, "", "", wire.ReasonAuthRejected, "the handshake message is malformed", "malformed")
		return accepted{}, false
	}

	// A peer on TierPlan's own self network is the ingress proxy relaying a connect that came in through
	// TierPlan's own route. It is refused before verifyAuth: the live trusted set would otherwise let it
	// skip the channel binding, and an agent must reach TierPlan directly (SELF-05, D-10 point 3, A-05). A
	// peer trusted only through TIERPLAN_TRUSTED_PROXIES is not on the self network and goes on as before.
	var acc accepted
	if httpx.PeerOnSelfNetwork(r.Context()) {
		err = &RefuseError{Code: wire.ReasonSelfNetworkPeer, Detail: detailSelfNetworkPeer, AuditReason: wire.ReasonSelfNetworkPeer}
	} else {
		acc, err = h.verifyAuth(ctx, a, serverNonce, peerInfo{
			ip: ip, tls: r.TLS, trusted: httpx.PeerTrusted(r.Context()), aud: aud, sentAt: sentAt, recvAt: recvAt,
		})
	}
	if err != nil {
		var re *RefuseError
		if errors.As(err, &re) {
			h.log.Info("agent handshake refused", "ip", ip, "mode", clip(a.Mode, 16), "code", re.Code, "reason", re.AuditReason, "quiet", re.Quiet)
			// A quiet refusal is expected to clear on the agent's next try: nobody is told and nothing is
			// recorded for it (D-09).
			if !re.Quiet {
				// Told before the agent is, so whoever watches has the event by the time
				// the agent can try again.
				if h.notifier != nil {
					h.notifier.AgentRefused(refusalEnv(a), re.Code, clip(a.Mode, 16), clip(a.Facts.Hostname, maxAuditNode), ip)
				}
				h.recordRefusal(ctx, ip, re.Code, a.Mode, a.Facts.Hostname, re.AuditReason)
			}
			h.refuseAfter(ctx, c, re.Code, re.Detail, re.RetryAfter)
		} else {
			h.log.Error("agent handshake failed", "ip", ip, "mode", clip(a.Mode, 16), "error", err)
			h.refuse(ctx, c, wire.RefuseInternal, "the server failed to verify this agent; it will retry")
		}
		return accepted{}, false
	}

	acc.URLs = h.URLs()
	if err := writeJSON(ctx, c, wire.Welcome{
		T: wire.TypeWelcome, AgentID: acc.AgentID, EnvID: acc.EnvID, Cert: acc.Cert,
		HeartbeatMs: int(h.heartbeat / time.Millisecond), URLs: acc.URLs, Pins: h.Pins(), ServerTime: h.now().UnixMilli(),
	}); err != nil {
		h.log.Warn("agent went away before the welcome", "agent_id", acc.AgentID, "error", err)
		return accepted{}, false
	}
	return acc, true
}

// verifyAuth checks an auth message and dispatches by mode. The cheap checks
// come first and need no database: protocol version, shape, audience and the
// channel binding. Only then is the verifier asked, with a transcript the
// handler rebuilt itself from the challenge it sent, never one the agent
// supplied. A refusal is a *RefuseError; any other error is a server fault.
func (h *Hub) verifyAuth(ctx context.Context, a wire.Auth, serverNonce []byte, p peerInfo) (accepted, error) {
	malformed := &RefuseError{Code: wire.ReasonAuthRejected, Detail: "the handshake message is malformed", AuditReason: "malformed"}

	// The protocol and the version window come first, for both modes: they need no
	// database and no key, and an agent that cannot work with this server should
	// hear that before anything else about it (D-25).
	agentVersion := clip(a.AgentVersion, 64)
	if ok, tooOld, detail := Compatible(h.serverVersion, agentVersion, a.Proto); !ok {
		reason := "too_new"
		switch {
		case a.Proto != wire.ProtoVersion:
			reason = "protocol"
		case tooOld:
			reason = "too_old"
		}
		if h.updateHint != nil {
			if hint := h.updateHint(tooOld, environmentType(a.Facts)); hint != "" {
				detail += ". " + hint
			}
		}
		return accepted{}, &RefuseError{Code: wire.ReasonVersionIncompatible, Detail: detail, AuditReason: reason}
	}
	// The scan facts are made safe once, here, so the verifier, the session and
	// every later reader see only checked values (SV-05).
	a.Facts.Scan = cleanScanFacts(a.Facts.Scan)

	switch {
	case a.Mode != wire.ModeEnrol && a.Mode != wire.ModeHello:
		return accepted{}, malformed
	case len(a.Nonce) != nonceLen || len(a.Sig) != ed25519.SignatureSize:
		return accepted{}, malformed
	case a.Mode == wire.ModeEnrol && len(a.Pub) != ed25519.PublicKeySize:
		return accepted{}, malformed
	case a.Mode == wire.ModeHello && (len(a.Cert) == 0 || len(a.Cert) > maxCertBytes):
		return accepted{}, malformed
	case a.Aud != p.aud:
		// A relay to a different host signs a different audience and fails here.
		h.log.Warn("agent handshake addressed to a different host", "ip", p.ip, "audience", clip(a.Aud, 256), "expected", p.aud)
		return accepted{}, &RefuseError{
			Code:        wire.ReasonAuthRejected,
			Detail:      "the handshake was addressed to a different host than this server's public URL",
			AuditReason: "audience",
		}
	}

	// Channel binding (D-05). When TierPlan terminates TLS itself both ends compute
	// the same exporter value, authn.EKM over tls.ConnectionState.ExportKeyingMaterial; behind a TLS-terminating proxy they cannot, so the
	// comparison is made only for a peer that is not a trusted proxy (RESEARCH
	// Pattern 2). A mismatch for such a peer means a proxy that is not listed in
	// TIERPLAN_TRUSTED_PROXIES, or a relay.
	ekm := a.EKM
	if p.tls != nil && !p.trusted {
		ekm = authn.EKM(p.tls)
		if !authn.EKMEqual(a.EKM, ekm) {
			h.log.Warn("agent handshake is not bound to this TLS connection; a TLS-terminating proxy may be missing from TIERPLAN_TRUSTED_PROXIES", "ip", p.ip)
			return accepted{}, &RefuseError{
				Code:        wire.ReasonAuthRejected,
				Detail:      "the handshake is not bound to this TLS connection; if a reverse proxy terminates TLS, add it to TIERPLAN_TRUSTED_PROXIES",
				AuditReason: "channel_binding",
			}
		}
	}

	// What the host is is not decided here. The Verifier checks the identity the
	// agent reported (type, host, cluster and duplicates for an enrolment, a changed
	// cluster for a hello) at its place in RESEARCH Pattern 2's order, after the
	// block list and before the clock: agents.CheckIdentity and agents.CheckCluster.
	// Each answers with a refusal that is turned away through turnAway, so the new
	// codes (duplicate_environment, type_mismatch, host_mismatch, cluster_changed) are
	// audited and published like any other.

	// The agent's clock against the middle of the time the exchange took, so the
	// round trip does not count as skew (D-45). The Verifier refuses an offset past
	// MaxClockOffset at the right point of its own checks; the hub keeps it for
	// the session, which warns past ClockWarnOffset.
	offset := time.UnixMilli(a.TS).Sub(p.sentAt.Add(p.recvAt.Sub(p.sentAt) / 2))

	if a.Mode == wire.ModeHello {
		res, err := h.v.Hello(ctx, HelloRequest{
			AgentID: a.AgentID, Cert: a.Cert, Sig: a.Sig,
			Transcript:   authn.Transcript(a.Mode, a.Proto, serverNonce, a.Nonce, p.aud, a.Cert, ekm),
			AgentVersion: agentVersion, Facts: a.Facts, IP: p.ip, ClockOffset: offset,
		})
		if err != nil {
			return accepted{}, err
		}
		return accepted{
			AgentID: res.AgentID, EnvID: res.EnvID, AgentVersion: agentVersion, Facts: a.Facts, IP: p.ip, ClockOffset: offset,
		}, nil
	}

	req := EnrolRequest{
		Token: a.Token, Pub: a.Pub, Sig: a.Sig,
		Transcript:   authn.Transcript(a.Mode, a.Proto, serverNonce, a.Nonce, p.aud, a.Pub, ekm),
		AgentVersion: agentVersion, Facts: a.Facts, IP: p.ip, ClockOffset: offset,
	}
	res, err := h.v.Enrol(ctx, req)
	if err != nil {
		return accepted{}, err
	}
	return accepted{
		AgentID: res.AgentID, EnvID: res.EnvID, Cert: res.Cert, AgentVersion: req.AgentVersion, Facts: req.Facts, IP: p.ip,
		ClockOffset: offset,
	}, nil
}

// turnAway records the refusal, through the throttle, and then tells the agent.
func (h *Hub) turnAway(ctx context.Context, c *websocket.Conn, ip, mode, node, code, detail, reason string) {
	h.recordRefusal(ctx, ip, code, mode, node, reason)
	h.refuse(ctx, c, code, detail)
}

// refuse tells the agent why it is turned away, then closes the connection with
// policy-violation status and the code as the reason.
func (h *Hub) refuse(ctx context.Context, c *websocket.Conn, code, detail string) {
	h.refuseAfter(ctx, c, code, detail, 0)
}

// refuseAfter is refuse for a refusal that passes, with the time after which the
// agent may try again.
func (h *Hub) refuseAfter(ctx context.Context, c *websocket.Conn, code, detail string, retryAfter time.Duration) {
	_ = writeJSON(ctx, c, wire.Refuse{
		T: wire.TypeRefuse, Code: code, Detail: detail, RetryAfterMs: int(retryAfter / time.Millisecond),
	})
	_ = c.Close(websocket.StatusPolicyViolation, code)
}

// environmentType is what kind of environment the agent's host belongs to, from
// the facts it reported: a swarm node when its swarm is active, else a standalone
// host. The refusal's update hint depends on it.
func environmentType(f wire.Facts) string {
	if f.Swarm != nil && f.Swarm.State == "active" {
		return "swarm"
	}
	return "standalone"
}

// refusalEnv is the environment a refused handshake said it was for: the ID in an
// enrolment's join token, or the one in a hello's certificate, read without
// checking anything. It is only where the event for a person watching is routed,
// and the receiver confirms the environment exists before it uses it; it is
// never evidence that the attempt had any right to the environment. An attempt
// that names none gives "".
func refusalEnv(a wire.Auth) string {
	var id string
	switch a.Mode {
	case wire.ModeEnrol:
		rest, ok := strings.CutPrefix(a.Token, joinTokenPrefix)
		if !ok {
			return ""
		}
		id, _, _ = strings.Cut(rest, "_")
	case wire.ModeHello:
		if len(a.Cert) == 0 || len(a.Cert) > maxCertBytes {
			return ""
		}
		leaf, err := x509.ParseCertificate(a.Cert)
		if err != nil || len(leaf.Subject.OrganizationalUnit) != 1 {
			return ""
		}
		id = leaf.Subject.OrganizationalUnit[0]
	}
	if _, err := uuid.Parse(id); err != nil {
		return ""
	}
	return id
}
