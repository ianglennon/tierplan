// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"net"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type step struct {
	typ  string
	ctl  any    // the control frame written, when typ is not TypeChunk
	off  int64  // the chunk's offset
	data []byte // the chunk's payload
}

// TestFramingRoundTripsASuccessTranscript writes a whole success transcript, an
// offer, the agent's have, three binary chunks, the end and the installed frame,
// over a net.Pipe and reads them back equal.
func TestFramingRoundTripsASuccessTranscript(t *testing.T) {
	rng := rand.New(rand.NewSource(31)) //nolint:gosec // a seeded generator, so the payload is the same every run
	payload := func(n int) []byte {
		b := make([]byte, n)
		if _, err := rng.Read(b); err != nil {
			t.Fatalf("fill the payload: %v", err)
		}
		b[0] = 0 // a payload may start with the marker value; it must not matter
		return b
	}
	builtAt := time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)
	digest := "sha256:" + strings.Repeat("ab", 32)
	steps := []step{
		{typ: TypeOffer, ctl: Offer{T: TypeOffer, V: ProtoVersion, Schema: 2, Digest: digest, Size: 2*MaxChunkBytes + 1000, BuiltAt: builtAt}},
		{typ: TypeHave, ctl: Have{T: TypeHave, V: ProtoVersion}},
		{typ: TypeChunk, off: 0, data: payload(MaxChunkBytes)},
		{typ: TypeChunk, off: MaxChunkBytes, data: payload(MaxChunkBytes)},
		{typ: TypeChunk, off: 2 * MaxChunkBytes, data: payload(1000)},
		{typ: TypeEnd, ctl: End{T: TypeEnd, Size: 2*MaxChunkBytes + 1000}},
		{typ: TypeInstalled, ctl: Installed{T: TypeInstalled, Schema: 2, BuiltAt: &builtAt}},
	}

	server, agent := net.Pipe()
	defer server.Close()
	defer agent.Close()

	writeErr := make(chan error, 1)
	go func() {
		defer server.Close()
		for _, s := range steps {
			if s.typ != TypeChunk {
				if err := WriteFrame(server, s.ctl); err != nil {
					writeErr <- err
					return
				}
				continue
			}
			hdr, err := ChunkHeader(s.off, len(s.data))
			if err != nil {
				writeErr <- err
				return
			}
			if _, err := server.Write(hdr); err != nil {
				writeErr <- err
				return
			}
			// The payload goes out in paced pieces after the header.
			for p := s.data; len(p) > 0; {
				n := min(len(p), 100<<10)
				if _, err := server.Write(p[:n]); err != nil {
					writeErr <- err
					return
				}
				p = p[n:]
			}
		}
		writeErr <- nil
	}()

	for i, s := range steps {
		body, err := ReadFrame(agent, MaxChunkFrameBytes)
		if err != nil {
			t.Fatalf("frame %d: ReadFrame: %v", i, err)
		}
		typ, err := Peek(body)
		if err != nil {
			t.Fatalf("frame %d: Peek: %v", i, err)
		}
		if typ != s.typ {
			t.Fatalf("frame %d: type %q, want %q", i, typ, s.typ)
		}
		if typ == TypeChunk {
			off, data, err := DecodeChunk(body)
			if err != nil {
				t.Fatalf("frame %d: DecodeChunk: %v", i, err)
			}
			if off != s.off || !bytes.Equal(data, s.data) {
				t.Fatalf("frame %d: chunk at %d of %d bytes differs from the one written at %d of %d", i, off, len(data), s.off, len(s.data))
			}
			continue
		}
		got := reflect.New(reflect.TypeOf(s.ctl))
		if err := json.Unmarshal(body, got.Interface()); err != nil {
			t.Fatalf("frame %d: decode %s: %v", i, body, err)
		}
		if !reflect.DeepEqual(got.Elem().Interface(), s.ctl) {
			t.Fatalf("frame %d differs:\n got  %+v\n want %+v", i, got.Elem().Interface(), s.ctl)
		}
	}
	if _, err := ReadFrame(agent, MaxChunkFrameBytes); !errors.Is(err, io.EOF) {
		t.Fatalf("after the transcript: %v, want io.EOF", err)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("writer: %v", err)
	}
}

// panicReader fails the test when a body byte is read: a refused frame must be
// refused on its header alone.
type panicReader struct {
	t   *testing.T
	hdr []byte
}

func (p *panicReader) Read(b []byte) (int, error) {
	if len(p.hdr) > 0 {
		n := copy(b, p.hdr)
		p.hdr = p.hdr[n:]
		return n, nil
	}
	p.t.Error("a body byte was read for a frame over the cap")
	return 0, io.EOF
}

func header(n uint32) []byte {
	var h [4]byte
	binary.BigEndian.PutUint32(h[:], n)
	return h[:]
}

func TestReadFrameRefusesOversizeBeforeAllocating(t *testing.T) {
	cases := []struct {
		name string
		n    uint32
		max  int
	}{
		{"control", MaxControlFrameBytes + 1, MaxControlFrameBytes},
		{"chunk", MaxChunkFrameBytes + 1, MaxChunkFrameBytes},
		{"huge", 1 << 31, MaxChunkFrameBytes},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ReadFrame(&panicReader{t: t, hdr: header(c.n)}, c.max)
			if !errors.Is(err, ErrFrameTooLarge) {
				t.Fatalf("err = %v, want ErrFrameTooLarge", err)
			}
		})
	}
	// A frame exactly at the cap is read.
	body := bytes.Repeat([]byte{ChunkMarker}, MaxChunkFrameBytes)
	got, err := ReadFrame(bytes.NewReader(append(header(MaxChunkFrameBytes), body...)), MaxChunkFrameBytes)
	if err != nil || len(got) != MaxChunkFrameBytes {
		t.Fatalf("frame at the cap: %d bytes, %v", len(got), err)
	}
	// A writer refuses an oversize control frame and writes nothing.
	var buf bytes.Buffer
	if err := WriteFrame(&buf, Err{T: TypeErr, Code: ErrProtocol, Detail: strings.Repeat("x", MaxControlFrameBytes)}); !errors.Is(err, ErrFrameTooLarge) || buf.Len() != 0 {
		t.Fatalf("WriteFrame oversize: %v, %d bytes written", err, buf.Len())
	}
}

func TestReadFrameRefusesEmptyAndShort(t *testing.T) {
	if _, err := ReadFrame(bytes.NewReader(header(0)), MaxControlFrameBytes); !errors.Is(err, ErrEmptyFrame) {
		t.Errorf("empty frame: %v, want ErrEmptyFrame", err)
	}
	if _, err := ReadFrame(bytes.NewReader(nil), MaxControlFrameBytes); !errors.Is(err, io.EOF) {
		t.Errorf("nothing: %v, want io.EOF", err)
	}
	if _, err := ReadFrame(bytes.NewReader([]byte{0, 0}), MaxControlFrameBytes); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("cut header: %v, want io.ErrUnexpectedEOF", err)
	}
	cut := append(header(100), bytes.Repeat([]byte("x"), 40)...)
	if _, err := ReadFrame(bytes.NewReader(cut), MaxControlFrameBytes); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("cut body: %v, want io.ErrUnexpectedEOF", err)
	}
	// A cut body is the same through a reader that returns one byte at a time.
	if _, err := ReadFrame(iotest.OneByteReader(bytes.NewReader(cut)), MaxControlFrameBytes); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("cut body, one byte reads: %v, want io.ErrUnexpectedEOF", err)
	}
	// A frame split across many small reads still arrives whole.
	var buf bytes.Buffer
	if err := WriteFrame(&buf, End{T: TypeEnd, Size: 7}); err != nil {
		t.Fatal(err)
	}
	body, err := ReadFrame(iotest.OneByteReader(&buf), MaxControlFrameBytes)
	if err != nil {
		t.Fatal(err)
	}
	if typ, err := Peek(body); err != nil || typ != TypeEnd {
		t.Fatalf("Peek = %q, %v", typ, err)
	}
}

func TestPeekRefusesAnUnknownType(t *testing.T) {
	for _, body := range []string{
		`{"t":"db_future"}`,
		`{"t":"db_chunk"}`, // a chunk is binary, never JSON
		`{"t":""}`,
		`{"x":1}`,
		`not json`,
		`[]`,
	} {
		if typ, err := Peek([]byte(body)); !errors.Is(err, ErrUnknownFrame) {
			t.Errorf("Peek(%s) = %q, %v, want ErrUnknownFrame", body, typ, err)
		}
	}
	if _, err := Peek(nil); !errors.Is(err, ErrEmptyFrame) {
		t.Errorf("Peek(nil) err = %v", err)
	}
	for _, typ := range []string{TypeOffer, TypeHave, TypeEnd, TypeInstalled, TypeCancel, TypeErr} {
		if got, err := Peek([]byte(`{"t":"` + typ + `"}`)); err != nil || got != typ {
			t.Errorf("Peek(%s) = %q, %v", typ, got, err)
		}
	}
	if got, err := Peek([]byte{ChunkMarker, 0, 0, 0, 0, 0, 0, 0, 0, 1}); err != nil || got != TypeChunk {
		t.Errorf("Peek(chunk) = %q, %v", got, err)
	}
}

func TestChunkHeaderRefusesSizesOutOfRange(t *testing.T) {
	for _, n := range []int{0, -1, MaxChunkBytes + 1} {
		if _, err := ChunkHeader(0, n); err == nil {
			t.Errorf("ChunkHeader(0, %d) did not fail", n)
		}
	}
	if _, err := ChunkHeader(-1, 10); err == nil {
		t.Error("ChunkHeader with a negative offset did not fail")
	}
	hdr, err := ChunkHeader(1<<40+5, MaxChunkBytes)
	if err != nil || len(hdr) != 13 {
		t.Fatalf("ChunkHeader = %x, %v", hdr, err)
	}
	if got := binary.BigEndian.Uint32(hdr); got != 1+8+MaxChunkBytes || hdr[4] != ChunkMarker {
		t.Fatalf("header = %x", hdr)
	}
	// DecodeChunk refuses a malformed body.
	for name, body := range map[string][]byte{
		"no marker":   append([]byte{'{'}, make([]byte, 9)...),
		"no payload":  append([]byte{ChunkMarker}, make([]byte, 8)...),
		"short":       {ChunkMarker, 1},
		"huge offset": append([]byte{ChunkMarker, 0x80, 0, 0, 0, 0, 0, 0, 0}, 1),
	} {
		if _, _, err := DecodeChunk(body); err == nil {
			t.Errorf("DecodeChunk(%s) did not fail", name)
		}
	}
	if _, _, err := DecodeChunk(make([]byte, MaxChunkFrameBytes+1)); !errors.Is(err, ErrFrameTooLarge) {
		t.Errorf("DecodeChunk oversize: %v", err)
	}
}
