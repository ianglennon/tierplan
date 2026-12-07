// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scanwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
)

// allCodes is every error code the scan stream defines. The test below fails when
// a code is added to frames.go without being added here and to ValidCode.
var allCodes = []string{
	ErrResourceLimit, ErrTimeout, ErrTooLarge, ErrNoSpace, ErrImageGone,
	ErrDBMissing, ErrDBSchema, ErrBusy, ErrScannerError, ErrResultTooLarge,
	ErrScannerDigestMismatch, ErrScannerUnavailable, ErrDisabledByHost,
	ErrHostTooSmall, ErrSandboxMismatch, ErrInvalidRequest, ErrInsecureSession, ErrStopped,
}

func TestValidCodeAcceptsExactlyTheDefinedCodes(t *testing.T) {
	if len(allCodes) != 18 {
		t.Fatalf("%d codes, want 18", len(allCodes))
	}
	seen := map[string]bool{}
	for _, c := range allCodes {
		if c == "" || seen[c] {
			t.Errorf("code %q is empty or defined twice", c)
		}
		seen[c] = true
		if !ValidCode(c) {
			t.Errorf("ValidCode(%q) = false", c)
		}
	}
	for _, bad := range []string{"", "ok", "clean", "RESOURCE_LIMIT", "resource_limit ", " timeout", "remove_failed", "unknown"} {
		if ValidCode(bad) {
			t.Errorf("ValidCode(%q) = true", bad)
		}
	}
}

func TestCodeStringsAreTheWireValues(t *testing.T) {
	want := map[string]string{
		ErrResourceLimit: "resource_limit", ErrTimeout: "timeout", ErrTooLarge: "too_large", ErrNoSpace: "no_space",
		ErrImageGone: "image_gone", ErrDBMissing: "db_missing", ErrDBSchema: "db_schema", ErrBusy: "busy",
		ErrScannerError: "scanner_error", ErrResultTooLarge: "result_too_large",
		ErrScannerDigestMismatch: "scanner_digest_mismatch", ErrScannerUnavailable: "scanner_unavailable",
		ErrDisabledByHost: "disabled_by_host", ErrHostTooSmall: "host_too_small", ErrSandboxMismatch: "sandbox_mismatch",
		ErrInvalidRequest: "invalid_request", ErrInsecureSession: "insecure_session", ErrStopped: "stopped",
	}
	for got, w := range want {
		if got != w {
			t.Errorf("code %q, want %q", got, w)
		}
	}
	for name, got := range map[string]string{
		TypeScanRequest: "scan_request", TypeScanAccepted: "scan_accepted", TypeScanProgress: "scan_progress",
		TypeScanResult: "scan_result", TypeScanOff: "scan_off", TypeScanOffResult: "scan_off_result",
	} {
		if name != got {
			t.Errorf("frame type %q, want %q", name, got)
		}
	}
}

func TestValidOffCode(t *testing.T) {
	for _, ok := range []string{OffErrRemoveFailed, ErrInsecureSession} {
		if !ValidOffCode(ok) {
			t.Errorf("ValidOffCode(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", ErrTimeout, ErrStopped, ErrScannerError, "REMOVE_FAILED", "ok"} {
		if ValidOffCode(bad) {
			t.Errorf("ValidOffCode(%q) = true", bad)
		}
	}
}

// TestTrailerErrorsAreASubsetOfCodes pins the six codes the wrapper may put in a
// trailer. Each must be a defined code, so the agent can pass it on unchanged.
func TestTrailerErrorsAreASubsetOfCodes(t *testing.T) {
	trailer := []string{ErrTimeout, ErrTooLarge, ErrNoSpace, ErrDBMissing, ErrDBSchema, ErrScannerError}
	for _, c := range trailer {
		if !ValidCode(c) {
			t.Errorf("trailer error %q is not a defined code", c)
		}
	}
	// A code only the agent can decide never comes from the wrapper.
	for _, c := range []string{ErrBusy, ErrScannerDigestMismatch, ErrInsecureSession, ErrStopped, ErrImageGone} {
		for _, tc := range trailer {
			if c == tc {
				t.Errorf("%q is an agent-only code listed as a trailer error", c)
			}
		}
	}
}

func TestInsecureSessionMatchesTheUpdateCode(t *testing.T) {
	// proto/wire.UpdateErrInsecureSession has the same string; scanwire does not
	// import wire, so the value is pinned here and in wire's frozen test.
	if ErrInsecureSession != "insecure_session" {
		t.Fatalf("ErrInsecureSession = %q", ErrInsecureSession)
	}
}

// roundTrip writes v as a frame and reads it back under max.
func roundTrip(t *testing.T, v any, max int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := WriteFrame(&buf, v); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	body, err := ReadFrame(&buf, max)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	return body
}

func TestRematchRequestRoundTrip(t *testing.T) {
	want := ScanRequest{
		T: TypeScanRequest, V: ProtoVersion, JobID: "job-1", Platform: "linux/amd64",
		Mode: ModeRematch, ConfigDigest: "sha256:" + strings.Repeat("a", 64), InventorySize: 1234,
	}
	body := roundTrip(t, want, MaxRequestFrameBytes)
	var got ScanRequest
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
	if got.Image != "" {
		t.Fatalf("a rematch request carries no image, got %q", got.Image)
	}
}

// TestRematchFieldsStayOutOfAnOrdinaryRequest pins that a request with no Mode
// marshals to the bytes it marshalled to before the rematch fields existed.
func TestRematchFieldsStayOutOfAnOrdinaryRequest(t *testing.T) {
	b, err := json.Marshal(ScanRequest{T: TypeScanRequest, V: ProtoVersion, JobID: "j", Image: "nginx:1"})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"t":"scan_request","v":1,"jobId":"j","image":"nginx:1"}`
	if string(b) != want {
		t.Fatalf("ordinary request = %s, want %s", b, want)
	}
	for _, key := range []string{"mode", "configDigest", "inventorySize"} {
		if strings.Contains(string(b), key) {
			t.Errorf("ordinary request has a %q key", key)
		}
	}
}

func TestInventoryResultSizeOmittedWhenZero(t *testing.T) {
	b, err := json.Marshal(ScanResult{T: TypeScanResult, JobID: "j", Error: ErrStopped})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "inventorySize") {
		t.Fatalf("a result with InventorySize 0 has an inventorySize key: %s", b)
	}
	b, err = json.Marshal(ScanResult{T: TypeScanResult, JobID: "j", InventorySize: 77})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"inventorySize":77`) {
		t.Fatalf("a result with InventorySize 77 has no inventorySize key: %s", b)
	}
}

// chunkBodyLen is the JSON body length of a worst-case chunk (longest job ID,
// largest Seq, bytes that base64 without padding savings) of n raw bytes.
func chunkBodyLen(t *testing.T, n int) int {
	t.Helper()
	body, err := json.Marshal(ScanInventoryChunk{T: TypeScanInventoryChunk, JobID: strings.Repeat("j", MaxJobIDLen),
		Seq: math.MaxInt32, Data: bytes.Repeat([]byte{0xff}, n)})
	if err != nil {
		t.Fatal(err)
	}
	return len(body)
}

// TestInventoryChunkToAgentAdjacency pins the edge between MaxInventoryChunkToAgent
// and MaxRequestFrameBytes. A chunk of exactly MaxInventoryChunkToAgent raw bytes
// is read by ReadFrame under MaxRequestFrameBytes. The largest raw chunk that
// still fits the frame cap is found by search; it must not be below the chunk cap
// (the cap leaves room for base64 and the JSON around it), and the next byte past
// it must be refused by ReadFrame, so the frame cap is the real ceiling.
func TestInventoryChunkToAgentAdjacency(t *testing.T) {
	full := ScanInventoryChunk{T: TypeScanInventoryChunk, JobID: strings.Repeat("j", MaxJobIDLen), Seq: math.MaxInt32,
		Data: bytes.Repeat([]byte{0xff}, MaxInventoryChunkToAgent)}
	body := roundTrip(t, full, MaxRequestFrameBytes)
	typ, err := Peek(body)
	if err != nil || typ != TypeScanInventoryChunk {
		t.Fatalf("Peek = %q, %v", typ, err)
	}
	var got ScanInventoryChunk
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Data, full.Data) || got.Seq != full.Seq {
		t.Fatal("chunk did not round-trip")
	}

	// Largest raw size whose frame body is at most MaxRequestFrameBytes.
	lo, hi := 0, MaxRequestFrameBytes
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if chunkBodyLen(t, mid) <= MaxRequestFrameBytes {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	maxFit := lo
	if maxFit < MaxInventoryChunkToAgent {
		t.Fatalf("only %d raw bytes fit MaxRequestFrameBytes, below MaxInventoryChunkToAgent %d", maxFit, MaxInventoryChunkToAgent)
	}
	var buf bytes.Buffer
	if err := WriteFrame(&buf, ScanInventoryChunk{T: TypeScanInventoryChunk, JobID: strings.Repeat("j", MaxJobIDLen),
		Seq: math.MaxInt32, Data: bytes.Repeat([]byte{0xff}, maxFit+1)}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFrame(&buf, MaxRequestFrameBytes); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("a chunk of %d raw bytes read under MaxRequestFrameBytes: %v, want ErrFrameTooLarge", maxFit+1, err)
	}
}

func TestInventoryChunkFromAgentFitsResultCap(t *testing.T) {
	full := ScanInventoryChunk{T: TypeScanInventoryChunk, JobID: "j", Seq: 0,
		Data: bytes.Repeat([]byte{0xff}, MaxInventoryChunkFromAgent)}
	body := roundTrip(t, full, MaxResultFrameBytes)
	if len(body) >= MaxResultFrameBytes {
		t.Fatalf("a full chunk encodes to %d bytes, not under MaxResultFrameBytes", len(body))
	}
}

func TestInventoryEndRoundTripAndPeek(t *testing.T) {
	want := ScanInventoryEnd{T: TypeScanInventoryEnd, JobID: "j", Size: 4096, SHA256: strings.Repeat("0", 64)}
	body := roundTrip(t, want, MaxRequestFrameBytes)
	typ, err := Peek(body)
	if err != nil || typ != TypeScanInventoryEnd {
		t.Fatalf("Peek = %q, %v", typ, err)
	}
	var got ScanInventoryEnd
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
}

func TestInventoryFrameTypeStrings(t *testing.T) {
	if TypeScanInventoryChunk != "scan_inventory_chunk" || TypeScanInventoryEnd != "scan_inventory_end" || ModeRematch != "rematch" {
		t.Fatalf("wire strings changed: %q %q %q", TypeScanInventoryChunk, TypeScanInventoryEnd, ModeRematch)
	}
	if MaxInventoryBytes != 8<<20 || MaxInventoryChunkToAgent != 32<<10 || MaxInventoryChunkFromAgent != 1<<20 {
		t.Fatal("inventory caps changed")
	}
}

func TestInventoryHeaderRoundTrip(t *testing.T) {
	want := InventoryHeader{V: InventoryHeaderVersion, Size: 5000, SHA256: strings.Repeat("ab", 32)}
	line := FormatInventoryHeader(want)
	if !bytes.HasPrefix(line, []byte(InventoryPrefix)) {
		t.Fatalf("line %q has no prefix", line)
	}
	if bytes.Count(line, []byte("\n")) != 1 || line[len(line)-1] != '\n' {
		t.Fatalf("line %q is not exactly one line", line)
	}
	for _, in := range [][]byte{line, bytes.TrimSuffix(line, []byte("\n"))} {
		got, err := ParseInventoryHeader(in)
		if err != nil || got != want {
			t.Fatalf("ParseInventoryHeader(%q) = %+v, %v", in, got, err)
		}
	}
	// The boundary sizes are accepted.
	for _, size := range []int64{0, MaxInventoryBytes} {
		h := want
		h.Size = size
		if _, err := ParseInventoryHeader(FormatInventoryHeader(h)); err != nil {
			t.Errorf("size %d refused: %v", size, err)
		}
	}
}

func TestInventoryHeaderRefusals(t *testing.T) {
	good := strings.Repeat("ab", 32)
	line := func(body string) []byte { return []byte(InventoryPrefix + body + "\n") }
	for name, in := range map[string][]byte{
		"no prefix":     []byte(`{"v":1,"size":1,"sha256":"` + good + `"}`),
		"size over cap": line(fmt.Sprintf(`{"v":1,"size":%d,"sha256":"%s"}`, MaxInventoryBytes+1, good)),
		"negative size": line(`{"v":1,"size":-1,"sha256":"` + good + `"}`),
		"short sha":     line(`{"v":1,"size":1,"sha256":"abc"}`),
		"upper sha":     line(`{"v":1,"size":1,"sha256":"` + strings.ToUpper(good) + `"}`),
		"non-hex sha":   line(`{"v":1,"size":1,"sha256":"` + strings.Repeat("g", 64) + `"}`),
		"wrong version": line(`{"v":2,"size":1,"sha256":"` + good + `"}`),
		"not json":      line(`size=1`),
		"empty":         nil,
	} {
		if _, err := ParseInventoryHeader(in); err == nil {
			t.Errorf("%s: ParseInventoryHeader accepted %q", name, in)
		}
	}
}
