// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ChunkMarker is the first byte of a db_chunk frame body. A JSON object starts
// with '{' (or white space), never 0x00, so the marker is unambiguous.
const ChunkMarker byte = 0x00

const (
	headerLen = 4
	// chunkHeaderLen is the marker and the offset.
	chunkHeaderLen = 1 + 8
	// firstBodyChunk is the most ReadFrame allocates for a body before any of
	// it has arrived.
	firstBodyChunk = 64 << 10
)

var (
	// ErrFrameTooLarge means a frame's length header, or the body to write,
	// exceeds the cap. A reader returns it before it allocates or reads any of
	// the body.
	ErrFrameTooLarge = errors.New("dbwire: frame too large")
	// ErrEmptyFrame means a frame's length header was zero.
	ErrEmptyFrame = errors.New("dbwire: empty frame")
	// ErrUnknownFrame means a frame body is neither a chunk nor a JSON object with
	// a known "t". The stream ends: bytes after a skipped frame would desync.
	ErrUnknownFrame = errors.New("dbwire: unknown frame type")
)

// WriteFrame marshals v and writes it as a 4-byte big-endian length followed by
// the JSON. A body over MaxControlFrameBytes is refused with ErrFrameTooLarge and
// nothing is written. The header and body go out in one Write call.
func WriteFrame(w io.Writer, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("dbwire: marshal frame: %w", err)
	}
	if len(body) > MaxControlFrameBytes {
		return ErrFrameTooLarge
	}
	buf := make([]byte, headerLen+len(body))
	binary.BigEndian.PutUint32(buf, uint32(len(body))) //nolint:gosec // len(body) <= MaxControlFrameBytes, checked above
	copy(buf[headerLen:], body)
	_, err = w.Write(buf)
	return err
}

// ChunkHeader returns the 13 bytes that precede n payload bytes of a db_chunk
// frame: the 4-byte length (1 + 8 + n), the marker and the 8-byte offset. n must
// be in 1..MaxChunkBytes. A sender writes the header and then the payload, which
// it may split into smaller paced writes.
func ChunkHeader(offset int64, n int) ([]byte, error) {
	if n < 1 || n > MaxChunkBytes {
		return nil, fmt.Errorf("dbwire: chunk of %d bytes outside 1..%d", n, MaxChunkBytes)
	}
	if offset < 0 {
		return nil, fmt.Errorf("dbwire: negative chunk offset %d", offset)
	}
	hdr := make([]byte, headerLen+chunkHeaderLen)
	binary.BigEndian.PutUint32(hdr, uint32(chunkHeaderLen+n)) //nolint:gosec // n is in 1..MaxChunkBytes, checked above
	hdr[headerLen] = ChunkMarker
	binary.BigEndian.PutUint64(hdr[headerLen+1:], uint64(offset))
	return hdr, nil
}

// ReadFrame reads one frame and returns its body, which is JSON for a control
// frame and marker, offset and payload for a chunk. A length over max returns
// ErrFrameTooLarge before any body byte is allocated or read, a zero length
// returns ErrEmptyFrame, and a header or body cut short returns
// io.ErrUnexpectedEOF. A clean end of stream before a header returns io.EOF.
// Pass MaxControlFrameBytes where only control frames are expected and
// MaxChunkFrameBytes where a chunk may arrive.
//
// The header is not trusted for the allocation: the buffer starts at
// firstBodyChunk (or the length, if smaller) and at most doubles as bytes
// arrive, never past the length.
func ReadFrame(r io.Reader, max int) ([]byte, error) {
	var hdr [headerLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err // io.EOF when nothing was read, io.ErrUnexpectedEOF when cut
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 {
		return nil, ErrEmptyFrame
	}
	if int64(n) > int64(max) {
		return nil, ErrFrameTooLarge
	}
	return readBody(r, int(n))
}

func readBody(r io.Reader, n int) ([]byte, error) {
	body := make([]byte, 0, min(n, firstBodyChunk))
	for len(body) < n {
		if len(body) == cap(body) {
			grown := make([]byte, len(body), min(2*cap(body), n))
			copy(grown, body)
			body = grown
		}
		got, err := r.Read(body[len(body):cap(body)])
		body = body[:len(body)+got]
		if err != nil {
			if len(body) == n {
				break // a reader may return the last bytes together with io.EOF
			}
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
	}
	return body, nil
}

// DecodeChunk splits a db_chunk body into its offset and payload. It refuses a
// body that does not start with ChunkMarker, one without at least one payload
// byte, one over MaxChunkFrameBytes, and an offset above the int64 range. The
// payload aliases body.
func DecodeChunk(body []byte) (offset int64, data []byte, err error) {
	if len(body) > MaxChunkFrameBytes {
		return 0, nil, ErrFrameTooLarge
	}
	if len(body) <= chunkHeaderLen || body[0] != ChunkMarker {
		return 0, nil, errors.New("dbwire: malformed chunk frame")
	}
	off := binary.BigEndian.Uint64(body[1:chunkHeaderLen])
	if off > 1<<63-1 {
		return 0, nil, errors.New("dbwire: chunk offset out of range")
	}
	return int64(off), body[chunkHeaderLen:], nil
}

// Peek returns the frame type of a body: TypeChunk when it starts with
// ChunkMarker, otherwise the JSON "t". A type it does not know, a body that is
// not a JSON object, or one with no "t" is ErrUnknownFrame, and the stream ends.
func Peek(body []byte) (string, error) {
	if len(body) == 0 {
		return "", ErrEmptyFrame
	}
	if body[0] == ChunkMarker {
		return TypeChunk, nil
	}
	var head struct {
		T string `json:"t"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnknownFrame, err)
	}
	switch head.T {
	case TypeOffer, TypeHave, TypeEnd, TypeInstalled, TypeCancel, TypeErr:
		return head.T, nil
	}
	return "", fmt.Errorf("%w: %q", ErrUnknownFrame, head.T)
}
