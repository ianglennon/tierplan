// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire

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

// withExtra adds two unknown fields to a JSON object, as a later version would.
func withExtra(t *testing.T, line []byte) []byte {
	t.Helper()
	s := strings.TrimSpace(string(line))
	if !strings.HasSuffix(s, "}") {
		t.Fatalf("not an object: %s", s)
	}
	return []byte(strings.TrimSuffix(s, "}") + `,"futureField":{"a":[1,2]},"another":"x"}`)
}

// chunkFrame stands for a db_chunk frame at Offset in a transcript: its payload is
// always the 16 bytes 0x00..0x0f (a chunk's size does not change its shape).
type chunkFrame struct{ Offset int64 }

func chunkPayload() []byte {
	p := make([]byte, 16)
	for i := range p {
		p[i] = byte(i)
	}
	return p
}

// writeTranscript writes the frames as they go on the stream: a JSON frame with
// WriteFrame, a chunkFrame as ChunkHeader and its payload.
func writeTranscript(t *testing.T, name string, frames []any) []byte {
	t.Helper()
	var buf bytes.Buffer
	for i, f := range frames {
		if c, ok := f.(chunkFrame); ok {
			hdr, err := ChunkHeader(c.Offset, len(chunkPayload()))
			if err != nil {
				t.Fatalf("chunk header of frame %d of %s: %v", i, name, err)
			}
			buf.Write(hdr)
			buf.Write(chunkPayload())
			continue
		}
		if err := WriteFrame(&buf, f); err != nil {
			t.Fatalf("write frame %d of %s: %v", i, name, err)
		}
	}
	return buf.Bytes()
}

// transcript compares the bytes of the frames, length prefixes included, with
// testdata/transcript_<name>.bin. It returns the bytes.
func transcript(t *testing.T, name string, frames ...any) []byte {
	t.Helper()
	got := writeTranscript(t, name, frames)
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

const fixedSize int64 = 150480559

func fixedDigest() string {
	sum := sha256.Sum256([]byte("tierplan vulnerability db fixture"))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func fixedBuiltAt() time.Time { return time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC) }

func fixedBuiltAtPtr() *time.Time { b := fixedBuiltAt(); return &b }

func fixedOffer() Offer {
	return Offer{T: TypeOffer, V: ProtoVersion, Schema: 2, Digest: fixedDigest(), Size: fixedSize, BuiltAt: fixedBuiltAt()}
}

func fixedHaveNone() Have { return Have{T: TypeHave, V: ProtoVersion} }

// fixedHaveBuild is the agent holding a DB of the offered schema, built before the
// offered build.
func fixedHaveBuild() Have {
	b := fixedBuiltAt().Add(-24 * time.Hour)
	return Have{T: TypeHave, V: ProtoVersion, Schema: 2, BuiltAt: &b}
}

// fixedHaveCurrent is the agent holding the offered build itself.
func fixedHaveCurrent() Have {
	return Have{T: TypeHave, V: ProtoVersion, Schema: 2, BuiltAt: fixedBuiltAtPtr()}
}

func fixedHavePartial() Have {
	return Have{T: TypeHave, V: ProtoVersion, Partial: &Partial{Digest: fixedDigest(), Offset: 16}}
}

func fixedEnd() End { return End{T: TypeEnd, Size: 32} }

func fixedInstalled() Installed {
	return Installed{T: TypeInstalled, Schema: 2, BuiltAt: fixedBuiltAtPtr()}
}

func fixedInstalledError(code string) Installed {
	return Installed{T: TypeInstalled, Error: code, Detail: "the unpacked file is not a bolt database"}
}

func fixedCancel(reason string) Cancel { return Cancel{T: TypeCancel, Reason: reason} }

func fixedErr(code string) Err {
	return Err{T: TypeErr, Code: code, Detail: "the volume has 104857600 bytes free, 2900000000 are needed"}
}

func fixedStatus() Status {
	return Status{
		V: WrapperVersion, DB: DBPresent, Schema: 2, BuiltAt: fixedBuiltAtPtr(),
		UnpackedBytes: 1073741824, FreeBytes: 21474836480,
		Parts: []Part{{Digest: fixedDigest(), Size: 16}},
	}
}

func fixedStatusAbsent() Status {
	return Status{V: WrapperVersion, DB: DBAbsent, FreeBytes: 21474836480}
}

func fixedReceiveResult() ReceiveResult { return ReceiveResult{V: WrapperVersion, Size: 32} }

func fixedReceiveResultError() ReceiveResult {
	return ReceiveResult{V: WrapperVersion, Size: 16, Error: ErrNoSpace, Detail: "write staging/part: no space left on device"}
}

func fixedInstallResult() InstallResult {
	return InstallResult{V: WrapperVersion, Schema: 2, BuiltAt: fixedBuiltAtPtr()}
}

func fixedInstallResultError() InstallResult {
	return InstallResult{V: WrapperVersion, Error: ErrBadDBFile, Detail: "bbolt meta page 0 and 1 are both invalid"}
}

// goldenCase is one frame or result with its golden name and a way to decode into
// its type.
type goldenCase struct {
	name  string
	value any
	fresh func() any // a pointer to a zero value of the type
}

func goldenCases() []goldenCase {
	return []goldenCase{
		{"db_offer", fixedOffer(), func() any { return new(Offer) }},
		{"db_have_none", fixedHaveNone(), func() any { return new(Have) }},
		{"db_have_build", fixedHaveBuild(), func() any { return new(Have) }},
		{"db_have_partial", fixedHavePartial(), func() any { return new(Have) }},
		{"db_end", fixedEnd(), func() any { return new(End) }},
		{"db_installed", fixedInstalled(), func() any { return new(Installed) }},
		{"db_installed_error", fixedInstalledError(ErrBadDBFile), func() any { return new(Installed) }},
		{"db_cancel", fixedCancel(CancelSuperseded), func() any { return new(Cancel) }},
		{"db_err", fixedErr(ErrNoSpace), func() any { return new(Err) }},
		{"wrapper_status", fixedStatus(), func() any { return new(Status) }},
		{"wrapper_status_absent", fixedStatusAbsent(), func() any { return new(Status) }},
		{"wrapper_receive_result", fixedReceiveResult(), func() any { return new(ReceiveResult) }},
		{"wrapper_receive_result_error", fixedReceiveResultError(), func() any { return new(ReceiveResult) }},
		{"wrapper_install_result", fixedInstallResult(), func() any { return new(InstallResult) }},
		{"wrapper_install_result_error", fixedInstallResultError(), func() any { return new(InstallResult) }},
	}
}

func TestFrozenDBFramesMatchTheirGoldenFiles(t *testing.T) {
	for _, c := range goldenCases() {
		t.Run(c.name, func(t *testing.T) {
			golden(t, c.name, c.value)
		})
	}

	// The files on disk are exactly the cases above.
	files, err := filepath.Glob(filepath.Join("testdata", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk, wanted []string
	for _, f := range files {
		onDisk = append(onDisk, strings.TrimSuffix(filepath.Base(f), ".json"))
	}
	for _, c := range goldenCases() {
		wanted = append(wanted, c.name)
	}
	sort.Strings(onDisk)
	sort.Strings(wanted)
	if !reflect.DeepEqual(onDisk, wanted) {
		t.Fatalf("golden files %v, want %v", onDisk, wanted)
	}
}

// installTimeCodes are the codes a transcript shows in a db_installed frame: the
// agent found the problem after it had the whole blob. Every other code is shown
// in a db_err frame.
var installTimeCodes = map[string]bool{
	ErrDigestMismatch: true, ErrTruncated: true, ErrBadLayout: true, ErrSizeOutOfBand: true,
	ErrWrongSchema: true, ErrBadDBFile: true, ErrInstallFailed: true,
}

// refusals are the err codes the agent answers an offer with, before it says what
// it holds. The other err codes arrive after the transfer has begun.
var refusals = map[string]bool{
	ErrNoSpace: true, ErrBusy: true, ErrInsecureSession: true, ErrInvalidOffer: true,
	ErrScannerUnavailable: true, ErrDisabledByHost: true,
}

// codeList is every code as a literal, apart from the constants, so a renamed
// constant or a changed string fails here. TestEveryErrConstantIsInTheCodeList
// ties it to frames.go and ValidCode.
var codeList = []string{
	"fetch_failed", "digest_mismatch", "truncated", "bad_layout", "size_out_of_band",
	"wrong_schema", "older_build", "bad_db_file", "signature_invalid", "no_space",
	"busy", "insecure_session", "invalid_offer", "scanner_unavailable",
	"disabled_by_host", "stopped", "install_failed", "protocol",
}

type transcriptCase struct {
	name   string
	frames []any
	types  []string
}

func transcriptCases() []transcriptCase {
	const chunk = TypeChunk
	out := []transcriptCase{
		{
			"success",
			[]any{fixedOffer(), fixedHaveNone(), chunkFrame{0}, chunkFrame{16}, fixedEnd(), fixedInstalled()},
			[]string{TypeOffer, TypeHave, chunk, chunk, TypeEnd, TypeInstalled},
		},
		{
			// The agent holds the first 16 bytes in a .part file, so the chunks start there.
			"resume",
			[]any{fixedOffer(), fixedHavePartial(), chunkFrame{16}, fixedEnd(), fixedInstalled()},
			[]string{TypeOffer, TypeHave, chunk, TypeEnd, TypeInstalled},
		},
		{
			// The agent holds the offered build: nothing is sent after the have.
			"current",
			[]any{fixedOffer(), fixedHaveCurrent()},
			[]string{TypeOffer, TypeHave},
		},
		{
			"cancel_server",
			[]any{fixedOffer(), fixedHaveNone(), chunkFrame{0}, fixedCancel(CancelStopped)},
			[]string{TypeOffer, TypeHave, chunk, TypeCancel},
		},
		{
			// The agent cancels after it has taken two chunks, so the file differs from
			// cancel_server by one chunk.
			"cancel_agent",
			[]any{fixedOffer(), fixedHaveNone(), chunkFrame{0}, chunkFrame{16}, fixedCancel(CancelStopped)},
			[]string{TypeOffer, TypeHave, chunk, chunk, TypeCancel},
		},
	}
	for _, code := range codeList {
		switch {
		case installTimeCodes[code]:
			out = append(out, transcriptCase{
				"err_" + code,
				[]any{fixedOffer(), fixedHaveNone(), chunkFrame{0}, chunkFrame{16}, fixedEnd(), fixedInstalledError(code)},
				[]string{TypeOffer, TypeHave, chunk, chunk, TypeEnd, TypeInstalled},
			})
		case refusals[code]:
			out = append(out, transcriptCase{
				"err_" + code,
				[]any{fixedOffer(), fixedErr(code)},
				[]string{TypeOffer, TypeErr},
			})
		default:
			out = append(out, transcriptCase{
				"err_" + code,
				[]any{fixedOffer(), fixedHaveNone(), chunkFrame{0}, fixedErr(code)},
				[]string{TypeOffer, TypeHave, chunk, TypeErr},
			})
		}
	}
	return out
}

func TestFrozenDBTranscripts(t *testing.T) {
	for _, c := range transcriptCases() {
		t.Run(c.name, func(t *testing.T) {
			transcript(t, c.name, c.frames...)
		})
	}

	// A stale transcript file, or a code without one, fails: the files on disk are
	// exactly the cases above, and the per-code ones cover exactly ValidCode's set.
	files, err := filepath.Glob(filepath.Join("testdata", "transcript_*.bin"))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk, wanted, codes []string
	for _, f := range files {
		onDisk = append(onDisk, strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "transcript_"), ".bin"))
	}
	for _, c := range transcriptCases() {
		wanted = append(wanted, c.name)
		if code, ok := strings.CutPrefix(c.name, "err_"); ok {
			codes = append(codes, code)
		}
	}
	sort.Strings(onDisk)
	sort.Strings(wanted)
	if !reflect.DeepEqual(onDisk, wanted) {
		t.Fatalf("transcript files %v, want %v", onDisk, wanted)
	}
	sort.Strings(codes)
	for _, code := range codes {
		if !ValidCode(code) {
			t.Errorf("a transcript for %q, which ValidCode does not accept", code)
		}
	}
	if len(codes) != len(codeList) {
		t.Errorf("%d per-code transcripts, want %d", len(codes), len(codeList))
	}
}

// TestFrozenDBTranscriptsReadBack reads each file with the package's own reader
// and checks the frame types in order, and that the chunk offsets and payloads are
// the ones the case lists.
func TestFrozenDBTranscriptsReadBack(t *testing.T) {
	for _, c := range transcriptCases() {
		t.Run(c.name, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("testdata", "transcript_"+c.name+".bin")) //nolint:gosec // a golden file in the repository
			if err != nil {
				t.Fatal(err)
			}
			r := bytes.NewReader(b)
			var got []string
			var offsets, want []int64
			for _, f := range c.frames {
				if ch, ok := f.(chunkFrame); ok {
					want = append(want, ch.Offset)
				}
			}
			for {
				body, err := ReadFrame(r, MaxChunkFrameBytes)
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
				if typ == TypeChunk {
					off, data, err := DecodeChunk(body)
					if err != nil {
						t.Fatalf("decode chunk %d: %v", len(offsets), err)
					}
					if !bytes.Equal(data, chunkPayload()) {
						t.Fatalf("chunk at %d holds %x, want %x", off, data, chunkPayload())
					}
					offsets = append(offsets, off)
				}
			}
			if !reflect.DeepEqual(got, c.types) {
				t.Fatalf("frame types %v, want %v", got, c.types)
			}
			if !reflect.DeepEqual(offsets, want) {
				t.Fatalf("chunk offsets %v, want %v", offsets, want)
			}
		})
	}
}

// TestCurrentTranscriptHoldsNoChunk pins the zero-chunk case: the agent holds the
// offered build, so the stream is an offer and a have and no db_chunk frame.
func TestCurrentTranscriptHoldsNoChunk(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "transcript_current.bin"))
	if err != nil {
		t.Fatal(err)
	}
	var have Have
	r := bytes.NewReader(b)
	var types []string
	for {
		body, err := ReadFrame(r, MaxChunkFrameBytes)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		typ, err := Peek(body)
		if err != nil {
			t.Fatal(err)
		}
		types = append(types, typ)
		if typ == TypeHave {
			if err := json.Unmarshal(body, &have); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !reflect.DeepEqual(types, []string{TypeOffer, TypeHave}) {
		t.Fatalf("frame types %v, want an offer and a have only", types)
	}
	if have.BuiltAt == nil || !have.BuiltAt.Equal(fixedBuiltAt()) {
		t.Fatalf("the have of the current transcript holds %v, want the offered build %v", have.BuiltAt, fixedBuiltAt())
	}
}

// TestFrozenChunkHeaderBytes pins the 13 bytes in front of a chunk's payload: the
// length 1 + 8 + 16, the marker and the big-endian offset.
func TestFrozenChunkHeaderBytes(t *testing.T) {
	got, err := ChunkHeader(16, 16)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0, 0, 0, 25, 0x00, 0, 0, 0, 0, 0, 0, 0, 16}
	if !bytes.Equal(got, want) {
		t.Fatalf("chunk header %x, want %x", got, want)
	}
}

func TestFrozenDBFramesIgnoreUnknownFieldsAndKeepTheKnownOnes(t *testing.T) {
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

// TestUnknownFrameEndsTheStream: a frame type this version does not know fails at
// Peek, because the reader cannot tell how to skip what follows.
func TestUnknownFrameEndsTheStream(t *testing.T) {
	b := writeTranscript(t, "unknown", []any{fixedOffer(), map[string]any{"t": "db_future", "x": 1}, fixedEnd()})
	r := bytes.NewReader(b)
	body, err := ReadFrame(r, MaxChunkFrameBytes)
	if err != nil {
		t.Fatal(err)
	}
	if typ, err := Peek(body); err != nil || typ != TypeOffer {
		t.Fatalf("first frame: %q, %v", typ, err)
	}
	body, err = ReadFrame(r, MaxChunkFrameBytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Peek(body); !errors.Is(err, ErrUnknownFrame) {
		t.Fatalf("Peek of an unknown frame type returned %v, want ErrUnknownFrame", err)
	}
}

func TestFrozenDBNamesDoNotChange(t *testing.T) {
	// A slice of pairs, not a map: ErrStopped and CancelStopped are both "stopped".
	for _, p := range [][2]string{
		{TypeOffer, "db_offer"},
		{TypeHave, "db_have"},
		{TypeChunk, "db_chunk"},
		{TypeEnd, "db_end"},
		{TypeInstalled, "db_installed"},
		{TypeCancel, "db_cancel"},
		{TypeErr, "db_err"},
		{CancelStopped, "stopped"},
		{CancelSuperseded, "superseded"},
		{CancelScanOff, "scan_off"},
		{ErrFetchFailed, "fetch_failed"},
		{ErrDigestMismatch, "digest_mismatch"},
		{ErrTruncated, "truncated"},
		{ErrBadLayout, "bad_layout"},
		{ErrSizeOutOfBand, "size_out_of_band"},
		{ErrWrongSchema, "wrong_schema"},
		{ErrOlderBuild, "older_build"},
		{ErrBadDBFile, "bad_db_file"},
		{ErrSignatureInvalid, "signature_invalid"},
		{ErrNoSpace, "no_space"},
		{ErrBusy, "busy"},
		{ErrInsecureSession, "insecure_session"},
		{ErrInvalidOffer, "invalid_offer"},
		{ErrScannerUnavailable, "scanner_unavailable"},
		{ErrDisabledByHost, "disabled_by_host"},
		{ErrStopped, "stopped"},
		{ErrInstallFailed, "install_failed"},
		{ErrProtocol, "protocol"},
		{CmdStatus, "db-status"},
		{CmdReceive, "db-receive"},
		{CmdInstall, "db-install"},
		{DBPresent, "present"},
		{DBAbsent, "absent"},
	} {
		if p[0] != p[1] {
			t.Errorf("a frozen name changed: %q, want %q", p[0], p[1])
		}
	}
	for _, c := range []struct {
		name      string
		got, want int64
	}{
		{"ChunkMarker", int64(ChunkMarker), 0x00},
		{"ProtoVersion", ProtoVersion, 1},
		{"WrapperVersion", WrapperVersion, 1},
		{"MaxChunkBytes", MaxChunkBytes, 262144},
		{"MaxControlFrameBytes", MaxControlFrameBytes, 65536},
		{"MaxChunkFrameBytes", MaxChunkFrameBytes, 1 + 8 + 262144},
		{"MaxDetailLen", MaxDetailLen, 2048},
		{"MaxSchema", MaxSchema, 1000},
		{"PreflightReserve", PreflightReserve, 512 << 20},
		{"PreflightNoDB", PreflightNoDB, 5 << 29},
	} {
		if c.got != c.want {
			t.Errorf("%s changed: %d, want %d", c.name, c.got, c.want)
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
	if ValidCode("future_code") {
		t.Error("ValidCode accepted a code that is not defined")
	}
	for _, c := range MirrorCodes() {
		if !ValidCode(c) {
			t.Errorf("mirror code %q is not a valid code", c)
		}
	}
}
