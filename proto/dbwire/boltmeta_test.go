// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"io"
	"testing"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
)

// The meta layout the tests edit, the same offsets the verifier reads.
const (
	offVersion  = 20
	offPageSize = 24
	offPgID     = 56
	offTxID     = 64
	offChecksum = 72
)

// reseal recomputes the checksum of the meta page that starts at page[0].
func reseal(page []byte) {
	h := fnv.New64a()
	_, _ = h.Write(page[16:72])
	binary.LittleEndian.PutUint64(page[offChecksum:], h.Sum64())
}

// fixtureHead returns the first 8 KiB of the fixture trivy.db, which are its two meta
// pages (page 0: txid 4, pgid 10; page 1: txid 3, pgid 7).
func fixtureHead(t *testing.T) []byte {
	t.Helper()
	db, _ := dbwiretest.FixtureDB(t)
	return append([]byte(nil), db[:8192]...)
}

func wantBadDBFile(t *testing.T, err error) {
	t.Helper()
	var ve *dbwire.VerifyError
	if !errors.As(err, &ve) || ve.Code != dbwire.ErrBadDBFile {
		t.Fatalf("CheckBolt = %v, want a *VerifyError with code bad_db_file", err)
	}
}

func TestMetaOKReadsTheFixturePages(t *testing.T) {
	t.Parallel()
	head := fixtureHead(t)
	if tx, pg, ok := dbwire.MetaOK(head[:4096]); !ok || tx != 4 || pg != 10 {
		t.Errorf("MetaOK(page 0) = %d, %d, %v, want 4, 10, true", tx, pg, ok)
	}
	if tx, pg, ok := dbwire.MetaOK(head[4096:]); !ok || tx != 3 || pg != 7 {
		t.Errorf("MetaOK(page 1) = %d, %d, %v, want 3, 7, true", tx, pg, ok)
	}
	if _, _, ok := dbwire.MetaOK(head[:79]); ok {
		t.Error("MetaOK accepted a page shorter than a meta")
	}
	bad := append([]byte(nil), head[:4096]...)
	bad[offChecksum] ^= 1
	if _, _, ok := dbwire.MetaOK(bad); ok {
		t.Error("MetaOK accepted a flipped checksum")
	}
	bad = append([]byte(nil), head[:4096]...)
	bad[offPgID] ^= 1 // a changed field under a checksum that no longer matches
	if _, _, ok := dbwire.MetaOK(bad); ok {
		t.Error("MetaOK accepted a changed pgid")
	}
}

func TestCheckBoltPicksTheNewerValidPage(t *testing.T) {
	t.Parallel()
	flipSum := func(h []byte, page int) { h[page*4096+offChecksum] ^= 1 }
	setTx := func(h []byte, page int, tx uint64) {
		binary.LittleEndian.PutUint64(h[page*4096+offTxID:], tx)
		reseal(h[page*4096 : page*4096+4096])
	}
	cases := []struct {
		name           string
		edit           func(h []byte)
		wantTx, wantPg uint64
	}{
		{"both valid, page 0 is newer", func([]byte) {}, 4, 10},
		{"both valid, page 1 is newer", func(h []byte) { setTx(h, 1, 9) }, 9, 7},
		{"equal txids take page 0", func(h []byte) { setTx(h, 1, 4) }, 4, 10},
		{"only page 1 is valid", func(h []byte) { flipSum(h, 0) }, 3, 7},
		{"only page 0 is valid", func(h []byte) { flipSum(h, 1) }, 4, 10},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			head := fixtureHead(t)
			c.edit(head)
			info, err := dbwire.CheckBolt(head)
			if err != nil {
				t.Fatalf("CheckBolt: %v", err)
			}
			if info.PageSize != 4096 || info.TxID != c.wantTx || info.PgID != c.wantPg {
				t.Errorf("CheckBolt = %+v, want page size 4096, txid %d, pgid %d", info, c.wantTx, c.wantPg)
			}
		})
	}
}

func TestCheckBoltRefuses(t *testing.T) {
	t.Parallel()
	setPageSize := func(n uint32) func([]byte) {
		return func(h []byte) { binary.LittleEndian.PutUint32(h[offPageSize:], n) }
	}
	setVersion := func(h []byte) {
		for _, p := range []int{0, 4096} {
			binary.LittleEndian.PutUint32(h[p+offVersion:], 3)
			reseal(h[p : p+4096])
		}
	}
	cases := []struct {
		name string
		edit func(h []byte) []byte
	}{
		{"neither checksum is valid", func(h []byte) []byte { h[offChecksum] ^= 1; h[4096+offChecksum] ^= 1; return h }},
		{"a page size of 3000", func(h []byte) []byte { setPageSize(3000)(h); return h }},
		{"a page size of 2048", func(h []byte) []byte { setPageSize(2048)(h); return h }},
		{"a page size of 128 KiB", func(h []byte) []byte { setPageSize(128 << 10)(h); return h }},
		{"a page size of zero", func(h []byte) []byte { setPageSize(0)(h); return h }},
		{"version 3 on both pages", func(h []byte) []byte { setVersion(h); return h }},
		{"a wrong magic on both pages", func(h []byte) []byte { h[16] ^= 1; h[4096+16] ^= 1; return h }},
		{"a head shorter than a first page", func(h []byte) []byte { return h[:20] }},
		{"a head with only the first page", func(h []byte) []byte { return h[:4096] }},
		{"a head one byte short of two pages", func(h []byte) []byte { return h[:8191] }},
		{"an empty head", func([]byte) []byte { return nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := dbwire.CheckBolt(c.edit(fixtureHead(t)))
			wantBadDBFile(t, err)
		})
	}
}

// bigHead builds two meta pages of the given page size, valid and sealed.
func bigHead(ps uint32) []byte {
	head := make([]byte, 2*int(ps))
	for i, tx := range []uint64{7, 8} {
		page := head[i*int(ps) : (i+1)*int(ps)]
		binary.LittleEndian.PutUint32(page[16:], 0xED0CDAED)
		binary.LittleEndian.PutUint32(page[offVersion:], 2)
		binary.LittleEndian.PutUint32(page[offPageSize:], ps)
		binary.LittleEndian.PutUint64(page[offPgID:], 10)
		binary.LittleEndian.PutUint64(page[offTxID:], tx)
		reseal(page)
	}
	return head
}

func TestCheckBoltAcceptsTheLargestPageSize(t *testing.T) {
	t.Parallel()
	for _, ps := range []uint32{4096, 8192, 16384, 32768, 65536} {
		info, err := dbwire.CheckBolt(bigHead(ps))
		if err != nil {
			t.Errorf("page size %d: %v", ps, err)
			continue
		}
		if info.PageSize != ps || info.TxID != 8 || info.PgID != 10 {
			t.Errorf("page size %d: CheckBolt = %+v", ps, info)
		}
	}
}

// pacedReader hands out at most step bytes per read and counts them.
type pacedReader struct {
	r    io.Reader
	step int
	n    int
}

func (p *pacedReader) Read(b []byte) (int, error) {
	if len(b) > p.step {
		b = b[:p.step]
	}
	n, err := p.r.Read(b)
	p.n += n
	return n, err
}

func TestHeadBytesReadsExactlyWhatCheckBoltNeeds(t *testing.T) {
	t.Parallel()
	for _, ps := range []uint32{4096, 16384, 65536} {
		stream := append(bigHead(ps), bytes.Repeat([]byte{1}, 3*int(ps))...) // more than needed follows
		src := &pacedReader{r: bytes.NewReader(stream), step: 1000}
		head, err := dbwire.HeadBytes(src)
		if err != nil {
			t.Fatalf("page size %d: HeadBytes: %v", ps, err)
		}
		if len(head) != 2*int(ps) || src.n != 2*int(ps) {
			t.Errorf("page size %d: HeadBytes returned %d bytes after reading %d, want %d of each", ps, len(head), src.n, 2*int(ps))
		}
		if _, err := dbwire.CheckBolt(head); err != nil {
			t.Errorf("page size %d: CheckBolt on what HeadBytes read: %v", ps, err)
		}
	}
}

func TestHeadBytesOnAShortOrBrokenReader(t *testing.T) {
	t.Parallel()
	fixture := fixtureHead(t)
	// A reader that ends early gives what it had and no error.
	for _, n := range []int{0, 100, 4096, 5000, 8191} {
		head, err := dbwire.HeadBytes(bytes.NewReader(fixture[:n]))
		if err != nil || len(head) != n {
			t.Errorf("a reader of %d bytes: HeadBytes = %d bytes, %v; want %d bytes and no error", n, len(head), err, n)
		}
	}
	// A page size that is not usable stops the read at the first 4 KiB.
	bad := append(append([]byte(nil), fixture...), make([]byte, 100000)...)
	binary.LittleEndian.PutUint32(bad[offPageSize:], 3000)
	src := &pacedReader{r: bytes.NewReader(bad), step: 1 << 20}
	if head, err := dbwire.HeadBytes(src); err != nil || len(head) != 4096 || src.n != 4096 {
		t.Errorf("a bad page size: HeadBytes = %d bytes after %d read, %v; want 4096 and no error", len(head), src.n, err)
	}
	// An error of the reader's own is returned, not turned into a short head.
	boom := errors.New("connection reset")
	head, err := dbwire.HeadBytes(&failingReader{b: fixture[:5000], err: boom})
	if !errors.Is(err, boom) || len(head) != 5000 {
		t.Errorf("a failing reader: HeadBytes = %d bytes, %v; want 5000 bytes and the reader's error", len(head), err)
	}
	// A reader that says it ended unexpectedly is an error, as a cut tar entry is.
	_, err = dbwire.HeadBytes(&failingReader{b: fixture[:5000], err: io.ErrUnexpectedEOF})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("an unexpected end: HeadBytes error = %v, want io.ErrUnexpectedEOF", err)
	}
}
