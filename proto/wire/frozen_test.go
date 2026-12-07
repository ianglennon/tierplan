// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wire

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// golden compares the JSON of v with testdata/<name>.json byte for byte. The
// files are the contract: an agent in the field parses exactly these bytes, so a
// failure here is a change of the frozen format, not a test to refresh. -update
// writes the files for a new message and must not be used to make a failure pass.
func golden(t *testing.T, name string, v any) []byte {
	t.Helper()
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s: %v", name, err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", name+".json")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil { //nolint:gosec // a golden file in the repository
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) //nolint:gosec // a golden file in the repository
	if err != nil {
		t.Fatalf("read the golden file: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s no longer matches its golden file (this format is frozen for all of 0.x):\n got: %s\nwant: %s", name, got, want)
	}
	return want
}

// withExtra adds an unknown field to a JSON object, as a later version would.
func withExtra(t *testing.T, line []byte) []byte {
	t.Helper()
	s := strings.TrimSpace(string(line))
	if !strings.HasSuffix(s, "}") {
		t.Fatalf("not an object: %s", s)
	}
	return []byte(strings.TrimSuffix(s, "}") + `,"futureField":{"a":[1,2]},"another":"x"}`)
}

func TestFrozenMessagesMatchTheirGoldenFiles(t *testing.T) {
	golden(t, "update", Update{T: TypeUpdate, ID: "req-1", Image: "ghcr.io/ianglennon/tierplan-agent:0.2.1"})
	golden(t, "update_digest", Update{T: TypeUpdate, Image: "ghcr.io/ianglennon/tierplan-agent@sha256:" + strings.Repeat("a", 64)})
	golden(t, "uninstall", Uninstall{T: TypeUninstall, ID: "req-2", RemoveData: true})
	golden(t, "uninstall_service", Uninstall{T: TypeUninstall, ID: "req-3", RemoveData: true, Service: true})
	golden(t, "update_result", UpdateResult{T: TypeUpdateResult, ID: "req-1", OK: true})
	golden(t, "update_result_error", UpdateResult{T: TypeUpdateResult, OK: false, Error: UpdateErrImageNotOwnRepository})
}

func TestTheInsecureSessionRefusalCodeIsTheStringTheServerAndTheUIKnow(t *testing.T) {
	if UpdateErrInsecureSession != "insecure_session" {
		t.Fatalf("UpdateErrInsecureSession = %q", UpdateErrInsecureSession)
	}
}

func TestFrozenMessageTypeNamesDoNotChange(t *testing.T) {
	for got, want := range map[string]string{
		TypeUpdate:       "update",
		TypeUninstall:    "uninstall",
		TypeUpdateResult: "update_result",
	} {
		if got != want {
			t.Errorf("a frozen message type changed: %q, want %q", got, want)
		}
	}
}

func TestFrozenMessagesIgnoreUnknownFieldsAndKeepTheKnownOnes(t *testing.T) {
	t.Run("update", func(t *testing.T) {
		var m Update
		if err := json.Unmarshal(withExtra(t, golden(t, "update", Update{T: TypeUpdate, ID: "req-1", Image: "ghcr.io/ianglennon/tierplan-agent:0.2.1"})), &m); err != nil {
			t.Fatalf("an unknown field must not fail the parse: %v", err)
		}
		if m.T != TypeUpdate || m.ID != "req-1" || m.Image != "ghcr.io/ianglennon/tierplan-agent:0.2.1" {
			t.Fatalf("known fields lost: %+v", m)
		}
	})
	t.Run("uninstall", func(t *testing.T) {
		var m Uninstall
		if err := json.Unmarshal(withExtra(t, golden(t, "uninstall", Uninstall{T: TypeUninstall, ID: "req-2", RemoveData: true})), &m); err != nil {
			t.Fatalf("an unknown field must not fail the parse: %v", err)
		}
		if m.T != TypeUninstall || m.ID != "req-2" || !m.RemoveData {
			t.Fatalf("known fields lost: %+v", m)
		}
	})
	t.Run("uninstall with service", func(t *testing.T) {
		var m Uninstall
		if err := json.Unmarshal(withExtra(t, golden(t, "uninstall_service", Uninstall{T: TypeUninstall, ID: "req-3", RemoveData: true, Service: true})), &m); err != nil {
			t.Fatalf("an unknown field must not fail the parse: %v", err)
		}
		if m.T != TypeUninstall || m.ID != "req-3" || !m.RemoveData || !m.Service {
			t.Fatalf("known fields lost: %+v", m)
		}
	})
	t.Run("update_result", func(t *testing.T) {
		var m UpdateResult
		if err := json.Unmarshal(withExtra(t, golden(t, "update_result", UpdateResult{T: TypeUpdateResult, ID: "req-1", OK: true})), &m); err != nil {
			t.Fatalf("an unknown field must not fail the parse: %v", err)
		}
		if m.T != TypeUpdateResult || m.ID != "req-1" || !m.OK || m.Error != "" {
			t.Fatalf("known fields lost: %+v", m)
		}
	})
}

// A request without an id is legal, and the result then carries an empty id.
func TestAnUpdateWithoutAnIDParsesAndItsResultCarriesAnEmptyID(t *testing.T) {
	var m Update
	if err := json.Unmarshal([]byte(`{"t":"update","image":"x/y:1"}`), &m); err != nil || m.ID != "" {
		t.Fatalf("parse: %v, id %q", err, m.ID)
	}
	b, _ := json.Marshal(UpdateResult{T: TypeUpdateResult})
	if got, want := string(b), `{"t":"update_result","id":"","ok":false,"error":""}`; got != want {
		t.Fatalf("an empty result is %s, want %s", got, want)
	}
}

func TestCapIDCutsToTheLimitOnACharacterBoundary(t *testing.T) {
	if got := CapID("abc"); got != "abc" {
		t.Fatalf("a short id changed: %q", got)
	}
	long := strings.Repeat("a", MaxMessageIDLen+10)
	if got := CapID(long); len(got) != MaxMessageIDLen {
		t.Fatalf("length %d, want %d", len(got), MaxMessageIDLen)
	}
	multi := strings.Repeat("é", MaxMessageIDLen) // two bytes each
	got := CapID(multi)
	if len(got) > MaxMessageIDLen || !strings.HasPrefix(multi, got) || strings.ContainsRune(got, '�') {
		t.Fatalf("the cut split a character: %q (%d bytes)", got, len(got))
	}
}

// fixedScanFacts is a frozen vector: the hello an agent that can scan sends.
func fixedScanFacts() Facts {
	return Facts{
		EngineReachable: true, APIVersion: "1.56", EngineVersion: "29.9.2",
		Policy:  PolicyFacts{SelfUpdate: true},
		HostNet: HostNetOK,
		Scan: &ScanFacts{
			V: ScanProtoVersion, Scanner: "trivy", ScannerVersion: "0.76.2",
			ScannerDigest: "sha256:" + strings.Repeat("b", 64),
			DB:            ScanDBPresent, DBSchema: 2, DBUpdatedAt: "2026-11-30T18:59:40Z",
			State: ScanStateIdle, Container: true, Volume: true,
			Limits: ScanLimits{MemoryBytes: 1 << 30, NanoCPUs: 1e9, Concurrency: 1, MaxImageBytes: 4 << 30, BudgetSeconds: 600},
		},
	}
}

func TestFrozenHelloFactsMatchTheirGoldenFiles(t *testing.T) {
	with := fixedScanFacts()
	golden(t, "facts_scan", with)

	// DBSyncSchema 0 is omitted, which facts_scan.json (unchanged) proves; with a
	// schema the hello carries "dbSyncSchema".
	sync := fixedScanFacts()
	sync.Scan.DBSyncSchema = 2
	if got := golden(t, "facts_scan_dbsync", sync); !strings.Contains(string(got), `"dbSyncSchema":2`) {
		t.Fatalf("the DB sync schema is missing from the hello: %s", got)
	}

	without := fixedScanFacts()
	without.Scan = nil
	got := golden(t, "facts_no_scan", without)
	if strings.Contains(string(got), `"scan"`) {
		t.Fatalf("an agent that cannot scan must omit the scan key: %s", got)
	}
}

func TestFrozenScanFactsIgnoreUnknownFieldsAndKeepTheKnownOnes(t *testing.T) {
	want := fixedScanFacts()
	line := golden(t, "facts_scan", want)

	// An unknown field at the top of the hello and one inside scan, as a later version would send.
	s := strings.TrimSpace(string(line))
	s = strings.Replace(s, `"scan":{`, `"scan":{"futureScanField":{"a":[1]},`, 1)
	var got Facts
	if err := json.Unmarshal(withExtra(t, []byte(s)), &got); err != nil {
		t.Fatalf("an unknown field must not fail the parse: %v", err)
	}
	if got.Scan == nil {
		t.Fatal("the scan facts were lost")
	}
	if !reflect.DeepEqual(got.Scan, want.Scan) {
		t.Fatalf("known scan fields lost:\n got: %+v\nwant: %+v", got.Scan, want.Scan)
	}
	if got.EngineVersion != want.EngineVersion || got.HostNet != want.HostNet || !got.Policy.SelfUpdate {
		t.Fatalf("known hello fields lost: %+v", got)
	}

	// The hello without scan decodes to a nil Scan: an agent too old to scan.
	var old Facts
	if err := json.Unmarshal(golden(t, "facts_no_scan", func() Facts { f := fixedScanFacts(); f.Scan = nil; return f }()), &old); err != nil {
		t.Fatal(err)
	}
	if old.Scan != nil {
		t.Fatalf("a hello without scan decoded to %+v", old.Scan)
	}
}

func TestFrozenScanFactsNamesDoNotChange(t *testing.T) {
	for _, p := range [][2]string{
		{ScanStateOff, "off"},
		{ScanStateDisabledByHost, "disabled_by_host"},
		{ScanStateUnavailable, "unavailable"},
		{ScanStateIdle, "idle"},
		{ScanStateRunning, "running"},
		{ScanDBPresent, "present"},
		{ScanDBAbsent, "absent"},
		{ScanDBUnknown, "unknown"},
		{ScanReasonReadOnly, "read_only"},
		{ScanReasonHostOff, "host_off"},
		{ScanReasonHostTooSmall, "host_too_small"},
		{ScanReasonScannerUnpublished, "scanner_unpublished"},
		{ScanReasonScannerUnavailable, "scanner_unavailable"},
		{ScanReasonEngineUnreachable, "engine_unreachable"},
	} {
		if p[0] != p[1] {
			t.Errorf("a frozen name changed: %q, want %q", p[0], p[1])
		}
	}
	if StreamKindScan != 0x04 {
		t.Errorf("StreamKindScan = %#x, want 0x04", StreamKindScan)
	}
	if StreamKindDB != 0x05 {
		t.Errorf("StreamKindDB = %#x, want 0x05", StreamKindDB)
	}
	field, ok := reflect.TypeOf(ScanFacts{}).FieldByName("DBSyncSchema")
	if !ok || field.Tag.Get("json") != "dbSyncSchema,omitempty" {
		t.Errorf("ScanFacts.DBSyncSchema json tag = %q, want %q", field.Tag.Get("json"), "dbSyncSchema,omitempty")
	}
	if ScanProtoVersion != 2 {
		t.Errorf("ScanProtoVersion = %d, want 2", ScanProtoVersion)
	}
	if ScanProtoVersion < ScanProtoRematch {
		t.Errorf("ScanProtoVersion = %d, below ScanProtoRematch %d", ScanProtoVersion, ScanProtoRematch)
	}
}
