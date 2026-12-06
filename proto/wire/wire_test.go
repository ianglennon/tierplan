// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wire

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func roundTrip[T any](t *testing.T, in T) T {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal %T: %v", in, err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal %T from %s: %v", in, b, err)
	}
	return out
}

func TestEveryMessageRoundTripsThroughJSON(t *testing.T) {
	nonce := bytes.Repeat([]byte{7}, 32)
	facts := Facts{
		EngineID: "ENG:1", Hostname: "node-1", EngineReachable: true, APIVersion: "1.52", EngineVersion: "29.1.0",
		Swarm:  &SwarmFacts{State: "active", NodeID: "n1", ClusterID: "c1", Control: true, ManagerIDs: []string{"n1", "n2"}},
		Policy: PolicyFacts{ReadOnly: true, SelfUpdate: false},
	}
	cases := map[string]any{
		"challenge": Challenge{T: TypeChallenge, Proto: ProtoVersion, Nonce: nonce, TS: 1700000000000, ServerVersion: "0.2.0", Features: []string{"x"}},
		"auth": Auth{T: TypeAuth, Mode: ModeEnrol, Proto: ProtoVersion, AgentVersion: "0.2.0", Aud: "tierplan.example:443", //nolint:gosec // the token is a placeholder in a round-trip test
			Nonce: nonce, TS: 1700000000001, Pub: []byte{1, 2, 3}, Token: "tpjt_x_y", EKM: nonce, Sig: []byte{9, 9}, Facts: facts},
		"auth hello": Auth{T: TypeAuth, Mode: ModeHello, Proto: ProtoVersion, AgentID: "a1", Aud: "h", Nonce: nonce, Cert: []byte{4, 5}, Sig: []byte{1}},
		"welcome": Welcome{T: TypeWelcome, AgentID: "a1", EnvID: "e1", Cert: []byte{1}, HeartbeatMs: DefaultHeartbeatMs,
			URLs: []string{"wss://h/agent/connect"}, Pins: []string{"sha256/abc"}, ServerTime: 1700000000002},
		"refuse": Refuse{T: TypeRefuse, Code: ReasonAuthRejected, Detail: "the join token was not accepted", RetryAfterMs: 5000},
		"facts":  facts,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			var out any
			switch v := in.(type) {
			case Challenge:
				out = roundTrip(t, v)
			case Auth:
				out = roundTrip(t, v)
			case Welcome:
				out = roundTrip(t, v)
			case Refuse:
				out = roundTrip(t, v)
			case Facts:
				out = roundTrip(t, v)
			}
			if !reflect.DeepEqual(in, out) {
				t.Fatalf("round trip changed the message:\n in: %+v\nout: %+v", in, out)
			}
		})
	}
}

func TestByteFieldsAreBase64OnTheWire(t *testing.T) {
	b, err := json.Marshal(Challenge{T: TypeChallenge, Nonce: []byte{0xff, 0xee}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"nonce":"/+4="`)) {
		t.Fatalf("nonce is not standard base64 in %s", b)
	}
}

func TestTheStreamKindAndSubprotocolAreFrozen(t *testing.T) {
	// These values are stored in, or spoken by, every deployed agent.
	if Subprotocol != "tierplan.agent.v1" || ProtoVersion != 1 || StreamKindDockerHTTP != 0x01 {
		t.Fatalf("a frozen wire constant changed: %q %d %#x", Subprotocol, ProtoVersion, StreamKindDockerHTTP)
	}
	if StreamKindControl != 0x02 || StreamKindHostNet != 0x03 {
		t.Fatalf("a stream kind changed: control %#x, host net %#x", StreamKindControl, StreamKindHostNet)
	}
}

func TestHostNetDocRoundTrips(t *testing.T) {
	in := HostNetDoc{V: 1, Routes: []HostRoute{{Iface: "eth0", Dst: "192.168.2.0/24", Gateway: "192.168.2.1"}, {Iface: "wg0", Dst: "10.8.0.0/24"}}, Truncated: true}
	if out := roundTrip(t, in); !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip changed the document:\n in: %+v\nout: %+v", in, out)
	}
	b, err := json.Marshal(HostNetDoc{V: 1, Routes: []HostRoute{{Iface: "wg0", Dst: "10.8.0.0/24"}}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"v":1,"routes":[{"iface":"wg0","dst":"10.8.0.0/24"}]}`; string(b) != want {
		t.Fatalf("doc = %s, want %s", b, want)
	}
}

func TestEveryD40ReasonCodeIsDefinedOnce(t *testing.T) {
	codes := []string{
		ReasonAgentOffline, ReasonTLSUntrusted, ReasonAuthRejected, ReasonCertExpired, ReasonRevoked,
		ReasonBlocked, ReasonVersionIncompatible, ReasonClockSkew, ReasonTimeout, ReasonNotAManager,
		ReasonNoQuorum, ReasonClusterChanged, ReasonEngineUnreachable, ReasonUnsupportedEngine, ReasonAgentPolicyDenied,
		ReasonUnknownAgent,
	}
	if RefuseNodeNotInSwarm != "node_not_in_swarm" {
		t.Fatalf("RefuseNodeNotInSwarm = %q, the agents of other versions read this exact text", RefuseNodeNotInSwarm)
	}
	if RefuseHostnameMismatch != "hostname_mismatch" {
		t.Fatalf("RefuseHostnameMismatch = %q, the agents of other versions read this exact text", RefuseHostnameMismatch)
	}
	if len(codes) != 16 {
		t.Fatalf("D-40 names 15 codes and D-31 adds one, the test lists %d", len(codes))
	}
	if ReasonSelfNetworkPeer != "self_network_peer" {
		t.Fatalf("ReasonSelfNetworkPeer = %q, the agents of other versions read this exact text", ReasonSelfNetworkPeer)
	}
	if ReasonUnknownAgent != "unknown_agent" {
		t.Fatalf("ReasonUnknownAgent = %q, the agents of other versions read this exact text", ReasonUnknownAgent)
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if c == "" || seen[c] {
			t.Fatalf("reason code %q is empty or duplicated", c)
		}
		seen[c] = true
	}
	for _, c := range []string{
		RefuseDuplicateEnvironment, RefuseTypeMismatch, RefuseHostMismatch, RefuseTokenDisabled, RefuseTokenSuperseded, RefuseInsecureTransport, RefuseRateLimited, RefuseInternal,
		RefuseHostAlreadyConnected, RefuseNodeNotInSwarm, RefuseHostnameMismatch, ReasonSelfNetworkPeer,
	} {
		if c == "" || seen[c] {
			t.Fatalf("enrolment refusal %q is empty or collides with a reason code", c)
		}
		seen[c] = true
	}
}

func TestAHeartbeatRoundTripsAndTheStreamKindsDiffer(t *testing.T) {
	in := Heartbeat{T: TypeHeartbeat, EngineReachable: true, ClockMs: 1700000000003}
	if out := roundTrip(t, in); out != in {
		t.Fatalf("heartbeat = %+v, want %+v", out, in)
	}
	b, _ := json.Marshal(in)
	if !bytes.Contains(b, []byte(`"t":"heartbeat"`)) || !bytes.Contains(b, []byte(`"engineReachable":true`)) {
		t.Errorf("the heartbeat's JSON names changed: %s", b)
	}
	if StreamKindControl == StreamKindDockerHTTP || StreamKindControl != 0x02 {
		t.Errorf("control stream kind = %#x", StreamKindControl)
	}
	kinds := []byte{StreamKindDockerHTTP, StreamKindControl, StreamKindHostNet, StreamKindScan, StreamKindDB}
	for i, a := range kinds {
		for _, b := range kinds[i+1:] {
			if a == b {
				t.Errorf("two stream kinds share the value %#x", a)
			}
		}
	}
}

func TestStreamKindDBIs0x05(t *testing.T) {
	if StreamKindDB != 0x05 {
		t.Fatalf("StreamKindDB = %#x, want 0x05", StreamKindDB)
	}
}

func TestADeniedMessageHasTheShapeTheServerReads(t *testing.T) {
	in := Denied{T: TypeDenied, Method: "POST", Path: "/containers/create", Reason: DeniedReadOnly}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"t":"denied","method":"POST","path":"/containers/create","reason":"read_only_flag"}`
	if string(b) != want {
		t.Fatalf("denied = %s, want %s", b, want)
	}
	if out := roundTrip(t, in); out != in {
		t.Fatalf("round trip = %+v, want %+v", out, in)
	}
	if DeniedAllowlist != "allowlist" || DeniedReadOnly != "read_only_flag" || DeniedHostPolicy != "host_policy" {
		t.Fatalf("reasons = %q, %q, %q", DeniedAllowlist, DeniedReadOnly, DeniedHostPolicy)
	}
}

// The new fact is optional on the wire: an agent that does not know it sends
// nothing, and the server reads that as false, so every existing golden stays
// byte-identical.
func TestPolicyFactsPrivilegedServicesIsOptional(t *testing.T) {
	b, err := json.Marshal(PolicyFacts{ReadOnly: true, SelfUpdate: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"readOnly":true,"selfUpdate":true}`; string(b) != want {
		t.Fatalf("policy = %s, want %s", b, want)
	}
	b, err = json.Marshal(PolicyFacts{PrivilegedServices: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"readOnly":false,"selfUpdate":false,"privilegedServices":true}`; string(b) != want {
		t.Fatalf("policy = %s, want %s", b, want)
	}
	var old PolicyFacts
	if err := json.Unmarshal([]byte(`{"readOnly":true,"selfUpdate":false}`), &old); err != nil || old.PrivilegedServices {
		t.Fatalf("a policy without the field read as %+v (%v)", old, err)
	}
}

func TestFactsHostNetIsOptional(t *testing.T) {
	b, err := json.Marshal(Facts{EngineReachable: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "hostNet") {
		t.Fatalf("facts without a host-net state carry the key: %s", b)
	}
	b, err = json.Marshal(Facts{EngineReachable: true, HostNet: HostNetOK})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"hostNet":"ok"`) {
		t.Fatalf("facts = %s, want hostNet ok", b)
	}
	var old Facts
	if err := json.Unmarshal([]byte(`{"engineReachable":true,"policy":{"readOnly":false,"selfUpdate":true}}`), &old); err != nil || old.HostNet != "" {
		t.Fatalf("facts from an older agent read as %+v (%v)", old, err)
	}
	// A receiver built before the field ignores it: the same JSON decodes into a
	// struct that has no HostNet.
	var unaware struct {
		EngineReachable bool `json:"engineReachable"`
	}
	if err := json.Unmarshal(b, &unaware); err != nil || !unaware.EngineReachable {
		t.Fatalf("a receiver without the field failed on %s: %v", b, err)
	}
}

func TestAHostNetDocOf512RoutesFitsTheStreamLimit(t *testing.T) {
	doc := HostNetDoc{V: 1}
	for range 512 {
		doc.Routes = append(doc.Routes, HostRoute{Iface: "0123456789abcde", Dst: "255.255.255.254/31", Gateway: "255.255.255.255"})
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) >= MaxHostNetBytes {
		t.Fatalf("the largest document is %d bytes, the limit is %d", len(b), MaxHostNetBytes)
	}
}

func TestValidIdentityAcceptsDockerIDsAndNothingElse(t *testing.T) {
	for _, ok := range []string{"7TRN:IPZB:QYBB:VPBQ:UWQD:ABJO:SQTX:3IBP:2Q5L:JQR7:EEL2:Z5ZX", "x3k2m9t0q4w5e6r7t8y9u0i1o", "9f2c8a1e-0b3d-4c5f-8a7e-1d2c3b4a5f60", "a_b.c-d", strings.Repeat("a", 128)} {
		if !ValidIdentity(ok) {
			t.Errorf("ValidIdentity(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "has space", "semi;colon", "quote'", "new\nline", "uni\u00e9", "slash/", strings.Repeat("a", 129)} {
		if ValidIdentity(bad) {
			t.Errorf("ValidIdentity(%q) = true", bad)
		}
	}
}

func TestRenewalMessagesHaveTheShapeBothEndsRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want string
	}{
		{"renew", Renew{T: TypeRenew}, `{"t":"renew"}`},
		{"renewed", Renewed{T: TypeRenewed, Cert: []byte{1, 2, 3}}, `{"t":"renewed","cert":"AQID"}`},
		{"renew_refused", RenewRefused{T: TypeRenewRefused, Code: RenewNotDue}, `{"t":"renew_refused","code":"not_due"}`},
	} {
		b, err := json.Marshal(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, b, tc.want)
		}
	}
	if TypeRenew != "renew" || TypeRenewed != "renewed" || TypeRenewRefused != "renew_refused" || RenewNotDue != "not_due" {
		t.Fatalf("renewal names changed: %q %q %q %q", TypeRenew, TypeRenewed, TypeRenewRefused, RenewNotDue)
	}
}

func TestAURLUpdateHasTheShapeBothEndsRead(t *testing.T) {
	in := URLUpdate{T: TypeURLs, URLs: []string{"wss://b.example/agent/connect"}, Pins: []string{"sha256/x"}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"t":"urls","urls":["wss://b.example/agent/connect"],"pins":["sha256/x"]}`
	if string(b) != want {
		t.Fatalf("urls = %s, want %s", b, want)
	}
	var out URLUpdate
	if err := json.Unmarshal(b, &out); err != nil || out.URLs[0] != in.URLs[0] || out.Pins[0] != in.Pins[0] {
		t.Fatalf("round trip = %+v (%v)", out, err)
	}
	if TypeURLs != "urls" {
		t.Fatalf("TypeURLs = %q", TypeURLs)
	}
}

func TestStreamKindScanIs0x04(t *testing.T) {
	if StreamKindScan != 0x04 {
		t.Fatalf("StreamKindScan = %#x, want 0x04", StreamKindScan)
	}
	kinds := map[byte]string{
		StreamKindDockerHTTP: "docker", StreamKindControl: "control",
		StreamKindHostNet: "hostnet", StreamKindScan: "scan",
	}
	if len(kinds) != 4 {
		t.Fatalf("two stream kinds share a byte: %v", kinds)
	}
}

func TestFactsScanIsOptionalAndAbsentMeansAnAgentTooOldToScan(t *testing.T) {
	b, err := json.Marshal(Facts{EngineReachable: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"scan"`) {
		t.Fatalf("a Facts without Scan carries the key: %s", b)
	}
	var f Facts
	if err := json.Unmarshal([]byte(`{"engineReachable":true,"policy":{"readOnly":false,"selfUpdate":false}}`), &f); err != nil {
		t.Fatal(err)
	}
	if f.Scan != nil {
		t.Fatalf("Scan = %+v, want nil for a hello from an older agent", f.Scan)
	}
	in := Facts{Scan: &ScanFacts{V: ScanProtoVersion, Scanner: "trivy", ScannerVersion: "0.76.2", DB: ScanDBPresent, State: ScanStateIdle}}
	if out := roundTrip(t, in); !reflect.DeepEqual(out, in) {
		t.Fatalf("round trip = %+v, want %+v", out.Scan, in.Scan)
	}
}

// TestALargestScanFactsHelloFitsTheHandshakeLimit builds the biggest hello the
// agent can send: every existing field at a realistic size and every ScanFacts
// string at MaxScanFactText. The handshake is read through a 16 KiB limit.
func TestALargestScanFactsHelloFitsTheHandshakeLimit(t *testing.T) {
	long := strings.Repeat("x", MaxScanFactText)
	ids := make([]string, 7) // a swarm has at most 7 managers
	for i := range ids {
		ids[i] = strings.Repeat("n", 25)
	}
	facts := Facts{
		EngineID: strings.Repeat("E", 64), Hostname: strings.Repeat("h", 253), EngineReachable: true,
		APIVersion: "1.56", EngineVersion: strings.Repeat("2", 64),
		Swarm:   &SwarmFacts{State: "active", NodeID: strings.Repeat("n", 25), ClusterID: strings.Repeat("c", 25), Control: true, ManagerIDs: ids},
		Policy:  PolicyFacts{ReadOnly: true, SelfUpdate: true, PrivilegedServices: true},
		HostNet: HostNetUnmounted,
		Scan: &ScanFacts{
			V: ScanProtoVersion, Scanner: long, ScannerVersion: long, ScannerDigest: long, DB: long,
			DBSchema: 1 << 30, DBUpdatedAt: long, State: long, Reason: long, Container: true, Volume: true,
			Limits: ScanLimits{MemoryBytes: 1<<62 - 1, NanoCPUs: 1<<62 - 1, Concurrency: 1 << 30, MaxImageBytes: 1<<62 - 1, BudgetSeconds: 1 << 30},
		},
	}
	auth := Auth{
		T: TypeAuth, Mode: ModeEnrol, Proto: ProtoVersion, AgentVersion: strings.Repeat("v", 64),
		AgentID: strings.Repeat("a", 36), Aud: strings.Repeat("a", 253) + ":443", Nonce: bytes.Repeat([]byte{7}, 32), TS: 1700000000001,
		Cert: bytes.Repeat([]byte{4}, 1200), Pub: bytes.Repeat([]byte{1}, 32), Token: strings.Repeat("t", 128),
		EKM: bytes.Repeat([]byte{2}, 32), Sig: bytes.Repeat([]byte{9}, 64), Facts: facts,
	}
	b, err := json.Marshal(auth)
	if err != nil {
		t.Fatal(err)
	}
	// The scan block alone is small, so the margin is the point of the test.
	scan, _ := json.Marshal(facts.Scan)
	if len(b) >= MaxHandshakeBytes {
		t.Fatalf("largest hello is %d bytes, limit %d (scan block %d)", len(b), MaxHandshakeBytes, len(scan))
	}
	t.Logf("largest hello %d bytes of %d, scan block %d", len(b), MaxHandshakeBytes, len(scan))
}

// TestALargestScanFactsHelloWithDBSyncFitsTheHandshakeLimit is the same hello as
// above with DBSyncSchema at the largest value the server accepts (dbwire's
// MaxSchema, 1000; wire never imports dbwire, so the number is written out).
func TestALargestScanFactsHelloWithDBSyncFitsTheHandshakeLimit(t *testing.T) {
	long := strings.Repeat("x", MaxScanFactText)
	ids := make([]string, 7)
	for i := range ids {
		ids[i] = strings.Repeat("n", 25)
	}
	facts := Facts{
		EngineID: strings.Repeat("E", 64), Hostname: strings.Repeat("h", 253), EngineReachable: true,
		APIVersion: "1.56", EngineVersion: strings.Repeat("2", 64),
		Swarm:   &SwarmFacts{State: "active", NodeID: strings.Repeat("n", 25), ClusterID: strings.Repeat("c", 25), Control: true, ManagerIDs: ids},
		Policy:  PolicyFacts{ReadOnly: true, SelfUpdate: true, PrivilegedServices: true},
		HostNet: HostNetUnmounted,
		Scan: &ScanFacts{
			V: ScanProtoVersion, Scanner: long, ScannerVersion: long, ScannerDigest: long, DB: long,
			DBSchema: 1 << 30, DBUpdatedAt: long, DBSyncSchema: 1000, State: long, Reason: long, Container: true, Volume: true,
			Limits: ScanLimits{MemoryBytes: 1<<62 - 1, NanoCPUs: 1<<62 - 1, Concurrency: 1 << 30, MaxImageBytes: 1<<62 - 1, BudgetSeconds: 1 << 30},
		},
	}
	auth := Auth{
		T: TypeAuth, Mode: ModeEnrol, Proto: ProtoVersion, AgentVersion: strings.Repeat("v", 64),
		AgentID: strings.Repeat("a", 36), Aud: strings.Repeat("a", 253) + ":443", Nonce: bytes.Repeat([]byte{7}, 32), TS: 1700000000001,
		Cert: bytes.Repeat([]byte{4}, 1200), Pub: bytes.Repeat([]byte{1}, 32), Token: strings.Repeat("t", 128),
		EKM: bytes.Repeat([]byte{2}, 32), Sig: bytes.Repeat([]byte{9}, 64), Facts: facts,
	}
	b, err := json.Marshal(auth)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"dbSyncSchema":1000`)) {
		t.Fatalf("the hello does not carry dbSyncSchema: %s", b)
	}
	if len(b) >= MaxHandshakeBytes {
		t.Fatalf("largest hello is %d bytes, limit %d", len(b), MaxHandshakeBytes)
	}
	// Without it the field is absent, so an agent that does not know it sends no
	// new bytes and every existing golden is unchanged.
	facts.Scan.DBSyncSchema = 0
	if plain, _ := json.Marshal(facts.Scan); bytes.Contains(plain, []byte("dbSyncSchema")) {
		t.Fatalf("a zero DBSyncSchema is on the wire: %s", plain)
	}
	t.Logf("largest hello with DB sync %d bytes of %d", len(b), MaxHandshakeBytes)
}

func TestValidScanStateAndReason(t *testing.T) {
	states := []string{ScanStateOff, ScanStateDisabledByHost, ScanStateUnavailable, ScanStateIdle, ScanStateRunning}
	for _, s := range states {
		if !ValidScanState(s) {
			t.Errorf("ValidScanState(%q) = false", s)
		}
	}
	reasons := []string{ScanReasonReadOnly, ScanReasonHostOff, ScanReasonHostTooSmall,
		ScanReasonScannerUnpublished, ScanReasonScannerUnavailable, ScanReasonEngineUnreachable}
	for _, r := range reasons {
		if !ValidScanReason(r) {
			t.Errorf("ValidScanReason(%q) = false", r)
		}
	}
	for _, bad := range []string{"", "OFF", "clean", "Idle", " idle", "idle ", "ok"} {
		if ValidScanState(bad) {
			t.Errorf("ValidScanState(%q) = true", bad)
		}
	}
	for _, bad := range []string{"", "READ_ONLY", "clean", "off", "host off"} {
		if ValidScanReason(bad) {
			t.Errorf("ValidScanReason(%q) = true", bad)
		}
	}
	// A state is not a reason and a reason is not a state.
	if ValidScanState(ScanReasonHostOff) || ValidScanReason(ScanStateOff) {
		t.Error("a state and a reason are interchangeable")
	}
	seen := map[string]bool{}
	for _, v := range append(append([]string{}, states...), reasons...) {
		if seen[v] {
			t.Errorf("value %q is defined twice", v)
		}
		seen[v] = true
	}
}

func TestScanDBValuesAreDistinct(t *testing.T) {
	if ScanDBPresent == ScanDBAbsent || ScanDBAbsent == ScanDBUnknown || ScanDBPresent == ScanDBUnknown {
		t.Fatal("the DB values must differ: a failed probe is unknown, never absent")
	}
}
