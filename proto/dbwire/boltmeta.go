// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
)

// The bbolt meta page layout, as parsed on the real Trivy DB: a 16-byte page header,
// then the magic at offset 16, the version at 20, the page size at 24, the high-water
// mark pgid at 56, the txid at 64 and an FNV-1a 64 checksum of bytes [16, 72) at 72.
// Meta page 0 starts the file and meta page 1 starts at offset pageSize.
const (
	boltMagic   = 0xED0CDAED
	boltVersion = 2

	boltMagicOff    = 16
	boltVersionOff  = 20
	boltPageSizeOff = 24
	boltPgIDOff     = 56
	boltTxIDOff     = 64
	boltChecksumOff = 72
	boltMetaEnd     = 80 // the first byte after the checksum

	// MinPageSize and MaxPageSize bound the page size a DB file may declare.
	MinPageSize = 4096
	MaxPageSize = 65536
)

// BoltInfo is what CheckBolt learned from the meta pages: the page size and the
// transaction id and high-water page count of the newer valid meta page.
type BoltInfo struct {
	PageSize uint32
	TxID     uint64
	PgID     uint64
}

// MetaOK reports whether page, which starts at a meta page, holds a valid bbolt meta:
// the magic, version 2 and a matching checksum. It returns the meta's txid and
// high-water page count. A page shorter than the meta is not valid.
func MetaOK(page []byte) (txid, pgid uint64, ok bool) {
	if len(page) < boltMetaEnd {
		return 0, 0, false
	}
	if binary.LittleEndian.Uint32(page[boltMagicOff:]) != boltMagic ||
		binary.LittleEndian.Uint32(page[boltVersionOff:]) != boltVersion {
		return 0, 0, false
	}
	h := fnv.New64a()
	_, _ = h.Write(page[boltMagicOff:boltChecksumOff]) // hash.Hash.Write never returns an error
	if h.Sum64() != binary.LittleEndian.Uint64(page[boltChecksumOff:]) {
		return 0, 0, false
	}
	return binary.LittleEndian.Uint64(page[boltTxIDOff:]), binary.LittleEndian.Uint64(page[boltPgIDOff:]), true
}

// validPageSize reports whether n is a power of two from MinPageSize to MaxPageSize.
func validPageSize(n uint32) bool {
	return n >= MinPageSize && n <= MaxPageSize && n&(n-1) == 0
}

// declaredPageSize reads the page size field of the first page and reports whether it
// is a usable one.
func declaredPageSize(head []byte) (uint32, bool) {
	if len(head) < boltPageSizeOff+4 {
		return 0, false
	}
	ps := binary.LittleEndian.Uint32(head[boltPageSizeOff:])
	return ps, validPageSize(ps)
}

// CheckBolt checks the two meta pages in head, the first 2 x pageSize bytes of a DB
// file. The page size is read from page 0 and must be a power of two from 4 KiB to
// 64 KiB. The file is accepted when at least one meta page is valid, as bbolt itself
// does; the page with the higher txid is reported. Every refusal is a *VerifyError with
// the code bad_db_file.
func CheckBolt(head []byte) (BoltInfo, error) {
	ps, ok := declaredPageSize(head)
	if !ok {
		if len(head) < boltPageSizeOff+4 {
			return BoltInfo{}, &VerifyError{Code: ErrBadDBFile, Detail: "the DB file is too short to hold a first page"}
		}
		return BoltInfo{}, &VerifyError{Code: ErrBadDBFile, Detail: fmt.Sprintf("the DB file declares page size %d, which is not a power of two from %d to %d", ps, MinPageSize, MaxPageSize)}
	}
	if len(head) < 2*int(ps) {
		return BoltInfo{}, &VerifyError{Code: ErrBadDBFile, Detail: fmt.Sprintf("the DB file is shorter than its two meta pages (%d bytes of %d)", len(head), 2*int(ps))}
	}
	tx0, pg0, ok0 := MetaOK(head[:ps])
	tx1, pg1, ok1 := MetaOK(head[ps : 2*int(ps)])
	switch {
	case ok0 && (!ok1 || tx0 >= tx1):
		return BoltInfo{PageSize: ps, TxID: tx0, PgID: pg0}, nil
	case ok1:
		return BoltInfo{PageSize: ps, TxID: tx1, PgID: pg1}, nil
	}
	return BoltInfo{}, &VerifyError{Code: ErrBadDBFile, Detail: "neither bbolt meta page of the DB file is valid"}
}

// HeadBytes reads from r what CheckBolt needs: the first 4 KiB, then, when page 0
// declares a usable page size, the rest of the first 2 x pageSize bytes. A reader that
// ends early gives the bytes it had and no error, so CheckBolt can name the file as
// too short; any other read error is returned with the bytes read so far. It never
// reads more than 2 x MaxPageSize bytes.
func HeadBytes(r io.Reader) ([]byte, error) {
	head := make([]byte, MinPageSize)
	n, err := readUpTo(r, head)
	head = head[:n]
	if err != nil {
		return head, eofIsNil(err)
	}
	ps, ok := declaredPageSize(head)
	if !ok {
		return head, nil // CheckBolt names the bad page size
	}
	head = append(head, make([]byte, 2*int(ps)-MinPageSize)...)
	m, err := readUpTo(r, head[MinPageSize:])
	return head[:MinPageSize+m], eofIsNil(err)
}

// readUpTo fills buf from r like io.ReadFull, but reports the reader's own error as it
// came: io.EOF when the reader ended and io.ErrUnexpectedEOF only when the reader said
// so, which io.ReadFull cannot tell apart.
func readUpTo(r io.Reader, buf []byte) (int, error) {
	n, empty := 0, 0
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if errors.Is(err, io.EOF) && n == len(buf) {
			return n, nil // the buffer is full; the end shows on the next read
		}
		if err != nil {
			return n, err
		}
		if m > 0 {
			empty = 0
		} else if empty++; empty >= maxEmptyReads {
			return n, io.ErrNoProgress
		}
	}
	return n, nil
}

// maxEmptyReads is how many reads in a row may return nothing before readUpTo gives up,
// the same allowance bufio uses.
const maxEmptyReads = 100

func eofIsNil(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
