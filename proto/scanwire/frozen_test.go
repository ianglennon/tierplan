// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scanwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "write the golden files that do not exist yet in testdata")

// writeNew writes path only when -update is set and the file does not exist, so a
// frozen file is never rewritten to make a failure pass. To add a frame, run with
// -update; a changed file is a break and the fix is to revert the change.
func writeNew(t *testing.T, path string, data []byte) {
	t.Helper()
	if !*update {
		return
	}
	if _, err := os.Stat(path); err == nil {
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil { //nolint:gosec // a golden file in the repository
		t.Fatal(err)
	}
}

// golden compares the JSON of v with testdata/<name>.json byte for byte. The
// files are the contract: an agent in the field parses exactly these bytes, so a
// failure here is a change of the frozen format, not a test to refresh.
func golden(t *testing.T, name string, v any) []byte {
	t.Helper()
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s: %v", name, err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", name+".json")
	writeNew(t, path, got)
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

// transcript writes frames with WriteFrame and compares the bytes, length
// prefixes included, with testdata/transcript_<name>.bin. It returns the bytes.
func transcript(t *testing.T, name string, frames ...any) []byte {
	t.Helper()
	var buf bytes.Buffer
	for _, f := range frames {
		if err := WriteFrame(&buf, f); err != nil {
			t.Fatalf("write a frame of %s: %v", name, err)
		}
	}
	got := buf.Bytes()
	path := filepath.Join("testdata", "transcript_"+name+".bin")
	writeNew(t, path, got)
	want, err := os.ReadFile(path) //nolint:gosec // a golden file in the repository
	if err != nil {
		t.Fatalf("read the transcript file: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("transcript %s no longer matches its file (this format is frozen for all of 0.x):\n got: %q\nwant: %q", name, got, want)
	}
	return want
}

// Fixed vectors. Every value is a constant: no clock, no random.

func fixedRequest() ScanRequest {
	return ScanRequest{
		T: TypeScanRequest, V: ProtoVersion, JobID: "job-1", Image: "docker.io/library/nginx:1.27",
		Platform: "linux/arm64", BudgetSeconds: 600,
		Limits: &Limits{MemoryBytes: 1 << 30, NanoCPUs: 1_000_000_000, MaxImageBytes: 4 << 30},
	}
}

func fixedRequestMinimal() ScanRequest {
	return ScanRequest{T: TypeScanRequest, V: ProtoVersion, JobID: "job-1", Image: "docker.io/library/nginx:1.27"}
}

func fixedAccepted() ScanAccepted {
	return ScanAccepted{T: TypeScanAccepted, JobID: "job-1", QueuePosition: 1}
}

func fixedProgress(state string) ScanProgress {
	p := ScanProgress{T: TypeScanProgress, JobID: "job-1", State: state}
	switch state {
	case StateQueued:
		p.QueuePosition = 2
	case StateExporting:
		p.Bytes = 104857600
	}
	return p
}

func fixedReport() *Report {
	return &Report{
		V: ReportVersion,
		Image: ImageInfo{
			Ref:            "docker.io/library/nginx:1.27",
			ConfigDigest:   "sha256:" + strings.Repeat("c", 64),
			ManifestDigest: "sha256:" + strings.Repeat("d", 64),
			Platform:       "linux/arm64",
		},
		Scanner: ScannerInfo{Name: "trivy", Version: "0.76.2"},
		DB:      DBInfo{Schema: 2, UpdatedAt: time.Date(2026, 11, 30, 18, 59, 40, 0, time.UTC)},
		OS:      &OSInfo{Family: "debian", Name: "12.8", EOSL: false},
		Findings: []Finding{
			{
				ID: "CVE-2024-0001", Pkg: "libssl3", PkgType: "debian", Installed: "3.0.11-1", Fixed: "3.0.15-1",
				Status: "fixed", Severity: "HIGH",
				CVSS: map[string]CVSS{
					"nvd":    {V2Score: 7.5, V3Score: 9.8, V2Vector: "AV:N/AC:L/Au:N/C:P/I:P/A:P", V3Vector: "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"},
					"redhat": {V3Score: 7.4, V3Vector: "CVSS:3.1/AV:N/AC:H/PR:N/UI:N/S:U/C:H/I:H/A:H"},
					"ghsa":   {V3Score: 8.1, V40Score: 8.7, V3Vector: "CVSS:3.1/AV:N/AC:H/PR:N/UI:N/S:U/C:H/I:H/A:H", V40Vector: "CVSS:4.0/AV:N/AC:L/AT:N/PR:N/UI:N/VC:H/VI:H/VA:H/SC:N/SI:N/SA:N"},
				},
				DataSource: "Debian Security Tracker",
			},
			{
				ID: "CVE-2024-0002", Pkg: "zlib1g", PkgType: "debian", Installed: "1:1.2.13.dfsg-1",
				Status: "affected", Severity: "UNKNOWN",
			},
		},
		Analysable: true,
		Counts:     Counts{High: 1, Unknown: 1},
		DurationMs: 8400,
		Stats: Stats{
			BytesReceived: 104857600, PeakMemoryBytes: 536870912, PeakAnonBytes: 268435456,
			ContainerPeakBytes: 603979776, OOMKillDelta: 0,
		},
	}
}

func fixedResultReport() ScanResult {
	return ScanResult{T: TypeScanResult, JobID: "job-1", Report: fixedReport()}
}

func fixedResultNotAnalysable() ScanResult {
	r := fixedReport()
	r.OS = nil
	r.Analysable = false
	r.Findings = []Finding{}
	r.Counts = Counts{}
	return ScanResult{T: TypeScanResult, JobID: "job-1", Report: r}
}

func fixedResultError() ScanResult {
	return ScanResult{T: TypeScanResult, JobID: "job-1", Error: ErrScannerError, Detail: "FATAL\tunable to open the database: unexpected EOF"}
}

func fixedResultTooLarge() ScanResult {
	return ScanResult{
		T: TypeScanResult, JobID: "job-1", Error: ErrResultTooLarge,
		Counts: &Counts{Critical: 120, High: 9000, Medium: 31000, Low: 12000, Unknown: 40},
	}
}

func fixedOff() ScanOff { return ScanOff{T: TypeScanOff, ID: "off-1"} }

func fixedOffResult() ScanOffResult {
	return ScanOffResult{T: TypeScanOffResult, ID: "off-1", Removed: true}
}

func fixedOffResultFailed() ScanOffResult {
	return ScanOffResult{T: TypeScanOffResult, ID: "off-1", Removed: false, Error: OffErrRemoveFailed}
}

func fixedOffResultInsecure() ScanOffResult {
	return ScanOffResult{T: TypeScanOffResult, ID: "off-1", Removed: false, Error: ErrInsecureSession}
}

func fixedTrailer() Trailer {
	return Trailer{
		V: 1, Bytes: 104857600, FreeBytes: 2147483648, Exit: 124, Signal: "SIGTERM", OOMKillDelta: 0,
		PeakMemoryBytes: 536870912, PeakAnonBytes: 268435456, ContainerPeakBytes: 603979776,
		DBSchema: 2, DBUpdatedAt: "2026-11-30T18:59:40Z", DurationMs: 600000, Error: ErrTimeout,
	}
}

func fixedStart() Start { return Start{V: 1, OOMKill: 3} }

// fixedInventoryBytes returns n fixed bytes that start with the gzip magic and
// then follow a fixed pattern: no clock, no random. They stand in for a gzip
// inventory, since the wire only carries the bytes and never reads them.
func fixedInventoryBytes(n int) []byte {
	b := make([]byte, n)
	copy(b, []byte{0x1f, 0x8b, 0x08, 0x00})
	for i := 4; i < n; i++ {
		b[i] = byte((i*31 + 7) & 0xff)
	}
	return b
}

func fixedSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// fixedRequestRematch is a rematch: no image reference, the key the report must
// carry, its platform and the size of the inventory that follows.
func fixedRequestRematch() ScanRequest {
	return ScanRequest{
		T: TypeScanRequest, V: ProtoVersion, JobID: "job-1", Image: "",
		Platform: "linux/arm64", Mode: ModeRematch,
		ConfigDigest:  "sha256:" + strings.Repeat("c", 64),
		InventorySize: MaxInventoryChunkToAgent + 121,
	}
}

func fixedResultReportInventory() ScanResult {
	r := fixedResultReport()
	r.InventorySize = 1200
	return r
}

func fixedInventoryChunk() ScanInventoryChunk {
	return ScanInventoryChunk{T: TypeScanInventoryChunk, JobID: "job-1", Seq: 0, Data: fixedInventoryBytes(16)}
}

func fixedInventoryEnd() ScanInventoryEnd {
	return ScanInventoryEnd{T: TypeScanInventoryEnd, JobID: "job-1", Size: 1200, SHA256: strings.Repeat("ab", 32)}
}

// inventoryFrames returns the chunk frames and the end frame for n fixed bytes
// cut into pieces of the given sizes, which must add up to n. Seq starts at 0.
func inventoryFrames(n int, sizes ...int) []any {
	data := fixedInventoryBytes(n)
	var out []any
	off := 0
	for seq, size := range sizes {
		out = append(out, ScanInventoryChunk{
			T: TypeScanInventoryChunk, JobID: "job-1", Seq: seq, Data: data[off : off+size],
		})
		off += size
	}
	if off != n {
		panic("inventoryFrames: the pieces do not add up to the whole")
	}
	return append(out, ScanInventoryEnd{T: TypeScanInventoryEnd, JobID: "job-1", Size: int64(n), SHA256: fixedSHA256(data)})
}

// rematchInventorySizes cut the rematch request's inventory: the first chunk is
// exactly MaxInventoryChunkToAgent raw bytes, the cap, so the transcript freezes
// that a chunk at the cap still reads back under MaxRequestFrameBytes.
var rematchInventorySizes = []int{MaxInventoryChunkToAgent, 100, 21}

func fixedInventoryHeader() InventoryHeader {
	return InventoryHeader{V: InventoryHeaderVersion, Size: 1200, SHA256: strings.Repeat("ab", 32)}
}

// goldenCase is one frame with its golden name and a way to decode into its type.
type goldenCase struct {
	name  string
	value any
	fresh func() any // a pointer to a zero value of the frame's type
}

func goldenCases() []goldenCase {
	return []goldenCase{
		{"scan_request", fixedRequest(), func() any { return new(ScanRequest) }},
		{"scan_request_minimal", fixedRequestMinimal(), func() any { return new(ScanRequest) }},
		{"scan_accepted", fixedAccepted(), func() any { return new(ScanAccepted) }},
		{"scan_progress_queued", fixedProgress(StateQueued), func() any { return new(ScanProgress) }},
		{"scan_progress_exporting", fixedProgress(StateExporting), func() any { return new(ScanProgress) }},
		{"scan_result_report", fixedResultReport(), func() any { return new(ScanResult) }},
		{"scan_result_not_analysable", fixedResultNotAnalysable(), func() any { return new(ScanResult) }},
		{"scan_result_error", fixedResultError(), func() any { return new(ScanResult) }},
		{"scan_result_too_large", fixedResultTooLarge(), func() any { return new(ScanResult) }},
		{"scan_off", fixedOff(), func() any { return new(ScanOff) }},
		{"scan_off_result", fixedOffResult(), func() any { return new(ScanOffResult) }},
		{"scan_off_result_failed", fixedOffResultFailed(), func() any { return new(ScanOffResult) }},
		{"scan_off_result_insecure", fixedOffResultInsecure(), func() any { return new(ScanOffResult) }},
		{"trailer", fixedTrailer(), func() any { return new(Trailer) }},
		{"start", fixedStart(), func() any { return new(Start) }},
		{"scan_request_rematch", fixedRequestRematch(), func() any { return new(ScanRequest) }},
		{"scan_result_report_inventory", fixedResultReportInventory(), func() any { return new(ScanResult) }},
		{"scan_inventory_chunk", fixedInventoryChunk(), func() any { return new(ScanInventoryChunk) }},
		{"scan_inventory_end", fixedInventoryEnd(), func() any { return new(ScanInventoryEnd) }},
		{"inventory_header", fixedInventoryHeader(), func() any { return new(InventoryHeader) }},
	}
}

func TestFrozenScanFramesMatchTheirGoldenFiles(t *testing.T) {
	for _, c := range goldenCases() {
		t.Run(c.name, func(t *testing.T) {
			golden(t, c.name, c.value)
		})
	}
}

// codeList is every scan error code as a literal, apart from the constants, so a
// renamed constant or a changed string fails here. TestEveryErrConstantIsInTheCodeList
// ties it to frames.go and ValidCode.
var codeList = []string{
	"resource_limit", "timeout", "too_large", "no_space", "image_gone", "db_missing", "db_schema",
	"busy", "scanner_error", "result_too_large", "scanner_digest_mismatch", "scanner_unavailable",
	"disabled_by_host", "host_too_small", "sandbox_mismatch", "invalid_request", "insecure_session", "stopped",
}

// loneResult is the codes the agent answers without first accepting the job.
var loneResult = map[string]bool{
	ErrBusy: true, ErrInvalidRequest: true, ErrInsecureSession: true, ErrDisabledByHost: true,
}

func resultForCode(code string) ScanResult {
	r := ScanResult{T: TypeScanResult, JobID: "job-1", Error: code}
	if code == ErrResultTooLarge {
		r.Counts = &Counts{Critical: 120, High: 9000, Medium: 31000, Low: 12000, Unknown: 40}
	}
	return r
}

// transcriptCases returns each outcome's name and frames, in wire order.
func transcriptCases() []struct {
	name   string
	frames []any
	types  []string
} {
	type tc = struct {
		name   string
		frames []any
		types  []string
	}
	out := []tc{
		{
			"success",
			[]any{fixedAccepted(), fixedProgress(StateQueued), fixedProgress(StateExporting), fixedProgress(StateScanning), fixedResultReport()},
			[]string{TypeScanAccepted, TypeScanProgress, TypeScanProgress, TypeScanProgress, TypeScanResult},
		},
		{
			"off",
			[]any{fixedOff(), fixedOffResult()},
			[]string{TypeScanOff, TypeScanOffResult},
		},
		{
			// The agent's answer to an ordinary scan that carries an inventory: the
			// result announces its size, then the chunks and the end follow.
			"success_inventory",
			append([]any{fixedAccepted(), fixedProgress(StateScanning), fixedResultReportInventory()}, inventoryFrames(1200, 800, 400)...),
			[]string{
				TypeScanAccepted, TypeScanProgress, TypeScanResult,
				TypeScanInventoryChunk, TypeScanInventoryChunk, TypeScanInventoryEnd,
			},
		},
		{
			// Server to agent: the request, the chunks by ascending Seq, the end.
			"rematch_request",
			append([]any{fixedRequestRematch()}, inventoryFrames(MaxInventoryChunkToAgent+121, rematchInventorySizes...)...),
			[]string{
				TypeScanRequest,
				TypeScanInventoryChunk, TypeScanInventoryChunk, TypeScanInventoryChunk,
				TypeScanInventoryEnd,
			},
		},
		{
			// A rematch has no export and no inventory back: accepted, scanning, result.
			"rematch_success",
			[]any{fixedAccepted(), fixedProgress(StateScanning), fixedResultReport()},
			[]string{TypeScanAccepted, TypeScanProgress, TypeScanResult},
		},
	}
	for _, code := range codeList {
		if loneResult[code] {
			out = append(out, tc{"err_" + code, []any{resultForCode(code)}, []string{TypeScanResult}})
			continue
		}
		out = append(out, tc{
			"err_" + code,
			[]any{fixedAccepted(), resultForCode(code)},
			[]string{TypeScanAccepted, TypeScanResult},
		})
	}
	// A rematch has no export, so image_gone and too_large cannot answer one.
	for _, code := range codeList {
		if code == ErrImageGone || code == ErrTooLarge {
			continue
		}
		if loneResult[code] {
			out = append(out, tc{"rematch_err_" + code, []any{resultForCode(code)}, []string{TypeScanResult}})
			continue
		}
		out = append(out, tc{
			"rematch_err_" + code,
			[]any{fixedAccepted(), resultForCode(code)},
			[]string{TypeScanAccepted, TypeScanResult},
		})
	}
	return out
}

func TestFrozenScanTranscripts(t *testing.T) {
	for _, c := range transcriptCases() {
		t.Run(c.name, func(t *testing.T) {
			transcript(t, c.name, c.frames...)
		})
	}

	// A stale transcript file, or a code without one, fails: the files on disk are
	// exactly the cases above.
	files, err := filepath.Glob(filepath.Join("testdata", "transcript_*.bin"))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk, wanted []string
	for _, f := range files {
		onDisk = append(onDisk, strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "transcript_"), ".bin"))
	}
	for _, c := range transcriptCases() {
		wanted = append(wanted, c.name)
	}
	sort.Strings(onDisk)
	sort.Strings(wanted)
	if !reflect.DeepEqual(onDisk, wanted) {
		t.Fatalf("transcript files %v, want %v", onDisk, wanted)
	}
}

func TestFrozenScanTranscriptsReadBack(t *testing.T) {
	for _, c := range transcriptCases() {
		t.Run(c.name, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("testdata", "transcript_"+c.name+".bin")) //nolint:gosec // a golden file in the repository
			if err != nil {
				t.Fatal(err)
			}
			r := bytes.NewReader(b)
			var got []string
			for {
				body, err := ReadFrame(r, MaxResultFrameBytes)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("read frame %d: %v", len(got), err)
				}
				typ, err := Peek(body)
				if err != nil {
					t.Fatalf("peek frame %d: %v", len(got), err)
				}
				got = append(got, typ)
			}
			if !reflect.DeepEqual(got, c.types) {
				t.Fatalf("frame types %v, want %v", got, c.types)
			}
		})
	}
}

// TestFrozenRematchRequestReadsBackUnderTheRequestCap reads the rematch request
// transcript the way the agent does, with MaxRequestFrameBytes, and checks the
// server-to-agent order and the chunk cap (D-08a).
func TestFrozenRematchRequestReadsBackUnderTheRequestCap(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "transcript_rematch_request.bin"))
	if err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(b)
	first, err := ReadFrame(r, MaxRequestFrameBytes)
	if err != nil {
		t.Fatalf("read the request frame: %v", err)
	}
	var req ScanRequest
	if err := json.Unmarshal(first, &req); err != nil {
		t.Fatal(err)
	}
	if req.T != TypeScanRequest || req.Mode != ModeRematch || req.Image != "" || req.ConfigDigest == "" || req.InventorySize <= 0 {
		t.Fatalf("the first frame is not a rematch request: %+v", req)
	}
	var inventory []byte
	var end *ScanInventoryEnd
	for seq := 0; ; seq++ {
		body, err := ReadFrame(r, MaxRequestFrameBytes)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read frame %d under MaxRequestFrameBytes: %v", seq+1, err)
		}
		if end != nil {
			t.Fatal("a frame follows the end frame")
		}
		typ, err := Peek(body)
		if err != nil {
			t.Fatal(err)
		}
		switch typ {
		case TypeScanInventoryChunk:
			var c ScanInventoryChunk
			if err := json.Unmarshal(body, &c); err != nil {
				t.Fatal(err)
			}
			if c.Seq != seq {
				t.Fatalf("chunk Seq %d, want %d: the chunks run by ascending Seq from 0", c.Seq, seq)
			}
			if len(c.Data) > MaxInventoryChunkToAgent {
				t.Fatalf("chunk %d carries %d raw bytes, the cap toward the agent is %d", seq, len(c.Data), MaxInventoryChunkToAgent)
			}
			inventory = append(inventory, c.Data...)
		case TypeScanInventoryEnd:
			end = new(ScanInventoryEnd)
			if err := json.Unmarshal(body, end); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("frame %d is %q, want a chunk or the end", seq+1, typ)
		}
	}
	if end == nil {
		t.Fatal("the transcript has no end frame")
	}
	if int64(len(inventory)) != req.InventorySize || end.Size != req.InventorySize {
		t.Fatalf("inventory %d bytes, end size %d, request size %d: all three must agree", len(inventory), end.Size, req.InventorySize)
	}
	if got := fixedSHA256(inventory); got != end.SHA256 {
		t.Fatalf("end sha256 %s, the chunks hash to %s", end.SHA256, got)
	}
}

// TestFrozenRematchErrTranscriptsAreExactlyTheRematchCodes ties the rematch_err
// files to ValidCode: one per accepted code except image_gone and too_large.
func TestFrozenRematchErrTranscriptsAreExactlyTheRematchCodes(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "transcript_rematch_err_*.bin"))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk, want []string
	for _, f := range files {
		onDisk = append(onDisk, strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "transcript_rematch_err_"), ".bin"))
	}
	for _, c := range codeList {
		if ValidCode(c) && c != ErrImageGone && c != ErrTooLarge {
			want = append(want, c)
		}
	}
	sort.Strings(onDisk)
	sort.Strings(want)
	if !reflect.DeepEqual(onDisk, want) {
		t.Fatalf("rematch_err files %v, want %v", onDisk, want)
	}
}

func TestFrozenScanFramesIgnoreUnknownFields(t *testing.T) {
	for _, c := range goldenCases() {
		t.Run(c.name, func(t *testing.T) {
			line := golden(t, c.name, c.value)
			got := c.fresh()
			if err := json.Unmarshal(withExtra(t, line), got); err != nil {
				t.Fatalf("an unknown field must not fail the parse: %v", err)
			}
			if gotV := reflect.ValueOf(got).Elem().Interface(); !reflect.DeepEqual(gotV, c.value) {
				t.Fatalf("known fields lost:\n got: %+v\nwant: %+v", gotV, c.value)
			}
		})
	}
}

func TestFrozenScanNamesDoNotChange(t *testing.T) {
	for _, p := range [][2]string{
		{TypeScanRequest, "scan_request"},
		{TypeScanAccepted, "scan_accepted"},
		{TypeScanProgress, "scan_progress"},
		{TypeScanResult, "scan_result"},
		{TypeScanOff, "scan_off"},
		{TypeScanOffResult, "scan_off_result"},
		{TypeScanInventoryChunk, "scan_inventory_chunk"},
		{TypeScanInventoryEnd, "scan_inventory_end"},
		{ModeRematch, "rematch"},
		{InventoryPrefix, "tierplan-scanner-inventory: "},
		{StateQueued, "queued"},
		{StateExporting, "exporting"},
		{StateScanning, "scanning"},
		{ErrResourceLimit, "resource_limit"},
		{ErrTimeout, "timeout"},
		{ErrTooLarge, "too_large"},
		{ErrNoSpace, "no_space"},
		{ErrImageGone, "image_gone"},
		{ErrDBMissing, "db_missing"},
		{ErrDBSchema, "db_schema"},
		{ErrBusy, "busy"},
		{ErrScannerError, "scanner_error"},
		{ErrResultTooLarge, "result_too_large"},
		{ErrScannerDigestMismatch, "scanner_digest_mismatch"},
		{ErrScannerUnavailable, "scanner_unavailable"},
		{ErrDisabledByHost, "disabled_by_host"},
		{ErrHostTooSmall, "host_too_small"},
		{ErrSandboxMismatch, "sandbox_mismatch"},
		{ErrInvalidRequest, "invalid_request"},
		{ErrInsecureSession, "insecure_session"},
		{ErrStopped, "stopped"},
		{OffErrRemoveFailed, "remove_failed"},
		{StartPrefix, "tierplan-scanner-start: "},
		{TrailerPrefix, "tierplan-scanner-trailer: "},
		{ContainerName, "tierplan-scanner"},
		{VolumeName, "tierplan-scanner"},
		{RoleLabel, "tierplan.role"},
		{RoleScanner, "scanner"},
		{KeepLabel, "tierplan.keep"},
		{ProbeNamePrefix, "tierplan-scanner-probe-"},
	} {
		if p[0] != p[1] {
			t.Errorf("a frozen name changed: %q, want %q", p[0], p[1])
		}
	}
	for name, c := range map[string][2]int{
		"MaxRequestFrameBytes":       {MaxRequestFrameBytes, 64 << 10},
		"MaxResultFrameBytes":        {MaxResultFrameBytes, 32 << 20},
		"MaxFindings":                {MaxFindings, 50000},
		"ProtoVersion":               {ProtoVersion, 1},
		"ReportVersion":              {ReportVersion, 1},
		"MaxInventoryBytes":          {MaxInventoryBytes, 8 << 20},
		"MaxInventoryChunkToAgent":   {MaxInventoryChunkToAgent, 32 << 10},
		"MaxInventoryChunkFromAgent": {MaxInventoryChunkFromAgent, 1 << 20},
		"InventoryHeaderVersion":     {InventoryHeaderVersion, 1},
	} {
		if c[0] != c[1] {
			t.Errorf("%s changed: %d, want %d", name, c[0], c[1])
		}
	}
}

func TestFrozenProbeNameRule(t *testing.T) {
	for _, c := range []struct {
		name string
		want bool
	}{
		{"tierplan-scanner-probe-00000000", true},
		{"tierplan-scanner-probe-deadbeef", true},
		{"tierplan-scanner-probe-0123abcd", true},
		{"tierplan-scanner-probe-", false},
		{"tierplan-scanner-probe-DEADBEEF", false},
		{"tierplan-scanner-probe-0123456", false},
		{"tierplan-scanner-probe-012345678", false},
		{"tierplan-scanner-probe-xyz", false},
		{"x-tierplan-scanner-probe-deadbeef", false},
		{"/tierplan-scanner-probe-deadbeef", false},
		{"tierplan-scanner-probe-deadbeef ", false},
		{"tierplan-scanner", false},
	} {
		if got := IsProbeName(c.name); got != c.want {
			t.Errorf("IsProbeName(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestEveryErrConstantIsInTheCodeList parses frames.go for its Err* string
// constants and requires them to be exactly codeList, every one accepted by
// ValidCode, so a new code without a transcript, or one ValidCode forgot, fails.
func TestEveryErrConstantIsInTheCodeList(t *testing.T) {
	src, err := os.ReadFile("frames.go")
	if err != nil {
		t.Fatal(err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), "frames.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, s := range gd.Specs {
			vs, ok := s.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, n := range vs.Names {
				if !strings.HasPrefix(n.Name, "Err") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				v, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				declared = append(declared, v)
			}
		}
	}
	sort.Strings(declared)
	want := append([]string(nil), codeList...)
	sort.Strings(want)
	if !reflect.DeepEqual(declared, want) {
		t.Fatalf("Err* constants in frames.go %v, want the code list %v", declared, want)
	}
	for _, c := range codeList {
		if !ValidCode(c) {
			t.Errorf("ValidCode(%q) = false", c)
		}
	}
}

func TestScanwireImportsOnlyTheStandardLibrary(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name) //nolint:gosec // G304: a Go file of this package, found by Glob
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		checked++
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("%s: import %s: %v", name, imp.Path.Value, err)
			}
			first, _, _ := strings.Cut(path, "/")
			if strings.Contains(first, ".") {
				t.Errorf("%s imports %s: the scan contract imports only the standard library", name, path)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no non-test Go file was checked")
	}
}
