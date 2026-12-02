// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scanwire

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"reflect"
	"testing"
	"testing/iotest"
	"time"
)

// TestFramingRoundTripsASuccessTranscript writes a whole success transcript, the
// four frames the agent sends for one scan, over a net.Pipe and reads them back.
func TestFramingRoundTripsASuccessTranscript(t *testing.T) {
	report := &Report{
		V:          ReportVersion,
		Image:      ImageInfo{Ref: "nginx:1.27", ConfigDigest: "sha256:aaaa", ManifestDigest: "sha256:bbbb", Platform: "linux/amd64"},
		Scanner:    ScannerInfo{Name: "trivy", Version: "0.76.2"},
		DB:         DBInfo{Schema: 2, UpdatedAt: time.Date(2026, 11, 30, 18, 59, 40, 0, time.UTC)},
		OS:         &OSInfo{Family: "debian", Name: "12.8", EOSL: false},
		Analysable: true,
		Findings: []Finding{
			{
				ID: "CVE-2026-0001", Pkg: "libssl3", PkgType: "debian", Installed: "3.0.1", Fixed: "3.0.2",
				Status: "fixed", Severity: "HIGH", DataSource: "debian",
				CVSS: map[string]CVSS{"nvd": {V3Score: 7.5, V3Vector: "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:N/A:N"}},
			},
			{ID: "CVE-2026-0002", Pkg: "zlib1g", PkgType: "debian", Installed: "1.2.13", Status: "affected", Severity: "UNKNOWN"},
		},
		Counts:     Counts{High: 1, Unknown: 1},
		DurationMs: 4210,
		Stats:      Stats{BytesReceived: 1 << 20, PeakMemoryBytes: 90 << 20, PeakAnonBytes: 60 << 20, ContainerPeakBytes: 120 << 20, OOMKillDelta: 0},
	}
	frames := []any{
		ScanAccepted{T: TypeScanAccepted, JobID: "job-1", QueuePosition: 0},
		ScanProgress{T: TypeScanProgress, JobID: "job-1", State: StateExporting, Bytes: 1 << 20},
		ScanProgress{T: TypeScanProgress, JobID: "job-1", State: StateScanning},
		ScanResult{T: TypeScanResult, JobID: "job-1", Report: report},
	}
	wantTypes := []string{TypeScanAccepted, TypeScanProgress, TypeScanProgress, TypeScanResult}

	server, agent := net.Pipe()
	defer server.Close()
	defer agent.Close()

	writeErr := make(chan error, 1)
	go func() {
		defer agent.Close()
		for _, f := range frames {
			if err := WriteFrame(agent, f); err != nil {
				writeErr <- err
				return
			}
		}
		writeErr <- nil
	}()

	var got [][]byte
	for {
		b, err := ReadFrame(server, MaxResultFrameBytes)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		got = append(got, b)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	if len(got) != len(frames) {
		t.Fatalf("read %d frames, wrote %d", len(got), len(frames))
	}
	for i, b := range got {
		typ, err := Peek(b)
		if err != nil {
			t.Fatalf("frame %d: Peek: %v", i, err)
		}
		if typ != wantTypes[i] {
			t.Fatalf("frame %d: type %q, want %q", i, typ, wantTypes[i])
		}
	}

	var accepted ScanAccepted
	mustDecode(t, got[0], &accepted)
	wantAccepted, ok := frames[0].(ScanAccepted)
	if !ok || accepted != wantAccepted {
		t.Fatalf("accepted = %+v", accepted)
	}
	for i := 1; i <= 2; i++ {
		var p ScanProgress
		mustDecode(t, got[i], &p)
		wantProgress, ok := frames[i].(ScanProgress)
		if !ok || p != wantProgress {
			t.Fatalf("progress %d = %+v, want %+v", i, p, frames[i])
		}
	}
	var res ScanResult
	mustDecode(t, got[3], &res)
	wantResult, ok := frames[3].(ScanResult)
	if !ok || !reflect.DeepEqual(res, wantResult) {
		t.Fatalf("result differs:\n got  %+v\n want %+v", res, frames[3])
	}
	if res.Report == nil || len(res.Report.Findings) != 2 || res.Error != "" {
		t.Fatalf("result = %+v", res)
	}
}

func mustDecode(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
}

// TestReadFrameRefusesOversizeBeforeAllocating feeds a header one byte over the
// cap and then nothing. A reader that allocated the body and read it would
// return io.ErrUnexpectedEOF, so ErrFrameTooLarge proves the check ran first,
// and the reader must have consumed the four header bytes only.
func TestReadFrameRefusesOversizeBeforeAllocating(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    uint32
		max  int
	}{
		{"one over the request cap", MaxRequestFrameBytes + 1, MaxRequestFrameBytes},
		{"one over the result cap", MaxResultFrameBytes + 1, MaxResultFrameBytes},
		{"largest header", 1<<32 - 1, MaxRequestFrameBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hdr [4]byte
			binary.BigEndian.PutUint32(hdr[:], tc.n)
			r := bytes.NewReader(append(hdr[:], 0xff)) // one stray byte, not the body
			_, err := ReadFrame(r, tc.max)
			if !errors.Is(err, ErrFrameTooLarge) {
				t.Fatalf("err = %v, want ErrFrameTooLarge", err)
			}
			if r.Len() != 1 {
				t.Fatalf("%d bytes left, want 1: the body must not be read", r.Len())
			}
		})
	}
}

func TestReadFrameAcceptsAFrameAtTheCap(t *testing.T) {
	body := bytes.Repeat([]byte("x"), MaxRequestFrameBytes)
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body))) //nolint:gosec // MaxRequestFrameBytes fits in uint32
	got, err := ReadFrame(bytes.NewReader(append(hdr[:], body...)), MaxRequestFrameBytes)
	if err != nil || len(got) != MaxRequestFrameBytes {
		t.Fatalf("ReadFrame = %d bytes, %v", len(got), err)
	}
}

// recordingReader serves data and records, for every Read, how much room it
// was given and how many bytes it had served before.
type recordingReader struct {
	data   []byte
	served int
	calls  []readCall
}

type readCall struct{ room, servedBefore int }

func (r *recordingReader) Read(p []byte) (int, error) {
	r.calls = append(r.calls, readCall{len(p), r.served})
	if r.served == len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.served:])
	r.served += n
	return n, nil
}

// TestReadFrameGrowsTheBodyAsBytesArrive is SV-02: a header that claims the
// largest result frame, followed by a few bytes and the end of the stream,
// returns io.ErrUnexpectedEOF without the reader ever being handed room for
// more than the first chunk or twice what it had served. A reader that trusted
// the header would hand the first Read the whole claimed length.
func TestReadFrameGrowsTheBodyAsBytesArrive(t *testing.T) {
	const sent = 3 * firstBodyChunk / 2
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], MaxResultFrameBytes)
	r := &recordingReader{data: append(hdr[:], bytes.Repeat([]byte("x"), sent)...)}
	if _, err := ReadFrame(r, MaxResultFrameBytes); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
	}
	if r.served != headerLen+sent {
		t.Fatalf("served %d bytes, want all %d", r.served, headerLen+sent)
	}
	for i, c := range r.calls {
		body := max(c.servedBefore-headerLen, 0) // the header's own reads come first
		if limit := max(firstBodyChunk, 2*body); c.room > limit {
			t.Errorf("read %d was given %d bytes of room after %d body bytes, want at most %d", i, c.room, body, limit)
		}
	}
}

// TestReadFrameReadsABigFrameInPiecesAndNothingPastIt reads a frame several
// times the first chunk through a reader that returns little at a time, so the
// buffer grows more than once, and leaves the next frame's bytes unread.
func TestReadFrameReadsABigFrameInPiecesAndNothingPastIt(t *testing.T) {
	body := make([]byte, 5*firstBodyChunk+123)
	for i := range body {
		body[i] = byte('a' + i%26)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body))) //nolint:gosec // a small test length
	next := []byte{0, 0, 0, 1, '{'}
	src := bytes.NewReader(append(append(hdr[:], body...), next...))
	got, err := ReadFrame(iotest.HalfReader(src), MaxResultFrameBytes)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("body differs: %d bytes, want %d", len(got), len(body))
	}
	if src.Len() != len(next) {
		t.Fatalf("%d bytes left, want the %d of the next frame", src.Len(), len(next))
	}
	// A reader that hands back the last bytes together with io.EOF still gives the whole body.
	one, err := ReadFrame(iotest.DataErrReader(bytes.NewReader(append(hdr[:], body...))), MaxResultFrameBytes)
	if err != nil || !bytes.Equal(one, body) {
		t.Fatalf("with data and EOF together: %d bytes, %v", len(one), err)
	}
}

func TestReadFrameRefusesEmptyAndShort(t *testing.T) {
	if _, err := ReadFrame(bytes.NewReader([]byte{0, 0, 0, 0}), 1024); !errors.Is(err, ErrEmptyFrame) {
		t.Fatalf("zero length: err = %v, want ErrEmptyFrame", err)
	}
	if _, err := ReadFrame(bytes.NewReader(nil), 1024); !errors.Is(err, io.EOF) {
		t.Fatalf("no bytes: err = %v, want io.EOF", err)
	}
	if _, err := ReadFrame(bytes.NewReader([]byte{0, 0}), 1024); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("cut header: err = %v, want io.ErrUnexpectedEOF", err)
	}
	cutBody := append([]byte{0, 0, 0, 10}, []byte("{\"t\"")...)
	if _, err := ReadFrame(bytes.NewReader(cutBody), 1024); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("cut body: err = %v, want io.ErrUnexpectedEOF", err)
	}
	headerOnly := []byte{0, 0, 0, 10}
	if _, err := ReadFrame(bytes.NewReader(headerOnly), 1024); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("header without body: err = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestWriteFrameRefusesABodyOverTheResultCap(t *testing.T) {
	var out bytes.Buffer
	big := ScanResult{T: TypeScanResult, JobID: "j", Detail: string(bytes.Repeat([]byte("a"), MaxResultFrameBytes))}
	if err := WriteFrame(&out, big); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("err = %v, want ErrFrameTooLarge", err)
	}
	if out.Len() != 0 {
		t.Fatalf("%d bytes written for a refused frame", out.Len())
	}
}

func TestPeek(t *testing.T) {
	if got, err := Peek([]byte(`{"t":"scan_off","id":"x"}`)); err != nil || got != TypeScanOff {
		t.Fatalf("Peek = %q, %v", got, err)
	}
	for _, bad := range []string{``, `[]`, `{}`, `{"t":""}`, `not json`, `{"t":5}`} {
		if got, err := Peek([]byte(bad)); err == nil {
			t.Fatalf("Peek(%q) = %q, want an error", bad, got)
		}
	}
}
