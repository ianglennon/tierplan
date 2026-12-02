// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scanwire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	// MaxRequestFrameBytes is the largest frame the agent reads from the server.
	MaxRequestFrameBytes = 64 << 10
	// MaxResultFrameBytes is the largest frame the server reads from the agent,
	// and the largest WriteFrame writes.
	MaxResultFrameBytes = 32 << 20

	headerLen = 4
	// firstBodyChunk is the most ReadFrame allocates for a body before any of
	// it has arrived. Past it the buffer at most doubles as bytes arrive.
	firstBodyChunk = 64 << 10
)

var (
	// ErrFrameTooLarge means a frame's length header, or the body to write,
	// exceeds the cap. A reader returns it before it allocates or reads any of
	// the body.
	ErrFrameTooLarge = errors.New("scanwire: frame too large")
	// ErrEmptyFrame means a frame's length header was zero.
	ErrEmptyFrame = errors.New("scanwire: empty frame")
)

// WriteFrame marshals v and writes it as a 4-byte big-endian length followed by
// the JSON. A body over MaxResultFrameBytes is refused with ErrFrameTooLarge and
// nothing is written. The header and body go out in one Write call, so a writer
// that frames on write boundaries keeps a frame whole.
func WriteFrame(w io.Writer, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("scanwire: marshal frame: %w", err)
	}
	if len(body) > MaxResultFrameBytes {
		return ErrFrameTooLarge
	}
	buf := make([]byte, headerLen+len(body))
	binary.BigEndian.PutUint32(buf, uint32(len(body))) //nolint:gosec // len(body) <= MaxResultFrameBytes (32 MiB), checked above
	copy(buf[headerLen:], body)
	if _, err := w.Write(buf); err != nil {
		return err
	}
	return nil
}

// ReadFrame reads one frame and returns its JSON body. A length over max returns
// ErrFrameTooLarge before any body byte is allocated or read, a zero length
// returns ErrEmptyFrame, and a header or body cut short returns
// io.ErrUnexpectedEOF. A clean end of stream before a header returns io.EOF.
//
// The header is not trusted for the allocation: the body buffer starts at
// firstBodyChunk (or the length, if smaller) and at most doubles as bytes
// arrive, never past the length. A peer that claims a large frame and then
// stalls or ends early pins only about twice what it has actually sent, not
// the whole claimed length (SV-02). The bytes on the wire are unchanged.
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

// readBody reads exactly n bytes, n > 0, growing its buffer as they arrive.
// Each Read is given room up to the buffer's capacity, capped at n, so no byte
// past the frame is consumed. A stream that ends before n bytes returns
// io.ErrUnexpectedEOF.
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

// Peek returns the "t" value of a frame body, which selects the frame type to
// decode it into. A body that is not a JSON object, or has no "t", is an error.
func Peek(b []byte) (string, error) {
	var head struct {
		T string `json:"t"`
	}
	if err := json.Unmarshal(b, &head); err != nil {
		return "", fmt.Errorf("scanwire: read frame type: %w", err)
	}
	if head.T == "" {
		return "", errors.New("scanwire: frame has no type")
	}
	return head.T, nil
}
