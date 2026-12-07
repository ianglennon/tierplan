// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package wire is the contract between the TierPlan server and its agents: the
// WebSocket subprotocol, the handshake messages, the reason codes and the kind
// byte that opens every multiplexed stream. The server and the agent are built
// from different modules and released together, so everything both sides must
// agree on lives here and nowhere else. Standard library only.
//
// Every deployed agent speaks this handshake (D-05), so a change that an old
// agent cannot follow ships as a new subprotocol name (tierplan.agent.v2) and
// the server accepts both for a window. That is what Subprotocol is for.
package wire

import "time"

const (
	// Subprotocol names the handshake. It is also the version transition
	// mechanism: an incompatible handshake becomes tierplan.agent.v2.
	Subprotocol = "tierplan.agent.v1"
	// ProtoVersion is the protocol version carried in every handshake message
	// and signed into the transcript.
	ProtoVersion = 1
	// MaxHandshakeBytes is the read limit of the raw WebSocket until the
	// handshake has finished. Wrapping the connection as a net.Conn removes the
	// limit, so it is applied before that point only.
	MaxHandshakeBytes = 16 << 10
	// HandshakeTimeout bounds the whole handshake, from accept to welcome.
	HandshakeTimeout = 10 * time.Second
	// DefaultHeartbeatMs is how often an agent sends a heartbeat, in
	// milliseconds (D-41). The welcome message tells the agent the value.
	DefaultHeartbeatMs = 10_000
)

// StreamKindDockerHTTP is the first byte of a server-opened stream that carries
// plain HTTP/1.1 to the agent's allowlisting proxy in front of the Docker
// socket. A stream that starts with any other byte is closed by the agent.
const StreamKindDockerHTTP byte = 0x01

// The control stream is the one stream the agent opens after the welcome; this is
// its first byte. It carries newline-delimited JSON, an agent message per line
// (heartbeats), and the server may write lines back. Each side ignores a line
// whose type it does not know, so later plans add messages without a protocol
// change.
const StreamKindControl byte = 0x02

// StreamKindHostNet is the first byte of a server-opened stream that asks the
// agent for its host's IPv4 routes. The server opens it only when the agent
// reported Facts.HostNet == HostNetOK; an agent older than Phase 10 closes a
// stream of a kind it does not know, so the server never asks one. The agent
// writes one JSON HostNetDoc read fresh from its route file and closes the
// stream. It reads one file and runs nothing: it never reaches the Docker socket.
const StreamKindHostNet byte = 0x03

// StreamKindScan is the first byte of a server-opened stream that carries the
// scan frames of proto/scanwire: a request to scan one image the agent's host
// holds, the agent's progress, its result, and the request to turn scanning off.
// The server opens it only when the agent reported Facts.Scan != nil; an agent
// older than Phase 30 closes a stream of a kind it does not know, so the server
// never asks one. The agent reaches its own engine to export the image and never
// sends the image through the tunnel, only the report.
const StreamKindScan byte = 0x04

// StreamKindDB is the first byte of a server-opened stream that carries the
// frames of proto/dbwire: an offer of a vulnerability DB build, the agent's
// answer, the blob in binary chunks, and the agent's report of what it installed.
// The server opens it only when the agent reported Facts.Scan with DBSyncSchema
// above 0; an agent older than Phase 31 closes a stream of a kind it does not
// know, so the server never asks one.
const StreamKindDB byte = 0x05

// What Facts.HostNet says about the host route file.
const (
	// HostNetOK means the agent can read the host's route file.
	HostNetOK = "ok"
	// HostNetUnmounted means the route file is not mounted, or not readable.
	HostNetUnmounted = "unmounted"
)

// HostNetDoc.Error codes.
const (
	// HostNetUnreadable means the route file could not be read.
	HostNetUnreadable = "unreadable"
	// HostNetTooLarge means a line or the file was larger than the agent reads.
	HostNetTooLarge = "too_large"
)

// MaxHostNetBytes is the most a server reads from a host-net stream: the 512
// routes an agent keeps come to well under half of it.
const MaxHostNetBytes = 64 << 10

// MaxControlLine is the longest line either side accepts on the control stream.
// The agent is authenticated by then, but not trusted to be well behaved.
const MaxControlLine = 64 << 10

// Message types, the value of the "t" field.
const (
	TypeChallenge = "challenge"
	TypeAuth      = "auth"
	TypeWelcome   = "welcome"
	TypeRefuse    = "refuse"
)

// Control-stream message types, the value of the "t" field of a line.
const (
	// TypeHeartbeat is sent by the agent every heartbeatMs.
	TypeHeartbeat = "heartbeat"
	// TypeDenied is sent by the agent for every request its policy refused.
	TypeDenied = "denied"
	// TypeRenew is sent by the agent when its certificate is due for renewal
	// (D-04). The server answers TypeRenewed or TypeRenewRefused.
	TypeRenew = "renew"
	// TypeRenewed is the server's answer to TypeRenew: the new certificate.
	TypeRenewed = "renewed"
	// TypeRenewRefused is the server's answer when it will not renew.
	TypeRenewRefused = "renew_refused"
	// TypeURLs is sent by the server to a connected agent when the address agents
	// dial, or the server's pins, changed (D-19, D-06).
	TypeURLs = "urls"
)

// Why the server did not renew a certificate, the code of a RenewRefused message.
// A revoked agent is told ReasonRevoked, and the server closes its session.
const (
	// RenewNotDue means the certificate still has more than half of its life left.
	// The agent asks at two thirds of the life, so a request earlier than half is
	// a fault or a flood, and every renewal is a write on the single database
	// writer.
	RenewNotDue = "not_due"
	// RenewInternal means the server failed while renewing. The agent retries.
	RenewInternal = "internal_error"
)

// Limits on a URLUpdate, which the agent applies to what a server sends.
const (
	// MaxPushedURLs is how many addresses one URLUpdate may list.
	MaxPushedURLs = 8
	// MaxURLLen is the longest address an agent keeps.
	MaxURLLen = 2048
)

// Why the agent refused a request, the reason of a Denied message.
const (
	// DeniedAllowlist means the request is not on the agent's allowlist.
	DeniedAllowlist = "allowlist"
	// DeniedReadOnly means the host set TIERPLAN_AGENT_READ_ONLY and the request
	// would change something.
	DeniedReadOnly = "read_only_flag"
	// DeniedHostPolicy means the host did not set
	// TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES and the service spec, a volume it
	// mounts, or a volume create gives tasks host access.
	DeniedHostPolicy = "host_policy"
)

// Modes of an auth message.
const (
	// ModeEnrol is the first connection of a host: it presents the join token
	// and a public key, and receives a certificate.
	ModeEnrol = "enrol"
	// ModeHello is every later connection: it presents the certificate and
	// signs with the key it was issued for.
	ModeHello = "hello"
)

// Challenge is the first message, server to agent. The nonce is fresh for
// every connection.
type Challenge struct {
	T             string   `json:"t"`
	Proto         int      `json:"proto"`
	Nonce         []byte   `json:"nonce"`
	TS            int64    `json:"ts"`
	ServerVersion string   `json:"serverVersion,omitempty"`
	Features      []string `json:"features,omitempty"`
}

// Auth is the agent's answer to the challenge. Sig is an Ed25519 signature over
// the transcript (see package authn): a proof of possession of the key in Pub
// when enrolling, and a proof of identity under the certificate's key in hello
// mode.
type Auth struct {
	T            string `json:"t"`
	Mode         string `json:"mode"`
	Proto        int    `json:"proto"`
	AgentVersion string `json:"agentVersion,omitempty"`
	// AgentID is the agent's ID, set in hello mode only.
	AgentID string `json:"agentId,omitempty"`
	// Aud is the host[:port] the agent dialed. The server checks it against its
	// own public URL, so a relay to a different host fails.
	Aud   string `json:"aud"`
	Nonce []byte `json:"nonce"`
	TS    int64  `json:"ts"`
	// Cert is the agent's DER certificate (hello mode).
	Cert []byte `json:"cert,omitempty"`
	// Pub is the agent's Ed25519 public key (enrol mode).
	Pub []byte `json:"pub,omitempty"`
	// Token is the join token (enrol mode). It travels here and never in a URL
	// so a proxy does not log it.
	Token string `json:"token,omitempty"`
	// EKM is the TLS exported keying material, empty when the agent has none.
	EKM   []byte `json:"ekm,omitempty"`
	Sig   []byte `json:"sig"`
	Facts Facts  `json:"facts"`
}

// Facts is what an agent reports about itself and its engine.
type Facts struct {
	EngineID        string      `json:"engineId,omitempty"`
	Hostname        string      `json:"hostname,omitempty"`
	EngineReachable bool        `json:"engineReachable"`
	APIVersion      string      `json:"apiVersion,omitempty"`
	EngineVersion   string      `json:"engineVersion,omitempty"`
	Swarm           *SwarmFacts `json:"swarm,omitempty"`
	Policy          PolicyFacts `json:"policy"`
	// HostNet says whether the agent can read its host's routes: HostNetOK or
	// HostNetUnmounted. Absent means an agent older than Phase 10, which has no
	// host-net stream; the server asks only when it is HostNetOK.
	HostNet string `json:"hostNet,omitempty"`
	// Scan says whether the agent can scan images, and with which scanner, DB and
	// limits. Absent means an agent too old to scan, which the server shows as
	// needing an update, never as clean or not scanned yet.
	Scan *ScanFacts `json:"scan,omitempty"`
}

// SwarmFacts describes the swarm a host belongs to. Only a manager knows the
// cluster ID.
type SwarmFacts struct {
	State      string   `json:"state"`
	NodeID     string   `json:"nodeId,omitempty"`
	ClusterID  string   `json:"clusterId,omitempty"`
	Control    bool     `json:"control"`
	ManagerIDs []string `json:"managerIds,omitempty"`
}

// PolicyFacts are the limits the host owner set on the agent (D-28).
type PolicyFacts struct {
	ReadOnly   bool `json:"readOnly"`
	SelfUpdate bool `json:"selfUpdate"`
	// PrivilegedServices is true when the host set
	// TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES, so a manager's agent forwards
	// service specs that give tasks host access, and every agent-managed host's
	// agent forwards the volume creates it would refuse (volume creates). Absent
	// reads as false.
	PrivilegedServices bool `json:"privilegedServices,omitempty"`
}

const (
	// ScanProtoVersion is the newest ScanFacts.V this tree speaks. An agent reports 1
	// up to it, by what its scanner image can do (the pin's wrapperProto), so V can
	// be lower; the version a feature needs is its own
	// constant, ScanProtoRematch for a rematch.
	ScanProtoVersion = 2
	// ScanProtoRematch is the ScanFacts.V from which an agent speaks the rematch
	// mode and the inventory frames of scanwire. An agent reporting ScanFacts.V
	// below it is never sent a rematch (D-08).
	ScanProtoRematch = 2
	// MaxScanFactText is the longest any string of ScanFacts is. The agent cuts to
	// it, so the hello stays under MaxHandshakeBytes however long an engine's or a
	// file's text is, and the server cuts to it again when it accepts the hello.
	MaxScanFactText = 128
)

// ScanFacts is what an agent reports about scanning on its host. Every field is
// untrusted on the server side, which checks it once when it accepts the hello:
// every string is stripped of control characters and cut to MaxScanFactText; a
// State that does not pass ValidScanState reads as ScanStateUnavailable and a
// Reason that does not pass ValidScanReason is dropped; a DB value outside the
// three reads as ScanDBUnknown; a DBUpdatedAt that is not RFC 3339 is dropped;
// and a negative number reads as zero.
type ScanFacts struct {
	V int `json:"v"`
	// Scanner and ScannerVersion name the scanner the agent runs, for example
	// "trivy" and "0.76.2".
	Scanner        string `json:"scanner"`
	ScannerVersion string `json:"scannerVersion"`
	// ScannerDigest is the digest of the scanner image the agent is pinned to.
	// Empty when the pin holds none (a release that has not published it).
	ScannerDigest string `json:"scannerDigest,omitempty"`
	// DB is ScanDBPresent, ScanDBAbsent or ScanDBUnknown.
	DB string `json:"db"`
	// DBSchema and DBUpdatedAt (RFC 3339) describe the DB on the volume, when one
	// is present. Phase 31 serves the DB whose schema the scanner reads.
	DBSchema    int    `json:"dbSchema,omitempty"`
	DBUpdatedAt string `json:"dbUpdatedAt,omitempty"`
	// DBSyncSchema is the DB schema this agent's scanner reads (its pin) and
	// accepts over a StreamKindDB stream, reported whether or not a DB is on the
	// volume. Absent or 0 means the agent cannot receive a DB and the server never
	// opens one. The server offers only this schema. DBSchema and DBUpdatedAt keep
	// their meaning: the DB on the volume, when one is present.
	DBSyncSchema int `json:"dbSyncSchema,omitempty"`
	// State is one of the ScanState* values; Reason says why for off-like states.
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Container and Volume say whether the scanner container and its volume exist
	// on the host now. The server compares them with the environment's setting at
	// every hello and sends ScanOff when scanning is off but either is present.
	Container bool `json:"container"`
	Volume    bool `json:"volume"`
	// Limits are the limits the agent applies: its ceilings after clamping.
	Limits ScanLimits `json:"limits"`
}

// ScanLimits are the effective scan limits of a host.
type ScanLimits struct {
	MemoryBytes   int64 `json:"memoryBytes"`
	NanoCPUs      int64 `json:"nanoCpus"`
	Concurrency   int   `json:"concurrency"`
	MaxImageBytes int64 `json:"maxImageBytes"`
	BudgetSeconds int   `json:"budgetSeconds"`
}

// ScanFacts.State values.
const (
	// ScanStateOff means scanning is off here and no container is wanted.
	ScanStateOff = "off"
	// ScanStateDisabledByHost means the host owner turned scanning off, or the
	// agent is read-only; Reason says which.
	ScanStateDisabledByHost = "disabled_by_host"
	// ScanStateUnavailable means the agent cannot scan now; Reason says why.
	ScanStateUnavailable = "unavailable"
	// ScanStateIdle means the agent can scan and no job runs.
	ScanStateIdle = "idle"
	// ScanStateRunning means a scan job is running.
	ScanStateRunning = "running"
)

// ScanFacts.DB values. A probe that failed is unknown, never absent: absent
// means the agent looked and found no DB.
const (
	ScanDBPresent = "present"
	ScanDBAbsent  = "absent"
	ScanDBUnknown = "unknown"
)

// ScanFacts.Reason values.
const (
	// ScanReasonReadOnly: TIERPLAN_AGENT_READ_ONLY is set, which implies scanning
	// off unless TIERPLAN_AGENT_SCAN=on is also set.
	ScanReasonReadOnly = "read_only"
	// ScanReasonHostOff: the host owner set TIERPLAN_AGENT_SCAN=off.
	ScanReasonHostOff = "host_off"
	// ScanReasonHostTooSmall: the host has less than 1 GiB of memory.
	ScanReasonHostTooSmall = "host_too_small"
	// ScanReasonScannerUnpublished: the agent's pin holds no scanner digest yet.
	ScanReasonScannerUnpublished = "scanner_unpublished"
	// ScanReasonScannerUnavailable: the pinned scanner image is not on the host
	// and could not be pulled.
	ScanReasonScannerUnavailable = "scanner_unavailable"
	// ScanReasonEngineUnreachable: the agent could not reach its engine.
	ScanReasonEngineUnreachable = "engine_unreachable"
)

// ValidScanState reports whether s is exactly one of the ScanState* values.
func ValidScanState(s string) bool {
	switch s {
	case ScanStateOff, ScanStateDisabledByHost, ScanStateUnavailable, ScanStateIdle, ScanStateRunning:
		return true
	}
	return false
}

// ValidScanReason reports whether s is exactly one of the ScanReason* values.
func ValidScanReason(s string) bool {
	switch s {
	case ScanReasonReadOnly, ScanReasonHostOff, ScanReasonHostTooSmall,
		ScanReasonScannerUnpublished, ScanReasonScannerUnavailable, ScanReasonEngineUnreachable:
		return true
	}
	return false
}

// HostRoute is one IPv4 route of the agent's host, as the agent read it: a
// destination network (masked, never the default route, never a single host)
// and the interface it leaves by. The server treats every field as untrusted.
type HostRoute struct {
	Iface   string `json:"iface"`
	Dst     string `json:"dst"`
	Gateway string `json:"gw,omitempty"`
}

// HostNetDoc is the one document an agent writes on a StreamKindHostNet stream.
type HostNetDoc struct {
	V         int         `json:"v"`
	Routes    []HostRoute `json:"routes"`
	Truncated bool        `json:"truncated,omitempty"`
	// Error is HostNetUnreadable or HostNetTooLarge, with no routes.
	Error string `json:"error,omitempty"`
}

// Welcome is the server's answer to a successful handshake. Cert is the DER
// certificate issued during enrolment and empty in hello mode.
type Welcome struct {
	T           string   `json:"t"`
	AgentID     string   `json:"agentId"`
	EnvID       string   `json:"envId"`
	Cert        []byte   `json:"cert,omitempty"`
	HeartbeatMs int      `json:"heartbeatMs"`
	URLs        []string `json:"urls,omitempty"`
	Pins        []string `json:"pins,omitempty"`
	ServerTime  int64    `json:"serverTime"`
}

// Refuse is the server's answer to a handshake it will not accept. The server
// closes the connection with status 1008 and Code as the reason afterwards.
type Refuse struct {
	T            string `json:"t"`
	Code         string `json:"code"`
	Detail       string `json:"detail,omitempty"`
	RetryAfterMs int    `json:"retryAfterMs,omitempty"`
}

// Heartbeat is the agent's proof of life on the control stream. The server keeps
// it in memory only (RESEARCH Pitfall 8).
type Heartbeat struct {
	T string `json:"t"`
	// EngineReachable is whether GET /_ping on the Docker socket answered.
	EngineReachable bool `json:"engineReachable"`
	// ClockMs is the agent's clock in Unix milliseconds, for the clock-skew hint.
	ClockMs int64 `json:"clockMs"`
}

// Denied is the agent telling the server that its policy refused a request, with
// what was asked and why. The server records it in the audit log (D-29): it means
// a bug in TierPlan or a server that is asking for more than it should. Method and
// Path come from the server's own request, so they are capped on both ends.
type Denied struct {
	T      string `json:"t"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Renew is the agent asking for a new certificate for the key it already holds.
// It carries nothing: the server knows the agent from the session.
type Renew struct {
	T string `json:"t"`
}

// Renewed is the server's answer to a Renew: a DER certificate for the same key,
// with a new serial and a fresh lifetime.
type Renewed struct {
	T    string `json:"t"`
	Cert []byte `json:"cert"`
}

// RenewRefused is the server saying it did not renew. Code is one of the Renew
// codes above or ReasonRevoked.
type RenewRefused struct {
	T    string `json:"t"`
	Code string `json:"code"`
}

// URLUpdate is the server telling a connected agent where to dial from now on and
// which server pins are current. URLs lists the endpoints, the one to dial first
// at the front. The agent keeps the address it had before in its dial list for a
// while (D-19), but the server accepts only its current host and port, so that
// entry is an undo window, not a fallback the server honours. Pins are what a welcome carries: the server's own certificate pins.
type URLUpdate struct {
	T    string   `json:"t"`
	URLs []string `json:"urls"`
	Pins []string `json:"pins,omitempty"`
}

// Reasons are the connection failure codes of D-40. They are what the UI and
// the OpenAPI contract show, each with plain-language text and a fix hint.
const (
	ReasonAgentOffline        = "agent_offline"
	ReasonTLSUntrusted        = "tls_untrusted"
	ReasonAuthRejected        = "auth_rejected"
	ReasonCertExpired         = "cert_expired"
	ReasonRevoked             = "revoked"
	ReasonBlocked             = "blocked"
	ReasonVersionIncompatible = "version_incompatible"
	ReasonClockSkew           = "clock_skew"
	ReasonTimeout             = "timeout"
	ReasonNotAManager         = "not_a_manager"
	ReasonNoQuorum            = "no_quorum"
	ReasonClusterChanged      = "cluster_changed"
	ReasonEngineUnreachable   = "engine_unreachable"
	ReasonUnsupportedEngine   = "unsupported_engine"
	ReasonAgentPolicyDenied   = "agent_policy_denied"
	// ReasonUnknownAgent is a hello refused because the certificate was issued by
	// the environment's own CA for an agent the environment does not know, as
	// happens to an agent enrolled after the backup this server was restored from
	// (D-31). It is only ever said to a holder of a certificate the environment
	// really issued; every other failed hello stays ReasonAuthRejected.
	ReasonUnknownAgent = "unknown_agent"
)

// ReasonSelfNetworkPeer refuses a handshake that reached TierPlan through its own ingress route: the TCP
// peer is on TierPlan's self network, so the connection came through the proxy, not from the agent's
// host. Agents connect to TierPlan directly, never through an ingress hostname (SELF-05, D-10). It is a
// handshake refusal, not a D-40 status code: no environment is ever put in this state. An agent that does
// not know the code logs it as it is.
const ReasonSelfNetworkPeer = "self_network_peer"

// Refusals only an enrolment can meet. token_disabled and token_superseded are
// never sent to the agent: each is reported as auth_rejected and kept specific
// in the audit detail, so a probe cannot tell a disabled or replaced token from
// a wrong one.
const (
	RefuseDuplicateEnvironment = "duplicate_environment"
	RefuseTypeMismatch         = "type_mismatch"
	// RefuseHostMismatch means a standalone environment is bound to one host and a
	// different host enrolled into it.
	RefuseHostMismatch      = "host_mismatch"
	RefuseTokenDisabled     = "token_disabled"
	RefuseTokenSuperseded   = "token_superseded"
	RefuseInsecureTransport = "insecure_transport"
	RefuseRateLimited       = "rate_limited"
	// RefuseHostAlreadyConnected means the host that is enrolling already has an agent
	// in this environment that is connected now: a second agent on one host, such as
	// a leftover container next to a new one or a cloned VM. The enrolment is refused
	// rather than retiring the connected agent, so two agents on one host do not
	// replace each other forever (review 17-2 WR-02). It passes once the other agent
	// is gone, so the agent waits the maximum backoff and tries again.
	RefuseHostAlreadyConnected = "host_already_connected"
	// RefuseNodeNotInSwarm means the swarm node an enrolling agent reports is not in the node
	// list a manager of the environment last gave the server. It passes once the node is
	// listed, so the agent retries with ordinary backoff: a node that just joined enrols at
	// a retry after the next read of the list. The server sends it only to an agent of
	// release 0.1.1 or later, which knows it; an older agent would exit on it at its first
	// enrolment, so it is sent RefuseRateLimited with a wait instead.
	RefuseNodeNotInSwarm = "node_not_in_swarm"
	// RefuseHostnameMismatch means the host name the enrolling agent reports is not a valid DNS
	// host name (RFC 1123 labels), or, on a swarm, is not the host name the swarm's node list
	// gives for the node the agent reports. It passes once the host is renamed or the list is
	// read again, so the agent retries with ordinary backoff. The server sends it only to an
	// agent of release 0.3.0 or later, which knows it; an older agent would exit on it at its
	// first enrolment, so it is sent RefuseRateLimited with a wait instead. The audit keeps the
	// specific reason, hostname_invalid or hostname_not_node.
	RefuseHostnameMismatch = "hostname_mismatch"
	// RefuseInternal means the server failed while handling an otherwise valid
	// handshake. The agent should retry with backoff.
	RefuseInternal = "internal_error"
)

// MaxIdentityLen is the longest engine, node or cluster ID either side accepts.
const MaxIdentityLen = 128

// ValidIdentity reports whether s may be an engine, node or cluster ID: 1 to 128
// characters of letters, digits, colon, underscore, dot and hyphen. Real IDs are
// hex, base 36 or colon-separated groups. The agent drops an ID that fails this
// and the server refuses one, so none reaches SQL or the audit log.
func ValidIdentity(s string) bool {
	if s == "" || len(s) > MaxIdentityLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == ':', c == '_', c == '.', c == '-':
		default:
			return false
		}
	}
	return true
}
